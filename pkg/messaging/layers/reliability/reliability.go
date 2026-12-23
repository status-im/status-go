package reliability

import (
	"context"
	"crypto/ecdsa"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang/protobuf/proto"
	"github.com/pkg/errors"
	"go.uber.org/zap"

	"github.com/waku-org/sds-go-bindings/sds"

	mvdsnode "github.com/status-im/mvds/node"
	mvdsproto "github.com/status-im/mvds/protobuf"
	mvdsstate "github.com/status-im/mvds/state"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability/datasync"
	datasyncpeer "github.com/status-im/status-go/pkg/messaging/layers/reliability/datasync/peer"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability/protobuf"
)

// pausedDuration is the tick interval handed to the mvds node while the host is
// backgrounded and service paused
const pausedDuration = 5 * time.Minute

// defaultCatchUpWindow is how long the outbound loop runs at the normal
// interval after reconnecting while paused. It fits the send of a held message
// and the first retry of one sent just before the drop.
const defaultCatchUpWindow = 10 * time.Second

var errNotStarted = errors.New("reliability layer not started")

// MessageDispatcher is a function that dispatches messages to a given public key.
//
//	publicKey: the recipient public key
//	wrappedPayload: the datasync wrapped payload
//	messages: the original messages that were wrapped
type MessageDispatcher func(publicKey *ecdsa.PublicKey, wrappedPayload []byte, messages [][]byte) error

// MissingDependenciesHandler is triggered when SDS reports missing dependencies
// for an incoming message.
type MissingDependenciesHandler func(messageID string, missingDeps []MissingDependency, channelID string) error

// MissingDependency retains the SDS identity and all envelopes needed to recover it.
type MissingDependency struct {
	MessageID      string
	EnvelopeHashes []string
}

// ChannelRetrievalHintProvider returns a transport-level retrieval hint for an
// SDS message in a specific channel.
type ChannelRetrievalHintProvider func(messageID, channelID string) []byte

// MessageSentHandler is triggered when SDS confirms an outgoing message was
// observed in an incoming message's bloom filter or causal history.
type MessageSentHandler func(messageID string)

type Reliability struct {
	identity              *ecdsa.PrivateKey
	mvdsPersistence       mvdsnode.Persistence
	sdsPersistence        sds.PersistenceCallbacks
	retrievalHintStore    SDSRetrievalHintPersistence
	mvdsStatusChangeEvent chan mvdsnode.PeerStatusChangeEvent
	peerActivity          peerActivity
	legacyTargetActivity  peerActivity
	sdsManager            *sds.ReliabilityManager
	sdsAuthorizer         sds.Authorizer
	legacyControl         atomic.Pointer[sds.AuthorizationMessage]
	logger                *zap.Logger

	// mu guards lifecycle transitions (Start/Stop/SetPaused/buildNode) so they
	// don't interleave. The hot path (Unwrap / WrapAndQueue) never takes mu;
	// datasync uses atomic loads and SDS uses sdsOpsMu.
	mu                   sync.Mutex
	datasync             atomic.Pointer[datasync.DataSync]
	dispatch             MessageDispatcher
	installationDispatch InstallationDispatcher
	started              bool // between Start and Stop, even if a rebuild failed
	paused               bool
	offline              bool
	tick                 time.Duration // outbound-loop interval the active node was built with
	catchUpWindow        time.Duration
	catchUpTimer         *time.Timer // set while catching up, see startCatchUpLocked
	syncContext          context.Context
	syncCancel           context.CancelFunc

	missingDepsHandlerMu sync.RWMutex
	missingDepsHandler   MissingDependenciesHandler

	channelRetrievalHintProviderMu sync.RWMutex
	channelRetrievalHintProvider   ChannelRetrievalHintProvider

	retrievalHintPersistenceMu sync.RWMutex

	messageSentHandlerMu sync.RWMutex
	messageSentHandler   MessageSentHandler

	sdsManagerFactory sdsManagerFactoryFunc

	// sdsOpsMu serializes SDS calls and channel recovery with manager shutdown.
	sdsOpsMu sync.Mutex
}

