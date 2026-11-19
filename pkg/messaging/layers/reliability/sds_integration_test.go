package reliability

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mvdsnode "github.com/status-im/mvds/node"
	mvdsmigrations "github.com/status-im/mvds/persistenceutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/waku-org/sds-go-bindings/sds"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/protobuf/encoding/protowire"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/panics"
)

func TestSDSManagerStartsExpirySweepWithoutTick(t *testing.T) {
	const channelID = "expiry-sweep"
	db := newSDSStateTestDB(t)
	store := NewSQLitePersistence(db)
	sender := newTestReliability(t)
	t.Cleanup(sender.Close)
	wire, _, err := sender.WrapPayloadForSDS([]byte("unacknowledged"), channelID)
	require.NoError(t, err)

	// Build the native ChannelMeta fixture with an outgoing entry that already
	// exhausted the default retry budget. The first sweep can expire it immediately.
	entry := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), wire)
	entry = protowire.AppendVarint(protowire.AppendTag(entry, 2, protowire.VarintType), uint64(time.Now().Add(-2*time.Minute).UnixMilli()))
	entry = protowire.AppendVarint(protowire.AppendTag(entry, 3, protowire.VarintType), 5)
	emptyMeta := protowire.AppendVarint(protowire.AppendTag(nil, 1, protowire.VarintType), 1)
	emptyMeta = protowire.AppendVarint(protowire.AppendTag(emptyMeta, 2, protowire.VarintType), 1)
	meta := protowire.AppendBytes(protowire.AppendTag(bytes.Clone(emptyMeta), 3, protowire.BytesType), entry)
	require.NoError(t, store.SaveChannelMeta(channelID, meta))

	core, logs := observer.New(zap.DebugLevel)
	var confirmed atomic.Int32
	manager, err := newSdsReliabilityManager(
		func(logger *zap.Logger, persistence sds.PersistenceCallbacks) (*sds.ReliabilityManager, error) {
			rm, err := sds.NewReliabilityManager(logger, persistence)
			require.NoError(t, err)
			// Load the channel before the immediate startup sweep runs.
			if err := rm.EnsureChannel(channelID); err != nil {
				_ = rm.Cleanup()
				return nil, err
			}
			return rm, nil
		},
		zap.New(core), store,
		func(sds.MessageID, string) { confirmed.Add(1) }, nil, nil,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, manager.Cleanup()) })

	require.EventuallyWithT(t, func(c *assert.CollectT) {
		require.Len(c, logs.FilterMessage("unacknowledged sds message expired").All(), 1)
		state, err := store.LoadChannel(channelID)
		require.NoError(c, err)
		require.Equal(c, emptyMeta, state.Meta)
	}, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, confirmed.Load())
}

func TestWrapPayloadForSDSIntegrationRoundTrip(t *testing.T) {
	r := newTestReliability(t)

	payload := []byte("community-sds-integration-payload")
	channelID := "community123general"

	wrapped, _, err := r.WrapPayloadForSDS(payload, channelID)
	require.NoError(t, err)
	require.NotEmpty(t, wrapped)
	require.False(t, bytes.Equal(payload, wrapped), "SDS wrap should change the payload bytes")

	unwrapped, err := r.UnwrapPayloadFromSDS(wrapped)
	require.NoError(t, err)
	require.Equal(t, payload, unwrapped)
}

func TestWrapPayloadForSDSIntegrationDistinctPerChannel(t *testing.T) {
	r := newTestReliability(t)

	payload := []byte("same-payload")
	channelA := "community-a-general"
	channelB := "community-b-general"

	wrappedA, _, err := r.WrapPayloadForSDS(payload, channelA)
	require.NoError(t, err)
	wrappedB, _, err := r.WrapPayloadForSDS(payload, channelB)
	require.NoError(t, err)

	require.NotEqual(t, wrappedA, wrappedB, "SDS wrap should be channel-specific")
}

func TestSDSTickEnsuresChannels(t *testing.T) {
	r := newTestReliability(t)
	t.Cleanup(r.Close)

	const channelID = "sync-channel"
	require.NoError(t, r.EnsureSDSChannel(channelID))
	events, err := r.TickSDS()
	require.NoError(t, err)
	for _, event := range events {
		require.Equal(t, channelID, event.ChannelID)
	}
}

