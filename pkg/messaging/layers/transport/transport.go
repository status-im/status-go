package transport

import (
	"context"
	"crypto/ecdsa"
	"sync"
	"time"

	"github.com/jellydator/ttlcache/v3"
	"github.com/pkg/errors"
	"github.com/waku-org/go-waku/waku/v2/api/history"
	"go.uber.org/zap"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/status-im/status-go/internal/connection"
	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/pausable"
	"github.com/status-im/status-go/pkg/messaging/layers/transport/rfc26"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/messaging/waku"
	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
	"github.com/status-im/status-go/pkg/pubsub"
)

var (
	// ErrNoMailservers returned if there is no configured mailservers that can be used.
	ErrNoMailservers = errors.New("no configured mailservers")
)

type Option func(*Transport) error

// Transport is a transport based on Whisper service.
type Transport struct {
	pausable.PauseBroadcaster

	waku       wakutypes.Waku
	api        MessagingAPI      // backend used to send messages and read received envelopes
	privateKey *ecdsa.PrivateKey // identity of the current user
	filters    *FiltersManager
	logger     *zap.Logger
	cache      ProcessedMessageIDsCachePersistence

	envelopesMonitor *EnvelopesMonitor
	cleanFiltersFn   func() error
	quit             chan struct{}

	// received buffers decoded messages pushed from the waku adapter until
	// RetrieveRawAll drains them. It is keyed by FilterID and then by message
	// hash so that the same envelope pushed more than once before a drain is
	// stored only once — mirroring the hash-keyed per-filter store the waku
	// adapter used to keep (the persistent cache only dedups across drains).
	receivedMu sync.Mutex
	received   map[string]map[string]*wakutypes.Message

	// barriers holds the tokens FlushReceived is waiting on, so receiveLoop
	// closes only its own: transports sharing a backend all see every token.
	barriersMu sync.Mutex
	barriers   map[chan struct{}]struct{}

	// matchedPublisher notifies subscribers (the messenger's retrieve loop)
	// whenever a received message matched at least one listening filter.
	// Non-blocking, coalescing — the buffer above holds the actual data.
	matchedPublisher *pubsub.TypePublisher[struct{}]

	// subs owns the backend's wire subscriptions: every filter returned by a
	// FiltersManager mutation is acquired here, and every removed filter
	// released.
	subs *FilterSubscriptions

	// routed holds hashes of envelopes recently decoded for one of our filters,
	// i.e. handed on for processing. Envelopes dropped for lack of a matching
	// filter are not recorded, so they can still be recovered from a store.
	routed *ttlcache.Cache[common.Hash, struct{}]
}

const (
	routedEnvelopesTTL     = 20 * time.Minute
	routedEnvelopesMaxSize = 10_000
)

// Pause signals Transport's internal goroutines to idle and cascades to
// EnvelopesMonitor and the underlying waku transport.
func (t *Transport) Pause() {
	t.MarkPaused()
	if t.envelopesMonitor != nil {
		t.envelopesMonitor.MarkPaused()
	}
	if t.waku != nil {
		if err := t.waku.Pause(); err != nil {
			t.logger.Warn("waku Pause failed", zap.Error(err))
		}
	}
}

// Resume signals Transport's internal goroutines to resume and cascades to
// EnvelopesMonitor and the underlying waku transport.
func (t *Transport) Resume() {
	t.MarkResumed()
	if t.envelopesMonitor != nil {
		t.envelopesMonitor.MarkResumed()
	}
	if t.waku != nil {
		if err := t.waku.Resume(); err != nil {
			t.logger.Warn("waku Resume failed", zap.Error(err))
		}
	}
}

var cleanFiltersLoopInterval = 5 * time.Minute

