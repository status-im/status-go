package processor

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"encoding/hex"
	"slices"

	"github.com/golang/protobuf/proto"
	"github.com/pkg/errors"
	mvdsproto "github.com/status-im/mvds/protobuf"
	"github.com/waku-org/sds-go-bindings/sds"
	otelattribute "go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/instrumentation/trace"
	adapters "github.com/status-im/status-go/pkg/messaging/adapters"
	common "github.com/status-im/status-go/pkg/messaging/common"
	"github.com/status-im/status-go/pkg/messaging/controller/utils"
	encryption "github.com/status-im/status-go/pkg/messaging/layers/encryption"
	"github.com/status-im/status-go/pkg/messaging/layers/encryption/multidevice"
	"github.com/status-im/status-go/pkg/messaging/layers/encryption/sharedsecret"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability"
	"github.com/status-im/status-go/pkg/messaging/layers/segmentation"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/pubsub"
)

const (
	maxNumOfEphemeralKeys = 3
)

var errReliabilityNotStarted = errors.New("reliability not started")

type Processor struct {
	identity *ecdsa.PrivateKey
	stack    *common.MessagingStack

	messageConfirmationStorage common.MessageConfirmationPersistence
	hashRatchetStorage         common.HashRatchetPersistence

	ephemeralKeysManager *EphemeralKeysManager

	publisher *pubsub.Publisher
	logger    *zap.Logger

	tracer trace.Tracer
}

func NewProcessor(
	identity *ecdsa.PrivateKey,
	stack *common.MessagingStack,
	messageConfirmationStorage common.MessageConfirmationPersistence,
	hashRatchetStorage common.HashRatchetPersistence,
	logger *zap.Logger,
	tracer trace.Tracer,
) *Processor {
	return &Processor{
		identity:                   identity,
		stack:                      stack,
		messageConfirmationStorage: messageConfirmationStorage,
		hashRatchetStorage:         hashRatchetStorage,
		ephemeralKeysManager:       NewEphemeralKeysManager(maxNumOfEphemeralKeys),
		publisher:                  pubsub.NewPublisher(),
		logger:                     logger.Named("processor"),
		tracer:                     tracer,
	}
}

func (r *Processor) Publisher() *pubsub.Publisher {
	return r.publisher
}

func (r *Processor) GetEphemeralKey() (*ecdsa.PrivateKey, error) {
	key, err := r.ephemeralKeysManager.GetRandom()
	if err != nil {
		return nil, err
	}
	_, err = r.stack.Transport.LoadKeyFilters(key)
	if err != nil {
		return nil, err
	}
	return key, nil
}

func (r *Processor) ProcessMessage(msg *messagingtypes.ReceivedMessage) (*messagingtypes.HandleMessageResponse, error) {
	response, err := r.processMessage(msg)
	if response == nil || err != nil {
		return nil, err
	}

	// Process queued hash ratchet messages
	for _, message := range response.messages {
		queuedMessagesResponse, err := r.processQueuedHashRatchetMessages(message.EncryptionLayer.HashRatchetInfo)
		if err != nil {
			return nil, err
		}
		response.messages = append(response.messages, queuedMessagesResponse.messages...)
		response.ackedMessageIDs = append(response.ackedMessageIDs, queuedMessagesResponse.ackedMessageIDs...)
		response.consumedEnvelopeHashes = append(response.consumedEnvelopeHashes, queuedMessagesResponse.consumedEnvelopeHashes...)
		response.rejectedEnvelopeHashes = append(response.rejectedEnvelopeHashes, queuedMessagesResponse.rejectedEnvelopeHashes...)
		response.retryableMessages = append(response.retryableMessages, queuedMessagesResponse.retryableMessages...)
		response.installationActivities = append(response.installationActivities, queuedMessagesResponse.installationActivities...)
	}

	if msg.FromHashRatchetQueue {
		if err := r.hashRatchetStorage.DeleteMessages([][]byte{msg.Hash}); err != nil {
			return nil, errors.Wrap(err, "failed to delete retried hash ratchet message")
		}
	}

	return &messagingtypes.HandleMessageResponse{
		Messages:               response.messages,
		AckedMessageIDs:        response.ackedMessageIDs,
		ConsumedEnvelopeHashes: response.consumedEnvelopeHashes,
		RejectedEnvelopeHashes: response.rejectedEnvelopeHashes,
		RetryableMessages:      response.retryableMessages,
		InstallationActivities: response.installationActivities,
	}, nil
}

