package reliability

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/golang/protobuf/proto"
	mvdsnode "github.com/status-im/mvds/node"
	mvdsmigrations "github.com/status-im/mvds/persistenceutil"
	mvdsstate "github.com/status-im/mvds/state"
	"github.com/stretchr/testify/require"
	"github.com/waku-org/sds-go-bindings/sds"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability/datasync"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability/protobuf"
)

func noopDispatch(*ecdsa.PublicKey, []byte, [][]byte) error { return nil }

func TestPeriodicSyncLifecycle(t *testing.T) {
	r := newTestReliability(t)
	t.Cleanup(r.Close)
	require.NoError(t, r.Start(noopDispatch))
	active := r.PeriodicSyncContext()
	require.NotNil(t, active)
	require.NoError(t, r.Start(noopDispatch))
	require.Same(t, active, r.PeriodicSyncContext())
	require.NoError(t, r.SetPaused(true))
	require.ErrorIs(t, active.Err(), context.Canceled)
	require.Nil(t, r.PeriodicSyncContext())
	require.NoError(t, r.SetPaused(false))
	active = r.PeriodicSyncContext()
	require.NotNil(t, active)
	r.Close()
	require.ErrorIs(t, active.Err(), context.Canceled)
	require.Nil(t, r.PeriodicSyncContext())
	require.NoError(t, r.Start(noopDispatch))
	require.NotNil(t, r.PeriodicSyncContext())
	active = r.PeriodicSyncContext()
	r.Close()
	require.ErrorIs(t, active.Err(), context.Canceled)
}

func newTestPersistence(t *testing.T) mvdsnode.Persistence {
	t.Helper()
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer(nil))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, mvdsmigrations.Migrate(db))
	return mvdsnode.NewSQLitePersistence(db)
}

func newTestReliability(t *testing.T) *Reliability {
	t.Helper()
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	r, err := NewReliability(newTestPersistence(t), key, func(string, []MissingDependency, string) error { return nil }, zap.NewNop())
	require.NoError(t, err)
	return r
}

func TestHandleMissingDependenciesDecodesAllHashes(t *testing.T) {
	r := newTestReliability(t)

	var captured []MissingDependency
	r.SetMissingDependenciesHandler(func(_ string, missingDeps []MissingDependency, _ string) error {
		captured = append(captured, missingDeps...)
		return nil
	})

	depOneHint, err := proto.Marshal(&protobuf.RetrievalHint{
		EnvelopeHashes: [][]byte{[]byte("0x01"), []byte("0x02")},
	})
	require.NoError(t, err)
	depTwoHint, err := proto.Marshal(&protobuf.RetrievalHint{
		EnvelopeHashes: [][]byte{[]byte("0x03")},
	})
	require.NoError(t, err)

	r.handleMissingDependencies(
		sds.MessageID("message-id"),
		[]sds.HistoryEntry{
			{MessageID: sds.MessageID("dep-1"), RetrievalHint: depOneHint},
			{MessageID: sds.MessageID("dep-2"), RetrievalHint: depTwoHint},
		},
		"channel-id",
	)

	require.Equal(t, []MissingDependency{
		{MessageID: "dep-1", EnvelopeHashes: []string{"0x01", "0x02"}},
		{MessageID: "dep-2", EnvelopeHashes: []string{"0x03"}},
	}, captured)
}

func TestHandleSDSMessageSentForwardsMessageID(t *testing.T) {
	r := newTestReliability(t)

	var received string
	r.SetMessageSentHandler(func(messageID string) {
		received = messageID
	})

	r.handleSDSMessageSent(sds.MessageID("0x1234"), "community-chat")
	require.Equal(t, "0x1234", received)
}

