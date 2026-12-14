package delivery

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"google.golang.org/protobuf/proto"

	"github.com/logos-messaging/logos-delivery-go-bindings/pkg/messaging"
	wakupb "github.com/waku-org/go-waku/waku/v2/protocol/pb"
	storepb "github.com/waku-org/go-waku/waku/v2/protocol/store/pb"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/pkg/messaging/layers/transport"
	"github.com/status-im/status-go/pkg/messaging/waku"
	"github.com/status-im/status-go/pkg/messaging/waku/types"
)

func TestSubscriptionsBeforeStartAreKept(t *testing.T) {
	a := newAdapter(nil, nil, zap.NewNop())
	ctx := context.Background()
	topics := []types.TopicType{{1, 2, 3, 4}, {5, 6, 7, 8}}

	require.NoError(t, a.Subscribe(ctx, "", topics))
	require.NoError(t, a.Unsubscribe(ctx, "", topics[1:]))
	require.Equal(t, map[string]struct{}{topics[0].ContentTopic(): {}}, a.topics)
}

var (
	_ transport.MessagingAPI     = (*Adapter)(nil)
	_ transport.ContentTopicOnly = (*Adapter)(nil)
)

const testHash = "0x0102030405060708091011121314151617181920212223242526272829303132"

func subscribeEvents(t *testing.T, a *Adapter) <-chan types.EnvelopeEvent {
	events := make(chan types.EnvelopeEvent, 4)
	sub := a.SubscribeEnvelopeEvents(events)
	t.Cleanup(sub.Unsubscribe)
	return events
}

func nextEvent(t *testing.T, ch <-chan types.EnvelopeEvent) types.EnvelopeEvent {
	select {
	case ev := <-ch:
		return ev
	case <-time.After(time.Second):
		t.Fatal("no envelope event")
		return types.EnvelopeEvent{}
	}
}

func TestSendOutcomesBecomeEnvelopeEvents(t *testing.T) {
	a := newAdapter(nil, nil, zap.NewNop())
	events := subscribeEvents(t, a)

	a.handleEvent(messaging.MessageSentEvent{MessageHash: testHash})
	a.handleEvent(messaging.MessagePropagatedEvent{MessageHash: testHash})
	ev := nextEvent(t, events)
	require.Equal(t, types.EventEnvelopeSent, ev.Event)
	require.Equal(t, cryptotypes.BytesToHash(decodeHash(testHash)), ev.Hash)

	a.handleEvent(messaging.MessageErrorEvent{MessageHash: testHash, Err: "retry window elapsed"})
	ev = nextEvent(t, events)
	require.Equal(t, types.EventEnvelopeExpired, ev.Event)
	require.Equal(t, cryptotypes.BytesToHash(decodeHash(testHash)), ev.Hash)
}

func TestReceivedMessageIsReportedWithoutPubsubTopic(t *testing.T) {
	a := newAdapter(nil, nil, zap.NewNop())
	events := subscribeEvents(t, a)
	topic := types.BytesToTopic([]byte{1, 2, 3, 4})

	a.handleEvent(messaging.MessageReceivedEvent{
		MessageHash: testHash,
		Message:     messaging.Message{ContentTopic: topic.ContentTopic(), Payload: []byte("hi"), Timestamp: 7},
	})

	ev := nextEvent(t, events)
	require.Equal(t, types.EventEnvelopeAvailable, ev.Event)
	msg := ev.Data.(*types.ReceivedMessage)
	require.Equal(t, []byte("hi"), msg.Payload)
	require.Equal(t, decodeHash(testHash), msg.Hash)
	require.Empty(t, msg.PubsubTopic)
	require.Empty(t, events)
}

func TestConnectionStatusIsTracked(t *testing.T) {
	a := newAdapter(nil, nil, zap.NewNop())
	sub, err := a.SubscribeToConnStatusChanges()
	require.NoError(t, err)

	go a.handleEvent(messaging.ConnectionStatusEvent{Status: messaging.PartiallyConnected})

	select {
	case status := <-sub.C:
		require.Equal(t, types.ConnectionStatePartiallyConnected, status.State)
		require.True(t, status.IsOnline)
	case <-time.After(time.Second):
		t.Fatal("no connection status")
	}
	require.Eventually(t, func() bool {
		return a.ConnectionState() == types.ConnectionStatePartiallyConnected
	}, time.Second, time.Millisecond)
}

func TestConnectionStatusDoesNotBlockOnFullSubscriber(t *testing.T) {
	a := newAdapter(nil, nil, zap.NewNop())
	sub, err := a.SubscribeToConnStatusChanges()
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer panics.LogOnPanic()
		defer close(done)
		for i := 0; i <= cap(sub.C); i++ {
			a.handleEvent(messaging.ConnectionStatusEvent{Status: messaging.PartiallyConnected})
		}
		a.handleEvent(messaging.ConnectionStatusEvent{Status: messaging.Connected})
		sub.Unsubscribe()
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("connection status blocked on a full subscriber")
	}

	var last types.ConnStatus
	for status := range sub.C {
		last = status
	}
	require.Equal(t, types.ConnectionStateConnected, last.State)
}