// NewTransport returns a new Transport.
// TODO: leaving a chat should verify that for a given public key
//
//	there are no other chats. It may happen that we leave a private chat
//	but still have a public chat for a given public key.
func NewTransport(
	waku wakutypes.Waku,
	privateKey *ecdsa.PrivateKey,
	keysPersistence KeysPersistence,
	messageIDsCachePersistence ProcessedMessageIDsCachePersistence,
	envelopesMonitorConfig *EnvelopesMonitorConfig,
	logger *zap.Logger,
	opts ...Option,
) (*Transport, error) {
	filtersManager, err := NewFiltersManager(keysPersistence, privateKey, logger)
	if err != nil {
		return nil, err
	}

	var envelopesMonitor *EnvelopesMonitor
	if envelopesMonitorConfig != nil {
		envelopesMonitor = NewEnvelopesMonitor(waku, *envelopesMonitorConfig)
		envelopesMonitor.Start()
	}

	// The waku backend also satisfies MessagingAPI (Send / Subscribe /
	// Unsubscribe / envelope events); those methods live on the concrete
	// backend, not on the wakutypes.Waku lifecycle interface. Offline transports
	// (tests) pass a nil waku and leave api nil.
	var api MessagingAPI
	if waku != nil {
		api, _ = waku.(MessagingAPI)
	}
	t := &Transport{
		waku:             waku,
		api:              api,
		cache:            messageIDsCachePersistence,
		envelopesMonitor: envelopesMonitor,
		quit:             make(chan struct{}),
		privateKey:       privateKey,
		filters:          filtersManager,
		logger:           logger.With(zap.Namespace("Transport")),
		received:         make(map[string]map[string]*wakutypes.Message),
		matchedPublisher: pubsub.NewTypePublisher[struct{}](),
		subs:             newFilterSubscriptions(api, logger),
		routed: ttlcache.New(
			ttlcache.WithTTL[common.Hash, struct{}](routedEnvelopesTTL),
			ttlcache.WithCapacity[common.Hash, struct{}](routedEnvelopesMaxSize),
		),
	}
	for _, opt := range opts {
		if err := opt(t); err != nil {
			return nil, err
		}
	}

	go func() {
		defer panics.LogOnPanic()
		t.routed.Start()
	}()

	t.cleanFiltersLoop()

	// Consume the adapter's push stream of received messages: decode, route by
	// content topic, match against our filters, and buffer for RetrieveRawAll.
	if t.api != nil {
		// Subscribe before returning: a barrier posted later must find the
		// subscription in place.
		events := make(chan wakutypes.EnvelopeEvent, 100)
		sub := t.api.SubscribeEnvelopeEvents(events)
		go t.receiveLoop(events, sub)
	}

	return t, nil
}

// receiveLoop consumes the backend's envelope-event stream and turns every
// EventEnvelopeAvailable into the decode/route step. The feed is a broadcast, so
// multiple transports sharing one backend (as in tests) each see every event and
// route it against their own filters. The events channel is amply buffered so
// the backend's producer is never blocked.
func (t *Transport) receiveLoop(events chan wakutypes.EnvelopeEvent, sub wakutypes.Subscription) {
	defer panics.LogOnPanic()
	defer sub.Unsubscribe()

	for {
		select {
		case <-t.quit:
			return
		case event := <-events:
			if event.Event == wakutypes.EventReceiveBarrier {
				if token, ok := event.Data.(chan struct{}); ok {
					t.releaseBarrier(token)
				}
				continue
			}
			if event.Event != wakutypes.EventEnvelopeAvailable {
				continue
			}
			msg, ok := event.Data.(*wakutypes.ReceivedMessage)
			if !ok {
				continue
			}
			t.handleReceivedMessage(msg)
		}
	}
}

// handleReceivedMessage routes a received message to the listening filters on
// its (pubsub, content) topic and buffers the decoded result. A content topic
// is only a 4-byte hash of the chat id, so distinct chats can collide on it;
// a successful authenticated decrypt is what confirms which key — and hence
// which filters — the message belongs to (replacing the old per-filter
// key-hash match). Since a message decrypts with exactly one key, candidates
// are grouped by key: decoding is attempted at most once per distinct key,
// stops at the first key that succeeds, and the decoded message is fanned out
// to every filter sharing that key.
func (t *Transport) handleReceivedMessage(msg *wakutypes.ReceivedMessage) {
	if msg == nil {
		return
	}

	candidates := t.filters.WatchersByTopic(msg.PubsubTopic, msg.ContentTopic)
	if len(candidates) == 0 {
		return
	}

	type keyGroup struct {
		symKey  []byte
		privKey *ecdsa.PrivateKey
		filters []*Filter
	}
	var order []string // group iteration order, deterministic over candidates
	groups := make(map[string]*keyGroup)
	for _, filter := range candidates {
		// Filters that exist only so we can publish never receive.
		if !filter.Listen {
			continue
		}

		symKey, privKey, err := t.filterKeys(filter)
		if err != nil {
			continue
		}

		var fingerprint string
		if symKey != nil {
			fingerprint = "s:" + string(symKey)
		} else {
			fingerprint = "a:" + string(crypto.FromECDSAPub(&privKey.PublicKey))
		}

		group := groups[fingerprint]
		if group == nil {
			group = &keyGroup{symKey: symKey, privKey: privKey}
			groups[fingerprint] = group
			order = append(order, fingerprint)
		}
		group.filters = append(group.filters, filter)
	}

	var matched bool
	for _, fingerprint := range order {
		group := groups[fingerprint]

		decoded, err := t.decode(msg, group.symKey, group.privKey)
		if err != nil {
			// Wrong key (e.g. a colliding chat's message); try the next one.
			continue
		}

		filters := group.filters
		if msg.PubsubTopic == "" {
			filters = onOnePubsubTopic(filters)
		}
		for _, filter := range filters {
			t.bufferMessage(filter.FilterID, toMessage(decoded, filter, msg, group.privKey))
		}
		t.markRouted(msg.Hash)
		matched = true
		break // only one key can authenticate a given message
	}

	if matched {
		t.matchedPublisher.Publish(struct{}{})
	}
}

