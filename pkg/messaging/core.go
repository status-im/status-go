package messaging

import (
	"context"
	"crypto/ecdsa"
	"sync"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/connection"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/timesource"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/messaging/common"
	"github.com/status-im/status-go/pkg/messaging/controller"
	"github.com/status-im/status-go/pkg/messaging/events"
	"github.com/status-im/status-go/pkg/messaging/layers/encryption"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability"
	reliabilitypb "github.com/status-im/status-go/pkg/messaging/layers/reliability/protobuf"
	"github.com/status-im/status-go/pkg/messaging/layers/segmentation"
	"github.com/status-im/status-go/pkg/messaging/layers/transport"
	"github.com/status-im/status-go/pkg/messaging/sdstest"
	"github.com/status-im/status-go/pkg/messaging/waku"
	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
	"github.com/status-im/status-go/pkg/messaging/wakumetrics"
	"github.com/status-im/status-go/pkg/pubsub"
)

type Core struct {
	config

	identity   *ecdsa.PrivateKey
	waku       wakutypes.Waku
	timeSource timesource.Provider
	stack      *common.MessagingStack
	controller *controller.Controller

	publisher *pubsub.Publisher

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	quit   chan struct{}

	connectionState connection.State

	wakumetrics *wakumetrics.Client

	missingDeps *missingDepsFetcher

	deliveryGate *deliveryGate
}

type sdsEnvelopeHashesTracker interface {
	TrackedEnvelopeHashes(identifier []byte) ([]string, error)
}

type sdsApplicationMessageIDTracker interface {
	TakeApplicationMessageIDForSDS(sdsMessageID []byte) ([]byte, bool)
}

// Mode selects Core (full/relay) vs Edge (light) operation. It is re-exported
// from the waku layer so callers configure the messaging API without importing
// the transport package directly.
type Mode = waku.Mode

const (
	ModeCore = waku.ModeCore
	ModeEdge = waku.ModeEdge
)

// ModeFromLightClient maps the legacy WakuV2Config.LightClient boolean onto a Mode.
func ModeFromLightClient(lightClient bool) Mode {
	return waku.ModeFromLightClient(lightClient)
}

type CoreParams struct {
	Identity       *ecdsa.PrivateKey
	InstallationID string

	NodeKey    *ecdsa.PrivateKey
	WakuConfig params.WakuV2Config

	// Fleet is the network preset the waku node resolves its peers from; Mode
	// selects Core (full/relay) vs Edge (light). Together they give the
	// messaging API its Start(fleet, mode)-shaped configuration.
	Fleet string
	Mode  Mode

	// Backend is the transport NewCore creates.
	Backend Backend

	TimeSource timesource.Provider

	// DataDir is where a logos-delivery backend keeps its state, unencrypted:
	// nothing sensitive while backfill-enabled is off. Enabling it needs this
	// state moved to the encrypted DB (https://github.com/logos-messaging/logos-delivery/issues/4588).
	DataDir string

	// LogFile is the file a logos-delivery backend appends its logs to, on
	// desktop. Empty, and on mobile, its logs go to stdout. It is fixed for
	// the backend's lifetime: logos-delivery takes its log output only when
	// the node is created.
	LogFile string

	// LogLevel is the level a logos-delivery backend logs at, one of status-go's
	// log level names. Empty, or another name, keeps logos-delivery's default.
	// logos-delivery takes it only when the node is created, and process wide:
	// the last node created sets it for all.
	LogLevel string
}