type testSDSAuthorizerFunc func(sds.AuthorizationMessage) (bool, error)

func (f testSDSAuthorizerFunc) Authorize(message sds.AuthorizationMessage) (bool, error) {
	return f(message)
}

func TestSDSAuthorizerSurvivesManagerRestart(t *testing.T) {
	r := newTestReliability(t)
	t.Cleanup(r.Close)
	wrapped, _, err := r.WrapPayloadForSDS([]byte("payload"), "channel")
	require.NoError(t, err)
	var context []byte
	require.NoError(t, r.SetSDSAuthorizer(testSDSAuthorizerFunc(func(message sds.AuthorizationMessage) (bool, error) {
		context = message.AuthorizationContext
		return false, nil
	})))
	for _, restart := range []bool{false, true} {
		if restart {
			r.Close()
			require.NoError(t, r.Start(noopDispatch))
		}
		payload, _, _, _, err := r.UnwrapPayloadFromSDSWithContext(wrapped, []byte("sender"))
		require.ErrorIs(t, err, sds.ErrMessageRejected)
		require.Nil(t, payload)
		require.Equal(t, []byte("sender"), context)
	}
	require.NoError(t, r.SetSDSAuthorizer(nil))
	payload, err := r.UnwrapPayloadFromSDS(wrapped)
	require.NoError(t, err)
	require.Equal(t, []byte("payload"), payload)
}

func TestSDSAuthorizationRejectsBeforeReliabilityEvents(t *testing.T) {
	receiver := newTestReliability(t)
	t.Cleanup(receiver.Close)
	peer := newTestReliability(t)
	t.Cleanup(peer.Close)
	pending, _, err := receiver.WrapPayloadForSDS([]byte("pending"), "channel")
	require.NoError(t, err)
	_, err = peer.UnwrapPayloadFromSDS(pending)
	require.NoError(t, err)
	_, _, err = peer.WrapPayloadForSDS([]byte("missing dependency"), "channel")
	require.NoError(t, err)
	wrapped, _, err := peer.WrapPayloadForSDS([]byte("unauthorized"), "channel")
	require.NoError(t, err)

	events := make(chan string, 8)
	receiver.SetMissingDependenciesHandler(func(string, []MissingDependency, string) error {
		events <- "missing dependencies"
		return nil
	})
	receiver.SetMessageSentHandler(func(string) { events <- "message sent" })
	require.NoError(t, receiver.SetSDSAuthorizer(testSDSAuthorizerFunc(func(sds.AuthorizationMessage) (bool, error) {
		return false, nil
	})))
	_, err = receiver.UnwrapPayloadFromSDS(wrapped)
	require.ErrorIs(t, err, sds.ErrMessageRejected)
	select {
	case event := <-events:
		t.Fatalf("rejected SDS metadata emitted %s", event)
	case <-time.After(100 * time.Millisecond):
	}

	// Prove the same envelope would otherwise trigger dependency recovery.
	require.NoError(t, receiver.SetSDSAuthorizer(nil))
	_, err = receiver.UnwrapPayloadFromSDS(wrapped)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		select {
		case event := <-events:
			return event == "missing dependencies"
		default:
			return false
		}
	}, time.Second, time.Millisecond)
}

func TestSDSChannelRetrievalHintProvider(t *testing.T) {
	r := newTestReliability(t)
	t.Cleanup(r.Close)

	const (
		messageID = "message-id"
		channelID = "sync-hints"
	)
	want := []byte("retrieval-hint")
	var gotMessageID, gotChannelID string
	r.SetChannelRetrievalHintProvider(func(id, channel string) []byte {
		gotMessageID = id
		gotChannelID = channel
		return want
	})

	require.Equal(t, want, r.provideRetrievalHint(sds.MessageID(messageID), channelID))
	require.Equal(t, messageID, gotMessageID)
	require.Equal(t, channelID, gotChannelID)
}

type historyCountingPersistence struct {
	sds.PersistenceCallbacks
	updateCount int
}

