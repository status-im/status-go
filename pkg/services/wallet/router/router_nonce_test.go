package router

import (
	"context"
	"encoding/json"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/event"

	"github.com/status-im/status-go/internal/db/walletdb"
	"github.com/status-im/status-go/internal/logutils"
	"github.com/status-im/status-go/internal/rpc"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/internal/transactions"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/pubsub"
	"github.com/status-im/status-go/pkg/security"
	"github.com/status-im/status-go/pkg/services/networks"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
	"github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker"
	mock_pendingtxtracker "github.com/status-im/status-go/pkg/services/wallet/pendingtxtracker/mock"
	"github.com/status-im/status-go/pkg/services/wallet/requests"
	"github.com/status-im/status-go/pkg/services/wallet/router/fees"
	"github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor"
	mockpathprocessor "github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor/mock"
	"github.com/status-im/status-go/pkg/services/wallet/router/routes"
	"github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
)

const nonceTestChainID = walletCommon.ArbitrumMainnet // has no L1 fee

var nonceTestAccount = common.HexToAddress("0x1")

type oneNetwork struct {
	networks.ManagerInterface
	network *params.Network
}

func (n oneNetwork) Find(uint64) *params.Network   { return n.network }
func (oneNetwork) GetPublisher() *pubsub.Publisher { return pubsub.NewPublisher() }

func newNonceRouter(t *testing.T, nodeNonce uint64, pending ...uint64) *Router {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var call struct{ ID json.RawMessage }
		if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":"%s"}`, call.ID, hexutil.EncodeUint64(nodeNonce))
	}))
	t.Cleanup(server.Close)
	rpcClient, err := rpc.NewClient(rpc.ClientConfig{NetworkManager: oneNetwork{network: &params.Network{
		ChainID:      nonceTestChainID,
		RpcProviders: []params.RpcProvider{*params.NewUserProvider(nonceTestChainID, "local", security.NewSensitiveString(server.URL), false)},
	}}})
	require.NoError(t, err)
	t.Cleanup(rpcClient.Stop)

	db, err := testutils.SetupTestMemorySQLDB(walletdb.DbInitializer{})
	require.NoError(t, err)
	statusFetcher := mock_pendingtxtracker.NewMockTxStatusFetcher(gomock.NewController(t))
	statusFetcher.EXPECT().FetchTxStatus(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil, nil).AnyTimes()
	tracker := pendingtxtracker.NewPendingTxTracker(db, statusFetcher, &event.Feed{}, time.Hour)
	t.Cleanup(func() {
		require.NoError(t, tracker.Stop())
		require.NoError(t, db.Close())
	})
	for _, nonce := range pending {
		require.NoError(t, tracker.StoreAndTrackPendingTx(&pendingtxtracker.PendingTransaction{
			Hash: common.BigToHash(new(big.Int).SetUint64(nonce)), Timestamp: uint64(time.Now().Unix()),
			From: nonceTestAccount, Nonce: nonce, ChainID: walletCommon.ChainID(nonceTestChainID), AutoDelete: new(bool),
		}))
	}

	transactor := transactions.NewTransactor()
	transactor.SetPendingTracker(tracker)
	logger := logutils.ZapLogger().Named("router-test")
	return &Router{logger: logger, rpcClient: rpcClient, transactor: transactor, feesManager: fees.NewFeeManager(rpcClient, logger)}
}

func TestResolveSuggestedNonceForPath_SkipsOwnPending(t *testing.T) {
	r := newNonceRouter(t, 178, 179, 181)

	usedNonces := make(map[uint64]uint64)
	withApproval := &routes.Path{FromChain: &params.Network{ChainID: nonceTestChainID}, ApprovalRequired: true}
	require.NoError(t, r.resolveSuggestedNonceForPath(context.Background(), withApproval, nonceTestAccount, usedNonces))
	require.Equal(t, uint64(178), uint64(*withApproval.SuggestedApprovalTxNonce))
	require.Equal(t, uint64(180), uint64(*withApproval.SuggestedTxNonce))

	next := &routes.Path{FromChain: &params.Network{ChainID: nonceTestChainID}}
	require.NoError(t, r.resolveSuggestedNonceForPath(context.Background(), next, nonceTestAccount, usedNonces))
	require.Equal(t, uint64(182), uint64(*next.SuggestedTxNonce))
}

func TestResolveSuggestedNonceForPath_KeepsThePlacedApproval(t *testing.T) {
	for _, tc := range []struct {
		name      string
		nodeNonce uint64
		pending   []uint64
		expected  uint64
	}{
		{name: "approval mined", nodeNonce: 179, expected: 179},
		{name: "approval mined, the node is behind", nodeNonce: 178, expected: 179},
		{name: "approval pending", nodeNonce: 178, pending: []uint64{178}, expected: 179},
		{name: "another tx was mined since", nodeNonce: 180, expected: 180},
		{name: "another tx is pending since", nodeNonce: 179, pending: []uint64{179}, expected: 180},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newNonceRouter(t, tc.nodeNonce, tc.pending...)
			approvalNonce := hexutil.Uint64(178)
			path := &routes.Path{
				FromChain:        &params.Network{ChainID: nonceTestChainID},
				ApprovalRequired: true, SentApprovalNonce: &approvalNonce,
			}
			require.NoError(t, r.resolveSuggestedNonceForPath(context.Background(), path, nonceTestAccount, make(map[uint64]uint64)))
			require.Equal(t, uint64(178), uint64(*path.SuggestedApprovalTxNonce))
			require.Equal(t, tc.expected, uint64(*path.SuggestedTxNonce))
		})
	}
}