func newCore(waku wakutypes.Waku, params CoreParams, config *config) (*Core, error) {
	var err error
	stack := &common.MessagingStack{}
	var core *Core

	stack.Transport, err = transport.NewTransport(
		waku,
		params.Identity,
		config.persistence.TransportStorage().KeysStorage(),
		config.persistence.TransportStorage().ProcessedMessageIDsCacheStorage(),
		config.envelopesMonitorConfig,
		config.logger,
	)
	if err != nil {
		return nil, errors.Wrap(err, "failed to create transport instance")
	}

	stack.Segmentation = segmentation.NewSegmenter(
		config.persistence.SegmentationStorage(),
		config.logger,
	)

	stack.Encryption = encryption.New(
		config.persistence.EncryptionStorage(),
		params.InstallationID,
		config.logger,
		config.tracer,
	)

	missingDepsHandler := func(messageID string, missingDeps []reliability.MissingDependency, channelID string) error {
		if config.missingDepsObserver != nil {
			var hashes []string
			for _, dep := range missingDeps {
				hashes = append(hashes, dep.EnvelopeHashes...)
			}
			config.missingDepsObserver(messageID, hashes, channelID)
		}
		return core.fetchMissingDependenciesAsync(messageID, missingDeps, channelID)
	}

	stack.Reliability, err = reliability.NewReliabilityWithSyncInterval(
		config.persistence.MVDSStorage(),
		params.Identity,
		missingDepsHandler,
		config.logger,
		config.persistence.SDSPersistenceStorage(),
		config.sdsSyncInterval,
	)
	if err != nil {
		return nil, err
	}

	publisher := pubsub.NewPublisher()

	controller := controller.NewController(
		params.Identity,
		stack,
		config.persistence.MessageConfirmationStorage(),
		config.persistence.HashRatchetStorage(),
		publisher,
		config.logger,
		config.tracer,
	)

	timeSource := params.TimeSource
	if timeSource == nil {
		timeSource = timesource.DefaultService()
	}

	ctx, cancel := context.WithCancel(context.Background())

	core = &Core{
		config:     *config,
		identity:   params.Identity,
		waku:       waku,
		timeSource: timeSource,
		stack:      stack,
		controller: controller,
		publisher:  publisher,
		ctx:        ctx,
		cancel:     cancel,
		quit:       make(chan struct{}),
	}
	core.deliveryGate = newDeliveryGate(controller.SetReliabilityOnline, func(delay time.Duration, fire func()) gateTimer {
		return time.AfterFunc(delay, func() {
			defer panics.LogOnPanic()
			fire()
		})
	})
	core.missingDeps = newMissingDepsFetcher(
		config.logger,
		stack.Transport,
		newRequestedHashes(requestedHashesTTL, requestedHashesMaxSize),
	)
	core.missingDeps.reconciler = stack.Reliability

	stack.Reliability.SetChannelRetrievalHintProvider(func(messageID, channelID string) []byte {
		return core.resolveSDSRetrievalHintForChannel(channelID, messageID)
	})
	stack.Reliability.SetSDSRetrievalHintPersistence(config.persistence.SDSEnvelopeHashesStorage())
	stack.Reliability.SetMessageSentHandler(core.handleSDSMessageSent)

	return core, nil
}

func buildSDSRetrievalHint(logger *zap.Logger, tracker sdsEnvelopeHashesTracker, messageID string) []byte {
	decodedMessageID, err := cryptotypes.DecodeHex(messageID)
	if err != nil {
		logger.Debug("failed to decode SDS message ID for retrieval hint",
			zap.String("messageID", messageID),
			zap.Error(err),
		)
		return nil
	}

	hashes, err := tracker.TrackedEnvelopeHashes(decodedMessageID)
	if err != nil {
		logger.Debug("no tracked envelope hash for SDS message ID",
			zap.String("messageID", messageID),
			zap.Error(err),
		)
		return nil
	}

	encodedHashes := make([][]byte, len(hashes))
	for i, hash := range hashes {
		encodedHashes[i] = []byte(hash)
	}
	return buildSDSRetrievalHintFromHashes(logger, messageID, encodedHashes)
}

