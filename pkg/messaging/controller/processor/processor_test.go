package processor

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/brianvoe/gofakeit/v6"
	"github.com/golang/protobuf/proto"
	bindata "github.com/status-im/migrate/v4/source/go_bindata"
	mvdsnode "github.com/status-im/mvds/node"
	mvdsmigrations "github.com/status-im/mvds/persistenceutil"
	mvdsproto "github.com/status-im/mvds/protobuf"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"github.com/waku-org/sds-go-bindings/sds"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/instrumentation/trace"
	"github.com/status-im/status-go/internal/testutils"
	common "github.com/status-im/status-go/pkg/messaging/common"
	commonmigrations "github.com/status-im/status-go/pkg/messaging/common/migrations"
	encryption "github.com/status-im/status-go/pkg/messaging/layers/encryption"
	encryptionmigrations "github.com/status-im/status-go/pkg/messaging/layers/encryption/migrations"
	"github.com/status-im/status-go/pkg/messaging/layers/encryption/multidevice"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability"
	reliabilitymigrations "github.com/status-im/status-go/pkg/messaging/layers/reliability/migrations"
	reliabilitypb "github.com/status-im/status-go/pkg/messaging/layers/reliability/protobuf"
	segmentation "github.com/status-im/status-go/pkg/messaging/layers/segmentation"
	segmentationmigrations "github.com/status-im/status-go/pkg/messaging/layers/segmentation/migrations"
	transport "github.com/status-im/status-go/pkg/messaging/layers/transport"
	transportmigrations "github.com/status-im/status-go/pkg/messaging/layers/transport/migrations"
	"github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/messaging/waku"
)

func TestProcessorSuite(t *testing.T) {
	suite.Run(t, new(ProcessorSuite))
}

type ProcessorSuite struct {
	suite.Suite

	processor   *Processor
	testPayload []byte
	logger      *zap.Logger
}

type testSDSRetrievalHintPersistence struct {
	hints        map[string][][]byte
	saveError    error
	received     map[string]bool
	receiveError error
}

type metadataOnlySDSLayerStub struct {
	channelID string
	received  bool
}

func (s *metadataOnlySDSLayerStub) UnwrapPayloadFromSDSWithContext([]byte, []byte) ([]byte, []byte, string, bool, error) {
	return nil, nil, s.channelID, true, nil
}

func (s *metadataOnlySDSLayerStub) RecordSDSMessageReceived(string, []byte, [][]byte) error {
	s.received = true
	return nil
}

func (p *testSDSRetrievalHintPersistence) SaveSDSMessageReceived(channelID, messageID string, envelopeHashes [][]byte) error {
	if p.receiveError != nil {
		return p.receiveError
	}
	if err := p.SaveSDSRetrievalHints(channelID, messageID, envelopeHashes); err != nil {
		return err
	}
	if p.received == nil {
		p.received = make(map[string]bool)
	}
	p.received[channelID+":"+messageID] = true
	return nil
}

func (p *testSDSRetrievalHintPersistence) IsSDSMessageReceived(channelID, messageID string) (bool, error) {
	return p.received[channelID+":"+messageID], nil
}

func (*testSDSRetrievalHintPersistence) DeleteExpiredSDSReceivedMessages() error {
	return nil
}

func (p *testSDSRetrievalHintPersistence) SaveSDSRetrievalHints(channelID, messageID string, envelopeHashes [][]byte) error {
	if p.saveError != nil {
		return p.saveError
	}
	key := channelID + ":" + messageID
	p.hints[key] = append(p.hints[key], envelopeHashes...)
	return nil
}

func (p *testSDSRetrievalHintPersistence) LoadSDSRetrievalHints(channelID, messageID string) ([][]byte, error) {
	return p.hints[channelID+":"+messageID], nil
}

func (s *ProcessorSuite) newStandaloneReliability(persistence ...sds.PersistenceCallbacks) *reliability.Reliability {
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer(nil))
	s.Require().NoError(err)

	s.T().Cleanup(func() {
		s.Require().NoError(db.Close())
	})

	err = mvdsmigrations.Migrate(db)
	s.Require().NoError(err)

	identity, err := crypto.GenerateKey()
	s.Require().NoError(err)

	r, err := reliability.NewReliability(
		mvdsnode.NewSQLitePersistence(db),
		identity,
		func(string, []reliability.MissingDependency, string) error { return nil },
		s.logger,
		persistence...,
	)
	s.Require().NoError(err)

	s.T().Cleanup(r.Close)

	return r
}

type failingSDSLoadPersistence struct {
	loadError error
}

type processorSDSAuthorizerFunc func(sds.AuthorizationMessage) (bool, error)

func (f processorSDSAuthorizerFunc) Authorize(message sds.AuthorizationMessage) (bool, error) {
	return f(message)
}

func (s *ProcessorSuite) TestSDSAuthorizationStopsBeforeReceivedEvidence() {
	for _, failure := range []bool{false, true} {
		s.Run(fmt.Sprintf("authorization-error=%t", failure), func() {
			sender := s.newStandaloneReliability()
			wrapped, messageID, err := sender.WrapPayloadForSDS(s.testPayload, "channel")
			s.Require().NoError(err)
			receiver := s.newStandaloneReliability()
			store := &testSDSRetrievalHintPersistence{hints: make(map[string][][]byte)}
			receiver.SetSDSRetrievalHintPersistence(store)
			var context []byte
			s.Require().NoError(receiver.SetSDSAuthorizer(processorSDSAuthorizerFunc(func(message sds.AuthorizationMessage) (bool, error) {
				context = message.AuthorizationContext
				if failure {
					return false, errors.New("permission lookup failed")
				}
				return false, nil
			})))
			s.processor.stack.Reliability = receiver
			key, err := crypto.GenerateKey()
			s.Require().NoError(err)
			message := &types.ReceivedMessage{
				Sig:     crypto.FromECDSAPub(&key.PublicKey),
				Payload: wrapped,
				Hash:    crypto.Keccak256(wrapped),
			}
			response, err := s.processor.ProcessMessage(message)
			if failure {
				s.Require().ErrorIs(err, sds.ErrAuthorizationFailed)
				s.Require().Nil(response)
			} else {
				s.Require().NoError(err)
				s.Require().Empty(response.Messages)
				s.Require().Equal([][]byte{message.Hash}, response.ConsumedEnvelopeHashes)
			}
			s.Require().Equal(message.Sig, context)
			received, err := store.IsSDSMessageReceived("channel", cryptotypes.EncodeHex(messageID))
			s.Require().NoError(err)
			s.Require().False(received)
			s.Require().Empty(store.hints)
		})
	}
}