func (p *historyCountingPersistence) UpdateHistory(channelID string, update sds.HistoryUpdate) error {
	p.updateCount++
	return p.PersistenceCallbacks.UpdateHistory(channelID, update)
}

type recoveryTestPersistence struct {
	sds.PersistenceCallbacks
	dropErr       error
	dropCount     atomic.Int32
	alwaysCorrupt bool
	failAfterDrop bool
}

func (p *recoveryTestPersistence) LoadChannel(channelID string) (sds.ChannelData, error) {
	if p.failAfterDrop && p.dropCount.Load() != 0 {
		return sds.ChannelData{}, errors.New("injected reload failure")
	}
	if p.alwaysCorrupt {
		return sds.ChannelData{Meta: []byte{0xff}}, nil
	}
	return p.PersistenceCallbacks.LoadChannel(channelID)
}

func (p *recoveryTestPersistence) DropChannel(channelID string) error {
	p.dropCount.Add(1)
	if p.dropErr != nil {
		return p.dropErr
	}
	if p.alwaysCorrupt {
		return nil
	}
	return p.PersistenceCallbacks.DropChannel(channelID)
}

func TestSDSCorruptStateRecovery(t *testing.T) {
	for _, failure := range []string{"metadata", "history"} {
		for _, operation := range []string{"unwrap", "wrap"} {
			t.Run(failure+"/"+operation, func(t *testing.T) {
				db := newSDSStateTestDB(t)
				require.NoError(t, mvdsmigrations.Migrate(db))
				persistence := &recoveryTestPersistence{PersistenceCallbacks: NewSQLitePersistence(db)}
				require.NoError(t, persistence.SaveChannelMeta("other", []byte("unchanged")))
				switch failure {
				case "metadata":
					require.NoError(t, persistence.SaveChannelMeta("channel", []byte{0xff}))
				case "history":
					require.NoError(t, persistence.UpdateHistory("channel", sds.HistoryUpdate{
						Append: []sds.HistoryMessage{{MessageID: "corrupt", Data: []byte{0xff}}},
					}))
				}
				sender := newTestReliability(t)
				t.Cleanup(sender.Close)
				wrapped, _, err := sender.WrapPayloadForSDS([]byte("payload"), "channel")
				require.NoError(t, err)
				key, err := crypto.GenerateKey()
				require.NoError(t, err)
				receiver, err := NewReliability(
					mvdsnode.NewSQLitePersistence(db), key,
					func(string, []MissingDependency, string) error { return nil },
					zap.NewNop(), persistence,
				)
				require.NoError(t, err)
				t.Cleanup(receiver.Close)

				if operation == "unwrap" {
					payload, err := receiver.UnwrapPayloadFromSDS(wrapped)
					require.NoError(t, err)
					require.Equal(t, []byte("payload"), payload)
				} else {
					_, _, err := receiver.WrapPayloadForSDS([]byte("outgoing"), "channel")
					require.NoError(t, err)
				}
				require.EqualValues(t, 1, persistence.dropCount.Load())
				other, err := persistence.LoadChannel("other")
				require.NoError(t, err)
				require.Equal(t, []byte("unchanged"), other.Meta)
				channel, err := persistence.LoadChannel("channel")
				require.NoError(t, err)
				for _, message := range channel.MessageHistory {
					require.NotEqual(t, []byte{0xff}, message)
				}
				require.NotEqual(t, []byte{0xff}, channel.Meta)
			})
		}
	}
}

