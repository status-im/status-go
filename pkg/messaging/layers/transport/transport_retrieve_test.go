package transport

import (
	"errors"
	"testing"
	"time"

	bindata "github.com/status-im/migrate/v4/source/go_bindata"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/messaging/layers/transport/migrations"
	"github.com/status-im/status-go/pkg/messaging/layers/transport/rfc26"
	"github.com/status-im/status-go/pkg/messaging/waku"
	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
)

// failingHitsCache fails the next Hits call, then delegates to the real cache.
// onFail runs inside the failing call, after the buffer was drained.
type failingHitsCache struct {
	ProcessedMessageIDsCachePersistence
	failNext bool
	onFail   func()
}

func (c *failingHitsCache) Hits(ids []string) (map[string]bool, error) {
	if c.failNext {
		c.failNext = false
		if c.onFail != nil {
			c.onFail()
		}
		return nil, errors.New("hits failed")
	}
	return c.ProcessedMessageIDsCachePersistence.Hits(ids)
}

type drainFixture struct {
	tr      *Transport
	cache   *failingHitsCache
	filter  *Filter
	receive func(hash []byte, payload []byte)
}

func newDrainFixture(t *testing.T) *drainFixture {
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{Names: migrations.AssetNames(), AssetFunc: migrations.Asset},
	}))
	require.NoError(t, err)

	logger := testutils.MustCreateTestLogger()
	t.Cleanup(func() { _ = logger.Sync() })

	wakuNode, err := waku.New(nil, &waku.DefaultConfig, logger, nil)
	require.NoError(t, err)

	identity, err := crypto.GenerateKey()
	require.NoError(t, err)

	cache := &failingHitsCache{ProcessedMessageIDsCachePersistence: NewSQLiteProcessedMessageIDsCachePersistence(db)}
	tr, err := NewTransport(wakuNode, identity, NewSQLiteKeysPersistence(db), cache, nil, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Stop() })

	filter, err := tr.JoinPublic("test-retrieve-failure")
	require.NoError(t, err)
	symKey, ok := tr.filters.SymKey(filter.FilterID)
	require.True(t, ok)

	receive := func(hash []byte, payload []byte) {
		encoded, err := rfc26.Encode(payload, symKey, nil, identity)
		require.NoError(t, err)
		tr.handleReceivedMessage(&wakutypes.ReceivedMessage{
			Hash:         hash,
			ContentTopic: filter.ContentTopic.ContentTopic(),
			PubsubTopic:  waku.DefaultShardPubsubTopic(),
			Payload:      encoded,
			Version:      1,
			Timestamp:    time.Now().UnixNano(),
		})
	}
	return &drainFixture{tr: tr, cache: cache, filter: filter, receive: receive}
}

func (f *drainFixture) payloads(t *testing.T) [][]byte {
	result, err := f.tr.RetrieveRawAll()
	require.NoError(t, err)
	var got [][]byte
	for _, m := range result[*f.filter] {
		got = append(got, m.Payload)
	}
	return got
}

func TestRetrieveRawAllKeepsBufferAndSchedulesRetryWhenDrainFails(t *testing.T) {
	f := newDrainFixture(t)
	payload := []byte("must survive a failed drain")
	f.receive([]byte{0xde, 0xad}, payload)

	matched := f.tr.SubscribeFilterMatched()
	defer f.tr.UnsubscribeFilterMatched(matched)

	f.cache.failNext = true
	_, err := f.tr.RetrieveRawAll()
	require.Error(t, err)

	select {
	case <-matched:
	default:
		require.Fail(t, "a failed drain must schedule another drain")
	}
	require.Equal(t, [][]byte{payload}, f.payloads(t))
}

func TestRetrieveRawAllKeepsMessagesArrivedDuringFailedDrain(t *testing.T) {
	f := newDrainFixture(t)
	payload := []byte("must survive a failed drain")
	arrived := []byte("arrived during the failed drain")
	f.receive([]byte{0xde, 0xad}, payload)

	f.cache.failNext = true
	f.cache.onFail = func() { f.receive([]byte{0xbe, 0xef}, arrived) }
	_, err := f.tr.RetrieveRawAll()
	require.Error(t, err)

	require.ElementsMatch(t, [][]byte{payload, arrived}, f.payloads(t))
}