func (s *ProcessorSuite) TestSegmentedSDSMessageCanRetryAfterAuthorizationError() {
	sender := s.newStandaloneReliability()
	wrapped, messageID, err := sender.WrapPayloadForSDS([]byte("retry segmented SDS message"), "channel")
	s.Require().NoError(err)
	segments, err := s.processor.stack.Segmentation.Segment(wrapped, (len(wrapped)+1)/2)
	s.Require().NoError(err)
	s.Require().Len(segments, 2)

	receiver := s.newStandaloneReliability()
	store := &testSDSRetrievalHintPersistence{hints: make(map[string][][]byte)}
	receiver.SetSDSRetrievalHintPersistence(store)
	var authorizationCalls int
	s.Require().NoError(receiver.SetSDSAuthorizer(processorSDSAuthorizerFunc(func(sds.AuthorizationMessage) (bool, error) {
		authorizationCalls++
		if authorizationCalls == 1 {
			return false, errors.New("temporary authorization lookup failure")
		}
		return true, nil
	})))
	s.processor.stack.Reliability = receiver

	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	lastSegment := segments[len(segments)-1]
	var lastHash []byte
	for i, segment := range segments {
		lastHash = crypto.Keccak256(segment)
		response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
			Sig: crypto.FromECDSAPub(&key.PublicKey), Hash: lastHash, Payload: segment,
		})
		if i == 0 {
			s.Require().NoError(err)
			s.Require().Nil(response)
			continue
		}
		s.Require().ErrorIs(err, sds.ErrAuthorizationFailed)
		s.Require().Nil(response)
	}

	received, err := store.IsSDSMessageReceived("channel", cryptotypes.EncodeHex(messageID))
	s.Require().NoError(err)
	s.Require().False(received, "failed authorization must not record received evidence")

	response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
		Sig: crypto.FromECDSAPub(&key.PublicKey), Hash: lastHash, Payload: lastSegment,
	})
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Equal(2, authorizationCalls)
	received, err = store.IsSDSMessageReceived("channel", cryptotypes.EncodeHex(messageID))
	s.Require().NoError(err)
	s.Require().True(received, "the retained reconstruction must be retryable")

	response, err = s.processor.ProcessMessage(&types.ReceivedMessage{
		Sig: crypto.FromECDSAPub(&key.PublicKey), Hash: lastHash, Payload: lastSegment,
	})
	s.Require().NoError(err)
	s.Require().Nil(response, "successfully processed segments must still be deduplicated")
}

func (*failingSDSLoadPersistence) SaveChannelMeta(string, []byte) error { return nil }
func (*failingSDSLoadPersistence) UpdateHistory(string, sds.HistoryUpdate) error {
	return nil
}
func (p *failingSDSLoadPersistence) LoadChannel(string) (sds.ChannelData, error) {
	return sds.ChannelData{}, p.loadError
}
func (*failingSDSLoadPersistence) DropChannel(string) error { return nil }

func (s *ProcessorSuite) TestSDSLoadFailureStopsProcessingAndAllowsRetry() {
	sender := s.newStandaloneReliability(nil)
	wrapped, _, err := sender.WrapPayloadForSDS(s.testPayload, "channel")
	s.Require().NoError(err)
	persistence := &failingSDSLoadPersistence{loadError: errors.New("injected read failure")}
	receiver := s.newStandaloneReliability(persistence)
	s.Require().NoError(receiver.Start(func(*ecdsa.PublicKey, []byte, [][]byte) error { return nil }))
	s.processor.stack.Reliability = receiver
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	message := &types.ReceivedMessage{
		Sig:     crypto.FromECDSAPub(&key.PublicKey),
		Payload: wrapped,
	}
	response, err := s.processor.ProcessMessage(message)
	s.Require().Error(err)
	s.Require().Nil(response, "failed envelopes must not reach application processing")

	persistence.loadError = nil
	response, err = s.processor.ProcessMessage(message)
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Len(response.Messages, 1)
	s.Require().Equal(s.testPayload, response.Messages[0].EncryptionLayer.Payload)
}

func (s *ProcessorSuite) SetupTest() {
	s.testPayload = []byte(gofakeit.Word())

	var err error

	s.logger, err = zap.NewDevelopment()
	s.Require().NoError(err)

	identity, err := crypto.GenerateKey()
	s.Require().NoError(err)

	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{
			Names:     transportmigrations.AssetNames(),
			AssetFunc: transportmigrations.Asset,
		},
		{
			Names:     segmentationmigrations.AssetNames(),
			AssetFunc: segmentationmigrations.Asset,
		},
		{
			Names:     encryptionmigrations.AssetNames(),
			AssetFunc: encryptionmigrations.Asset,
		},
		{
			Names:     commonmigrations.AssetNames(),
			AssetFunc: commonmigrations.Asset,
		},
	}))
	s.Require().NoError(err)

	err = mvdsmigrations.Migrate(db)
	s.Require().NoError(err)

	stack := &common.MessagingStack{}

	wakuConfig := waku.DefaultConfig
	shh, err := waku.New(
		nil,
		&wakuConfig,
		s.logger,
		nil,
	)
	s.Require().NoError(err)
	s.Require().NoError(shh.Start())

	stack.Transport, err = transport.NewTransport(
		shh,
		identity,
		transport.NewSQLiteKeysPersistence(db),
		transport.NewSQLiteProcessedMessageIDsCachePersistence(db),
		&transport.EnvelopesMonitorConfig{},
		s.logger,
	)
	s.Require().NoError(err)

	stack.Segmentation = segmentation.NewSegmenter(
		segmentation.NewSQLitePersistence(db),
		s.logger,
	)

	stack.Encryption = encryption.New(
		encryption.NewSQLitePersistence(db),
		"installation-1",
		s.logger,
		trace.NewNoopTracer(),
	)

	stack.Reliability, err = reliability.NewReliability(
		mvdsnode.NewSQLitePersistence(db),
		identity,
		func(string, []reliability.MissingDependency, string) error { return nil },
		s.logger,
		nil,
	)
	s.Require().NoError(err)

	err = stack.Reliability.Start(func(*ecdsa.PublicKey, []byte, [][]byte) error { return nil })
	s.Require().NoError(err)

	s.T().Cleanup(stack.Reliability.Close)

	s.processor = NewProcessor(
		identity,
		stack,
		common.NewSQLiteMessageConfirmationPersistence(db),
		common.NewSQLiteHashRatchetPersistence(db),
		s.logger,
		trace.NewNoopTracer(),
	)
}

func (s *ProcessorSuite) TestProcessMessage() {
	senderKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	encodedPayload := s.testPayload

	message := &types.ReceivedMessage{}
	message.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	message.Payload = s.testPayload

	response, err := s.processor.ProcessMessage(message)
	s.Require().NoError(err)
	decodedMessages := response.Messages

	s.Require().Equal(1, len(decodedMessages))
	s.Require().Equal(&senderKey.PublicKey, decodedMessages[0].SigPubKey())
	s.Require().Equal(encodedPayload, decodedMessages[0].EncryptionLayer.Payload)
}

