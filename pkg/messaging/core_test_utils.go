package messaging

import (
	"context"
	"crypto/ecdsa"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/event"

	"github.com/status-im/status-go/pkg/messaging/layers/transport"
	"github.com/status-im/status-go/pkg/messaging/waku/types"
)

// testBackend is the messaging backend a TestMessagingEnvironment shares
// between its cores, of the DefaultBackend kind.
type testBackend interface {
	types.Waku
	transport.MessagingAPI
	// SkipPublishToTopic makes sends fail while value is true.
	SkipPublishToTopic(value bool)
}

type TestMessagingEnvironment struct {
	// To enable communication between multiple messaging core instances in tests,
	// share a single Waku instance across them.
	waku *testWakuWrapper
}

func newTestBackend() (testBackend, error) {
	switch DefaultBackend {
	case BackendLogosDelivery:
		return newLogosDeliveryTestBackend()
	default:
		return newGoWakuTestBackend()
	}
}

func NewTestMessagingEnvironment() (*TestMessagingEnvironment, error) {
	backend, err := newTestBackend()
	if err != nil {
		return nil, err
	}
	waku := &testWakuWrapper{testBackend: backend}

	return &TestMessagingEnvironment{
		waku: waku,
	}, nil
}

func (f *TestMessagingEnvironment) Setup(t *testing.T) error {
	err := f.waku.testBackend.Start()
	if err != nil {
		return err
	}

	t.Cleanup(func() {
		err = f.waku.testBackend.Stop()
		if err != nil {
			t.Error(err)
		}
	})

	return nil
}

func (f *TestMessagingEnvironment) NewTestCore(params CoreParams, options ...Options) (*Core, error) {
	return newCore(f.waku, params, newConfig(options...))
}

func (f *TestMessagingEnvironment) SubscribePostEvents() chan *PostMessageSubscription {
	return f.waku.SubscribePostEvents()
}

// SetProcessMailserverBatchHook installs a hook that intercepts every store
// (mailserver) batch request issued through this environment. Passing nil
// restores the default behavior of forwarding to the underlying waku.
func (f *TestMessagingEnvironment) SetProcessMailserverBatchHook(hook func(ctx context.Context, batch types.MailserverBatch, pageLimit uint64, shouldProcessNextPage func(int) (bool, uint64), processEnvelopes bool) error) {
	f.waku.processMailserverBatchHook = hook
}

func (f *TestMessagingEnvironment) SetConnectionState(state types.ConnectionState) {
	f.waku.connectionStateMu.Lock()
	defer f.waku.connectionStateMu.Unlock()
	f.waku.connectionStateOverride = &state
}

// ReportConnectionState sets the state and notifies the cores, as the node does
// when it gains or loses its peers.
func (f *TestMessagingEnvironment) ReportConnectionState(state types.ConnectionState) {
	f.SetConnectionState(state)
	f.waku.connectionStateMu.RLock()
	defer f.waku.connectionStateMu.RUnlock()
	for _, sub := range f.waku.connStatusSubscriptions {
		sub.Send(types.ConnStatus{IsOnline: state.IsOnline(), State: state})
	}
}

func (f *TestMessagingEnvironment) SimulateOffline() func() {
	f.waku.SkipPublishToTopic(true)
	return func() {
		f.waku.SkipPublishToTopic(false)
	}
}

// ReportSendsAsFailed reports every send as failed, though recipients still get
// it. It applies to the cores created afterwards.
func (f *TestMessagingEnvironment) ReportSendsAsFailed() {
	f.waku.reportSendsAsFailed = true
}

// Wraps the backend to provide ability to subscribe to post events. It embeds
// testBackend (not just types.Waku) so that the messaging API methods that live
// on the backend — Send / Subscribe / Unsubscribe / envelope events, i.e.
// transport.MessagingAPI — are promoted too.
type testWakuWrapper struct {
	testBackend
	postSubscriptions       []chan *PostMessageSubscription
	connectionStateMu       sync.RWMutex
	connectionStateOverride *types.ConnectionState
	connStatusSubscriptions []*types.ConnStatusSubscription
	reportSendsAsFailed     bool

	// processMailserverBatchHook, when set, intercepts every store (mailserver)
	// batch request instead of forwarding it to the underlying waku. Used by
	// tests to observe store queries without a real store node.
	processMailserverBatchHook func(ctx context.Context, batch types.MailserverBatch, pageLimit uint64, shouldProcessNextPage func(int) (bool, uint64), processEnvelopes bool) error
}