type processMessageResponse struct {
	messages               []*messagingtypes.Message
	ackedMessageIDs        []types.HexBytes
	consumedEnvelopeHashes [][]byte
	rejectedEnvelopeHashes [][]byte
	retryableMessages      []*messagingtypes.ReceivedMessage
	installationActivities []messagingtypes.InstallationActivity
}

type sdsLayerReliability interface {
	UnwrapPayloadFromSDSWithContext([]byte, []byte) ([]byte, []byte, string, bool, error)
	RecordSDSMessageReceived(string, []byte, [][]byte) error
}

func (r *Processor) processMessage(m *messagingtypes.ReceivedMessage) (*processMessageResponse, error) {
	logger := r.logger.With(zap.Stringer("hash", types.HexBytes(m.Hash)))
	logger.Debug("processing received message")

	responseMessage := &messagingtypes.Message{}

	response := &processMessageResponse{
		messages:        []*messagingtypes.Message{responseMessage},
		ackedMessageIDs: []types.HexBytes{},
	}

	err := processTransportLayer(responseMessage, m)
	if err != nil {
		logger.Error("failed to process transport layer", zap.Error(err))
		return nil, err
	}

	err = r.processSegmentationLayer(responseMessage)
	if err != nil {
		return nil, err
	}

	hashes := [][]byte{m.Hash}
	if responseMessage.SegmentationLayer.Segmented {
		// Segments not completed yet, stop processing
		if !responseMessage.SegmentationLayer.Completed {
			return nil, nil
		}
		hashes = responseMessage.SegmentationLayer.Hashes
	}

	ctx, span := r.tracer.Start(trace.DeriveRemoteContext(utils.MergeByteSlices(hashes)), "Processor.processMessage",
		oteltrace.WithAttributes(
			otelattribute.String("hash", types.EncodeHex(m.Hash)),
			otelattribute.StringSlice("hashes", types.EncodeHexes(hashes)),
		),
	)
	defer span.End()

	err = r.processEncryptionLayer(ctx, responseMessage, logger)
	if err == nil {
		span.AddEvent("encryption layer processed")
	} else if activity := responseMessage.EncryptionLayer.OwnInstallationActivity; activity != nil &&
		(errors.Is(err, encryption.ErrNoPayload) || errors.Is(err, encryption.ErrNotPairedDevice)) {
		if err := r.completeReconstructedMessage(responseMessage); err != nil {
			return nil, errors.Wrap(err, "failed to complete processed segmented message")
		}
		response.installationActivities = append(response.installationActivities, *activity)
		response.messages = nil
		response.consumedEnvelopeHashes = hashes
		return response, nil
	} else {
		// Hash ratchet with a group id not found yet, save the message for future processing
		if err == encryption.ErrHashRatchetGroupIDNotFound && len(responseMessage.EncryptionLayer.HashRatchetInfo) == 1 {
			info := responseMessage.EncryptionLayer.HashRatchetInfo[0]
			span.AddEvent("hash ratchet with group id not found yet", oteltrace.WithAttributes(
				otelattribute.String("groupID", types.ToHex(info.GroupID)),
			))
			return nil, r.hashRatchetStorage.SaveMessage(info.GroupID, info.KeyID, m)
		} else {
			span.AddEvent("encryption layer not processed", oteltrace.WithAttributes(
				otelattribute.String("error", err.Error()),
			))
			logger.Debug("failed to process encryption layer", zap.Error(err))
		}
	}

	// A broken SDS layer yields a payload that silently fails to decode further up,
	// so fail the whole envelope instead: it must be retried, not marked processed.
	err = r.processSDSLayer(responseMessage)
	if err != nil {
		if errors.Is(err, sds.ErrMessageRejected) {
			if completeErr := r.completeReconstructedMessage(responseMessage); completeErr != nil {
				return nil, errors.Wrap(completeErr, "failed to complete rejected segmented message")
			}
			logger.Debug("discarding unauthorized SDS message", zap.Error(err))
			response.messages = nil
			response.consumedEnvelopeHashes = hashes
			response.rejectedEnvelopeHashes = hashes
			return response, nil
		}
		logger.Error("failed to unwrap payload for SDS", zap.Error(err))
		return nil, err
	}
	if err := r.completeReconstructedMessage(responseMessage); err != nil {
		return nil, errors.Wrap(err, "failed to complete processed segmented message")
	}
	if activity := responseMessage.EncryptionLayer.OwnInstallationActivity; activity != nil {
		response.installationActivities = append(response.installationActivities, *activity)
	}
	if responseMessage.SDSSync {
		response.messages = nil
		response.consumedEnvelopeHashes = hashes
		return response, nil
	}

	messages, ackedMessageIDs, err := r.processReliabilityLayer(responseMessage, logger)
	if err == nil {
		span.AddEvent("reliability layer processed")
		response.messages = messages
		response.ackedMessageIDs = ackedMessageIDs
	} else {
		span.AddEvent("reliability layer not processed")
		logger.Debug("failed to process reliability layer", zap.Error(err))
	}

	return response, nil
}