func TestSDSExpiryDoesNotConfirmDelivery(t *testing.T) {
	r := newTestReliability(t)
	t.Cleanup(r.Close)

	var confirmed []string
	r.SetMessageSentHandler(func(messageID string) {
		confirmed = append(confirmed, messageID)
	})

	r.sdsManager.OnEvent(`{"eventType":"message_expired","messageId":"0x1234","channelId":"community-chat"}`)
	require.Empty(t, confirmed)

	r.sdsManager.OnEvent(`{"eventType":"message_sent","messageId":"0x1234","channelId":"community-chat"}`)
	require.Equal(t, []string{"0x1234"}, confirmed)
}

func TestHandleMissingDependenciesPreservesIDWithoutValidHint(t *testing.T) {
	r := newTestReliability(t)

	var captured []MissingDependency
	r.SetMissingDependenciesHandler(func(_ string, deps []MissingDependency, _ string) error {
		captured = deps
		return nil
	})

	r.handleMissingDependencies(
		sds.MessageID("message-id"),
		[]sds.HistoryEntry{
			{MessageID: sds.MessageID("dep-1"), RetrievalHint: []byte{0xff, 0xff, 0xff, 0xff}},
		},
		"channel-id",
	)

	require.Equal(t, []MissingDependency{{MessageID: "dep-1"}}, captured)
}

func TestHandleMissingDependenciesRejectsPartialHints(t *testing.T) {
	r := newTestReliability(t)
	t.Cleanup(r.Close)
	valid, err := proto.Marshal(&protobuf.RetrievalHint{EnvelopeHashes: [][]byte{[]byte("hash")}})
	require.NoError(t, err)
	withEmpty, err := proto.Marshal(&protobuf.RetrievalHint{EnvelopeHashes: [][]byte{[]byte("hash"), nil}})
	require.NoError(t, err)
	var captured []MissingDependency
	r.SetMissingDependenciesHandler(func(_ string, deps []MissingDependency, _ string) error {
		captured = deps
		return nil
	})
	r.handleMissingDependencies("waiting", []sds.HistoryEntry{
		{MessageID: "truncated", RetrievalHint: append(valid, 0xff)},
		{MessageID: "empty-hash", RetrievalHint: withEmpty},
		{MessageID: "no-hint"},
	}, "channel")
	require.Equal(t, []MissingDependency{
		{MessageID: "truncated"}, {MessageID: "empty-hash"}, {MessageID: "no-hint"},
	}, captured)
}

func TestNewReliabilityRequiresMissingDepsHandler(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	r, err := NewReliability(newTestPersistence(t), key, nil, zap.NewNop(), nil)
	require.Error(t, err)
	require.Nil(t, r)
}

func TestMarkDependenciesMetAfterClose(t *testing.T) {
	r := newTestReliability(t)
	r.Close()
	require.ErrorIs(t, r.MarkDependenciesMet([]string{"dependency"}, "channel"), ErrSDSManagerUnavailable)
}

func TestNewReliabilityFailsWhenSDSManagerInitFails(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)

	r, err := newReliabilityWithSDSFactory(
		newTestPersistence(t),
		key,
		func(string, []MissingDependency, string) error { return nil },
		zap.NewNop(),
		nil,
		func(*zap.Logger, sds.PersistenceCallbacks) (*sds.ReliabilityManager, error) {
			return nil, errors.New("boom")
		},
	)
	require.Error(t, err)
	require.Nil(t, r)
	require.ErrorContains(t, err, "failed to create ReliabilityManager")
}

func TestReliabilityStartFailsWhenSDSRebuildFails(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))
	r.Close()
	require.Nil(t, r.sdsManager)

	r.sdsManagerFactory = func(*zap.Logger, sds.PersistenceCallbacks) (*sds.ReliabilityManager, error) {
		return nil, errors.New("boom")
	}

	err := r.Start(noopDispatch)
	require.Error(t, err)
	require.ErrorContains(t, err, "failed to create ReliabilityManager")
	require.False(t, r.Started())
}