// onOnePubsubTopic keeps the filters of one pubsub topic, the default shard
// when any filter is on it, else the lowest.
//
// A filter is per (pubsub topic, content topic, key), and a chat can have one
// on several pubsub topics: the community control chat has one on shard 64 and
// one on the default shard during the #7498 shard migration. A message that names its pubsub topic (go-waku)
// matches only that one. A message without one (logos-delivery, which delivers
// by content topic) would match each of them and reach the chat once per
// filter; keeping one pubsub topic delivers it once, on a stable filter.
func onOnePubsubTopic(filters []*Filter) []*Filter {
	pubsubOf := func(filter *Filter) string {
		if filter.PubsubTopic == "" {
			return waku.DefaultShardPubsubTopic()
		}
		return filter.PubsubTopic
	}
	chosen := ""
	for _, filter := range filters {
		pubsubTopic := pubsubOf(filter)
		if pubsubTopic == waku.DefaultShardPubsubTopic() {
			chosen = pubsubTopic
			break
		}
		if chosen == "" || pubsubTopic < chosen {
			chosen = pubsubTopic
		}
	}
	res := make([]*Filter, 0, len(filters))
	for _, filter := range filters {
		if pubsubOf(filter) == chosen {
			res = append(res, filter)
		}
	}
	return res
}

// bufferMessage stores a decoded message in the per-filter receive buffer,
// keyed by envelope hash, until RetrieveRawAll drains it.
func (t *Transport) bufferMessage(filterID string, message *wakutypes.Message) {
	t.receivedMu.Lock()
	defer t.receivedMu.Unlock()
	byHash := t.received[filterID]
	if byHash == nil {
		byHash = make(map[string]*wakutypes.Message)
		t.received[filterID] = byHash
	}
	byHash[cryptotypes.EncodeHex(message.Hash)] = message
}

// filterKeys resolves the key material used to decode messages received on a
// filter. Both symmetric and asymmetric keys come from the FiltersManager's
// runtime maps, keyed by FilterID (the same path the send side uses). Exactly
// one of the returned keys is non-nil.
func (t *Transport) filterKeys(filter *Filter) (symKey []byte, privKey *ecdsa.PrivateKey, err error) {
	if symKey, ok := t.filters.SymKey(filter.FilterID); ok {
		return symKey, nil, nil
	}
	if privKey, ok := t.filters.AsymKey(filter.FilterID); ok {
		return nil, privKey, nil
	}
	return nil, nil, errors.New("no decode key for filter")
}

// decode reverses the rfc26 payload codec using the filter's key material.
//
// The WakuMessage `version` field is deliberately ignored here, as part of the
// migration to retire it (status-im/status-go#7499): the rfc26 codec is
// independent of `version`, and the caller only reaches this point with a
// decryption key (keyless filters are skipped in handleReceivedMessage), so we
// always decrypt. status-go only ever emitted version==1, so a keyed version==0
// envelope is never genuine plaintext; once senders start advertising version==0
// (a later migration step) those messages must still decrypt here. Previously
// version==0 was passed through unencrypted — that phase-0 behaviour is removed.
func (t *Transport) decode(msg *wakutypes.ReceivedMessage, symKey []byte, privKey *ecdsa.PrivateKey) (*rfc26.DecodedPayload, error) {
	keyInfo := &rfc26.KeyInfo{}
	switch {
	case privKey != nil:
		keyInfo.Kind = rfc26.Asymmetric
		keyInfo.PrivKey = privKey
	case symKey != nil:
		keyInfo.Kind = rfc26.Symmetric
		keyInfo.SymKey = symKey
	default:
		return nil, errors.New("no decode key for filter")
	}

	return rfc26.Decode(msg.Payload, keyInfo)
}

// toMessage assembles the transport's *wakutypes.Message from a decoded payload,
// the matched filter and the raw received message.
func toMessage(decoded *rfc26.DecodedPayload, filter *Filter, raw *wakutypes.ReceivedMessage, privKey *ecdsa.PrivateKey) *wakutypes.Message {
	m := &wakutypes.Message{
		Payload:   decoded.Data,
		Padding:   decoded.Padding,
		Timestamp: uint32(raw.Timestamp / int64(time.Second)),
		Hash:      raw.Hash,
		Topic:     filter.ContentTopic,
	}
	if privKey != nil {
		m.Dst = crypto.FromECDSAPub(&privKey.PublicKey)
	}
	if decoded.PubKey != nil {
		m.Sig = crypto.FromECDSAPub(decoded.PubKey)
	}
	return m
}