// fakeStoreRequestor serves pages in order, each with a cursor to the next.
type fakeStoreRequestor struct {
	mu       sync.Mutex
	pages    [][]*storepb.WakuMessageKeyValue
	requests []*storepb.StoreQueryRequest
}

func (f *fakeStoreRequestor) Query(_ context.Context, _ peer.AddrInfo, request *storepb.StoreQueryRequest) ([]*storepb.WakuMessageKeyValue, []byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, proto.Clone(request).(*storepb.StoreQueryRequest))
	page := len(f.requests) - 1
	if page >= len(f.pages) {
		return nil, nil, nil
	}
	var cursor []byte
	if page+1 < len(f.pages) {
		cursor = []byte{byte(page + 1)}
	}
	return f.pages[page], cursor, nil
}

func storedMessage(hash byte, payload string) *storepb.WakuMessageKeyValue {
	return &storepb.WakuMessageKeyValue{
		MessageHash: []byte{hash},
		PubsubTopic: proto.String("/waku/2/rs/16/32"),
		Message:     &wakupb.WakuMessage{ContentTopic: "/waku/1/0x01020304/rfc26", Payload: []byte(payload), Timestamp: proto.Int64(7)},
	}
}

func TestFetchMessagesByHashesFollowsCursorsAndReportsMessages(t *testing.T) {
	requestor := &fakeStoreRequestor{pages: [][]*storepb.WakuMessageKeyValue{{storedMessage(1, "a")}, {storedMessage(2, "b")}}}
	a := newAdapter(nil, requestor, zap.NewNop())
	a.storeClient.SetStorenodes([]peer.AddrInfo{{ID: "16Uiu2HAmStore"}})
	events := subscribeEvents(t, a)

	hashes := []string{common.BytesToHash([]byte{1}).Hex(), common.BytesToHash([]byte{2}).Hex()}
	require.NoError(t, a.FetchMessagesByHashes(context.Background(), append(hashes, "0x01", "not-hex")))

	for _, want := range []string{"a", "b"} {
		ev := nextEvent(t, events)
		require.Equal(t, types.EventEnvelopeAvailable, ev.Event)
		msg := ev.Data.(*types.ReceivedMessage)
		require.Equal(t, []byte(want), msg.Payload)
		require.Equal(t, "/waku/2/rs/16/32", msg.PubsubTopic)
	}
	require.Len(t, requestor.requests, 2)
	require.Equal(t, [][]byte{common.BytesToHash([]byte{1}).Bytes(), common.BytesToHash([]byte{2}).Bytes()}, requestor.requests[0].MessageHashes)
	require.Nil(t, requestor.requests[0].PaginationCursor)
	require.Equal(t, []byte{1}, requestor.requests[1].PaginationCursor)
}

func TestStoreQueryPageCallbackCanCallTheAdapterWhileStopWaits(t *testing.T) {
	requestor := &fakeStoreRequestor{pages: [][]*storepb.WakuMessageKeyValue{{storedMessage(1, "a")}}}
	a := newAdapter(nil, requestor, zap.NewNop())
	a.storeClient.SetStorenodes([]peer.AddrInfo{{ID: "16Uiu2HAmStore"}})
	topics := []types.TopicType{{1, 2, 3, 4}}
	batch := types.MailserverBatch{From: time.Now().Add(-time.Hour), To: time.Now(), PubsubTopic: "/waku/2/rs/16/32", Topics: topics}

	done := make(chan error, 1)
	go func() {
		done <- a.StoreQuery(context.Background(), batch, 10, func(int) (bool, uint64) {
			go func() {
				a.calls.Lock()
				defer a.calls.Unlock()
			}()
			time.Sleep(50 * time.Millisecond)
			require.NoError(t, a.Subscribe(context.Background(), "", topics))
			return false, 0
		}, false)
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the page callback deadlocked on the native-call lock")
	}
}

func TestStoreQueryWithoutStorenodesFails(t *testing.T) {
	a := newAdapter(nil, &fakeStoreRequestor{}, zap.NewNop())
	err := a.StoreQuery(context.Background(), types.MailserverBatch{}, 10, nil, false)
	require.ErrorIs(t, err, waku.ErrNoStorenodesReachable)
}

func TestHistoryReconcilerSeesEveryConnectionTransition(t *testing.T) {
	a := newAdapter(nil, nil, zap.NewNop())
	a.handleEvent(messaging.ConnectionStatusEvent{Status: messaging.Connected})
	<-a.connStates
	a.wg.Add(1)
	go a.historyReconcileLoop()
	t.Cleanup(func() {
		close(a.quit)
		a.wg.Wait()
	})

	a.handleEvent(messaging.ConnectionStatusEvent{Status: messaging.PartiallyConnected})
	a.handleEvent(messaging.ConnectionStatusEvent{Status: messaging.Connected})

	select {
	case window := <-a.OnHistoryReconcileNeeded():
		require.False(t, window.To.Before(window.From))
	case <-time.After(time.Second):
		t.Fatal("no history reconcile window")
	}
}