func TestSDSConcurrentCorruptStateRecovery(t *testing.T) {
	db := newSDSStateTestDB(t)
	require.NoError(t, mvdsmigrations.Migrate(db))
	persistence := &recoveryTestPersistence{PersistenceCallbacks: NewSQLitePersistence(db)}
	require.NoError(t, persistence.SaveChannelMeta("channel", []byte{0xff}))
	key, err := crypto.GenerateKey()
	require.NoError(t, err)
	receiver, err := NewReliability(
		mvdsnode.NewSQLitePersistence(db), key,
		func(string, []MissingDependency, string) error { return nil },
		zap.NewNop(), persistence,
	)
	require.NoError(t, err)
	t.Cleanup(receiver.Close)

	sender := newTestReliability(t)
	t.Cleanup(sender.Close)
	wrapped, _, err := sender.WrapPayloadForSDS([]byte("incoming"), "channel")
	require.NoError(t, err)

	const workers = 8
	start := make(chan struct{})
	results := make(chan error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			defer panics.LogOnPanic()
			<-start
			if i%2 == 0 {
				_, err := receiver.UnwrapPayloadFromSDS(wrapped)
				results <- err
				return
			}
			_, _, err := receiver.WrapPayloadForSDS([]byte(fmt.Sprintf("payload-%d", i)), "channel")
			results <- err
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)
	require.Len(t, results, workers)
	for err := range results {
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, persistence.dropCount.Load())
}

func TestSDSPersistenceRecoveryFailuresRemainRetryable(t *testing.T) {
	for _, failure := range []string{"read", "drop", "reload", "reload-read", "unsupported-version"} {
		t.Run(failure, func(t *testing.T) {
			db := newSDSStateTestDB(t)
			require.NoError(t, mvdsmigrations.Migrate(db))
			persistence := &recoveryTestPersistence{PersistenceCallbacks: NewSQLitePersistence(db)}
			switch failure {
			case "read":
				_, err := db.Exec("ALTER TABLE sds_channel_metadata RENAME TO unavailable_metadata")
				require.NoError(t, err)
			case "drop":
				require.NoError(t, persistence.SaveChannelMeta("channel", []byte{0xff}))
				persistence.dropErr = errors.New("injected drop failure")
			case "reload":
				persistence.alwaysCorrupt = true
			case "reload-read":
				require.NoError(t, persistence.SaveChannelMeta("channel", []byte{0xff}))
				persistence.failAfterDrop = true
			case "unsupported-version":
				require.NoError(t, persistence.SaveChannelMeta("channel", []byte{0x08, 0xe7, 0x07, 0x10, 0x00}))
			}
			sender := newTestReliability(t)
			t.Cleanup(sender.Close)
			wrapped, _, err := sender.WrapPayloadForSDS([]byte("payload"), "channel")
			require.NoError(t, err)
			key, err := crypto.GenerateKey()
			require.NoError(t, err)
			receiver, err := NewReliability(
				mvdsnode.NewSQLitePersistence(db), key,
				func(string, []MissingDependency, string) error { return nil },
				zap.NewNop(), persistence,
			)
			require.NoError(t, err)
			t.Cleanup(receiver.Close)

			legacy := []byte("legacy payload")
			payload, err := receiver.UnwrapPayloadFromSDS(legacy)
			require.NoError(t, err)
			require.Equal(t, legacy, payload)

			payload, err = receiver.UnwrapPayloadFromSDS(wrapped)
			require.Error(t, err)
			require.Nil(t, payload, "a failed SDS envelope must not become an application payload")

			if failure == "read" || failure == "unsupported-version" {
				require.Zero(t, persistence.dropCount.Load())
			} else {
				require.EqualValues(t, 1, persistence.dropCount.Load())
			}
			if failure == "drop" || failure == "unsupported-version" {
				data, err := persistence.PersistenceCallbacks.LoadChannel("channel")
				require.NoError(t, err)
				require.NotEmpty(t, data.Meta)
			}
			if failure == "read" {
				_, err := db.Exec("ALTER TABLE unavailable_metadata RENAME TO sds_channel_metadata")
				require.NoError(t, err)
			}
			persistence.dropErr = nil
			persistence.alwaysCorrupt = false
			persistence.failAfterDrop = false
			if failure == "drop" || failure == "unsupported-version" {
				require.NoError(t, persistence.DropChannel("channel"))
			}
			payload, err = receiver.UnwrapPayloadFromSDS(wrapped)
			require.NoError(t, err)
			require.Equal(t, []byte("payload"), payload)
		})
	}
}