func (t *Transport) InitFilters(chatIDs []FiltersToInitialize, publicKeys []*ecdsa.PublicKey) ([]*Filter, error) {
	filters, err := t.filters.Init(chatIDs, publicKeys)
	if err != nil {
		return nil, err
	}
	if err := t.subs.Acquire(filters...); err != nil {
		return nil, err
	}
	return filters, nil
}

func (t *Transport) InitPublicFilters(filtersToInit []FiltersToInitialize) ([]*Filter, error) {
	filters, err := t.filters.InitPublicFilters(filtersToInit)
	if err != nil {
		return nil, err
	}
	if err := t.subs.Acquire(filters...); err != nil {
		return nil, err
	}
	return filters, nil
}

func (t *Transport) LoadStoreNodeFetchFilter(chatID, pubsubTopic string) (*Filter, error) {
	filter, err := t.filters.LoadStoreNodeFetch(chatID, pubsubTopic)
	if err != nil {
		return nil, err
	}
	if err := t.subs.Acquire(filter); err != nil {
		_ = t.filters.Remove(filter)
		return nil, err
	}
	return filter, nil
}

func (t *Transport) Filters() []*Filter {
	return t.filters.Filters()
}

func (t *Transport) FilterByChatID(chatID string) *Filter {
	return t.filters.FilterByChatID(chatID)
}

func (t *Transport) FilterByTopic(topic []byte) *Filter {
	return t.filters.FilterByTopic(topic)
}

func (t *Transport) FiltersByIdentities(identities []string) []*Filter {
	return t.filters.FiltersByIdentities(identities)
}

func (t *Transport) InitCommunityFilters(communityFiltersToInitialize []CommunityFilterToInitialize) ([]*Filter, error) {
	filters, err := t.filters.InitCommunityFilters(communityFiltersToInitialize)
	if err != nil {
		return nil, err
	}
	if err := t.subs.Acquire(filters...); err != nil {
		return nil, err
	}
	return filters, nil
}

func (t *Transport) RemoveFilters(filters []*Filter) error {
	if err := t.filters.Remove(filters...); err != nil {
		return err
	}
	t.subs.Release(filters...)
	return nil
}

func (t *Transport) RemoveFilterByChatID(chatID string) (*Filter, error) {
	filter, err := t.filters.RemoveFilterByChatID(chatID)
	if err != nil {
		return nil, err
	}
	if filter != nil {
		t.subs.Release(filter)
	}
	return filter, nil
}

func (t *Transport) ResetFilters(ctx context.Context) error {
	removed, err := t.filters.Reset()
	if err != nil {
		return err
	}
	t.subs.Release(removed...)
	return nil
}

func (t *Transport) ProcessNegotiatedSecret(secret messagingtypes.NegotiatedSecret) (*Filter, error) {
	filter, err := t.filters.LoadNegotiated(secret)
	if err != nil {
		return nil, err
	}
	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}
	return filter, nil
}

func (t *Transport) JoinPublic(chatID string) (*Filter, error) {
	filter, err := t.filters.LoadPublic(chatID, "")
	if err != nil {
		return nil, err
	}
	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}
	return filter, nil
}

func (t *Transport) JoinPrivate(publicKey *ecdsa.PublicKey) (*Filter, error) {
	filter, err := t.filters.LoadContactCode(publicKey)
	if err != nil {
		return nil, err
	}
	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}
	return filter, nil
}

func (t *Transport) JoinGroup(publicKeys []*ecdsa.PublicKey) ([]*Filter, error) {
	var filters []*Filter
	for _, pk := range publicKeys {
		f, err := t.filters.LoadContactCode(pk)
		if err != nil {
			return nil, err
		}
		filters = append(filters, f)

	}
	if err := t.subs.Acquire(filters...); err != nil {
		return nil, err
	}
	return filters, nil
}