func buildSDSRetrievalHintFromHashes(logger *zap.Logger, messageID string, hashes [][]byte) []byte {
	if len(hashes) == 0 {
		return nil
	}

	envelopeHashes := make([][]byte, len(hashes))
	for i := range hashes {
		envelopeHashes[i] = hashes[i]
	}

	hint, err := proto.Marshal(&reliabilitypb.RetrievalHint{
		EnvelopeHashes: envelopeHashes,
	})
	if err != nil {
		logger.Debug("failed to marshal SDS retrieval hint",
			zap.String("messageID", messageID),
			zap.Error(err),
		)
		return nil
	}

	return hint
}

func (c *Core) resolveSDSRetrievalHintForChannel(channelID, messageID string) []byte {
	hashes, err := c.stack.Reliability.SDSEnvelopeHashes(channelID, messageID)
	if err != nil {
		c.logger.Debug("failed to load persisted SDS retrieval hints",
			zap.String("channelID", channelID),
			zap.String("messageID", messageID),
			zap.Error(err),
		)
	} else if len(hashes) > 0 {
		if hint := buildSDSRetrievalHintFromHashes(c.logger, messageID, hashesAsHex(hashes)); hint != nil {
			return hint
		}
	}
	return buildSDSRetrievalHint(c.logger, c.stack.Transport, messageID)
}

func hashesAsHex(hashes [][]byte) [][]byte {
	encoded := make([][]byte, len(hashes))
	for i, hash := range hashes {
		encoded[i] = []byte(cryptotypes.EncodeHex(hash))
	}
	return encoded
}

func (c *Core) handleSDSMessageSent(sdsMessageID string) {
	publishSDSMessageDelivered(c.logger, c.stack.Transport, c.publisher, sdsMessageID)
}

func publishSDSMessageDelivered(
	logger *zap.Logger,
	tracker sdsApplicationMessageIDTracker,
	publisher *pubsub.Publisher,
	sdsMessageID string,
) {
	decodedSDSMessageID, err := cryptotypes.DecodeHex(sdsMessageID)
	if err != nil {
		logger.Debug("failed to decode SDS delivery confirmation", zap.String("messageID", sdsMessageID), zap.Error(err))
		return
	}

	applicationMessageID, ok := tracker.TakeApplicationMessageIDForSDS(decodedSDSMessageID)
	if !ok {
		logger.Debug("ignoring delivery confirmation for untracked SDS message", zap.String("messageID", sdsMessageID))
		return
	}

	pubsub.Publish(publisher, events.DeliveredMessage{MessageIDs: [][]byte{applicationMessageID}})
}

func NewCore(params CoreParams, options ...Options) (*Core, error) {
	config := newConfig(options...)

	if config.persistence == nil {
		return nil, errors.New("persistence is not configured")
	}

	switch params.Backend.Resolve() {
	case BackendLogosDelivery:
		backend, err := newDeliveryBackend(params, config.logger)
		if err != nil {
			return nil, errors.Wrap(err, "failed to create logos-delivery backend")
		}
		core, err := newCore(backend, params, config)
		if err != nil {
			_ = backend.Stop()
			return nil, err
		}
		return core, nil
	default:
		return newGoWakuCore(params, config)
	}
}

func newGoWakuCore(params CoreParams, config *config) (*Core, error) {
	waku, err := newWaku(wakuParams{
		nodeKey:        params.NodeKey,
		fleet:          params.Fleet,
		mode:           params.Mode,
		port:           params.WakuConfig.Port,
		udpPort:        params.WakuConfig.UDPPort,
		nameserver:     params.WakuConfig.Nameserver,
		metricsEnabled: config.metricsEnabled,
		timeSource:     params.TimeSource,
		logger:         config.logger,
	})
	if err != nil {
		return nil, errors.Wrap(err, "failed to create waku instance")
	}

	return newCore(waku, params, config)
}

func (c *Core) API() *API {
	return NewAPI(c)
}