func (tw *testWakuWrapper) ConnectionState() types.ConnectionState {
	tw.connectionStateMu.RLock()
	defer tw.connectionStateMu.RUnlock()
	if tw.connectionStateOverride != nil {
		return *tw.connectionStateOverride
	}
	return tw.testBackend.ConnectionState()
}

func (tw *testWakuWrapper) SubscribeToConnStatusChanges() (*types.ConnStatusSubscription, error) {
	sub, err := tw.testBackend.SubscribeToConnStatusChanges()
	if err != nil {
		return nil, err
	}
	tw.connectionStateMu.Lock()
	defer tw.connectionStateMu.Unlock()
	tw.connStatusSubscriptions = append(tw.connStatusSubscriptions, sub)
	return sub, nil
}

// Send overrides the backend's Send to fan out post events to any subscribers
// registered via SubscribePostEvents. Msg is nil because Send takes raw bytes,
// not a NewMessage; the only consumer (MessagesOrderController) reads ID.
func (tw *testWakuWrapper) Send(ctx context.Context, pubsubTopic, contentTopic string, payload []byte, ephemeral bool, priority *int) ([]byte, error) {
	id, err := tw.testBackend.Send(ctx, pubsubTopic, contentTopic, payload, ephemeral, priority)
	if err != nil {
		return nil, err
	}
	for _, s := range tw.postSubscriptions {
		select {
		case s <- &PostMessageSubscription{ID: id}:
		default:
			// subscription channel full
		}
	}
	return id, nil
}

func (tw *testWakuWrapper) SubscribeEnvelopeEvents(events chan<- types.EnvelopeEvent) types.Subscription {
	if !tw.reportSendsAsFailed {
		return tw.testBackend.SubscribeEnvelopeEvents(events)
	}
	source := make(chan types.EnvelopeEvent, 100)
	sub := tw.testBackend.SubscribeEnvelopeEvents(source)
	return event.NewSubscription(func(quit <-chan struct{}) error {
		defer sub.Unsubscribe()
		for {
			select {
			case ev := <-source:
				if ev.Event == types.EventEnvelopeSent {
					ev.Event = types.EventEnvelopeExpired
				}
				select {
				case events <- ev:
				case <-quit:
					return nil
				}
			case err := <-sub.Err():
				return err
			case <-quit:
				return nil
			}
		}
	})
}

func (tw *testWakuWrapper) StoreQuery(
	ctx context.Context,
	batch types.MailserverBatch,
	pageLimit uint64,
	shouldProcessNextPage func(int) (bool, uint64),
	processEnvelopes bool,
) error {
	if tw.processMailserverBatchHook != nil {
		return tw.processMailserverBatchHook(ctx, batch, pageLimit, shouldProcessNextPage, processEnvelopes)
	}
	return tw.testBackend.StoreQuery(ctx, batch, pageLimit, shouldProcessNextPage, processEnvelopes)
}

func (tw *testWakuWrapper) SubscribePostEvents() chan *PostMessageSubscription {
	subscription := make(chan *PostMessageSubscription, 100)
	tw.postSubscriptions = append(tw.postSubscriptions, subscription)
	return subscription
}

func (tw *testWakuWrapper) Start() error {
	// No-op, as one waku instance is shared across multiple cores in tests
	// and it must be started only once.
	return nil
}

func (tw *testWakuWrapper) Stop() error {
	// No-op, as one waku instance is shared across multiple cores in tests
	// and it must be stopped only once.
	return nil
}

type PostMessageSubscription struct {
	ID  []byte
	Msg *types.NewMessage
}

type testTimeSource struct {
}

func (ts *testTimeSource) Now() time.Time {
	return time.Now()
}

type TestUtils struct {
	API *API
}

func (t TestUtils) GetAllHRKeysCount(groupID []byte) (int, error) {
	keys, err := t.API.core.stack.Encryption.GetAllHRKeys(groupID)
	if err != nil {
		return 0, err
	}
	if keys == nil {
		return 0, nil
	}
	return len(keys.Keys), nil
}

func (t TestUtils) GetKeysForGroupCount(groupID []byte) (int, error) {
	keys, err := t.API.core.stack.Encryption.GetKeysForGroup(groupID)
	if err != nil {
		return 0, err
	}
	return len(keys), nil
}

func (t TestUtils) ProcessPublicBundle(myIdentityKey *ecdsa.PrivateKey, theirAPI *API, theirIdentityKey *ecdsa.PrivateKey) error {
	theirBundle, err := theirAPI.core.stack.Encryption.GetBundle(theirIdentityKey)
	if err != nil {
		return err
	}

	_, err = t.API.core.stack.Encryption.ProcessPublicBundle(myIdentityKey, theirBundle)
	return err
}