// RetrieveRawAll drains the messages pushed in by the waku adapter and decoded
// by receiveLoop, dropping any the persistent processed-message cache has
// already seen, and returns them grouped by filter.
func (t *Transport) RetrieveRawAll() (map[Filter][]*wakutypes.Message, error) {
	result := make(map[Filter][]*wakutypes.Message)
	logger := t.logger.With(zap.String("site", "retrieveRawAll"))

	t.receivedMu.Lock()
	drained := t.received
	t.received = make(map[string]map[string]*wakutypes.Message)
	t.receivedMu.Unlock()

	for filterID, byHash := range drained {
		if len(byHash) == 0 {
			continue
		}

		filter := t.filters.FilterByFilterID(filterID)
		if filter == nil {
			// Filter was removed between receipt and drain; drop its messages.
			continue
		}

		ids := make([]string, 0, len(byHash))
		for id := range byHash {
			ids = append(ids, id)
		}

		hits, err := t.cache.Hits(ids)
		if err != nil {
			logger.Error("failed to check messages exists", zap.Error(err))
			t.restoreDrained(drained)
			return nil, err
		}

		for _, id := range ids {
			// Exclude anything the processed-message cache has already seen.
			if !hits[id] {
				result[*filter] = append(result[*filter], byHash[id])
				logger.Debug("message not cached", zap.String("hash", id))
			} else {
				logger.Debug("message cached", zap.String("hash", id))
			}
		}
	}

	return result, nil
}

// FlushReceived returns once every envelope the backend sent on its event feed
// before the call is in the receive buffer. A backend without barriers makes it
// a no-op.
func (t *Transport) FlushReceived(ctx context.Context) error {
	poster, ok := t.api.(ReceiveBarrier)
	if !ok {
		return nil
	}

	token := make(chan struct{})
	t.barriersMu.Lock()
	if t.barriers == nil {
		t.barriers = make(map[chan struct{}]struct{})
	}
	t.barriers[token] = struct{}{}
	t.barriersMu.Unlock()
	defer func() {
		t.barriersMu.Lock()
		delete(t.barriers, token)
		t.barriersMu.Unlock()
	}()

	poster.PostReceiveBarrier(token)

	select {
	case <-token:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.quit:
		return errors.New("transport stopped")
	}
}

func (t *Transport) releaseBarrier(token chan struct{}) {
	t.barriersMu.Lock()
	defer t.barriersMu.Unlock()
	if _, ok := t.barriers[token]; ok {
		close(token)
		delete(t.barriers, token)
	}
}

// restoreDrained puts a failed drain back into the receive buffer so the next
// drain retries it. Messages buffered since the drain are kept.
func (t *Transport) restoreDrained(drained map[string]map[string]*wakutypes.Message) {
	t.receivedMu.Lock()
	defer t.receivedMu.Unlock()
	for filterID, byHash := range drained {
		current := t.received[filterID]
		if current == nil {
			t.received[filterID] = byHash
			continue
		}
		for hash, message := range byHash {
			if _, ok := current[hash]; !ok {
				current[hash] = message
			}
		}
	}
}

// SendPublic sends a new message using the Whisper service.
// For public filters, chat name is used as an ID as well as
// a topic.
func (t *Transport) SendPublic(ctx context.Context, newMessage *wakutypes.NewMessage, chatName string) ([]byte, error) {
	filter, err := t.filters.LoadPublic(chatName, newMessage.PubsubTopic)
	if err != nil {
		return nil, err
	}

	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}

	return t.sendPublicWithFilter(ctx, newMessage, filter)
}

// SendPublicWithExistingFilter publishes using a listening filter without
// creating or acquiring a subscription.
func (t *Transport) SendPublicWithExistingFilter(ctx context.Context, newMessage *wakutypes.NewMessage, chatName string) ([]byte, error) {
	filter := t.filters.publicListeningFilter(chatName, newMessage.PubsubTopic)
	if filter == nil {
		return nil, errors.New("no public listening filter for chat and pubsub topic")
	}

	return t.sendPublicWithFilter(ctx, newMessage, filter)
}

func (t *Transport) sendPublicWithFilter(ctx context.Context, newMessage *wakutypes.NewMessage, filter *Filter) ([]byte, error) {
	symKey, ok := t.filters.SymKey(filter.FilterID)
	if !ok {
		return nil, errors.New("no sym key found for filter")
	}

	encoded, err := t.encode(newMessage.Payload, symKey, nil)
	if err != nil {
		return nil, err
	}

	return t.api.Send(ctx, filter.PubsubTopic, filter.ContentTopic.ContentTopic(), encoded, newMessage.Ephemeral, newMessage.Priority)
}

func (t *Transport) SendPrivateWithSharedSecret(ctx context.Context, newMessage *wakutypes.NewMessage, publicKey *ecdsa.PublicKey, secret []byte) ([]byte, error) {
	filter, err := t.filters.LoadNegotiated(messagingtypes.NegotiatedSecret{
		PublicKey: publicKey,
		Key:       secret,
	})
	if err != nil {
		return nil, err
	}

	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}

	symKey, ok := t.filters.SymKey(filter.FilterID)
	if !ok {
		return nil, errors.New("no sym key found for filter")
	}

	encoded, err := t.encode(newMessage.Payload, symKey, nil)
	if err != nil {
		return nil, err
	}

	return t.api.Send(ctx, filter.PubsubTopic, filter.ContentTopic.ContentTopic(), encoded, newMessage.Ephemeral, newMessage.Priority)
}

