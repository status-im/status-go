package pendingtxtracker_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	ethTypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/params"
	ac "github.com/status-im/status-go/pkg/services/wallet/activity/common"
	"github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker"
	"github.com/status-im/status-go/pkg/services/wallet/requests"
	"github.com/status-im/status-go/pkg/services/wallet/routeexecution/storage"
	"github.com/status-im/status-go/pkg/services/wallet/router/routes"
	"github.com/status-im/status-go/pkg/services/wallet/router/sendtype"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

func TestPendingTxTracker_PendingTxDetailsCarryRouteSendDetails(t *testing.T) {
	state := setupTestTransactionDB(t, nil)
	defer state.close()

	chainID := uint64(1)
	txs := pendingtxtracker.GenerateTestPendingTransactions(0, 1, chainID)
	state.txStatusFetcher.EXPECT().FetchTxStatus(gomock.Any(), gomock.Any(), gomock.Any()).
		Return([]pendingtxtracker.TxStatusRes{{Status: ac.Pending, Hash: txs[0].Hash}}, nil).AnyTimes()

	network := &params.Network{ChainID: chainID}
	require.NoError(t, storage.NewDB(state.db).PutRouteData(wallettypes.NewRouteData(
		&requests.RouteInputParams{Uuid: "ens-route", SendType: sendtype.ENSSetPubKey, Username: "alice.eth", FromChainID: chainID, ToChainID: chainID},
		[]*wallettypes.RouterTransactionDetails{{
			RouterPath: &routes.Path{ProcessorName: "ENSPublicKey", FromChain: network, ToChain: network},
			TxData: &wallettypes.TransactionData{
				TxArgs:    &wallettypes.SendTxArgs{},
				Tx:        ethTypes.NewTx(&ethTypes.DynamicFeeTx{}),
				Signature: []byte{1},
				SentHash:  types.Hash(txs[0].Hash),
			},
		}},
	)))
	require.NoError(t, state.pendingTxTracker.StoreAndTrackPendingTx(txs[0]))

	details, err := state.pendingTxTracker.PendingTxDetails()
	require.NoError(t, err)
	require.Len(t, details, 1)
	require.Equal(t, txs[0].Hash, details[0].Hash)
	require.NotNil(t, details[0].SendDetails)
	require.Equal(t, int(sendtype.ENSSetPubKey), details[0].SendDetails.SendType)
	require.Equal(t, "alice.eth", details[0].SendDetails.Username)
}
