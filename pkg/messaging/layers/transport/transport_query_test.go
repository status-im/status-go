package transport

import (
	"context"
	"crypto/rand"
	"testing"
	"time"

	bindata "github.com/status-im/migrate/v4/source/go_bindata"
	"github.com/stretchr/testify/require"
	"github.com/waku-org/go-waku/waku/v2/protocol"
	"github.com/waku-org/go-waku/waku/v2/protocol/pb"
	"google.golang.org/protobuf/proto"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/messaging/layers/transport/migrations"
	"github.com/status-im/status-go/pkg/messaging/layers/transport/rfc26"
	"github.com/status-im/status-go/pkg/messaging/waku"
	"github.com/status-im/status-go/pkg/messaging/waku/common"
	wakutypes "github.com/status-im/status-go/pkg/messaging/waku/types"
)

// pagingWaku serves pages from memory the way the store client does: it
// reports each page's envelopes, then calls shouldProcessNextPage.
type pagingWaku struct {
	*waku.Waku
	pages [][]*protocol.Envelope
}

func (w *pagingWaku) StoreQuery(_ context.Context, _ wakutypes.MailserverBatch, _ uint64, shouldProcessNextPage func(int) (bool, uint64), processEnvelopes bool) error {
	for _, page := range w.pages {
		for _, env := range page {
			if err := w.OnNewEnvelopes(env, common.StoreMessageType, processEnvelopes); err != nil {
				return err
			}
		}
		if shouldProcessNextPage == nil {
			continue
		}
		if next, _ := shouldProcessNextPage(len(page)); !next {
			return nil
		}
	}
	return nil
}

func TestQueryRoutesPageBeforeCallback(t *testing.T) {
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

	key := make([]byte, 32)
	_, err = rand.Read(key)
	require.NoError(t, err)

	pubsubTopic := waku.DefaultShardPubsubTopic()
	contentTopic := wakutypes.BytesToTopic(ToTopic("community-description"))

	const pages, perPage = 3, 50
	backend := &pagingWaku{Waku: wakuNode}
	for p := 0; p < pages; p++ {
		var page []*protocol.Envelope
		for i := 0; i < perPage; i++ {
			payload := make([]byte, 16)
			_, err = rand.Read(payload)
			require.NoError(t, err)
			encoded, err := rfc26.Encode(payload, key, nil, identity)
			require.NoError(t, err)
			ts := time.Now().UnixNano()
			msg := &pb.WakuMessage{
				Payload:      encoded,
				ContentTopic: contentTopic.ContentTopic(),
				Version:      proto.Uint32(1),
				Timestamp:    proto.Int64(ts),
			}
			page = append(page, protocol.NewEnvelope(msg, ts, pubsubTopic))
		}
		backend.pages = append(backend.pages, page)
	}

	tr, err := NewTransport(backend, identity, NewSQLiteKeysPersistence(db), NewSQLiteProcessedMessageIDsCachePersistence(db), nil, logger)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tr.Stop() })
	// receiveLoop subscribes to the backend asynchronously.
	require.NoError(t, tr.flushReceived(context.Background()))

	require.NoError(t, tr.filters.addSymKey("chat", key))
	filter := &Filter{ChatID: "chat", FilterID: "chat", ContentTopic: contentTopic, PubsubTopic: pubsubTopic, Listen: true}
	tr.filters.filters[filter.FilterID] = filter

	var routedPerPage []int
	err = tr.Query(context.Background(), wakutypes.MailserverBatch{}, perPage, func(int) (bool, uint64) {
		result, err := tr.RetrieveRawAll()
		require.NoError(t, err)
		routedPerPage = append(routedPerPage, len(result[*filter]))
		return true, perPage
	}, true)
	require.NoError(t, err)
	require.Equal(t, []int{perPage, perPage, perPage}, routedPerPage)

	require.NoError(t, tr.Query(context.Background(), wakutypes.MailserverBatch{}, perPage, nil, true))
	result, err := tr.RetrieveRawAll()
	require.NoError(t, err)
	require.Len(t, result[*filter], pages*perPage)

	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	err = tr.Query(ctx, wakutypes.MailserverBatch{}, perPage, func(int) (bool, uint64) {
		calls++
		cancel()
		return true, perPage
	}, true)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
}