func activateSwapPath(t *testing.T, r *Router) (*routes.Path, *requests.PathTxIdentity) {
	const uuid, processorName = "uuid", "Paraswap"
	processor := mockpathprocessor.NewMockPathProcessor(gomock.NewController(t))
	processor.EXPECT().Name().Return(processorName).AnyTimes()
	processor.EXPECT().PackTxInputData(gomock.Any()).Return([]byte{0xab}, nil).AnyTimes()
	processor.EXPECT().EstimateGas(gomock.Any(), gomock.Any()).Return(uint64(150000), nil).AnyTimes()
	r.pathProcessors = map[string]pathprocessor.PathProcessor{processorName: processor}

	token := &tokentypes.Token{Token: &tokenlist.Token{Symbol: "ETH"}}
	path := &routes.Path{
		RouterInputParamsUuid: uuid, ProcessorName: processorName, ApprovalRequired: true,
		FromChain: &params.Network{ChainID: nonceTestChainID}, ToChain: &params.Network{ChainID: nonceTestChainID},
		FromToken: token, ToToken: token, AmountIn: bigHex(1000),
		TxGasPrice: bigHex(1), ApprovalGasPrice: bigHex(1),
	}
	r.lastInputParams = &requests.RouteInputParams{Uuid: uuid, AddrFrom: nonceTestAccount, AmountIn: bigHex(1000),
		FromChainID: nonceTestChainID, ToChainID: nonceTestChainID}
	r.activeRoutes = &SuggestedRoutes{Uuid: uuid, Route: routes.Route{path}}
	return path, &requests.PathTxIdentity{RouterInputParamsUuid: uuid, PathName: processorName, ChainID: nonceTestChainID}
}

func TestReevaluateRouterPath_ApprovalNonce(t *testing.T) {
	sent, changedLater := hexutil.Uint64(178), hexutil.Uint64(185)
	for _, tc := range []struct {
		name             string
		sent             *hexutil.Uint64
		expectedApproval uint64
		expectedMain     uint64
	}{
		{name: "sent", sent: &sent, expectedApproval: 178, expectedMain: 180},
		{name: "not sent yet", expectedApproval: 185, expectedMain: 186},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newNonceRouter(t, 179, 179)
			path, identity := activateSwapPath(t, r)
			path.ApprovalTxNonce = &changedLater

			require.NoError(t, r.ReevaluateRouterPath(context.Background(), identity, func(p *routes.Path) *hexutil.Uint64 {
				require.Same(t, path, p)
				return tc.sent
			}))
			require.Equal(t, tc.expectedApproval, uint64(*path.ApprovalTxNonce))
			require.Equal(t, tc.expectedMain, uint64(*path.TxNonce))
		})
	}
}

func TestSetCustomTxDetails_LaterPathKeepsItsNonce(t *testing.T) {
	r := newNonceRouter(t, 178)
	first, identity := activateSwapPath(t, r)
	second := first.Copy()
	second.ProcessorName = "Second"
	otherChain := first.Copy()
	otherChain.ProcessorName = "Third"
	otherChain.FromChain = &params.Network{ChainID: walletCommon.EthereumMainnet}
	r.activeRoutes.Route = routes.Route{first, otherChain, second}
	usedNonces := make(map[uint64]uint64)
	for _, path := range r.activeRoutes.Route {
		require.NoError(t, r.resolveSuggestedNonceForPath(context.Background(), path, nonceTestAccount, usedNonces))
	}
	require.Equal(t, uint64(181), uint64(*second.SuggestedTxNonce))

	identity.PathName = second.ProcessorName
	require.NoError(t, r.SetCustomTxDetails(context.Background(), identity, &requests.PathTxCustomParams{
		GasFeeMode: fees.GasFeeCustom, GasAmount: 200000, GasPrice: bigHex(10),
	}))
	require.Equal(t, uint64(180), uint64(*second.ApprovalTxNonce))
	require.Equal(t, uint64(181), uint64(*second.TxNonce))
}

func TestSetCustomTxDetails_Nonce(t *testing.T) {
	for _, isApproval := range []bool{false, true} {
		t.Run(fmt.Sprintf("approval %t", isApproval), func(t *testing.T) {
			r := newNonceRouter(t, 178)
			path, identity := activateSwapPath(t, r)
			identity.IsApprovalTx = isApproval
			suggested := uint64(179)
			if isApproval {
				suggested = 178
			}
			requireNonce := func(nonce uint64, chosen bool) {
				t.Helper()
				if isApproval {
					require.Equal(t, nonce, uint64(*path.ApprovalTxNonce))
					require.Equal(t, chosen, path.ApprovalTxNonceChosen)
					return
				}
				require.Equal(t, nonce, uint64(*path.TxNonce))
				require.Equal(t, chosen, path.TxNonceChosen)
			}
			setCustom := func(nonce *uint64) {
				t.Helper()
				require.NoError(t, r.SetCustomTxDetails(context.Background(), identity, &requests.PathTxCustomParams{
					GasFeeMode: fees.GasFeeCustom, Nonce: nonce, GasAmount: 200000, GasPrice: bigHex(10),
				}))
			}

			setCustom(nil)
			requireNonce(suggested, false)

			setCustom(&suggested)
			requireNonce(suggested, true)

			// only the fees are changed
			chosen := uint64(177)
			setCustom(&chosen)
			setCustom(nil)
			requireNonce(chosen, true)

			require.NoError(t, r.SetFeeMode(context.Background(), identity, fees.GasFeeMedium))
			requireNonce(suggested, false)
			setCustom(nil)
			requireNonce(suggested, false)
		})
	}
}