func (t *Transport) SendPrivateWithPartitioned(ctx context.Context, newMessage *wakutypes.NewMessage, publicKey *ecdsa.PublicKey) ([]byte, error) {
	filter, err := t.filters.LoadPartitioned(publicKey, t.privateKey, false)
	if err != nil {
		return nil, err
	}

	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}

	encoded, err := t.encode(newMessage.Payload, nil, publicKey)
	if err != nil {
		return nil, err
	}

	return t.api.Send(ctx, filter.PubsubTopic, filter.ContentTopic.ContentTopic(), encoded, newMessage.Ephemeral, newMessage.Priority)
}

func (t *Transport) SendPrivateOnPersonalTopic(ctx context.Context, newMessage *wakutypes.NewMessage, publicKey *ecdsa.PublicKey) ([]byte, error) {
	filter, err := t.filters.LoadPersonal(publicKey, t.privateKey, false)
	if err != nil {
		return nil, err
	}

	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}

	encoded, err := t.encode(newMessage.Payload, nil, publicKey)
	if err != nil {
		return nil, err
	}

	return t.api.Send(ctx, filter.PubsubTopic, filter.ContentTopic.ContentTopic(), encoded, newMessage.Ephemeral, newMessage.Priority)
}

func (t *Transport) PersonalTopicFilter() *Filter {
	return t.filters.PersonalTopicFilter()
}

func (t *Transport) LoadKeyFilters(key *ecdsa.PrivateKey) (*Filter, error) {
	filter, err := t.filters.LoadEphemeral(&key.PublicKey, key, true)
	if err != nil {
		return nil, err
	}
	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}
	return filter, nil
}

func (t *Transport) SendCommunityMessage(ctx context.Context, newMessage *wakutypes.NewMessage, publicKey *ecdsa.PublicKey) ([]byte, error) {
	// We load the filter to make sure we can post on it
	filter, err := t.filters.LoadPublic(PubkeyToHex(publicKey)[2:], newMessage.PubsubTopic)
	if err != nil {
		return nil, err
	}

	if err := t.subs.Acquire(filter); err != nil {
		return nil, err
	}

	encoded, err := t.encode(newMessage.Payload, nil, publicKey)
	if err != nil {
		return nil, err
	}

	return t.api.Send(ctx, filter.PubsubTopic, filter.ContentTopic.ContentTopic(), encoded, newMessage.Ephemeral, newMessage.Priority)
}

func (t *Transport) cleanFilters() error {
	if t.cleanFiltersFn != nil {
		return t.cleanFiltersFn()
	}
	if t.filters == nil {
		return nil
	}
	removed, err := t.filters.RemoveNoListenFilters()
	if err != nil {
		return err
	}
	t.subs.Release(removed...)
	return nil
}

// encode produces the WakuMessage version=1 payload for the given plaintext.
// Exactly one of symKey or recipient must be non-nil. The message is always
// signed with the local identity key.
func (t *Transport) encode(payload []byte, symKey []byte, recipient *ecdsa.PublicKey) ([]byte, error) {
	return rfc26.Encode(payload, symKey, recipient, t.privateKey)
}

// Track records sent envelopes for delivery monitoring. It is the
// single-identifier convenience wrapper around TrackMany.
func (t *Transport) Track(identifier []byte, hashes [][]byte, newMessages []*wakutypes.NewMessage) {
	t.TrackMany([][]byte{identifier}, hashes, newMessages)
}

func (t *Transport) TrackMany(identifiers [][]byte, hashes [][]byte, newMessages []*wakutypes.NewMessage) {
	if t.envelopesMonitor == nil {
		return
	}

	envelopeHashes := make([]cryptotypes.Hash, len(hashes))
	for i, hash := range hashes {
		envelopeHashes[i] = cryptotypes.BytesToHash(hash)
	}

	err := t.envelopesMonitor.Add(identifiers, envelopeHashes, newMessages)
	if err != nil {
		t.logger.Error("failed to track messages", zap.Error(err))
	}
}

// TrackWithSDSAlias tracks an application message for publish confirmation and
// associates its SDS ID solely for SDS retrieval hints and delivery callbacks.
func (t *Transport) TrackWithSDSAlias(applicationMessageID, sdsMessageID []byte, hashes [][]byte, newMessages []*wakutypes.NewMessage) {
	if t.envelopesMonitor == nil {
		return
	}
	t.Track(applicationMessageID, hashes, newMessages)
	t.envelopesMonitor.AddSDSAlias(applicationMessageID, sdsMessageID)
}