func TestReliabilityPauseResume(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)

	require.True(t, r.Started())
	require.Less(t, r.currentTick(), time.Second, "running node should tick frequently")

	// Pause: the mvds node is recreated with the long (pausedDuration) interval
	// so its outbound loop idles. The node stays started.
	require.NoError(t, r.SetPaused(true))
	require.True(t, r.Started())
	require.Equal(t, pausedDuration, r.currentTick())

	// Idempotent: a second SetPaused(true) does not recreate the node again.
	require.NoError(t, r.SetPaused(true))
	require.Equal(t, pausedDuration, r.currentTick())

	// Resume: recreated with the normal interval.
	require.NoError(t, r.SetPaused(false))
	require.True(t, r.Started())
	require.Less(t, r.currentTick(), time.Second)

	r.Close()
	require.False(t, r.Started())
}

func TestReliabilitySetPausedBeforeStart(t *testing.T) {
	r := newTestReliability(t)

	// Before Start: SetPaused only records the state; there is no node yet.
	require.NoError(t, r.SetPaused(true))
	require.False(t, r.Started())

	// Start while paused → the node is built with the paused interval.
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)
	require.True(t, r.Started())
	require.Equal(t, pausedDuration, r.currentTick())

	// Resume.
	require.NoError(t, r.SetPaused(false))
	require.Less(t, r.currentTick(), time.Second)
}

// Going offline must not discard SDS state: its bloom filter and causal
// history are what detect messages missed while offline. Pausing must not
// either, since the app is merely backgrounded.
func TestReliabilityOfflineAndPauseKeepSDS(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)

	payload := []byte("hello")
	wrapped, _, err := r.WrapPayloadForSDS(payload, "channel-1")
	require.NoError(t, err)
	require.NotEqual(t, payload, wrapped)

	require.NoError(t, r.SetPaused(true))
	require.NotNil(t, r.sdsManager, "pausing must keep SDS alive")
	require.NoError(t, r.SetPaused(false))

	// Offline → online.
	require.NoError(t, r.SetOnline(false))
	require.NotNil(t, r.sdsManager, "going offline must keep SDS alive")
	require.NoError(t, r.SetOnline(true))

	unwrapped, err := r.UnwrapPayloadFromSDS(wrapped)
	require.NoError(t, err)
	require.Equal(t, payload, unwrapped)
}

// Close releases the SDS manager, so a later Start must rebuild it rather than
// leaving every incoming wrapped message undecodable.
func TestReliabilityCloseStartRestoresSDS(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)

	r.Close()
	require.Nil(t, r.sdsManager)

	// With no manager, unwrapping must report a failure rather than silently
	// returning the still-wrapped payload.
	_, err := r.UnwrapPayloadFromSDS([]byte("wrapped"))
	require.ErrorIs(t, err, ErrSDSManagerUnavailable)

	require.NoError(t, r.Start(noopDispatch))
	require.NotNil(t, r.sdsManager)

	payload := []byte("hello")
	wrapped, _, err := r.WrapPayloadForSDS(payload, "channel-1")
	require.NoError(t, err)

	unwrapped, err := r.UnwrapPayloadFromSDS(wrapped)
	require.NoError(t, err)
	require.Equal(t, payload, unwrapped)
}

// A payload that was never SDS-wrapped is passed through untouched: wrapping is
// not mandatory, so this must not be reported as an error. Erroring here would
// drop every unwrapped message instead of just delivering it as-is.
func TestUnwrapPayloadFromSDSPassesThroughUnwrappedPayload(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)

	payloads := map[string][]byte{
		"text":   []byte("not an sds frame"),
		"binary": {0x0a, 0x2a, 0x08, 0x01, 0x12, 0xff, 0x00, 0xde, 0xad, 0xbe, 0xef},
		"empty":  {},
	}

	for name, payload := range payloads {
		t.Run(name, func(t *testing.T) {
			unwrapped, err := r.UnwrapPayloadFromSDS(payload)
			require.NoError(t, err)
			require.Equal(t, payload, unwrapped)
		})
	}
}