func TestSDSDuplicateIsNotReaddedAfterManagerRestart(t *testing.T) {
	db := newSDSStateTestDB(t)
	require.NoError(t, mvdsmigrations.Migrate(db))

	sender := newTestReliability(t)
	t.Cleanup(sender.Close)

	const channelID = "community-persistent-channel"
	payload := []byte("message received before restart")
	wrapped, _, err := sender.WrapPayloadForSDS(payload, channelID)
	require.NoError(t, err)

	persistence := &historyCountingPersistence{
		PersistenceCallbacks: NewSQLitePersistence(db),
	}

	newReceiver := func() *Reliability {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		receiver, err := NewReliability(
			mvdsnode.NewSQLitePersistence(db),
			key,
			func(string, []MissingDependency, string) error { return nil },
			zap.NewNop(),
			persistence,
		)
		require.NoError(t, err)
		return receiver
	}

	firstReceiver := newReceiver()
	unwrapped, err := firstReceiver.UnwrapPayloadFromSDS(wrapped)
	require.NoError(t, err)
	require.Equal(t, payload, unwrapped)
	require.Equal(t, 1, persistence.updateCount)
	firstReceiver.Close()

	restartedReceiver := newReceiver()
	t.Cleanup(restartedReceiver.Close)
	unwrapped, err = restartedReceiver.UnwrapPayloadFromSDS(wrapped)
	require.NoError(t, err)
	require.Equal(t, payload, unwrapped)
	require.Equal(t, 1, persistence.updateCount, "the persisted message must take SDS's duplicate path")

	channel, err := persistence.LoadChannel(channelID)
	require.NoError(t, err)
	require.Len(t, channel.MessageHistory, 1)
}

func TestSDSRestoresCausalHistoryAndFIFOAfterManagerRestart(t *testing.T) {
	const (
		channelID   = "history-order"
		historySize = 500 // Default nim-sds message history capacity.
		recoveredID = sds.MessageID("late-recovery")
	)
	db := newSDSStateTestDB(t)
	persistence := NewSQLitePersistence(db)
	newManager := func(storage sds.PersistenceCallbacks) *sds.ReliabilityManager {
		t.Helper()
		manager, err := sds.NewReliabilityManager(zap.NewNop(), storage)
		require.NoError(t, err)
		return manager
	}
	wrap := func(manager *sds.ReliabilityManager, id sds.MessageID) []byte {
		t.Helper()
		wrapped, err := manager.WrapOutgoingMessage([]byte("payload"), id, channelID)
		require.NoError(t, err)
		return wrapped
	}
	sender := newManager(nil)
	t.Cleanup(func() { require.NoError(t, sender.Cleanup()) })
	recoveredSender := newManager(nil)
	t.Cleanup(func() { require.NoError(t, recoveredSender.Cleanup()) })
	recovered := wrap(recoveredSender, recoveredID)
	func() {
		receiver := newManager(persistence)
		defer func() { require.NoError(t, receiver.Cleanup()) }()
		for i := 0; i < historySize-1; i++ {
			id := sds.MessageID(fmt.Sprintf("ordered-%03d", i))
			_, err := receiver.UnwrapReceivedMessage(wrap(sender, id))
			require.NoError(t, err)
		}
		_, err := receiver.UnwrapReceivedMessage(recovered)
		require.NoError(t, err)
	}()

	restarted := newManager(persistence)
	t.Cleanup(func() { require.NoError(t, restarted.Cleanup()) })
	probe := wrap(restarted, "probe")

	observer := newManager(nil)
	t.Cleanup(func() { require.NoError(t, observer.Cleanup()) })
	observed, err := observer.UnwrapReceivedMessage(probe)
	require.NoError(t, err)
	require.NotNil(t, observed.MissingDeps)
	require.Condition(t, func() bool {
		for _, dependency := range *observed.MissingDeps {
			if dependency.MessageID == recoveredID {
				return true
			}
		}
		return false
	}, "the late recovery should be advertised in recent causal history")

	var firstRemaining string
	require.NoError(t, db.QueryRow(`SELECT message_id FROM sds_channel_history
		WHERE channel_id = ? ORDER BY insertion_seq LIMIT 1`, channelID).Scan(&firstRemaining))
	require.Equal(t, "ordered-001", firstRemaining)
}