func (s *ProcessorSuite) TestPublicMessageDoesNotAuthenticateInstallation() {
	local := s.processor.stack.Encryption.GetMultiDevice().InstallationID()
	envelope := &encryption.ProtocolMessage{
		InstallationId: "paired-device",
		PublicMessage:  s.testPayload,
		EncryptedMessage: map[string]*encryption.EncryptedMessageProtocol{
			local: {DRHeader: &encryption.DRHeader{}},
		},
	}
	payload, err := proto.Marshal(envelope)
	s.Require().NoError(err)
	response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
		Sig:     crypto.FromECDSAPub(&s.processor.identity.PublicKey),
		Payload: payload,
	})
	s.Require().NoError(err)
	s.Require().Len(response.Messages, 1)
	s.Require().Equal(s.testPayload, response.Messages[0].EncryptionLayer.Payload)
	s.Require().Empty(response.Messages[0].EncryptionLayer.SenderInstallation)
}

func (s *ProcessorSuite) TestOwnDeviceActivitySurvivesSDSSyncWithoutMessages() {
	native, err := sds.NewReliabilityManager(s.logger, nil, sds.WithSyncInterval(time.Millisecond))
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(native.Cleanup()) })
	s.Require().NoError(native.EnsureChannel("presence-test"))
	var syncPayload []byte
	s.Require().Eventually(func() bool {
		events, tickErr := native.Tick()
		if tickErr == nil && len(events) > 0 {
			syncPayload = events[0].Payload
		}
		return len(syncPayload) > 0
	}, time.Second, time.Millisecond)
	s.Require().NoError(s.processor.stack.Reliability.SetSDSAuthorizer(processorSDSAuthorizerFunc(func(sds.AuthorizationMessage) (bool, error) {
		return true, nil
	})))

	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{Names: encryptionmigrations.AssetNames(), AssetFunc: encryptionmigrations.Asset},
	}))
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(db.Close()) })
	sender := encryption.New(encryption.NewSQLitePersistence(db), "other-device", s.logger, trace.NewNoopTracer())
	spec, err := sender.BuildPublicMessage(s.processor.identity, syncPayload)
	s.Require().NoError(err)
	payload, err := proto.Marshal(spec.Message)
	s.Require().NoError(err)
	response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
		Sig: crypto.FromECDSAPub(&s.processor.identity.PublicKey), Hash: []byte("presence"), Payload: payload,
	})
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Empty(response.Messages)
	s.Require().Equal([]types.InstallationActivity{{
		InstallationID: "other-device", Timestamp: spec.Message.Bundles[0].Timestamp,
	}}, response.InstallationActivities)
}

func (s *ProcessorSuite) TestOwnDeviceActivityWithoutDecryptablePayload() {
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{Names: encryptionmigrations.AssetNames(), AssetFunc: encryptionmigrations.Asset},
	}))
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(db.Close()) })
	sender := encryption.New(encryption.NewSQLitePersistence(db), "other-device", s.logger, trace.NewNoopTracer())

	for _, tc := range []struct {
		name      string
		encrypted bool
	}{
		{name: "bundle only"},
		{name: "addressed to another device", encrypted: true},
	} {
		s.Run(tc.name, func() {
			spec, err := sender.BuildPublicMessage(s.processor.identity, []byte("unused"))
			s.Require().NoError(err)
			spec.Message.PublicMessage = nil
			if tc.encrypted {
				spec.Message.EncryptedMessage = map[string]*encryption.EncryptedMessageProtocol{
					"third-device": {Payload: []byte("encrypted")},
				}
			}
			payload, err := proto.Marshal(spec.Message)
			s.Require().NoError(err)
			hash := []byte(tc.name)
			response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
				Sig: crypto.FromECDSAPub(&s.processor.identity.PublicKey), Hash: hash, Payload: payload,
			})
			s.Require().NoError(err)
			s.Require().NotNil(response)
			s.Require().Empty(response.Messages)
			s.Require().Equal([][]byte{hash}, response.ConsumedEnvelopeHashes)
			s.Require().Equal([]types.InstallationActivity{{
				InstallationID: "other-device", Timestamp: spec.Message.Bundles[0].Timestamp,
			}}, response.InstallationActivities)
		})
	}

	spec, err := sender.BuildPublicMessage(s.processor.identity, []byte("unused"))
	s.Require().NoError(err)
	spec.Message.PublicMessage = nil
	foreign, err := crypto.GenerateKey()
	s.Require().NoError(err)
	result, err := s.processor.stack.Encryption.HandleMessage(
		context.Background(), s.processor.identity, &foreign.PublicKey, spec.Message, nil,
	)
	s.Require().ErrorIs(err, encryption.ErrNoPayload)
	s.Require().Nil(result)
	spec.Message.Bundles[0].Timestamp++
	result, err = s.processor.stack.Encryption.HandleMessage(
		context.Background(), s.processor.identity, &s.processor.identity.PublicKey, spec.Message, nil,
	)
	s.Require().Error(err)
	s.Require().Nil(result)
}

func (s *ProcessorSuite) TestProcessMessageDatasync() {
	senderKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	dataSyncMessage := mvdsproto.Payload{
		Messages: []*mvdsproto.Message{
			{Body: s.testPayload},
		},
	}
	marshalledDataSyncMessage, err := proto.Marshal(&dataSyncMessage)
	s.Require().NoError(err)
	message := &types.ReceivedMessage{}
	message.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	message.Payload = marshalledDataSyncMessage

	response, err := s.processor.ProcessMessage(message)
	s.Require().NoError(err)
	decodedMessages := response.Messages

	// We send two messages, the unwrapped one will be attributed to the relayer, while the wrapped one will be attributed to the author
	s.Require().Equal(1, len(decodedMessages))
	s.Require().Equal(&senderKey.PublicKey, decodedMessages[0].SigPubKey())
	s.Require().Equal(s.testPayload, decodedMessages[0].EncryptionLayer.Payload)
}

func (s *ProcessorSuite) TestProcessMessageDatasyncEncrypted() {
	senderKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	dataSyncMessage := mvdsproto.Payload{
		Messages: []*mvdsproto.Message{
			{Body: s.testPayload},
		},
	}
	marshalledDataSyncMessage, err := proto.Marshal(&dataSyncMessage)
	s.Require().NoError(err)

	// Create sender encryption protocol.
	senderDatabase, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{
			Names:     encryptionmigrations.AssetNames(),
			AssetFunc: encryptionmigrations.Asset,
		},
	}))
	s.Require().NoError(err)

	senderEncryptionProtocol := encryption.New(
		encryption.NewSQLitePersistence(senderDatabase),
		"installation-2",
		s.logger,
		trace.NewNoopTracer(),
	)

	messageSpec, err := senderEncryptionProtocol.BuildEncryptedMessage(
		senderKey,
		&s.processor.identity.PublicKey,
		marshalledDataSyncMessage,
	)
	s.Require().NoError(err)

	encryptedPayload, err := proto.Marshal(messageSpec.Message)
	s.Require().NoError(err)

	message := &types.ReceivedMessage{}
	message.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	message.Payload = encryptedPayload

	response, err := s.processor.ProcessMessage(message)
	s.Require().NoError(err)
	decodedMessages := response.Messages

	// We send two messages, the unwrapped one will be attributed to the relayer,
	// while the wrapped one will be attributed to the author.
	s.Require().Equal(1, len(decodedMessages))
	s.Require().Equal(&senderKey.PublicKey, decodedMessages[0].SigPubKey())
	s.Require().Equal(s.testPayload, decodedMessages[0].EncryptionLayer.Payload)
}