// SetSDSRetrievalHintPersistence configures durable storage for SDS envelope hashes.
func (r *Reliability) SetSDSRetrievalHintPersistence(store SDSRetrievalHintPersistence) {
	r.retrievalHintPersistenceMu.Lock()
	defer r.retrievalHintPersistenceMu.Unlock()
	r.retrievalHintStore = store
}

// RecordSDSRetrievalHints associates envelope hashes with one channel's SDS message.
func (r *Reliability) RecordSDSRetrievalHints(channelID string, messageID []byte, envelopeHashes [][]byte) error {
	r.retrievalHintPersistenceMu.RLock()
	store := r.retrievalHintStore
	r.retrievalHintPersistenceMu.RUnlock()
	if store == nil {
		return nil
	}
	if len(messageID) == 0 {
		return errors.New("record SDS retrieval hints: empty message ID")
	}
	return store.SaveSDSRetrievalHints(channelID, cryptotypes.EncodeHex(messageID), envelopeHashes)
}

// SDSEnvelopeHashes loads the envelope hashes for a message in one channel.
func (r *Reliability) SDSEnvelopeHashes(channelID, messageID string) ([][]byte, error) {
	r.retrievalHintPersistenceMu.RLock()
	store := r.retrievalHintStore
	r.retrievalHintPersistenceMu.RUnlock()
	if store == nil {
		return nil, errors.New("SDS retrieval hint persistence is not configured")
	}
	return store.LoadSDSRetrievalHints(channelID, messageID)
}

// RecordSDSMessageReceived saves the receipt and envelope hashes for a complete inbound unwrap.
func (r *Reliability) RecordSDSMessageReceived(channelID string, messageID []byte, envelopeHashes [][]byte) error {
	r.retrievalHintPersistenceMu.RLock()
	store := r.retrievalHintStore
	r.retrievalHintPersistenceMu.RUnlock()
	if store == nil {
		return nil
	}
	return store.SaveSDSMessageReceived(channelID, cryptotypes.EncodeHex(messageID), envelopeHashes)
}

// IsSDSMessageReceived checks complete inbound unwraps, independent of bounded SDS history.
func (r *Reliability) IsSDSMessageReceived(channelID, messageID string) (bool, error) {
	r.retrievalHintPersistenceMu.RLock()
	store := r.retrievalHintStore
	r.retrievalHintPersistenceMu.RUnlock()
	if store == nil {
		return false, errors.New("SDS retrieval hint persistence is not configured")
	}
	return store.IsSDSMessageReceived(channelID, messageID)
}

func (r *Reliability) DeleteExpiredSDSReceivedMessages() error {
	r.retrievalHintPersistenceMu.RLock()
	store := r.retrievalHintStore
	r.retrievalHintPersistenceMu.RUnlock()
	if store == nil {
		return errors.New("SDS retrieval hint persistence is not configured")
	}
	return store.DeleteExpiredSDSReceivedMessages()
}

func NewReliability(datasyncPersistence mvdsnode.Persistence, identity *ecdsa.PrivateKey, missingDepsHandler MissingDependenciesHandler, logger *zap.Logger, persistence ...sds.PersistenceCallbacks) (*Reliability, error) {
	if len(persistence) > 1 {
		return nil, errors.New("at most one SDS persistence callback set is allowed")
	}
	var sdsPersistence sds.PersistenceCallbacks
	if len(persistence) == 1 {
		sdsPersistence = persistence[0]
	}
	return NewReliabilityWithSyncInterval(datasyncPersistence, identity, missingDepsHandler, logger, sdsPersistence, 0)
}

// NewReliabilityWithSyncInterval overrides the native SDS sync interval. Zero uses the native default.
func NewReliabilityWithSyncInterval(datasyncPersistence mvdsnode.Persistence, identity *ecdsa.PrivateKey, missingDepsHandler MissingDependenciesHandler, logger *zap.Logger, sdsPersistence sds.PersistenceCallbacks, syncInterval time.Duration) (*Reliability, error) {
	return newReliabilityWithSDSFactory(
		datasyncPersistence,
		identity,
		missingDepsHandler,
		logger,
		sdsPersistence,
		func(logger *zap.Logger, persistence sds.PersistenceCallbacks) (*sds.ReliabilityManager, error) {
			return sds.NewReliabilityManager(logger, persistence, sds.WithSyncInterval(syncInterval))
		},
	)
}