// failingEpochStore makes mvdsnode.NewPersistentNode fail (it reads the epoch
// during construction).
type failingEpochStore struct{}

func (failingEpochStore) Get(mvdsstate.PeerID) (int64, error) {
	return 0, errors.New("epoch read failed")
}
func (failingEpochStore) Set(mvdsstate.PeerID, int64) error { return nil }

// epochFailsOnNthBuild wraps a real Persistence but hands out a failing
// EpochStore on the n-th call (1-indexed) — used to make the recreate inside
// SetPaused fail while the initial Start succeeds.
type epochFailsOnNthBuild struct {
	mvdsnode.Persistence
	n     int
	calls int
}

func (p *epochFailsOnNthBuild) EpochStore() mvdsnode.EpochPersistence {
	p.calls++
	if p.calls == p.n {
		return failingEpochStore{}
	}
	return p.Persistence.EpochStore()
}

func TestReliabilityBuildNodeFailureLeavesNoZombie(t *testing.T) {
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	// Fail the 2nd NewPersistentNode (the recreate in SetPaused); the 1st (Start)
	// succeeds.
	persistence := &epochFailsOnNthBuild{Persistence: newTestPersistence(t), n: 2}
	r, err := NewReliability(persistence, key, func(string, []MissingDependency, string) error { return nil }, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(r.Close)

	require.NoError(t, r.Start(noopDispatch))
	require.True(t, r.Started())

	// The recreate fails: SetPaused must report the error and must NOT leave the
	// reliability instance pointing at the stopped old node.
	err = r.SetPaused(true)
	require.Error(t, err)
	require.False(t, r.Started(), "a failed rebuild must not leave a zombie node")

	// A subsequent Start (e.g. on a connection change) recovers — the 3rd
	// NewPersistentNode succeeds.
	require.NoError(t, r.Start(noopDispatch))
	require.True(t, r.Started())
}

// Nothing calls Start again after startup, so the next state change has to
// bring back a node whose rebuild failed.
func TestReliabilityFailedRebuildRecoversOnNextChange(t *testing.T) {
	for name, tc := range map[string]struct {
		fail, recover func(*Reliability) error
		tick          time.Duration
	}{
		"failed going offline": {
			fail:    func(r *Reliability) error { return r.SetOnline(false) },
			recover: func(r *Reliability) error { return r.SetOnline(true) },
			tick:    datasync.DatasyncTicker,
		},
		"failed pausing": {
			fail:    func(r *Reliability) error { return r.SetPaused(true) },
			recover: func(r *Reliability) error { return r.SetOnline(false) },
			tick:    0,
		},
	} {
		t.Run(name, func(t *testing.T) {
			key, err := crypto.GenerateKey()
			require.NoError(t, err)
			persistence := &epochFailsOnNthBuild{Persistence: newTestPersistence(t), n: 2}
			r, err := NewReliability(persistence, key, func(string, []MissingDependency, string) error { return nil }, zap.NewNop())
			require.NoError(t, err)
			t.Cleanup(r.Close)
			require.NoError(t, r.Start(noopDispatch))

			require.Error(t, tc.fail(r))
			require.False(t, r.Started())

			require.NoError(t, tc.recover(r))
			require.True(t, r.Started())
			require.Equal(t, tc.tick, r.currentTick())
		})
	}
}

func TestReliabilityStateChangesDoNotStartStoppedNode(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.SetOnline(false))
	require.False(t, r.Started(), "not started yet")
	require.NoError(t, r.Start(noopDispatch))

	r.Close()
	require.NoError(t, r.SetOnline(true))
	require.NoError(t, r.SetPaused(true))
	require.False(t, r.Started(), "closed")
}