// TakeApplicationMessageIDForSDS resolves and consumes an outgoing SDS ID's
// application message ID after its delivery confirmation.
func (t *Transport) TakeApplicationMessageIDForSDS(sdsMessageID []byte) ([]byte, bool) {
	if t.envelopesMonitor == nil {
		return nil, false
	}
	return t.envelopesMonitor.TakeApplicationMessageIDForSDS(sdsMessageID)
}

// TrackedEnvelopeHashes returns all tracked envelope hashes for a given message
// identifier. A single message maps to multiple envelopes when it is split by
// the segmentation layer. The returned hashes are hex-encoded (0x-prefixed).
func (t *Transport) TrackedEnvelopeHashes(identifier []byte) ([]string, error) {
	if t.envelopesMonitor == nil {
		return nil, errors.New("envelopes monitor not initialized")
	}

	key := cryptotypes.HexBytes(identifier).String()

	t.envelopesMonitor.mu.Lock()
	defer t.envelopesMonitor.mu.Unlock()

	hashes, ok := t.envelopesMonitor.messageEnvelopeHashes[key]
	if !ok || len(hashes) == 0 {
		return nil, errors.New("no tracked envelope hash found")
	}

	result := make([]string, len(hashes))
	for i, hash := range hashes {
		result[i] = hash.String()
	}

	return result, nil
}

func (t *Transport) MaxMessageSize() uint32 {
	return t.waku.MaxMessageSize()
}