func (r *Processor) completeReconstructedMessage(message *messagingtypes.Message) error {
	if !message.SegmentationLayer.Segmented || !message.SegmentationLayer.Completed {
		return nil
	}
	return r.stack.Segmentation.CompleteReconstruction(message.TransportLayer.Payload, message.SigPubKey())
}

func (r *Processor) processQueuedHashRatchetMessages(hashRatchetInfos []*messagingtypes.HashRatchetInfo) (*processMessageResponse, error) {
	response := &processMessageResponse{
		messages:        []*messagingtypes.Message{},
		ackedMessageIDs: []types.HexBytes{},
	}

	for _, hashRatchetInfo := range hashRatchetInfos {
		messages, err := r.hashRatchetStorage.GetMessages(hashRatchetInfo.KeyID)
		if err != nil {
			return nil, err
		}

		var processedIds [][]byte
		for _, message := range messages {
			logger := r.logger.With(zap.String("hash", types.EncodeHex(message.Hash)))
			logger.Debug("processing queued hash ratchet message")

			r, err := r.processMessage(message)
			if err != nil {
				if errors.Is(err, sds.ErrAuthorizationFailed) {
					retryMessage := *message
					retryMessage.FromHashRatchetQueue = true
					response.retryableMessages = append(response.retryableMessages, &retryMessage)
				}
				continue
			}
			if r == nil {
				// Not processed: the message is still incomplete (segmentation) or was
				// re-queued waiting for its hash ratchet key — leave it in the queue.
				continue
			}

			processedIds = append(processedIds, message.Hash)

			response.messages = append(response.messages, r.messages...)
			response.ackedMessageIDs = append(response.ackedMessageIDs, r.ackedMessageIDs...)
			response.consumedEnvelopeHashes = append(response.consumedEnvelopeHashes, r.consumedEnvelopeHashes...)
			response.rejectedEnvelopeHashes = append(response.rejectedEnvelopeHashes, r.rejectedEnvelopeHashes...)
			response.retryableMessages = append(response.retryableMessages, r.retryableMessages...)
			response.installationActivities = append(response.installationActivities, r.installationActivities...)
		}

		err = r.hashRatchetStorage.DeleteMessages(processedIds)
		if err != nil {
			r.logger.Warn("failed to delete hash ratchet messages", zap.Error(err))
			return nil, err
		}
	}

	return response, nil
}