// TestReliabilityConcurrent stresses the lifecycle ops against concurrent
// readers (Started / currentTick); run the package with -race to exercise the
// lifecycle locking around concurrent state checks.
func TestReliabilityConcurrent(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 20; i++ {
			_ = r.SetPaused(i%2 == 0)
		}
	}()
	for i := 0; i < 300; i++ {
		_ = r.Started()
		_ = r.currentTick()
	}
	<-done
	require.True(t, r.Started())
}

func TestReliabilityCloseWaitsForInFlightSDSOps(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))

	lockHeld := make(chan struct{})
	releaseLock := make(chan struct{})
	go func() {
		r.sdsOpsMu.Lock()
		close(lockHeld)
		<-releaseLock
		r.sdsOpsMu.Unlock()
	}()

	<-lockHeld

	closed := make(chan struct{})
	go func() {
		r.Close()
		close(closed)
	}()

	select {
	case <-closed:
		t.Fatal("Close returned while SDS operation lock was still held")
	case <-time.After(50 * time.Millisecond):
		// expected: Close is blocked waiting for in-flight SDS operation
	}

	close(releaseLock)

	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not return after in-flight SDS operation completed")
	}

	require.Nil(t, r.sdsManager)
}

func recordingDispatch(dispatched chan<- [][]byte) MessageDispatcher {
	return func(_ *ecdsa.PublicKey, _ []byte, messages [][]byte) error {
		dispatched <- messages
		return nil
	}
}

// A message sent while offline must be queued, not lost, and go out once the
// connection is back.
func TestReliabilityOfflineQueuesUntilOnline(t *testing.T) {
	r := newTestReliability(t)
	dispatched := make(chan [][]byte, 8)
	require.NoError(t, r.Start(recordingDispatch(dispatched)))
	t.Cleanup(r.Close)

	require.NoError(t, r.SetOnline(false))

	peer, err := crypto.GenerateKey()
	require.NoError(t, err)
	_, err = r.WrapAndQueueMessageForDispatch(&peer.PublicKey, []byte("hello"))
	require.NoError(t, err)

	select {
	case <-dispatched:
		t.Fatal("dispatched while offline")
	case <-time.After(5 * datasync.DatasyncTicker):
	}

	require.NoError(t, r.SetOnline(true))

	select {
	case messages := <-dispatched:
		require.Equal(t, [][]byte{[]byte("hello")}, messages)
	case <-time.After(5 * time.Second):
		t.Fatal("not dispatched after coming back online")
	}
}

// Connectivity and pausing are independent: a reconnect while backgrounded
// must keep the paused interval, and resuming while offline must not start
// the outbound loop.
func TestReliabilityPausedSurvivesReconnect(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)

	require.NoError(t, r.SetPaused(true))
	require.NoError(t, r.SetOnline(false))
	require.NoError(t, r.SetOnline(true))
	require.Equal(t, pausedDuration, r.currentTick())
	require.Nil(t, r.PeriodicSyncContext())

	require.NoError(t, r.SetOnline(false))
	require.NoError(t, r.SetPaused(false))
	require.Zero(t, r.currentTick(), "resuming while offline must not start the outbound loop")
	require.Nil(t, r.PeriodicSyncContext())

	require.NoError(t, r.SetOnline(true))
	require.Equal(t, datasync.DatasyncTicker, r.currentTick())
	require.NotNil(t, r.PeriodicSyncContext())
}

// A message whose first send went out just before the connection dropped
// waits ~72s for its first retry. Coming back online brings that retry
// forward instead.
func TestReliabilityReconnectRetriesFirstAttemptPromptly(t *testing.T) {
	r := newTestReliability(t)
	dispatched := make(chan [][]byte, 8)
	require.NoError(t, r.Start(recordingDispatch(dispatched)))
	t.Cleanup(r.Close)

	peer, err := crypto.GenerateKey()
	require.NoError(t, err)
	_, err = r.WrapAndQueueMessageForDispatch(&peer.PublicKey, []byte("hello"))
	require.NoError(t, err)

	select {
	case <-dispatched:
	case <-time.After(5 * time.Second):
		t.Fatal("first send did not happen")
	}

	require.NoError(t, r.SetOnline(false))
	require.NoError(t, r.SetOnline(true))

	select {
	case messages := <-dispatched:
		require.Equal(t, [][]byte{[]byte("hello")}, messages)
	case <-time.After(10 * time.Second):
		t.Fatal("first retry was not brought forward on reconnect")
	}
}