func (t *Transport) Stop() error {
	close(t.quit)
	if t.routed != nil {
		t.routed.Stop()
	}

	if t.envelopesMonitor != nil {
		t.envelopesMonitor.Stop()
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	err := t.ResetFilters(ctx)
	if err != nil {
		return err
	}

	return nil
}

// cleanFiltersLoop cleans up the topic we create for the only purpose
// of sending messages.
// Whenever we send a message we also need to listen to that particular topic
// but in case of asymettric topics, we are not interested in listening to them.
// We therefore periodically clean them up so we don't receive unnecessary data.

func (t *Transport) cleanFiltersLoop() {
	go func() {
		defer panics.LogOnPanic()
		sub := t.Subscribe()
		defer sub.Unsubscribe()
		pt := pausable.NewPausableTicker(pausable.PausableTickerConfig{
			Interval: cleanFiltersLoopInterval,
			OnTick: func() {
				err := t.cleanFilters()
				if err != nil {
					t.logger.Error("failed to clean up topics", zap.Error(err))
				}
			},
		}, sub.C())
		pt.Run(t.quit)
	}()
}

func (t *Transport) PeerCount() int {
	return len(t.waku.Peers())
}

// ConnectionState returns the waku node's current three-state connection status.
func (t *Transport) ConnectionState() wakutypes.ConnectionState {
	return t.waku.ConnectionState()
}

// OnHistoryReconcileNeeded returns the waku node's history-reconcile signal
// (#7568): fired periodically while connectivity is not reliable and once when
// it recovers. Without a waku node (offline transport) it returns a nil
// channel, which blocks forever — i.e. never signals.
func (t *Transport) OnHistoryReconcileNeeded() <-chan wakutypes.HistoryReconcileWindow {
	if t.waku == nil {
		return nil
	}
	return t.waku.OnHistoryReconcileNeeded()
}

func (t *Transport) Peers() wakutypes.PeerStats {
	return t.waku.Peers()
}

// TrafficReport returns the backend's traffic counters, or an empty report
// when it does not count traffic.
func (t *Transport) TrafficReport() wakutypes.TrafficReport {
	if r, ok := t.waku.(wakutypes.TrafficReporter); ok {
		return r.TrafficReport()
	}
	return wakutypes.TrafficReport{}
}

func (t *Transport) ResetTrafficStats() {
	if r, ok := t.waku.(wakutypes.TrafficReporter); ok {
		r.ResetTrafficStats()
	}
}

// ConfirmMessagesProcessed marks the messages as processed in the cache so
// they won't be passed to the next layer anymore
func (t *Transport) ConfirmMessagesProcessed(ids []string, timestamp uint64) error {
	t.logger.Debug("confirming message processed", zap.Any("ids", ids), zap.Any("timestamp", timestamp))
	return t.cache.Add(ids, timestamp)
}

func (t *Transport) ConfirmRejectedMessagesProcessed(ids []string, timestamp uint64) error {
	t.logger.Debug("confirming rejected message processed", zap.Any("ids", ids), zap.Any("timestamp", timestamp))
	return t.cache.AddRejected(ids, timestamp)
}

func (t *Transport) AlreadyProcessed(ids []string) (map[string]bool, error) {
	return t.cache.Hits(ids)
}

func (t *Transport) DependencyHits(ids []string) (map[string]bool, error) {
	return t.cache.DependencyHits(ids)
}

// CleanMessagesProcessed clears the messages that are older than timestamp
func (t *Transport) CleanMessagesProcessed(timestamp uint64) error {
	return t.cache.Clean(timestamp)
}

func (t *Transport) SetEnvelopeEventsHandler(handler EnvelopeEventsHandler) error {
	if t.envelopesMonitor == nil {
		return errors.New("Current transport has no envelopes monitor")
	}
	t.envelopesMonitor.handler = handler
	return nil
}

func (t *Transport) ClearProcessedMessageIDsCache() error {
	t.logger.Debug("clearing processed messages cache")
	return t.cache.Clear()
}

func PubkeyToHex(key *ecdsa.PublicKey) string {
	return cryptotypes.EncodeHex(crypto.FromECDSAPub(key))
}

func (t *Transport) ConnectionChanged(state connection.State) {
	if h, ok := t.waku.(wakutypes.ConnectionChangeHandler); ok {
		h.ConnectionChanged(state)
	}
}

func (t *Transport) ConfirmMessageDelivered(messageID string) {
	confirmer, ok := t.waku.(wakutypes.DeliveryConfirmer)
	if !ok || t.envelopesMonitor == nil {
		return
	}
	hashes, ok := t.envelopesMonitor.messageEnvelopeHashes[messageID]
	if !ok {
		return
	}
	commHashes := make([]common.Hash, len(hashes))
	for i, h := range hashes {
		commHashes[i] = common.BytesToHash(h[:])
	}
	confirmer.ConfirmMessageDelivered(commHashes)
}

// SubscribeFilterMatched returns a channel notified (non-blocking, coalescing) whenever
// an incoming envelope matches at least one installed filter. Callers must call
// UnsubscribeFilterMatched with the returned channel when done.
func (t *Transport) SubscribeFilterMatched() chan struct{} {
	return t.matchedPublisher.Subscribe(1)
}

func (t *Transport) UnsubscribeFilterMatched(ch chan struct{}) {
	if ch == nil {
		return
	}
	t.matchedPublisher.Unsubscribe(ch)
}

// Query retrieves historic messages for a single batch, selecting the store node
// internally (no peer argument). See waku.StoreClient.
func (t *Transport) Query(
	ctx context.Context,
	batch wakutypes.MailserverBatch,
	pageLimit uint64,
	shouldProcessNextPage func(int) (bool, uint64),
	processEnvelopes bool,
) error {
	return t.waku.StoreQuery(ctx, batch, pageLimit, shouldProcessNextPage, processEnvelopes)
}

func (t *Transport) markRouted(hash []byte) {
	if t.routed == nil || len(hash) != common.HashLength {
		return
	}
	t.routed.Set(common.BytesToHash(hash), struct{}{}, ttlcache.DefaultTTL)
}

// EnvelopesSeen reports which of the hex-encoded envelope hashes were recently
// decoded for one of our filters and handed on for processing, even if that
// processing failed. Envelopes received before a matching filter existed are
// not reported, so they can still be fetched. Invalid hashes are not reported.
func (t *Transport) EnvelopesSeen(messageHashes []string) map[string]bool {
	seen := make(map[string]bool)
	if t.routed == nil {
		return seen
	}
	for _, messageHash := range messageHashes {
		decoded, err := hexutil.Decode(messageHash)
		if err != nil || len(decoded) != common.HashLength {
			continue
		}
		if t.routed.Has(common.BytesToHash(decoded)) {
			seen[messageHash] = true
		}
	}
	return seen
}

func (t *Transport) FetchMessagesByHashes(ctx context.Context, messageHashes []string) error {
	if len(messageHashes) == 0 {
		return nil
	}

	type hashFetcher interface {
		FetchMessagesByHashes(ctx context.Context, messageHashes []string) error
	}

	fetcher, ok := t.waku.(hashFetcher)
	if !ok {
		return errors.New("waku backend does not support hash-based message fetch")
	}

	return fetcher.FetchMessagesByHashes(ctx, messageHashes)
}

func (t *Transport) SetStorenodeConfigProvider(c history.StorenodeConfigProvider) {
	type storenodeConfigProviderSetter interface {
		SetStorenodeConfigProvider(history.StorenodeConfigProvider)
	}

	if setter, ok := t.waku.(storenodeConfigProviderSetter); ok {
		setter.SetStorenodeConfigProvider(c)
	}
}