func processTransportLayer(m *messagingtypes.Message, receivedMessage *messagingtypes.ReceivedMessage) error {
	publicKey, err := crypto.UnmarshalPubkey(receivedMessage.Sig)
	if err != nil {
		return errors.Wrap(err, "failed to get signature")
	}

	m.TransportLayer.Message = receivedMessage
	m.TransportLayer.Hash = receivedMessage.Hash
	m.TransportLayer.SigPubKey = publicKey
	m.TransportLayer.Payload = receivedMessage.Payload

	if receivedMessage.Dst != nil {
		publicKey, err := crypto.UnmarshalPubkey(receivedMessage.Dst)
		if err != nil {
			return err
		}
		m.TransportLayer.Dst = publicKey
	}

	return nil
}

func (r *Processor) processSegmentationLayer(m *messagingtypes.Message) error {
	reconstructedPayload, transportIDs, err := r.stack.Segmentation.ReconstructForProcessing(
		m.TransportLayer.Payload,
		m.TransportLayer.SigPubKey,
		m.TransportLayer.Hash)

	switch err {
	case nil:
		m.TransportLayer.Payload = reconstructedPayload
		m.SegmentationLayer.Segmented = true
		m.SegmentationLayer.Completed = true
		m.SegmentationLayer.Hashes = transportIDs
	case segmentation.ErrIncomplete:
		m.SegmentationLayer.Segmented = true
		m.SegmentationLayer.Completed = false
		err = nil
	case segmentation.ErrAlreadyCompleted:
		// A duplicate segment for an already reconstructed message should be ignored.
		m.SegmentationLayer.Segmented = true
		m.SegmentationLayer.Completed = false
		err = nil
	case segmentation.ErrInvalidPayload:
		m.SegmentationLayer.Segmented = false
		m.SegmentationLayer.Completed = false
		err = nil
	}

	return err
}

func (r *Processor) processEncryptionLayer(ctx context.Context, m *messagingtypes.Message, logger *zap.Logger) error {
	logger = logger.Named("processEncryptionLayer")

	ctx, span := r.tracer.Start(ctx, "Processor.processEncryptionLayer")
	defer span.End()

	// As we handle non-encrypted messages, we make sure that DecryptPayload
	// is set regardless of whether this step is successful
	m.EncryptionLayer.Payload = m.TransportLayer.Payload

	// if it's an ephemeral key, we don't negotiate a topic
	ephemeralKey := r.ephemeralKeysManager.GetPrivateKeyFor(m.TransportLayer.Dst)
	if ephemeralKey != nil {
		span.AddEvent("targeted ephemeral key")
		return nil
	}

	var protocolMessage encryption.ProtocolMessage
	err := proto.Unmarshal(m.TransportLayer.Payload, &protocolMessage)
	if err != nil {
		return errors.Wrap(err, "failed to unmarshal ProtocolMessage")
	}

	response, err := r.stack.Encryption.HandleMessage(
		ctx,
		r.identity,
		m.SigPubKey(),
		&protocolMessage,
		m.TransportLayer.Hash,
	)

	// Bundles are saved before decryption, so they count even if the payload
	// could not be decrypted (e.g. an empty envelope from a freshly paired device).
	if id, ok := ownInstallationWithBundle(&protocolMessage, m.SigPubKey(), &r.identity.PublicKey, r.stack.Encryption.GetMultiDevice().InstallationID(), err); ok {
		r.reportInstallationOnline(id)
	}

	if response != nil && response.OwnInstallationTimestamp > 0 {
		m.EncryptionLayer.OwnInstallationActivity = &messagingtypes.InstallationActivity{
			InstallationID: protocolMessage.GetInstallationId(),
			Timestamp:      response.OwnInstallationTimestamp,
		}
	}

	switch err {
	case nil:
		m.EncryptionLayer.Payload = response.DecryptedMessage
		m.EncryptionLayer.SenderInstallation = response.SenderInstallation
		m.EncryptionLayer.HashRatchetGroupID = response.HashRatchetGroupID
		m.EncryptionLayer.Installations = adapters.FromEncryptionInstallations(response.Installations)
		m.EncryptionLayer.HashRatchetInfo = adapters.FromEncryptionHashRatchets(response.HashRatchetInfo)

		err := r.ProcessSharedSecrets(response.SharedSecrets)
		if err != nil {
			logger.Error("failed to process shared secrets", zap.Error(err))
		}
	case encryption.ErrHashRatchetGroupIDNotFound:
		if response != nil {
			m.EncryptionLayer.HashRatchetInfo = adapters.FromEncryptionHashRatchets(response.HashRatchetInfo)
		}
	case encryption.ErrDeviceNotFound:
		pubsub.Publish(r.publisher, SenderUnawareOfInstallation{
			PublicKey: m.SigPubKey(),
		})
	default:
		logger.Error("failed to decrypt message", zap.Error(err))
	}

	return err
}

