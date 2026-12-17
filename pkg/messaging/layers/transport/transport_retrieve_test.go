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

func TestRetrieveRawAllKeepsBufferWhenDrainFails(t *testing.T) {
	db, err := testutils.SetupTestMemorySQLDB(testutils.NewTestDBInitializer([]*bindata.AssetSource{
		{Names: migrations.AssetNames(), AssetFunc: migrations.Asset},
	}))
	require.NoError(t, err)

	logger := testutils.MustCreateTestLogger()
	defer func() { _ = logger.Sync() }()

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

	payload := []byte("must survive a failed drain")
	arrived := []byte("arrived during the failed drain")
	receive([]byte{0xde, 0xad}, payload)

	matched := tr.SubscribeFilterMatched()
	defer tr.UnsubscribeFilterMatched(matched)

	cache.failNext = true
	cache.onFail = func() { receive([]byte{0xbe, 0xef}, arrived) }
	_, err = tr.RetrieveRawAll()
	require.Error(t, err)

	select {
	case <-matched:
	default:
		require.Fail(t, "a failed drain must schedule another drain")
	}

	result, err := tr.RetrieveRawAll()
	require.NoError(t, err)
	var got [][]byte
	for _, m := range result[*filter] {
		got = append(got, m.Payload)
	}
	require.ElementsMatch(t, [][]byte{payload, arrived}, got)
}