func (c *Core) start() error {
	err := c.waku.Start()
	if err != nil {
		return err
	}

	if c.metricsEnabled {
		err := c.startWakuMetrics()
		if err != nil {
			return err
		}
	}

	err = c.controller.Start()
	if err != nil {
		return err
	}

	c.wg.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer c.wg.Done()
		c.missingDeps.run(c.ctx)
	}()

	return c.watchNodeConnectivity()
}

// watchNodeConnectivity feeds the node's own connectivity to the delivery
// gate, so clients that never report the OS state still hold messages while
// the node has no peers.
func (c *Core) watchNodeConnectivity() error {
	sub, err := c.waku.SubscribeToConnStatusChanges()
	if err != nil {
		return err
	}
	c.reportNodeOnline(c.waku.ConnectionState().IsOnline())
	c.wg.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer c.wg.Done()
		defer sub.Unsubscribe()
		defer c.deliveryGate.stop()
		for {
			select {
			case <-c.ctx.Done():
				return
			case status, ok := <-sub.C:
				if !ok {
					return
				}
				c.reportNodeOnline(status.IsOnline)
			}
		}
	}()
	return nil
}

func (c *Core) reportNodeOnline(online bool) {
	if err := c.deliveryGate.setNodeOnline(online); err != nil {
		c.logger.Error("failed to update datasync connectivity", zap.Error(err))
	}
}

func (c *Core) stop() error {
	close(c.quit)
	c.cancel()
	defer c.wg.Wait()

	err := c.controller.Stop()
	if err != nil {
		return err
	}

	if c.metricsEnabled {
		err := wakumetrics.UnregisterMetrics()
		if err != nil {
			return err
		}
	}

	err = c.waku.Stop()
	if err != nil {
		return err
	}

	return nil
}

func (c *Core) fetchMissingDependenciesAsync(messageID string, missingDeps []reliability.MissingDependency, channelID string) error {
	if len(missingDeps) == 0 {
		return nil
	}

	noted := make([]sdstest.MissingDependency, len(missingDeps))
	for i, dep := range missingDeps {
		noted[i] = sdstest.MissingDependency{
			MessageID:      dep.MessageID,
			EnvelopeHashes: dep.EnvelopeHashes,
		}
	}
	sdstest.NoteMissingDependencies(noted)
	if sdstest.DisableHashFetch() {
		c.logger.Debug("skipping SDS missing-dependency fetch",
			zap.String("messageID", messageID),
			zap.String("channelID", channelID),
			zap.Int("dependencies", len(missingDeps)),
		)
		return nil
	}

	_, dropped := c.missingDeps.enqueueDependencies(channelID, missingDeps)
	if dropped > 0 {
		c.logger.Warn("missing dependencies fetch queue full, dropping dependencies",
			zap.String("messageID", messageID),
			zap.String("channelID", channelID),
			zap.Int("dropped", dropped),
		)
	}
	return nil
}

type wakuParams struct {
	nodeKey *ecdsa.PrivateKey

	// fleet + mode fully determine the peer configuration and the Core/Edge
	// policy; the waku node builds the rest of its config from them.
	fleet string
	mode  waku.Mode

	// port / udpPort / nameserver are the only node settings a caller configures
	// (zero/empty falls back to the waku defaults). Everything else — host,
	// discovery limit, max message size, etc. — is defaulted
	// by the waku layer or derived from the mode.
	port       int
	udpPort    int
	nameserver string

	metricsEnabled bool

	timeSource timesource.Provider

	logger *zap.Logger
}

func newWaku(params wakuParams) (*waku.Waku, error) {
	cfg := &waku.Config{
		// Fleet + Mode drive peer resolution and the peer-exchange/discv5/
		// light-client policy inside the waku node (see waku.setDefaults). The
		// host, discovery limit, max message size and default shard topic are
		// filled by the waku layer's setDefaults.
		Fleet:      params.fleet,
		Mode:       params.mode,
		Port:       params.port,
		UDPPort:    params.udpPort,
		Nameserver: params.nameserver,
		// Status nodes advertise the ip/port observed by their peers.
		AutoUpdate:          true,
		UseThrottledPublish: true,
		MetricsEnabled:      params.metricsEnabled,
	}

	waku, err := waku.New(
		params.nodeKey,
		cfg,
		params.logger,
		params.timeSource,
	)
	if err != nil {
		return nil, err
	}

	return waku, nil
}