// A message sent offline must not wait for the paused interval when the
// connection comes back in the background. The interval is only lifted for the
// catch-up window, and an unacknowledged message then gets an early retry
// instead of one ~240 paused intervals away.
func TestReliabilityPausedReconnectSendsHeldMessages(t *testing.T) {
	r := newTestReliability(t)
	r.catchUpWindow = 2 * time.Second
	dispatched := make(chan [][]byte, 8)
	require.NoError(t, r.Start(recordingDispatch(dispatched)))
	t.Cleanup(r.Close)

	require.NoError(t, r.SetOnline(false))
	queueTestMessage(t, r)
	require.NoError(t, r.SetPaused(true))
	require.NoError(t, r.SetOnline(true))
	require.Nil(t, r.PeriodicSyncContext(), "catching up must not resume periodic sync")

	select {
	case messages := <-dispatched:
		require.Equal(t, [][]byte{[]byte("hello")}, messages)
	case <-time.After(5 * time.Second):
		t.Fatal("not dispatched after reconnecting in the background")
	}

	require.Eventually(t, func() bool { return r.currentTick() == pausedDuration }, 5*time.Second, 20*time.Millisecond)
	states, err := r.mvdsPersistence.StateStore().All(math.MaxInt64)
	require.NoError(t, err)
	require.Len(t, states, 1)
	require.EqualValues(t, 1, states[0].SendCount)
	require.Equal(t, r.datasync.Load().CurrentEpoch()+1, states[0].SendEpoch)
}

// Resuming ends the catch-up without rebuilding the node, which already runs at
// the normal interval. The ended window must not stop the loop later, and
// periodic sync must be back.
func TestReliabilityResumeDuringCatchUp(t *testing.T) {
	r := newTestReliability(t)
	r.catchUpWindow = 500 * time.Millisecond
	dispatched := make(chan [][]byte, 8)
	require.NoError(t, r.Start(recordingDispatch(dispatched)))
	t.Cleanup(r.Close)

	require.NoError(t, r.SetPaused(true))
	require.NoError(t, r.SetOnline(false))
	queueTestMessage(t, r)
	require.NoError(t, r.SetOnline(true))
	require.Equal(t, datasync.DatasyncTicker, r.currentTick())
	require.Nil(t, r.PeriodicSyncContext())

	require.NoError(t, r.SetPaused(false))
	require.NotNil(t, r.PeriodicSyncContext(), "resuming must restore periodic sync")
	select {
	case <-dispatched:
	case <-time.After(5 * time.Second):
		t.Fatal("the held message was not dispatched")
	}

	time.Sleep(2 * r.catchUpWindow)
	peer, err := crypto.GenerateKey()
	require.NoError(t, err)
	_, err = r.WrapAndQueueMessageForDispatch(&peer.PublicKey, []byte("after the window"))
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		select {
		case messages := <-dispatched:
			return string(messages[0]) == "after the window"
		default:
			return false
		}
	}, 5*time.Second, 20*time.Millisecond, "the outbound loop stopped after resuming")
}

func TestReliabilityOfflineDuringCatchUp(t *testing.T) {
	r := newTestReliability(t)
	r.catchUpWindow = 500 * time.Millisecond
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)

	require.NoError(t, r.SetPaused(true))
	require.NoError(t, r.SetOnline(false))
	queueTestMessage(t, r)
	require.NoError(t, r.SetOnline(true))
	require.Equal(t, datasync.DatasyncTicker, r.currentTick())

	require.NoError(t, r.SetOnline(false))
	require.Never(t, func() bool { return r.currentTick() != 0 }, 2*r.catchUpWindow, 20*time.Millisecond)
}

