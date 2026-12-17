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
type failingHitsCache struct {
	ProcessedMessageIDsCachePersistence
	failNext bool
}

func (c *failingHitsCache) Hits(ids []string) (map[string]bool, error) {
	if c.failNext {
		c.failNext = false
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

	payload := []byte("must survive a failed drain")
	encoded, err := rfc26.Encode(payload, symKey, nil, identity)
	require.NoError(t, err)

	tr.handleReceivedMessage(&wakutypes.ReceivedMessage{
		Hash:         []byte{0xde, 0xad},
		ContentTopic: filter.ContentTopic.ContentTopic(),
		PubsubTopic:  waku.DefaultShardPubsubTopic(),
		Payload:      encoded,
		Version:      1,
		Timestamp:    time.Now().UnixNano(),
	})

	matched := tr.SubscribeFilterMatched()
	defer tr.UnsubscribeFilterMatched(matched)

	cache.failNext = true
	_, err = tr.RetrieveRawAll()
	require.Error(t, err)

	select {
	case <-matched:
	default:
		require.Fail(t, "a failed drain must schedule another drain")
	}

	result, err := tr.RetrieveRawAll()
	require.NoError(t, err)
	msgs := result[*filter]
	require.Len(t, msgs, 1)
	require.Equal(t, payload, msgs[0].Payload)
}