func (c *Core) startWakuMetrics() error {
	if c.wakumetrics == nil {
		options := []wakumetrics.TelemetryClientOption{
			wakumetrics.WithPeerID(c.waku.PeerID().String()),
		}

		wakuMetricsHandler, err := wakumetrics.NewClient(options...)
		if err != nil {
			return err
		}

		err = wakuMetricsHandler.RegisterWithRegistry()
		if err != nil {
			return err
		}

		// TODO: Remove type assertion once Waku metrics are fully integrated into the Messaging module.
		if w, ok := c.waku.(*waku.Waku); ok {
			w.SetMetricsHandler(wakuMetricsHandler)
		}

		c.wakumetrics = wakuMetricsHandler
	}

	return nil
}

func (c *Core) metrics() string {
	// TODO: Remove type assertion once Waku metrics are fully integrated into the Messaging module.
	if m, ok := c.waku.(interface{ Metrics() string }); ok {
		return m.Metrics()
	}
	return ""
}

func (c *Core) generateHashRatchetKey(groupID []byte) error {
	key, err := c.stack.Encryption.GenerateHashRatchetKey(groupID)
	if err != nil {
		return err
	}

	keyID, err := key.GetKeyID()
	if err != nil {
		return err
	}

	c.logger.Info("generate hash ratchet key",
		zap.String("group-id", cryptotypes.Bytes2Hex(groupID)),
		zap.String("key-id", cryptotypes.Bytes2Hex(keyID)),
	)

	return nil
}

func (c *Core) encryptWithHashRatchet(groupID []byte, payload []byte) ([]byte, []byte, uint32, error) {
	encryptedPayload, ratchet, newSeqNo, err := c.stack.Encryption.EncryptWithHashRatchet(groupID, payload)
	if err == encryption.ErrNoEncryptionKey {
		_, err := c.stack.Encryption.GenerateHashRatchetKey(groupID)
		if err != nil {
			return nil, nil, 0, err
		}
		encryptedPayload, ratchet, newSeqNo, err = c.stack.Encryption.EncryptWithHashRatchet(groupID, payload)
		if err != nil {
			return nil, nil, 0, err
		}

	} else if err != nil {
		return nil, nil, 0, err
	}

	keyID, err := ratchet.GetKeyID()
	if err != nil {
		return nil, nil, 0, err
	}

	return encryptedPayload, keyID, newSeqNo, nil
}

func (c *Core) buildHashRatchetMessage(groupID []byte, payload []byte) ([]byte, error) {
	messageSpec, err := c.stack.Encryption.BuildHashRatchetMessage(groupID, payload)
	if err != nil {
		return nil, err
	}
	return proto.Marshal(messageSpec.Message)
}

func (c *Core) decryptMessage(myIdentityKey *ecdsa.PrivateKey, theirPublicKey *ecdsa.PublicKey, data []byte) ([]byte, error) {
	var encryptionMessage encryption.ProtocolMessage
	err := proto.Unmarshal(data, &encryptionMessage)
	if err != nil {
		return nil, err
	}

	decrypted, err := c.stack.Encryption.HandleMessage(context.Background(), myIdentityKey, theirPublicKey, &encryptionMessage, make([]byte, 0))
	if err != nil {
		return nil, err
	}

	return decrypted.DecryptedMessage, nil
}

func (c *Core) connectionChanged(state connection.State) {
	c.stack.Transport.ConnectionChanged(state)

	if err := c.deliveryGate.setOSOffline(state.Offline); err != nil {
		c.logger.Error("failed to update datasync connectivity", zap.Error(err))
	}

	c.connectionState = state
}
