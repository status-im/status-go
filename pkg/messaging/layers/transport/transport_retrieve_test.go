package transport

import (
	"context"
	"errors"
	"testing"
	"time"

	bindata "github.com/status-im/migrate/v4/source/go_bindata"

	wakuprotocol "github.com/waku-org/go-waku/waku/v2/protocol"
	wakupb "github.com/waku-org/go-waku/waku/v2/protocol/pb"
	"google.golang.org/protobuf/proto"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/messaging/layers/transport/migrations"
	"github.com/status-im/status-go/pkg/messaging/layers/transport/rfc26"
	"github.com/status-im/status-go/pkg/messaging/waku"
	wakucommon "github.com/status-im/status-go/pkg/messaging/waku/common"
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

	cache.failNext = true
	_, err = tr.RetrieveRawAll()
	require.Error(t, err)

	result, err := tr.RetrieveRawAll()
	require.NoError(t, err)
	msgs := result[*filter]
	require.Len(t, msgs, 1)
	require.Equal(t, payload, msgs[0].Payload)
}

func TestFlushReceivedWaitsForEnvelopesAlreadySent(t *testing.T) {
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

	tr, err := NewTransport(wakuNode, identity, NewSQLiteKeysPersistence(db), NewSQLiteProcessedMessageIDsCachePersistence(db), nil, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Stop() })

	filter, err := tr.JoinPublic("test-flush-received")
	require.NoError(t, err)
	symKey, ok := tr.filters.SymKey(filter.FilterID)
	require.True(t, ok)

	const count = 50
	for i := 0; i < count; i++ {
		encoded, err := rfc26.Encode([]byte{byte(i)}, symKey, nil, identity)
		require.NoError(t, err)
		env := wakuprotocol.NewEnvelope(&wakupb.WakuMessage{
			Payload:      encoded,
			ContentTopic: filter.ContentTopic.ContentTopic(),
			Version:      proto.Uint32(1),
			Timestamp:    proto.Int64(time.Now().UnixNano() + int64(i)),
		}, time.Now().UnixNano(), waku.DefaultShardPubsubTopic())
		require.NoError(t, wakuNode.OnNewEnvelopes(env, wakucommon.StoreMessageType, true))
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, tr.FlushReceived(ctx))

	result, err := tr.RetrieveRawAll()
	require.NoError(t, err)
	require.Len(t, result[*filter], count)
}