func newReliabilityWithSDSFactory(
	datasyncPersistence mvdsnode.Persistence,
	identity *ecdsa.PrivateKey,
	missingDepsHandler MissingDependenciesHandler,
	logger *zap.Logger,
	sdsPersistence sds.PersistenceCallbacks,
	sdsManagerFactory sdsManagerFactoryFunc,
) (*Reliability, error) {
	if missingDepsHandler == nil {
		return nil, errors.New("missingDepsHandler is required")
	}
	if sdsManagerFactory == nil {
		return nil, errors.New("sdsManagerFactory is required")
	}
	logger = logger.Named("reliability")
	r := &Reliability{
		identity:              identity,
		mvdsPersistence:       datasyncPersistence,
		sdsPersistence:        sdsPersistence,
		mvdsStatusChangeEvent: make(chan mvdsnode.PeerStatusChangeEvent, 5),
		logger:                logger,
		missingDepsHandler:    missingDepsHandler,
		sdsManagerFactory:     sdsManagerFactory,
		catchUpWindow:         defaultCatchUpWindow,
	}

	if err := r.buildSdsManager(); err != nil {
		return nil, err
	}

	return r, nil
}

// buildSdsManager installs a fresh SDS reliability manager. Close() destroys the
// previous one, so this must run again on every Start().
func (r *Reliability) buildSdsManager() error {
	manager, err := newSdsReliabilityManager(
		r.sdsManagerFactory,
		r.logger.Named("sds"),
		r.sdsPersistence,
		r.handleSDSMessageSent,
		r.handleMissingDependencies,
		r.provideRetrievalHint,
	)
	if err != nil {
		return err
	}

	r.sdsOpsMu.Lock()
	defer r.sdsOpsMu.Unlock()
	if r.sdsAuthorizer != nil {
		if err := manager.SetAuthorizer(r.wrapSDSAuthorizer(r.sdsAuthorizer)); err != nil {
			if cleanupErr := manager.Cleanup(); cleanupErr != nil {
				r.logger.Error("failed to cleanup SDS manager after authorizer registration failure", zap.Error(cleanupErr))
			}
			return errors.Wrap(err, "failed to restore SDS authorizer")
		}
	}
	r.sdsManager = manager
	return nil
}

// SetSDSAuthorizer configures authorization and preserves it across manager restarts.
func (r *Reliability) SetSDSAuthorizer(authorizer sds.Authorizer) error {
	r.sdsOpsMu.Lock()
	defer r.sdsOpsMu.Unlock()
	if r.sdsManager == nil {
		return ErrSDSManagerUnavailable
	}
	if err := r.sdsManager.SetAuthorizer(r.wrapSDSAuthorizer(authorizer)); err != nil {
		return errors.Wrap(err, "failed to register SDS authorizer")
	}
	r.sdsAuthorizer = authorizer
	return nil
}

// SetMissingDependenciesHandler configures how SDS missing dependencies should be handled.
func (r *Reliability) SetMissingDependenciesHandler(handler MissingDependenciesHandler) {
	r.missingDepsHandlerMu.Lock()
	defer r.missingDepsHandlerMu.Unlock()
	r.missingDepsHandler = handler
}

// SetChannelRetrievalHintProvider configures channel-aware SDS retrieval hints.
func (r *Reliability) SetChannelRetrievalHintProvider(provider ChannelRetrievalHintProvider) {
	r.channelRetrievalHintProviderMu.Lock()
	defer r.channelRetrievalHintProviderMu.Unlock()
	r.channelRetrievalHintProvider = provider
}

// SetMessageSentHandler configures the handler for outgoing SDS delivery
// confirmations.
func (r *Reliability) SetMessageSentHandler(handler MessageSentHandler) {
	r.messageSentHandlerMu.Lock()
	defer r.messageSentHandlerMu.Unlock()
	r.messageSentHandler = handler
}