func (s *ProcessorSuite) TestHandleOutOfOrderHashRatchet() {
	groupID := []byte("group-id")
	senderKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	// Create sender encryption protocol.
	senderDatabase, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{
			Names:     encryptionmigrations.AssetNames(),
			AssetFunc: encryptionmigrations.Asset,
		},
	}))
	s.Require().NoError(err)

	senderEncryptionProtocol := encryption.New(
		encryption.NewSQLitePersistence(senderDatabase),
		"installation-2",
		s.logger,
		trace.NewNoopTracer(),
	)

	ratchet, err := senderEncryptionProtocol.GenerateHashRatchetKey(groupID)
	s.Require().NoError(err)

	ratchets := []*encryption.HashRatchetKeyCompatibility{ratchet}

	hashRatchetKeyExchangeMessage, err := senderEncryptionProtocol.BuildHashRatchetKeyExchangeMessage(context.Background(), senderKey, &s.processor.identity.PublicKey, groupID, ratchets)
	s.Require().NoError(err)

	encryptedPayload1, err := proto.Marshal(hashRatchetKeyExchangeMessage.Message)
	s.Require().NoError(err)

	messageSpec2, err := senderEncryptionProtocol.BuildHashRatchetMessage(
		groupID,
		s.testPayload,
	)
	s.Require().NoError(err)

	encryptedPayload2, err := proto.Marshal(messageSpec2.Message)
	s.Require().NoError(err)

	message := &types.ReceivedMessage{}
	message.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	message.Hash = []byte{0x1}
	message.Payload = encryptedPayload2

	_, err = s.processor.processMessage(message)
	s.Require().NoError(err)

	keyID, err := ratchet.GetKeyID()
	s.Require().NoError(err)

	msgs, err := s.processor.hashRatchetStorage.GetMessages(keyID)
	s.Require().NoError(err)

	s.Require().Len(msgs, 1)

	message = &types.ReceivedMessage{}
	message.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	message.Hash = []byte{0x2}
	message.Payload = encryptedPayload1

	response, err := s.processor.ProcessMessage(message)
	s.Require().NoError(err)
	decodedMessages2 := response.Messages
	s.Require().NotNil(decodedMessages2)

	// It should have 2 messages, the key exchange and the one from the database
	s.Require().Len(decodedMessages2, 2)

	// it deletes the messages after being processed
	msgs, err = s.processor.hashRatchetStorage.GetMessages(keyID)
	s.Require().NoError(err)

	s.Require().Len(msgs, 0)
}

// A queued hash ratchet message can legitimately fail to complete on replay —
// here, it is encrypted with a ratchet key that still hasn't arrived, so
// processing it re-queues it and yields no response. That must not crash the
// replay and must not lose the message.
func (s *ProcessorSuite) TestQueuedHashRatchetMessageStillMissingItsKeySurvivesReplay() {
	groupID := []byte("group-id")
	otherGroupID := []byte("group-id-other")
	senderKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	senderDatabase, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{
			Names:     encryptionmigrations.AssetNames(),
			AssetFunc: encryptionmigrations.Asset,
		},
	}))
	s.Require().NoError(err)

	senderEncryptionProtocol := encryption.New(
		encryption.NewSQLitePersistence(senderDatabase),
		"installation-2",
		s.logger,
		trace.NewNoopTracer(),
	)

	ratchet, err := senderEncryptionProtocol.GenerateHashRatchetKey(groupID)
	s.Require().NoError(err)
	keyID, err := ratchet.GetKeyID()
	s.Require().NoError(err)

	// A second ratchet whose key exchange is never delivered to the receiver.
	otherRatchet, err := senderEncryptionProtocol.GenerateHashRatchetKey(otherGroupID)
	s.Require().NoError(err)
	otherKeyID, err := otherRatchet.GetKeyID()
	s.Require().NoError(err)

	hashRatchetKeyExchangeMessage, err := senderEncryptionProtocol.BuildHashRatchetKeyExchangeMessage(context.Background(), senderKey, &s.processor.identity.PublicKey, groupID, []*encryption.HashRatchetKeyCompatibility{ratchet})
	s.Require().NoError(err)
	keyExchangePayload, err := proto.Marshal(hashRatchetKeyExchangeMessage.Message)
	s.Require().NoError(err)

	dataMessageSpec, err := senderEncryptionProtocol.BuildHashRatchetMessage(groupID, s.testPayload)
	s.Require().NoError(err)
	dataPayload, err := proto.Marshal(dataMessageSpec.Message)
	s.Require().NoError(err)

	strayMessageSpec, err := senderEncryptionProtocol.BuildHashRatchetMessage(otherGroupID, s.testPayload)
	s.Require().NoError(err)
	strayPayload, err := proto.Marshal(strayMessageSpec.Message)
	s.Require().NoError(err)

	// The data message arrives before its key and gets queued.
	message := &types.ReceivedMessage{}
	message.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	message.Hash = []byte{0x1}
	message.Payload = dataPayload

	_, err = s.processor.processMessage(message)
	s.Require().NoError(err)

	// A message for the other, still missing ratchet key sits in the same queue.
	strayMessage := &types.ReceivedMessage{}
	strayMessage.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	strayMessage.Hash = []byte{0x2}
	strayMessage.Payload = strayPayload

	err = s.processor.hashRatchetStorage.SaveMessage(groupID, keyID, strayMessage)
	s.Require().NoError(err)

	// The key arrives: the replay must decode the data message, not crash on the
	// stray one, and re-queue the stray one under its own key.
	message = &types.ReceivedMessage{}
	message.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	message.Hash = []byte{0x3}
	message.Payload = keyExchangePayload

	response, err := s.processor.ProcessMessage(message)
	s.Require().NoError(err)
	s.Require().NotNil(response)

	// The key exchange itself and the queued data message.
	s.Require().Len(response.Messages, 2)

	// The stray message is not lost: it waits for its own key.
	msgs, err := s.processor.hashRatchetStorage.GetMessages(otherKeyID)
	s.Require().NoError(err)
	s.Require().Len(msgs, 1)
}