// reportInstallationOnline brings forward pending retries towards one of our installations.
func (r *Processor) reportInstallationOnline(installationID string) {
	installations, err := r.stack.Encryption.GetMultiDevice().GetOurInstallations(&r.identity.PublicKey)
	if err != nil {
		r.logger.Warn("failed to get our installations", zap.Error(err))
	}
	r.stack.Reliability.ReportInstallationOnline(installationID, isLegacySelfSendTarget(installations, installationID))
}

// isLegacySelfSendTarget mirrors the targets of the legacy self-send route: the
// enabled legacy installations, or every enabled one when none is legacy.
func isLegacySelfSendTarget(installations []*multidevice.Installation, installationID string) bool {
	var legacyIDs, enabledIDs []string
	for _, i := range installations {
		if !i.Enabled {
			continue
		}
		enabledIDs = append(enabledIDs, i.ID)
		if i.Version < encryption.InstallationMVDSVersion {
			legacyIDs = append(legacyIDs, i.ID)
		}
	}
	targets := legacyIDs
	if len(targets) == 0 {
		targets = enabledIDs
	}
	return slices.Contains(targets, installationID)
}

// ownInstallationWithBundle returns the ID of another installation of ours whose
// prekey bundle was just imported, which makes pending sends to it deliverable.
// Our own published envelopes are received back and must not count.
func ownInstallationWithBundle(
	pm *encryption.ProtocolMessage,
	sender, identity *ecdsa.PublicKey,
	localInstallationID string,
	handleErr error,
) (string, bool) {
	id := pm.GetInstallationId()
	if id == "" || id == localInstallationID || len(pm.GetBundles()) == 0 ||
		sender == nil || !sender.Equal(identity) {
		return "", false
	}
	// Any other error may mean the bundle was rejected
	if handleErr != nil &&
		!errors.Is(handleErr, encryption.ErrNoPayload) &&
		!errors.Is(handleErr, encryption.ErrNotPairedDevice) {
		return "", false
	}
	return id, true
}

func (r *Processor) processSDSLayer(msg *messagingtypes.Message) error {
	return r.processSDSLayerWithReliability(msg, r.stack.Reliability)
}

func (r *Processor) processSDSLayerWithReliability(msg *messagingtypes.Message, sdsLayer sdsLayerReliability) error {
	if len(msg.EncryptionLayer.Payload) <= 0 {
		return nil
	}

	unwrappedPayload, sdsMessageID, channelID, isSDS, err := sdsLayer.UnwrapPayloadFromSDSWithContext(
		msg.EncryptionLayer.Payload, reliability.BuildSDSAuthorizationContext(msg.SigPubKey(), msg.EncryptionLayer.HashRatchetGroupID),
	)
	if err != nil {
		return err
	}

	metadataOnly := isSDS && unwrappedPayload == nil
	if isSDS && !metadataOnly {
		envelopeHashes := [][]byte{msg.TransportLayer.Hash}
		if msg.SegmentationLayer.Segmented {
			envelopeHashes = msg.SegmentationLayer.Hashes
		}
		if err := sdsLayer.RecordSDSMessageReceived(channelID, sdsMessageID, envelopeHashes); err != nil {
			r.logger.Error("failed to persist received SDS message and retrieval hints",
				zap.String("channelID", channelID),
				zap.String("messageID", types.EncodeHex(sdsMessageID)),
				zap.Error(err),
			)
		}
	}

	msg.SDSWrapped = !bytes.Equal(msg.EncryptionLayer.Payload, unwrappedPayload)
	msg.SDSSync = metadataOnly
	msg.EncryptionLayer.Payload = unwrappedPayload
	return nil
}