func (r *Reliability) handleSDSMessageSent(messageID sds.MessageID, _ string) {
	r.messageSentHandlerMu.RLock()
	handler := r.messageSentHandler
	r.messageSentHandlerMu.RUnlock()
	if handler != nil {
		handler(string(messageID))
	}
}

func (r *Reliability) provideRetrievalHint(messageID sds.MessageID, channelID string) []byte {
	r.channelRetrievalHintProviderMu.RLock()
	channelProvider := r.channelRetrievalHintProvider
	r.channelRetrievalHintProviderMu.RUnlock()
	if channelProvider == nil {
		return nil
	}
	return channelProvider(string(messageID), channelID)
}

func (r *Reliability) handleMissingDependencies(messageID sds.MessageID, missingDeps []sds.HistoryEntry, channelID string) {
	r.missingDepsHandlerMu.RLock()
	handler := r.missingDepsHandler
	r.missingDepsHandlerMu.RUnlock()

	if handler == nil || len(missingDeps) == 0 {
		return
	}

	dependencies := make([]MissingDependency, 0, len(missingDeps))
	for _, dep := range missingDeps {
		if dep.MessageID == "" {
			r.logger.Warn("missing SDS dependency has no message ID", zap.String("channelID", channelID))
			continue
		}
		dependency := MissingDependency{MessageID: string(dep.MessageID)}
		var hint protobuf.RetrievalHint
		if err := proto.Unmarshal(dep.RetrievalHint, &hint); err != nil {
			r.logger.Debug("failed to unmarshal retrieval hint",
				zap.String("messageId", string(dep.MessageID)),
				zap.Error(err))
			hint.EnvelopeHashes = nil
		}

		for _, envelopeHash := range hint.EnvelopeHashes {
			if len(envelopeHash) == 0 {
				r.logger.Warn("SDS retrieval hint contains an empty envelope hash",
					zap.String("messageID", dependency.MessageID))
				dependency.EnvelopeHashes = nil
				break
			}
			dependency.EnvelopeHashes = append(dependency.EnvelopeHashes, string(envelopeHash))
		}
		dependencies = append(dependencies, dependency)
	}
	if len(dependencies) == 0 {
		return
	}

	if err := handler(string(messageID), dependencies, channelID); err != nil {
		r.logger.Debug("failed to fetch missing dependencies from sds callback", zap.Error(err))
	}
}

func (r *Reliability) Start(dispatch MessageDispatcher, installationDispatch ...InstallationDispatcher) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.datasync.Load() != nil {
		return nil
	}
	r.dispatch = dispatch
	if len(installationDispatch) != 0 {
		r.installationDispatch = installationDispatch[0]
	}
	if r.sdsManager == nil {
		if err := r.buildSdsManager(); err != nil {
			return err
		}
	}
	if r.paused && !r.offline {
		r.startCatchUpLocked()
	}
	if err := r.buildNode(r.desiredTickLocked()); err != nil {
		r.stopCatchUpLocked()
		return err
	}
	r.started = true
	r.updateSyncContextLocked()
	return nil
}

// desiredTickLocked is the outbound-loop interval for the current state. Zero
// means offline: the node exists, so messages are still queued, but its loop
// does not run, so the MVDS clock stands still and no retry is spent. Inbound
// payloads still reach the app, but MVDS doesn't process them, so ACKs received
// or due meanwhile are lost and the messages are sent again later.
func (r *Reliability) desiredTickLocked() time.Duration {
	switch {
	case r.offline:
		return 0
	case r.paused && r.catchUpTimer == nil:
		return pausedDuration
	default:
		return datasync.DatasyncTicker
	}
}

func (r *Reliability) syncEnabledLocked() bool {
	return !r.paused && !r.offline && r.datasync.Load() != nil
}

// PeriodicSyncContext is cancelled whenever sending is paused or stopped.
func (r *Reliability) PeriodicSyncContext() context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.syncContext
}

func (r *Reliability) updateSyncContextLocked() {
	if r.syncCancel != nil {
		r.syncCancel()
		r.syncCancel = nil
		r.syncContext = nil
	}
	if r.syncEnabledLocked() {
		r.syncContext, r.syncCancel = context.WithCancel(context.Background())
	}
}