func (s *ProcessorSuite) TestQueuedHashRatchetValidationFailureCanBeRetried() {
	groupID := []byte("validation-retry-group")
	senderKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	senderReliability := s.newStandaloneReliability()
	s.T().Cleanup(senderReliability.Close)
	wrapped, _, err := senderReliability.WrapPayloadForSDS(s.testPayload, "channel")
	s.Require().NoError(err)

	senderDatabase, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{Names: encryptionmigrations.AssetNames(), AssetFunc: encryptionmigrations.Asset},
	}))
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(senderDatabase.Close()) })
	senderEncryptionProtocol := encryption.New(
		encryption.NewSQLitePersistence(senderDatabase),
		"installation-2",
		s.logger,
		trace.NewNoopTracer(),
	)
	ratchet, err := senderEncryptionProtocol.GenerateHashRatchetKey(groupID)
	s.Require().NoError(err)
	keyID, err := ratchet.GetKeyID()
	s.Require().NoError(err)

	keyExchange, err := senderEncryptionProtocol.BuildHashRatchetKeyExchangeMessage(
		context.Background(), senderKey, &s.processor.identity.PublicKey, groupID,
		[]*encryption.HashRatchetKeyCompatibility{ratchet},
	)
	s.Require().NoError(err)
	keyExchangePayload, err := proto.Marshal(keyExchange.Message)
	s.Require().NoError(err)

	dataMessage, err := senderEncryptionProtocol.BuildHashRatchetMessage(groupID, wrapped)
	s.Require().NoError(err)
	dataPayload, err := proto.Marshal(dataMessage.Message)
	s.Require().NoError(err)

	receiver := s.newStandaloneReliability()
	s.T().Cleanup(receiver.Close)
	var authorizationCalls int
	s.Require().NoError(receiver.SetSDSAuthorizer(processorSDSAuthorizerFunc(func(sds.AuthorizationMessage) (bool, error) {
		authorizationCalls++
		if authorizationCalls == 1 {
			return false, errors.New("temporary authorization lookup failure")
		}
		return true, nil
	})))
	s.processor.stack.Reliability = receiver

	queuedMessage := &types.ReceivedMessage{
		Sig: crypto.FromECDSAPub(&senderKey.PublicKey), Hash: []byte{0x41}, Payload: dataPayload,
		ProcessingContext: &types.ReceivedMessageProcessingContext{FromArchive: true},
	}
	response, err := s.processor.ProcessMessage(queuedMessage)
	s.Require().NoError(err)
	s.Require().Nil(response, "the envelope waits for its hash-ratchet key")

	response, err = s.processor.ProcessMessage(&types.ReceivedMessage{
		Sig: crypto.FromECDSAPub(&senderKey.PublicKey), Hash: []byte{0x42}, Payload: keyExchangePayload,
		ProcessingContext: &types.ReceivedMessageProcessingContext{StoreWakuMessages: true},
	})
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Len(response.RetryableMessages, 1)
	s.Require().True(response.RetryableMessages[0].FromHashRatchetQueue)
	s.Require().Equal(queuedMessage.ProcessingContext, response.RetryableMessages[0].ProcessingContext)
	s.Require().Equal(1, authorizationCalls)

	stored, err := s.processor.hashRatchetStorage.GetMessages(keyID)
	s.Require().NoError(err)
	s.Require().Len(stored, 1, "failed authorization must retain the stored envelope")

	response, err = s.processor.ProcessMessage(response.RetryableMessages[0])
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Equal(2, authorizationCalls)
	stored, err = s.processor.hashRatchetStorage.GetMessages(keyID)
	s.Require().NoError(err)
	s.Require().Empty(stored, "successful retry must remove the stored copy")
}

func (s *ProcessorSuite) TestHandleSegmentMessages() {

	senderKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	segmentedMessages, err := s.processor.stack.Segmentation.Segment(s.testPayload, int(math.Ceil(float64(len(s.testPayload))/2)))
	s.Require().NoError(err)
	s.Require().Len(segmentedMessages, 2)

	message := &types.ReceivedMessage{}
	message.Sig = crypto.FromECDSAPub(&senderKey.PublicKey)
	message.Payload = segmentedMessages[0]

	// First segment is received, no messages are decoded
	response, err := s.processor.ProcessMessage(message)
	s.Require().NoError(err)
	s.Require().Nil(response)

	// Second (and final) segment is received, reassembled message is decoded
	message.Payload = segmentedMessages[1]
	response, err = s.processor.ProcessMessage(message)
	s.Require().NoError(err)

	decodedMessages := response.Messages
	s.Require().Len(decodedMessages, 1)
	s.Require().Equal(&senderKey.PublicKey, decodedMessages[0].SigPubKey())
	s.Require().Equal(s.testPayload, decodedMessages[0].EncryptionLayer.Payload)

	// Receiving another segment after reassembly should be ignored as a duplicate.
	response, err = s.processor.ProcessMessage(message)
	s.Require().NoError(err)
	s.Require().Nil(response)
}

func (s *ProcessorSuite) TestGetEphemeralKey() {
	keyMap := make(map[string]bool)
	for i := 0; i < maxNumOfEphemeralKeys; i++ {
		key, err := s.processor.GetEphemeralKey()
		s.Require().NoError(err)
		s.Require().NotNil(key)
		keyMap[crypto.PubkeyToHex(&key.PublicKey)] = true
	}
	s.Require().Len(keyMap, maxNumOfEphemeralKeys)
	// Add one more
	key, err := s.processor.GetEphemeralKey()
	s.Require().NoError(err)
	s.Require().NotNil(key)

	s.Require().True(keyMap[crypto.PubkeyToHex(&key.PublicKey)])
}

func (s *ProcessorSuite) TestSDSWrappedMessages() {
	payload := []byte("hello")
	sdsChannelID := "community123channel-1"

	wrappedPayload, _, err := s.processor.stack.Reliability.WrapPayloadForSDS(payload, sdsChannelID)
	s.Require().NoError(err)
	s.Require().True(len(wrappedPayload) > 0)

	receivedMsg := types.Message{
		EncryptionLayer: types.EncryptionLayer{
			Payload: wrappedPayload,
		},
	}

	err = s.processor.processSDSLayer(&receivedMsg)
	s.Require().NoError(err)
	s.Require().Equal(payload, receivedMsg.EncryptionLayer.Payload)
	s.Require().True(receivedMsg.SDSWrapped)
	cloned, err := receivedMsg.Clone()
	s.Require().NoError(err)
	s.Require().True(cloned.SDSWrapped)

	anotherPayload := []byte("another-message")
	receivedMsg2 := types.Message{
		EncryptionLayer: types.EncryptionLayer{
			Payload: anotherPayload,
		},
	}
	err = s.processor.processSDSLayer(&receivedMsg2)
	s.Require().NoError(err)
	s.Require().Equal(anotherPayload, receivedMsg2.EncryptionLayer.Payload)
	s.Require().False(receivedMsg2.SDSWrapped)
}