// A message held when the previous process ended must not wait for the paused
// interval either when messaging starts in the background.
func TestReliabilityPausedStartSendsHeldMessages(t *testing.T) {
	previous := newTestReliability(t)
	require.NoError(t, previous.Start(noopDispatch))
	require.NoError(t, previous.SetOnline(false))
	queueTestMessage(t, previous)
	previous.Close()

	r, err := NewReliability(previous.mvdsPersistence, previous.identity, func(string, []MissingDependency, string) error { return nil }, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(r.Close)
	dispatched := make(chan [][]byte, 8)
	require.NoError(t, r.SetPaused(true))
	require.NoError(t, r.Start(recordingDispatch(dispatched)))

	select {
	case messages := <-dispatched:
		require.Equal(t, [][]byte{[]byte("hello")}, messages)
	case <-time.After(5 * time.Second):
		t.Fatal("not dispatched after starting in the background")
	}
}

// The same for a message already sent once: its first retry is due only ~72s
// after that send, which is past the catch-up window.
func TestReliabilityPausedStartRetriesFirstAttempt(t *testing.T) {
	previous := newTestReliability(t)
	sent := make(chan [][]byte, 8)
	require.NoError(t, previous.Start(recordingDispatch(sent)))
	queueTestMessage(t, previous)
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		t.Fatal("first send did not happen")
	}
	previous.Close()

	r, err := NewReliability(previous.mvdsPersistence, previous.identity, func(string, []MissingDependency, string) error { return nil }, zap.NewNop())
	require.NoError(t, err)
	t.Cleanup(r.Close)
	dispatched := make(chan [][]byte, 8)
	require.NoError(t, r.SetPaused(true))
	require.NoError(t, r.Start(recordingDispatch(dispatched)))

	select {
	case messages := <-dispatched:
		require.Equal(t, [][]byte{[]byte("hello")}, messages)
	case <-time.After(defaultCatchUpWindow):
		t.Fatal("first retry was not brought forward when starting in the background")
	}
}

// RetryNow sends the queued copy again and restarts its backoff.
func TestReliabilityRetryNow(t *testing.T) {
	r := newTestReliability(t)
	dispatched := make(chan [][]byte, 8)
	require.NoError(t, r.Start(recordingDispatch(dispatched)))
	t.Cleanup(r.Close)

	peer, err := crypto.GenerateKey()
	require.NoError(t, err)
	id, err := r.WrapAndQueueMessageForDispatch(&peer.PublicKey, []byte("hello"))
	require.NoError(t, err)
	ids := map[mvdsstate.MessageID]struct{}{id: {}}

	for range 2 {
		select {
		case <-dispatched:
		case <-time.After(3 * time.Second):
			t.Fatal("not dispatched")
		}
		states, err := r.mvdsPersistence.StateStore().All(math.MaxInt64)
		require.NoError(t, err)
		require.Len(t, states, 1)
		require.EqualValues(t, 1, states[0].SendCount)

		queued, err := r.RetryNow(ids)
		require.NoError(t, err)
		require.Equal(t, ids, queued)
	}
	require.NotNil(t, r.PeriodicSyncContext())

	queued, err := r.RetryNow(map[mvdsstate.MessageID]struct{}{{1}: {}})
	require.NoError(t, err)
	require.Empty(t, queued)
}

func queueTestMessage(t *testing.T, r *Reliability) {
	t.Helper()
	peer, err := crypto.GenerateKey()
	require.NoError(t, err)
	_, err = r.WrapAndQueueMessageForDispatch(&peer.PublicKey, []byte("hello"))
	require.NoError(t, err)
}