// buildNode (re)creates the mvds data-sync node with the given outbound-loop
// interval and installs it. Caller must hold r.mu.
//
// NewPersistentNode reloads the last persisted epoch from r.mvdsPersistence
// (SQLite) on construction, so the epoch counter survives a recreate; the
// status-change channel is reused so peer-online events keep flowing.
func (r *Reliability) buildNode(duration time.Duration) error {
	ds, err := r.newDataSync(duration)
	if err != nil {
		return err
	}
	ds.Init(r.mvdsDispatch, r.logger)
	if r.catchUpTimer != nil {
		r.bringFirstRetriesForwardLocked(ds)
	}
	if duration > 0 {
		ds.Start(duration)
	}
	r.tick = duration
	r.datasync.Store(ds)
	return nil
}

func (r *Reliability) newDataSync(duration time.Duration) (*datasync.DataSync, error) {
	transport := datasync.NewNodeTransport()
	var node *mvdsnode.Node
	// The getter is installed before construction, but is only available after
	// assignment. Start launches the goroutines after that assignment completes.
	currentEpoch := func() (int64, bool) {
		if node == nil {
			return 0, false
		}
		return node.CurrentEpoch(), true
	}
	persistence := datasync.WithPeerOnlineResetPolicy(
		r.mvdsPersistence, duration, currentEpoch,
	)
	var err error
	node, err = mvdsnode.NewPersistentNode(
		persistence,
		transport,
		datasyncpeer.PublicKeyToPeerID(r.identity.PublicKey),
		mvdsnode.BATCH,
		datasync.CalculateSendTime,
		r.mvdsStatusChangeEvent,
		r.logger,
	)
	if err != nil {
		return nil, err
	}
	return datasync.New(node, transport, true, r.logger), nil
}

// currentTick returns the outbound-loop interval the active mvds node was built
// with — DatasyncTicker when running, pausedDuration when paused. Used by tests.
func (r *Reliability) currentTick() time.Duration {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tick
}

// mvdsDispatch adapts mvds's dispatch signature to r.dispatch.
func (r *Reliability) mvdsDispatch(receiver mvdsstate.PeerID, payload *mvdsproto.Payload) error {
	if !payload.IsValid() {
		return errors.New("payload is invalid")
	}
	marshalledPayload, err := proto.Marshal(payload)
	if err != nil {
		return errors.Wrap(err, "failed to marshal payload")
	}
	messages := make([][]byte, 0, len(payload.Messages))
	for _, msg := range payload.Messages {
		messages = append(messages, msg.Body)
	}
	if receiver[0] == installationPeerPrefix && r.installationDispatch != nil {
		return r.installationDispatch(receiver, marshalledPayload, messages)
	}
	publicKey, err := datasyncpeer.IDToPublicKey(receiver)
	if err != nil {
		return errors.Wrap(err, "failed to convert id to public key")
	}
	return r.dispatch(publicKey, marshalledPayload, messages)
}

// SetPaused idles (paused==true) or re-arms (paused==false) the mvds outbound
// loop by stopping the data-sync node and recreating it with a different tick
// interval (pausedDuration vs DatasyncTicker). While paused the loop's outbound
// work runs only every pausedDuration; inbound processing and peer-status
// handling keep running. Pausing is independent of connectivity: it is kept
// across SetOnline changes.
func (r *Reliability) SetPaused(paused bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.paused == paused {
		return nil
	}
	r.paused = paused
	r.stopCatchUpLocked()
	return r.applyLocked("SetPaused")
}

// SetOnline reports connectivity. Offline, the data-sync node keeps accepting
// messages but its outbound loop stands still; online, it runs at the interval
// SetPaused chose, after catching up if it was paused.
func (r *Reliability) SetOnline(online bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.offline == !online {
		return nil
	}
	r.offline = !online
	r.stopCatchUpLocked()
	if online {
		if r.started && r.paused {
			r.startCatchUpLocked()
		}
		r.bringFirstRetriesForwardLocked(r.datasync.Load())
	}
	return r.applyLocked("SetOnline")
}