func (r *Processor) ProcessSharedSecrets(secrets []*sharedsecret.Secret) error {
	for _, secret := range secrets {
		_, err := r.stack.Transport.ProcessNegotiatedSecret(messagingtypes.NegotiatedSecret{
			PublicKey: secret.Identity,
			Key:       secret.Key,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func (r *Processor) processReliabilityLayer(m *messagingtypes.Message, logger *zap.Logger) ([]*messagingtypes.Message, []types.HexBytes, error) {
	if !r.stack.Reliability.Started() {
		return nil, nil, errReliabilityNotStarted
	}

	deliveries, err := r.unwrapMVDSMessage(m)
	if err != nil {
		return nil, nil, err
	}

	var statusMessages []*messagingtypes.Message
	var ackedMessageIDs []types.HexBytes
	for _, delivery := range deliveries {
		for _, data := range delivery.payload.Messages {
			message, err := m.Clone()
			if err != nil {
				return nil, nil, err
			}
			message.EncryptionLayer.Payload = data.Body
			statusMessages = append(statusMessages, message)
		}
		for _, ack := range delivery.payload.Acks {
			messageID, err := r.messageConfirmationStorage.MarkAsConfirmedFrom(ack, delivery.peer)
			if err != nil {
				logger.Info("got datasync acknowledge for message we don't have in db", zap.String("ack", hex.EncodeToString(ack)))
				continue
			}
			if len(messageID) != 0 {
				r.stack.Transport.ConfirmMessageDelivered(messageID.String())
				ackedMessageIDs = append(ackedMessageIDs, messageID)
			}
		}
	}

	return statusMessages, ackedMessageIDs, nil
}

type mvdsDelivery struct {
	payload *mvdsproto.Payload
	peer    []byte
}

func (r *Processor) unwrapMVDSMessage(m *messagingtypes.Message) ([]mvdsDelivery, error) {
	key := m.SigPubKey()
	sender := m.EncryptionLayer.SenderInstallation
	devices := r.stack.Encryption.GetMultiDevice()
	local := devices.InstallationID()
	payload := m.EncryptionLayer.Payload

	if sender != "" && key != nil && !crypto.IsPubKeyEqual(key, &r.identity.PublicKey) {
		scoped, legacy, err := r.stack.Reliability.ProcessRemoteInstallationPayload(key, local, sender, payload)
		if err != nil {
			return nil, err
		}
		peer := reliability.RemoteInstallationPeerID(key, sender)
		return []mvdsDelivery{{legacy, crypto.CompressPubkey(key)}, {scoped, peer[:]}}, nil
	}

	if sender != "" && sender != local && key != nil && crypto.IsPubKeyEqual(key, &r.identity.PublicKey) {
		installations, err := devices.GetOurInstallations(key)
		if err != nil {
			return nil, err
		}
		for _, installation := range installations {
			if installation.ID != sender || installation.Version < encryption.InstallationMVDSVersion {
				continue
			}
			// Pairing can be one-way. Receive data from the known sender and
			// accept installation-scoped ACKs only from enabled targets.
			scoped, legacy, err := r.stack.Reliability.ProcessInstallationPayload(local, sender, payload, installation.Enabled)
			if err != nil {
				return nil, err
			}
			peer := reliability.InstallationPeerID(key, sender)
			return []mvdsDelivery{{legacy, crypto.CompressPubkey(key)}, {scoped, peer[:]}}, nil
		}
	}
	packet, err := r.stack.Reliability.UnwrapAndAcknowledgeMessage(key, payload)
	if err != nil {
		return nil, err
	}
	return []mvdsDelivery{{packet, crypto.CompressPubkey(key)}}, nil
}