func (s *ProcessorSuite) TestEncryptedSDSSyncRetriesAfterKeyArrival() {
	native, err := sds.NewReliabilityManager(s.logger, nil, sds.WithSyncInterval(time.Millisecond))
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(native.Cleanup()) })
	const channelID = "encrypted-test-channel"
	groupID := []byte("community-group")
	s.Require().NoError(native.EnsureChannel(channelID))
	var syncPayload []byte
	s.Require().Eventually(func() bool {
		events, err := native.Tick()
		if err == nil && len(events) > 0 {
			syncPayload = events[0].Payload
		}
		return len(syncPayload) > 0
	}, time.Second, time.Millisecond)

	authorizations := make(chan sds.AuthorizationMessage, 2)
	s.Require().NoError(s.processor.stack.Reliability.SetSDSAuthorizer(processorSDSAuthorizerFunc(func(msg sds.AuthorizationMessage) (bool, error) {
		authorizations <- msg
		sender, decryptedGroup, err := reliability.ParseSDSAuthorizationContext(msg.AuthorizationContext)
		return err == nil && sender != nil && bytes.Equal(groupID, decryptedGroup), err
	})))

	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{Names: encryptionmigrations.AssetNames(), AssetFunc: encryptionmigrations.Asset},
	}))
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(db.Close()) })
	sender := encryption.New(encryption.NewSQLitePersistence(db), "sync-sender", s.logger, trace.NewNoopTracer())
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	ratchet, err := sender.GenerateHashRatchetKey(groupID)
	s.Require().NoError(err)
	send := func(spec *encryption.ProtocolMessageSpec, hash byte) *types.HandleMessageResponse {
		payload, err := proto.Marshal(spec.Message)
		s.Require().NoError(err)
		response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
			Sig: crypto.FromECDSAPub(&key.PublicKey), Hash: []byte{hash}, Payload: payload,
		})
		s.Require().NoError(err)
		return response
	}

	plaintext, err := sender.BuildPublicMessage(key, syncPayload)
	s.Require().NoError(err)
	response := send(plaintext, 1)
	s.Require().Empty(response.Messages)
	s.Require().Equal([][]byte{{1}}, response.ConsumedEnvelopeHashes)
	s.Require().Len(authorizations, 1)
	senderKey, decryptedGroup, err := reliability.ParseSDSAuthorizationContext((<-authorizations).AuthorizationContext)
	s.Require().NoError(err)
	s.Require().True(crypto.IsPubKeyEqual(&key.PublicKey, senderKey))
	s.Require().Empty(decryptedGroup)

	encryptedSync, err := sender.BuildHashRatchetMessage(groupID, syncPayload)
	s.Require().NoError(err)
	s.Require().Nil(send(encryptedSync, 2), "the missing-key sync must be queued")
	s.Require().Empty(authorizations)

	keyExchange, err := sender.BuildHashRatchetKeyExchangeMessage(s.T().Context(), key, &s.processor.identity.PublicKey, groupID, []*encryption.HashRatchetKeyCompatibility{ratchet})
	s.Require().NoError(err)
	response = send(keyExchange, 3)
	s.Require().Contains(response.ConsumedEnvelopeHashes, []byte{2})
	s.Require().Len(authorizations, 1)
	senderKey, decryptedGroup, err = reliability.ParseSDSAuthorizationContext((<-authorizations).AuthorizationContext)
	s.Require().NoError(err)
	s.Require().True(crypto.IsPubKeyEqual(&key.PublicKey, senderKey))
	s.Require().Equal(groupID, decryptedGroup)
}

func (s *ProcessorSuite) TestSDSSyncConsumedWithoutContentEvidence() {
	for _, segmented := range []bool{false, true} {
		s.Run(fmt.Sprintf("segmented=%t", segmented), func() {
			sdsLayer := &metadataOnlySDSLayerStub{channelID: "sync-channel"}
			message := &types.Message{
				TransportLayer: types.TransportLayer{Hash: []byte("sync-envelope")},
				SegmentationLayer: types.SegmentationLayer{
					Segmented: segmented,
					Hashes:    [][]byte{[]byte("sync-envelope")},
				},
				EncryptionLayer: types.EncryptionLayer{Payload: []byte("wrapped-sync")},
			}

			s.Require().NoError(s.processor.processSDSLayerWithReliability(message, sdsLayer))
			s.Require().True(message.SDSSync)
			s.Require().True(message.SDSWrapped)
			s.Require().Nil(message.EncryptionLayer.Payload)
			s.Require().False(sdsLayer.received)
		})
	}
}

func (s *ProcessorSuite) TestProcessSDSLayerRecordsReceivedEnvelopeHashes() {
	hintStore := &testSDSRetrievalHintPersistence{hints: make(map[string][][]byte)}
	s.processor.stack.Reliability.SetSDSRetrievalHintPersistence(hintStore)

	senderReliability := s.newStandaloneReliability()
	const channelID = "community123general"
	for _, test := range []struct {
		name           string
		payload        []byte
		segmented      bool
		transportHash  []byte
		segmentHashes  [][]byte
		expectedHashes [][]byte
	}{
		{
			name:           "unsegmented",
			payload:        []byte("received regular message"),
			transportHash:  []byte("transport-hash"),
			expectedHashes: [][]byte{[]byte("transport-hash")},
		},
		{
			name:          "segmented",
			payload:       []byte("received segmented message"),
			segmented:     true,
			transportHash: []byte("first-segment"),
			segmentHashes: [][]byte{
				[]byte("first-segment"),
				[]byte("second-segment"),
			},
			expectedHashes: [][]byte{
				[]byte("first-segment"),
				[]byte("second-segment"),
			},
		},
	} {
		s.Run(test.name, func() {
			wrapped, _, err := senderReliability.WrapPayloadForSDS(test.payload, channelID)
			s.Require().NoError(err)

			message := types.Message{
				TransportLayer: types.TransportLayer{Hash: test.transportHash},
				SegmentationLayer: types.SegmentationLayer{
					Segmented: test.segmented,
					Hashes:    test.segmentHashes,
				},
				EncryptionLayer: types.EncryptionLayer{Payload: wrapped},
			}
			s.Require().NoError(s.processor.processSDSLayer(&message))
			s.Require().Equal(test.payload, message.EncryptionLayer.Payload)

			messageID := cryptotypes.EncodeHex(crypto.Keccak256(test.payload))
			got, err := hintStore.LoadSDSRetrievalHints(channelID, messageID)
			s.Require().NoError(err)
			s.Require().Equal(test.expectedHashes, got)
			received, err := hintStore.IsSDSMessageReceived(channelID, messageID)
			s.Require().NoError(err)
			s.Require().True(received)
		})
	}
}