// startCatchUpLocked lifts the paused interval for catchUpWindow when a message
// waits for its first send or first retry. At the paused interval a held
// message would go out only on the second tick, ten minutes later.
// Caller must hold r.mu.
func (r *Reliability) startCatchUpLocked() {
	pending, err := datasync.HasEarlySends(r.mvdsPersistence.StateStore())
	if err != nil {
		r.logger.Error("failed to look for held messages on reconnect", zap.Error(err))
		return
	}
	if !pending {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(r.catchUpWindow, func() {
		defer panics.LogOnPanic()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.catchUpTimer != timer {
			return
		}
		r.catchUpTimer = nil
		// A first retry is ~240 ticks away, which is 20 hours at the paused
		// interval. The loop is stopped first, so it doesn't race the update.
		if ds := r.datasync.Load(); ds != nil {
			ds.SetSendingEnabled(false)
			ds.Stop()
			r.bringFirstRetriesForwardLocked(ds)
		}
		_ = r.applyLocked("catch-up ended") // logs its failure
	})
	r.catchUpTimer = timer
	r.logger.Info("messages are waiting while paused, sending at the normal interval", zap.Duration("window", r.catchUpWindow))
}

// Caller must hold r.mu.
func (r *Reliability) stopCatchUpLocked() {
	if r.catchUpTimer != nil {
		r.catchUpTimer.Stop()
		r.catchUpTimer = nil
	}
}

// bringFirstRetriesForwardLocked must run while ds is idle, so no outbound loop
// races the update. Caller must hold r.mu.
func (r *Reliability) bringFirstRetriesForwardLocked(ds *datasync.DataSync) {
	if ds == nil {
		return
	}
	if err := datasync.BringFirstRetriesForward(r.mvdsPersistence.StateStore(), ds.CurrentEpoch(), r.desiredTickLocked()); err != nil {
		r.logger.Error("failed to bring first retries forward on reconnect", zap.Error(err))
	}
}

// applyLocked recreates the data-sync node when the outbound-loop interval for
// the current state differs from the running one, or when an earlier rebuild
// failed. Caller must hold r.mu.
func (r *Reliability) applyLocked(reason string) error {
	if !r.started {
		return nil // Start will pick the right interval
	}
	if !r.syncEnabledLocked() {
		r.updateSyncContextLocked() // cancel periodic sync before the node stops
	}
	old := r.datasync.Load()
	duration := r.desiredTickLocked()
	if old != nil && duration == r.tick {
		if r.syncCancel == nil {
			r.updateSyncContextLocked() // resumed while catching up: same interval
		}
		return nil
	}
	return r.rebuildLocked(reason, duration)
}

// SendAttempts returns how often the most attempted of the given queued messages was sent.
func (r *Reliability) SendAttempts(ids map[mvdsstate.MessageID]struct{}) (uint64, error) {
	return datasync.SendAttempts(r.mvdsPersistence.StateStore(), ids)
}

// RetryNow sends the given messages again right away, or on reconnect, and
// restarts their backoff. It returns the ones that are still queued.
func (r *Reliability) RetryNow(ids map[mvdsstate.MessageID]struct{}) (map[mvdsstate.MessageID]struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ds := r.datasync.Load()
	if ds == nil {
		return nil, errNotStarted
	}
	// The loop is stopped first, so it doesn't race the update.
	ds.SetSendingEnabled(false)
	ds.Stop()
	queued, err := datasync.RestartRetries(r.mvdsPersistence.StateStore(), ids, ds.CurrentEpoch())
	if rebuildErr := r.rebuildLocked("RetryNow", r.desiredTickLocked()); err == nil {
		err = rebuildErr
	}
	return queued, err
}

// Caller must hold r.mu.
func (r *Reliability) rebuildLocked(reason string, duration time.Duration) error {
	old := r.datasync.Load()
	start := time.Now()
	if old != nil {
		// Stop accepting inbound packets into the (about-to-be-stopped) node
		old.SetSendingEnabled(false)
		old.Stop()
	}
	stopDur := time.Since(start)
	buildStart := time.Now()
	if err := r.buildNode(duration); err != nil {
		r.datasync.Store(nil)
		r.updateSyncContextLocked()
		r.logger.Error("reliability "+reason+": rebuild failed; data-sync node is down until the next state change", zap.Error(err))
		return err
	}
	r.updateSyncContextLocked()
	r.logger.Info("reliability "+reason,
		zap.Bool("paused", r.paused),
		zap.Bool("offline", r.offline),
		zap.Duration("stop", stopDur),
		zap.Duration("build", time.Since(buildStart)),
		zap.Duration("total", time.Since(start)))
	return nil
}

func (r *Reliability) stopLocked() {
	r.started = false
	r.stopCatchUpLocked()
	old := r.datasync.Swap(nil)
	r.updateSyncContextLocked()
	if old != nil {
		old.SetSendingEnabled(false)
		old.Stop()
	}
}

// Close stops the data-sync node and releases the SDS manager's native resources.
func (r *Reliability) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopLocked()
	r.sdsOpsMu.Lock()
	defer r.sdsOpsMu.Unlock()
	if old := r.sdsManager; old != nil {
		r.sdsManager = nil
		err := old.Cleanup()
		if err != nil {
			r.logger.Error("failed to cleanup sds reliability manager", zap.Error(err))
		}
	}
}

func (r *Reliability) Started() bool {
	return r.datasync.Load() != nil
}

// WrapAndQueueMessageForDispatch wraps the message in the reliability layer,
// then queues it for delivery to the target public key using configured MVDSDispatcher.
func (r *Reliability) WrapAndQueueMessageForDispatch(publicKey *ecdsa.PublicKey, message []byte) (mvdsstate.MessageID, error) {
	ds := r.datasync.Load()
	if ds == nil {
		return mvdsstate.MessageID{}, errNotStarted
	}
	groupID := datasync.ToOneToOneGroupID(&r.identity.PublicKey, publicKey)
	return queueMessage(ds, groupID, datasyncpeer.PublicKeyToPeerID(*publicKey), message)
}

func queueMessage(ds *datasync.DataSync, groupID mvdsstate.GroupID, peerID mvdsstate.PeerID, message []byte) (mvdsstate.MessageID, error) {
	exist, err := ds.IsPeerInGroup(groupID, peerID)
	if err != nil {
		return mvdsstate.MessageID{}, errors.Wrap(err, "failed to check if peer is in group")
	}
	if !exist {
		if err := ds.AddPeer(groupID, peerID); err != nil {
			return mvdsstate.MessageID{}, errors.Wrap(err, "failed to add peer")
		}
	}
	return ds.AppendMessage(groupID, message)
}

// UnwrapAndAcknowledge tries to unwrap received datasync message,
// and potentially acknowledges it.
func (r *Reliability) UnwrapAndAcknowledgeMessage(publicKey *ecdsa.PublicKey, message []byte) (*mvdsproto.Payload, error) {
	ds := r.datasync.Load()
	if ds == nil {
		return nil, errNotStarted
	}
	payload, err := ds.Unwrap(publicKey, message)
	if err == nil {
		r.peerActivity.record(datasyncpeer.PublicKeyToPeerID(*publicKey), time.Now())
	}
	return payload, err
}

// ReportPeerOnline reports to MVDS that a peer is online at a given event time.
func (r *Reliability) ReportPeerOnline(publicKey *ecdsa.PublicKey, eventTime uint64) {
	peerID := datasyncpeer.PublicKeyToPeerID(*publicKey)
	now := time.Now()
	reason := "stale_event"
	if eventTime > uint64(now.Unix())-mvdsnode.FreshEventPeriod {
		reason = r.peerActivity.reportOnline(peerID, now, func() bool {
			select {
			case r.mvdsStatusChangeEvent <- mvdsnode.PeerStatusChangeEvent{
				PeerID: peerID, Status: mvdsnode.OnlineStatus, EventTime: eventTime,
			}:
				return true
			default:
				return false
			}
		})
	}
	if reason == "queue_full" {
		r.logger.Debug("mvdsStatusChangeEvent channel is full")
	}
}