func (s *ProcessorSuite) TestSDSHintSaveFailureDoesNotPreventDelivery() {
	for _, segmented := range []bool{false, true} {
		name := "unsegmented"
		if segmented {
			name = "segmented"
		}

		s.Run(name, func() {
			saveError := errors.New("injected hint save failure")
			s.processor.stack.Reliability.SetSDSRetrievalHintPersistence(&testSDSRetrievalHintPersistence{
				saveError: saveError,
			})
			core, logs := observer.New(zap.ErrorLevel)
			s.processor.logger = zap.New(core)

			payload := []byte("received SDS message with failed hint persistence: " + name)
			const channelID = "community123general"
			sender := s.newStandaloneReliability()
			wrapped, messageID, err := sender.WrapPayloadForSDS(payload, channelID)
			s.Require().NoError(err)
			segments := [][]byte{wrapped}
			if segmented {
				segments, err = s.processor.stack.Segmentation.Segment(wrapped, (len(wrapped)+1)/2)
				s.Require().NoError(err)
				s.Require().Len(segments, 2)
			}
			key, err := crypto.GenerateKey()
			s.Require().NoError(err)
			hashes := make([][]byte, len(segments))
			for i, segment := range segments {
				hashes[i] = crypto.Keccak256(segment)
				response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
					Sig:     crypto.FromECDSAPub(&key.PublicKey),
					Hash:    hashes[i],
					Payload: segment,
				})
				s.Require().NoError(err)
				if i < len(segments)-1 {
					s.Require().Nil(response)
					continue
				}
				s.Require().NotNil(response)
				s.Require().Len(response.Messages, 1)
				message := response.Messages[0]
				s.Require().Equal(payload, message.EncryptionLayer.Payload)
				s.Require().True(message.SDSWrapped)
				s.Require().Equal(segmented, message.SegmentationLayer.Segmented)
				if segmented {
					s.Require().True(message.SegmentationLayer.Completed)
					s.Require().ElementsMatch(hashes, message.SegmentationLayer.Hashes)
				}
			}

			entries := logs.FilterMessage("failed to persist received SDS message and retrieval hints").All()
			s.Require().Len(entries, 1)
			s.Require().Equal(channelID, entries[0].ContextMap()["channelID"])
			s.Require().Equal(cryptotypes.EncodeHex(messageID), entries[0].ContextMap()["messageID"])
			s.Require().Equal(saveError.Error(), entries[0].ContextMap()["error"])

			if segmented {
				response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
					Sig:     crypto.FromECDSAPub(&key.PublicKey),
					Hash:    hashes[0],
					Payload: segments[0],
				})
				s.Require().NoError(err)
				s.Require().Nil(response, "completed segments must not deliver the message again")
			}
		})
	}
}

func (s *ProcessorSuite) TestSDSReceivedEvidenceRequiresCompleteUnwrap() {
	store := &testSDSRetrievalHintPersistence{hints: make(map[string][][]byte)}
	s.processor.stack.Reliability.SetSDSRetrievalHintPersistence(store)
	sender := s.newStandaloneReliability()
	const channelID = "segmented-dependency"
	wrapped, id, err := sender.WrapPayloadForSDS([]byte("complete segmented dependency"), channelID)
	s.Require().NoError(err)
	segments, err := s.processor.stack.Segmentation.Segment(wrapped, (len(wrapped)+1)/2)
	s.Require().NoError(err)
	s.Require().Len(segments, 2)
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	for i, segment := range segments {
		response, err := s.processor.ProcessMessage(&types.ReceivedMessage{
			Sig: crypto.FromECDSAPub(&key.PublicKey), Hash: crypto.Keccak256(segment), Payload: segment,
		})
		s.Require().NoError(err)
		received, err := store.IsSDSMessageReceived(channelID, cryptotypes.EncodeHex(id))
		s.Require().NoError(err)
		s.Require().Equal(i == len(segments)-1, received)
		if i == 0 {
			s.Require().Nil(response)
		}
	}
}

func (s *ProcessorSuite) TestSDSReceivedEvidenceSaveFailureIsLogged() {
	failure := errors.New("injected received-message persistence failure")
	store := &testSDSRetrievalHintPersistence{
		hints: make(map[string][][]byte), receiveError: failure,
	}
	s.processor.stack.Reliability.SetSDSRetrievalHintPersistence(store)
	logger, logs := observer.New(zap.ErrorLevel)
	s.processor.logger = zap.New(logger)
	sender := s.newStandaloneReliability()
	const channelID = "received-evidence-failure"
	payload := []byte("valid SDS payload")
	wrapped, id, err := sender.WrapPayloadForSDS(payload, channelID)
	s.Require().NoError(err)
	message := types.Message{
		TransportLayer:  types.TransportLayer{Hash: []byte("hash")},
		EncryptionLayer: types.EncryptionLayer{Payload: wrapped},
	}
	s.Require().NoError(s.processor.processSDSLayer(&message))
	s.Require().Equal(payload, message.EncryptionLayer.Payload)
	received, err := store.IsSDSMessageReceived(channelID, cryptotypes.EncodeHex(id))
	s.Require().NoError(err)
	s.Require().False(received)
	entries := logs.FilterMessage("failed to persist received SDS message and retrieval hints").All()
	s.Require().Len(entries, 1)
	s.Require().Equal(failure.Error(), entries[0].ContextMap()["error"])
}

func (s *ProcessorSuite) TestFailedSDSUnwrapDoesNotRecordReceivedEvidence() {
	store := &testSDSRetrievalHintPersistence{hints: make(map[string][][]byte)}
	s.processor.stack.Reliability.SetSDSRetrievalHintPersistence(store)
	sender := s.newStandaloneReliability()
	wrapped, id, err := sender.WrapPayloadForSDS([]byte("payload"), "channel")
	s.Require().NoError(err)
	s.processor.stack.Reliability.Close()
	message := types.Message{EncryptionLayer: types.EncryptionLayer{Payload: wrapped}}
	s.Require().Error(s.processor.processSDSLayer(&message))
	received, err := store.IsSDSMessageReceived("channel", cryptotypes.EncodeHex(id))
	s.Require().NoError(err)
	s.Require().False(received)
}

func (s *ProcessorSuite) TestSDSMissingDependencyTriggersFetchHintsAndRecoversPayloads() {
	senderReliability := s.newStandaloneReliability()
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{Names: reliabilitymigrations.AssetNames(), AssetFunc: reliabilitymigrations.Asset},
	}))
	s.Require().NoError(err)
	s.T().Cleanup(func() { s.Require().NoError(db.Close()) })
	receiverStore := reliability.NewSQLitePersistence(db)
	receiverReliability := s.newStandaloneReliability(receiverStore)
	receiverReliability.SetSDSRetrievalHintPersistence(receiverStore)
	hintStore := &testSDSRetrievalHintPersistence{hints: make(map[string][][]byte)}
	senderReliability.SetSDSRetrievalHintPersistence(hintStore)

	channelID := "community123general"
	oldPayload := []byte("old-community-message")
	newPayload := []byte("new-community-message")

	expectedOldMessageID := cryptotypes.EncodeHex(crypto.Keccak256(oldPayload))
	expectedNewMessageID := cryptotypes.EncodeHex(crypto.Keccak256(newPayload))
	expectedOldHint := "store-hash-" + expectedOldMessageID

	s.Require().NoError(senderReliability.RecordSDSRetrievalHints(
		channelID,
		crypto.Keccak256(oldPayload),
		[][]byte{[]byte(expectedOldHint)},
	))
	senderReliability.SetChannelRetrievalHintProvider(func(messageID, _ string) []byte {
		hashes, err := senderReliability.SDSEnvelopeHashes(channelID, messageID)
		s.Require().NoError(err)
		hint, err := proto.Marshal(&reliabilitypb.RetrievalHint{
			EnvelopeHashes: hashes,
		})
		s.Require().NoError(err)
		return hint
	})

	type missingDepsCall struct {
		messageID string
		deps      []reliability.MissingDependency
		channelID string
	}

	var (
		callsMu sync.Mutex
		calls   []missingDepsCall
	)

	receiverReliability.SetMissingDependenciesHandler(func(messageID string, missingDeps []reliability.MissingDependency, missingDepsChannelID string) error {
		callsMu.Lock()
		calls = append(calls, missingDepsCall{
			messageID: messageID,
			deps:      append([]reliability.MissingDependency(nil), missingDeps...),
			channelID: missingDepsChannelID,
		})
		callsMu.Unlock()
		return nil
	})

	wrappedOldPayload, _, err := senderReliability.WrapPayloadForSDS(oldPayload, channelID)
	s.Require().NoError(err)
	wrappedNewPayload, _, err := senderReliability.WrapPayloadForSDS(newPayload, channelID)
	s.Require().NoError(err)

	originalReliability := s.processor.stack.Reliability
	s.processor.stack.Reliability = receiverReliability
	defer func() {
		s.processor.stack.Reliability = originalReliability
	}()

	newMessageFirst := types.Message{
		EncryptionLayer: types.EncryptionLayer{Payload: wrappedNewPayload},
		SegmentationLayer: types.SegmentationLayer{
			Segmented: true,
			Hashes:    [][]byte{[]byte("segment-a"), []byte("segment-b")},
		},
	}
	err = s.processor.processSDSLayer(&newMessageFirst)
	s.Require().NoError(err)
	got, err := receiverStore.LoadSDSRetrievalHints(channelID, expectedNewMessageID)
	s.Require().NoError(err)
	s.Require().Empty(got, "buffered messages must not create durable hints")

	err = testutils.RetryWithBackOff(func() error {
		callsMu.Lock()
		defer callsMu.Unlock()

		if len(calls) == 0 {
			return errors.New("missing dependencies callback not triggered")
		}

		return nil
	})
	s.Require().NoError(err)

	callsMu.Lock()
	firstCall := calls[0]
	callsMu.Unlock()

	s.Require().Equal(expectedNewMessageID, firstCall.messageID)
	s.Require().Equal(channelID, firstCall.channelID)
	s.Require().Contains(firstCall.deps, reliability.MissingDependency{
		MessageID: expectedOldMessageID, EnvelopeHashes: []string{expectedOldHint},
	})

	recovered := map[string]bool{}
	if bytes.Equal(newMessageFirst.EncryptionLayer.Payload, newPayload) {
		recovered["new"] = true
	}

	oldMessage := types.Message{
		EncryptionLayer: types.EncryptionLayer{Payload: wrappedOldPayload},
		TransportLayer:  types.TransportLayer{Hash: []byte("missing-envelope")},
	}
	err = s.processor.processSDSLayer(&oldMessage)
	s.Require().NoError(err)
	got, err = reliability.NewSQLitePersistence(db).LoadSDSRetrievalHints(channelID, expectedNewMessageID)
	s.Require().NoError(err)
	s.Require().Equal(newMessageFirst.SegmentationLayer.Hashes, got, "all segment hashes must survive promotion to history")
	if bytes.Equal(oldMessage.EncryptionLayer.Payload, oldPayload) {
		recovered["old"] = true
	}

	newMessageReplay := types.Message{
		EncryptionLayer:   types.EncryptionLayer{Payload: wrappedNewPayload},
		SegmentationLayer: newMessageFirst.SegmentationLayer,
	}
	err = s.processor.processSDSLayer(&newMessageReplay)
	s.Require().NoError(err)
	if bytes.Equal(newMessageReplay.EncryptionLayer.Payload, newPayload) {
		recovered["new"] = true
	}

	s.Require().True(recovered["old"], "old payload should be recoverable after dependency handling")
	s.Require().True(recovered["new"], "new payload should be recoverable after dependency handling")
}

func TestOwnInstallationWithBundle(t *testing.T) {
	identity, err := crypto.GenerateKey()
	require.NoError(t, err)
	other, err := crypto.GenerateKey()
	require.NoError(t, err)

	withBundle := &encryption.ProtocolMessage{InstallationId: "remote", Bundles: []*encryption.Bundle{{}}}
	noBundle := &encryption.ProtocolMessage{InstallationId: "remote"}
	local := &encryption.ProtocolMessage{InstallationId: "local", Bundles: []*encryption.Bundle{{}}}

	for name, tc := range map[string]struct {
		pm     *encryption.ProtocolMessage
		sender *ecdsa.PublicKey
		err    error
		want   bool
	}{
		"own installation":          {withBundle, &identity.PublicKey, nil, true},
		"empty envelope":            {withBundle, &identity.PublicKey, encryption.ErrNoPayload, true},
		"addressed to third device": {withBundle, &identity.PublicKey, encryption.ErrNotPairedDevice, true},
		"local echo":                {local, &identity.PublicKey, nil, false},
		"no bundle":                 {noBundle, &identity.PublicKey, nil, false},
		"other profile":             {withBundle, &other.PublicKey, nil, false},
		"rejected bundle":           {withBundle, &identity.PublicKey, errors.New("invalid bundle"), false},
	} {
		t.Run(name, func(t *testing.T) {
			id, ok := ownInstallationWithBundle(tc.pm, tc.sender, &identity.PublicKey, "local", tc.err)
			require.Equal(t, tc.want, ok)
			if tc.want {
				require.Equal(t, "remote", id)
			}
		})
	}
}

func TestIsLegacySelfSendTarget(t *testing.T) {
	legacy := &multidevice.Installation{ID: "legacy", Version: encryption.InstallationMVDSVersion - 1, Enabled: true}
	legacyDisabled := &multidevice.Installation{ID: "legacy-off", Version: encryption.InstallationMVDSVersion - 1}
	upgraded := &multidevice.Installation{ID: "upgraded", Version: encryption.InstallationMVDSVersion, Enabled: true}
	other := &multidevice.Installation{ID: "other", Version: encryption.InstallationMVDSVersion, Enabled: true}

	for name, tc := range map[string]struct {
		installations []*multidevice.Installation
		id            string
		want          bool
	}{
		"legacy device":                   {[]*multidevice.Installation{legacy, upgraded}, "legacy", true},
		"upgraded with legacy peers":      {[]*multidevice.Installation{legacy, upgraded}, "upgraded", false},
		"upgraded without legacy peers":   {[]*multidevice.Installation{upgraded, other}, "upgraded", true},
		"disabled legacy is not a target": {[]*multidevice.Installation{legacyDisabled, upgraded}, "upgraded", true},
		"disabled installation":           {[]*multidevice.Installation{legacyDisabled, upgraded}, "legacy-off", false},
		"unknown installation":            {[]*multidevice.Installation{upgraded}, "missing", false},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, isLegacySelfSendTarget(tc.installations, tc.id))
		})
	}
}
