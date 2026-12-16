package transfer

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/transactions"
	"github.com/status-im/status-go/params"
	"github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor"
	pathprocessorcommon "github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor/common"
	mockpathprocessor "github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor/mock"
	"github.com/status-im/status-go/pkg/services/wallet/router/routes"
	"github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
	"github.com/status-im/status-go/pkg/services/wallet/wallettypes"
)

func TestCheckGasEstimatesFresh(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	fresh := now.Add(-time.Second)
	stale := now.Add(-routes.GasEstimateMaxAge - time.Second)

	newPath := func(processor string, approvalRequired bool, txEstimatedAt, approvalEstimatedAt time.Time) *routes.Path {
		return &routes.Path{
			ProcessorName:          processor,
			FromChain:              &params.Network{ChainID: 1},
			ToChain:                &params.Network{ChainID: 1},
			ApprovalRequired:       approvalRequired,
			TxGasEstimatedAt:       txEstimatedAt,
			ApprovalGasEstimatedAt: approvalEstimatedAt,
		}
	}
	noApprovalPlaced := func(*routes.Path) bool { return false }
	approvalPlacedFor := func(name string) func(*routes.Path) bool {
		return func(path *routes.Path) bool { return path.ProcessorName == name }
	}

	testCases := []struct {
		name           string
		route          routes.Route
		approvalPlaced func(*routes.Path) bool
		expectExpired  bool
	}{
		// only fees were refreshed since the route was built, or every gas re-estimate failed
		{"main tx estimate too old", routes.Route{newPath("Transfer", false, stale, time.Time{})}, noApprovalPlaced, true},
		{"main tx never estimated", routes.Route{newPath("Transfer", false, time.Time{}, time.Time{})}, noApprovalPlaced, true},
		{"main tx re-estimated recently", routes.Route{newPath("Transfer", false, fresh, time.Time{})}, noApprovalPlaced, false},
		{"any stale path expires the route", routes.Route{
			newPath("Transfer", false, fresh, time.Time{}),
			newPath("ERC721Transfer", false, stale, time.Time{}),
		}, noApprovalPlaced, true},

		// approval-pending main txs can't be estimated yet and aren't checked
		{"approval-pending: fresh approval, main tx never estimated", routes.Route{newPath("Paraswap", true, time.Time{}, fresh)}, noApprovalPlaced, false},
		{"approval-pending: fresh approval, old main tx fallback", routes.Route{newPath("Hop", true, stale, fresh)}, noApprovalPlaced, false},
		{"approval-pending: stale approval", routes.Route{newPath("Paraswap", true, fresh, stale)}, noApprovalPlaced, true},

		// once the approval is placed the main tx is built, so its estimate is what counts
		{"approval placed: main tx re-evaluated", routes.Route{newPath("Paraswap", true, fresh, stale)}, approvalPlacedFor("Paraswap"), false},
		{"approval placed: main tx estimate too old", routes.Route{newPath("Paraswap", true, stale, fresh)}, approvalPlacedFor("Paraswap"), true},
		{"approval placed for another processor", routes.Route{newPath("Paraswap", true, stale, fresh)}, approvalPlacedFor("LiFi"), false},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stalePath, err := checkGasEstimatesFresh(tc.route, tc.approvalPlaced, now)
			if tc.expectExpired {
				require.ErrorIs(t, err, ErrRouteGasEstimateExpired)
				require.NotNil(t, stalePath)
			} else {
				require.NoError(t, err)
				require.Nil(t, stalePath)
			}
		})
	}
}

func TestCheckGasCoversEstimates(t *testing.T) {
	newPath := func(processor string, approvalRequired bool, txGas, txEstimated, approvalGas, approvalEstimated uint64) *routes.Path {
		return &routes.Path{
			ProcessorName:              processor,
			FromChain:                  &params.Network{ChainID: 1},
			ToChain:                    &params.Network{ChainID: 1},
			ApprovalRequired:           approvalRequired,
			TxGasAmount:                txGas,
			EstimatedTxGasAmount:       txEstimated,
			ApprovalGasAmount:          approvalGas,
			EstimatedApprovalGasAmount: approvalEstimated,
		}
	}
	noApprovalPlaced := func(*routes.Path) bool { return false }
	approvalPlaced := func(*routes.Path) bool { return true }

	testCases := []struct {
		name           string
		path           *routes.Path
		approvalPlaced func(*routes.Path) bool
		expectLow      bool
	}{
		{"suggested gas covers the estimate", newPath("Transfer", false, 157500, 150000, 0, 0), noApprovalPlaced, false},
		{"custom gas equal to the estimate", newPath("Transfer", false, 150000, 150000, 0, 0), noApprovalPlaced, false},
		// e.g. 60,000 set for an ERC-20 send whose recipient emptied their balance since
		{"custom gas overtaken by a refreshed estimate", newPath("Transfer", false, 60000, 154000, 0, 0), noApprovalPlaced, true},
		{"no estimate: nothing to compare", newPath("Transfer", false, 21000, 0, 0, 0), noApprovalPlaced, false},

		{"approval pending: low approval gas", newPath("Paraswap", true, 500000, 0, 40000, 46000), noApprovalPlaced, true},
		{"approval pending: swap main tx isn't built yet", newPath("Paraswap", true, 100000, 156000, 48300, 46000), noApprovalPlaced, false},
		{"approval pending: non-swap main tx is built in the same pass", newPath("Hop", true, 100000, 156000, 48300, 46000), noApprovalPlaced, true},
		{"approval placed: the approval isn't built again", newPath("Paraswap", true, 157500, 150000, 40000, 46000), approvalPlaced, false},
		{"approval placed: confirmed main tx gas below the new estimate", newPath("Paraswap", true, 157500, 160000, 48300, 46000), approvalPlaced, true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			lowPath, err := checkGasCoversEstimates(routes.Route{tc.path}, tc.approvalPlaced)
			if tc.expectLow {
				require.ErrorIs(t, err, ErrGasBelowEstimate)
				require.Same(t, tc.path, lowPath)
				require.True(t, RouteNeedsReview(err))
			} else {
				require.NoError(t, err)
				require.Nil(t, lowPath)
			}
		})
	}
}

func TestRouteNeedsReview(t *testing.T) {
	require.True(t, RouteNeedsReview(ErrRouteGasEstimateExpired))
	require.True(t, RouteNeedsReview(ErrGasBelowEstimate))
	require.True(t, RouteNeedsReview(ErrNonceTaken))
	require.False(t, RouteNeedsReview(ErrNoRoute))
	require.False(t, RouteNeedsReview(nil))
}

func TestSendRouterTransactions_NonceTaken(t *testing.T) {
	sendErr := fmt.Errorf("%w: replacement transaction underpriced", transactions.ErrNonceTaken)
	otherErr := errors.New("insufficient funds")

	for _, tc := range []struct {
		name       string
		approval   bool
		chosen     bool
		sendErr    error
		firstSent  bool
		needReview bool
	}{
		{name: "suggested nonce", sendErr: sendErr, needReview: true},
		{name: "suggested nonce of an approval", approval: true, sendErr: sendErr, needReview: true},
		{name: "nonce chosen by the user", chosen: true, sendErr: sendErr},
		{name: "nonce of an approval chosen by the user", approval: true, chosen: true, sendErr: sendErr},
		{name: "something was already sent", sendErr: sendErr, firstSent: true},
		{name: "another error", sendErr: otherErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm, transactor := setupTestSuite(t)
			to := common.HexToAddress("0x2")
			txData := func() *wallettypes.TransactionData {
				return &wallettypes.TransactionData{
					TxArgs: &wallettypes.SendTxArgs{FromChainID: 10},
					Tx:     gethtypes.NewTx(&gethtypes.DynamicFeeTx{To: &to}),
				}
			}
			details := func() *wallettypes.RouterTransactionDetails {
				chain := &params.Network{ChainID: 10}
				path := &routes.Path{ProcessorName: pathprocessorcommon.ProcessorTransferName, FromChain: chain, ToChain: chain}
				if tc.approval {
					path.ApprovalTxNonceChosen = tc.chosen
					return &wallettypes.RouterTransactionDetails{RouterPath: path, ApprovalTxData: txData()}
				}
				path.TxNonceChosen = tc.chosen
				return &wallettypes.RouterTransactionDetails{RouterPath: path, TxData: txData()}
			}
			tm.routerTransactions = []*wallettypes.RouterTransactionDetails{details()}

			transactor.EXPECT().AddSignatureToTransaction(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
				func(_ uint64, tx *gethtypes.Transaction, _ []byte) (*gethtypes.Transaction, error) { return tx, nil }).AnyTimes()
			if tc.firstSent {
				tm.routerTransactions = append(tm.routerTransactions, details())
				transactor.EXPECT().SendTransactionWithSignature(gomock.Any(), gomock.Any()).Return(types.Hash{1}, nil)
			}
			transactor.EXPECT().SendTransactionWithSignature(gomock.Any(), gomock.Any()).Return(types.Hash{}, tc.sendErr)

			_, _, _, err := tm.SendRouterTransactions(context.Background())
			require.Equal(t, tc.needReview, RouteNeedsReview(err), "unexpected error: %v", err)
			if !tc.needReview {
				require.ErrorIs(t, err, tc.sendErr)
			}
		})
	}
}

func TestBuildTransactionsFromRoute_NonceTakenMeanwhile(t *testing.T) {
	for _, tc := range []struct {
		name       string
		approval   bool
		chosen     bool
		free       bool
		needReview bool
	}{
		{name: "still free", free: true},
		{name: "taken", needReview: true},
		{name: "taken, approval", approval: true, needReview: true},
		{name: "chosen by the user", chosen: true},
		{name: "chosen by the user, approval", approval: true, chosen: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tm, transactor := setupTestSuite(t)
			from := tm.accountsDB.(*dummyAccountsStorage).account.Address
			nonce := hexutil.Uint64(8)
			path := &routes.Path{
				ProcessorName: pathprocessorcommon.ProcessorSwapParaswapName, ApprovalRequired: tc.approval,
				FromChain: &params.Network{ChainID: 1, EIP1559Enabled: true}, ToChain: &params.Network{ChainID: 1},
				FromToken: &tokentypes.Token{Token: &tokenlist.Token{}},
				TxNonce:   &nonce, TxNonceChosen: tc.chosen, TxGasEstimatedAt: time.Now(),
				ApprovalTxNonce: &nonce, ApprovalTxNonceChosen: tc.chosen, ApprovalGasEstimatedAt: time.Now(),
			}
			tx := gethtypes.NewTx(&gethtypes.DynamicFeeTx{Nonce: uint64(nonce)})
			transactor.EXPECT().IsNonceFree(uint64(1), from, uint64(8)).Return(tc.free, nil).AnyTimes()
			processor := mockpathprocessor.NewMockPathProcessor(gomock.NewController(t))
			if !tc.needReview && tc.approval {
				transactor.EXPECT().ValidateAndBuildTransaction(uint64(1), gomock.Any(), int64(-1)).Return(tx, uint64(nonce), nil)
			} else if !tc.needReview {
				processor.EXPECT().BuildTransactionV2(gomock.Any(), int64(-1)).Return(tx, uint64(nonce), nil)
			}

			_, _, _, err := tm.BuildTransactionsFromRoute(routes.Route{path},
				map[string]pathprocessor.PathProcessor{path.ProcessorName: processor},
				&pathprocessor.ProcessorInputParams{FromAddr: common.Address(from)})
			if tc.needReview {
				require.ErrorIs(t, err, ErrNonceTaken)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

// The user cancels signing, chooses the nonce and signs again.
func TestSendRouterTransactions_NonceChosenAfterTheFirstBuild(t *testing.T) {
	tm, transactor := setupTestSuite(t)
	from := tm.accountsDB.(*dummyAccountsStorage).account.Address
	to := common.HexToAddress("0x2")
	nonce := hexutil.Uint64(182)
	path := &routes.Path{
		ProcessorName: pathprocessorcommon.ProcessorTransferName,
		FromChain:     &params.Network{ChainID: 1, EIP1559Enabled: true}, ToChain: &params.Network{ChainID: 1},
		TxNonce: &nonce, TxGasEstimatedAt: time.Now(),
	}
	tx := gethtypes.NewTx(&gethtypes.DynamicFeeTx{Nonce: uint64(nonce), To: &to})
	transactor.EXPECT().IsNonceFree(gomock.Any(), gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
	processor := mockpathprocessor.NewMockPathProcessor(gomock.NewController(t))
	processor.EXPECT().BuildTransactionV2(gomock.Any(), gomock.Any()).Return(tx, uint64(nonce), nil).Times(2)
	for _, chosen := range []bool{false, true} {
		path.TxNonceChosen = chosen
		_, _, _, err := tm.BuildTransactionsFromRoute(routes.Route{path.Copy()},
			map[string]pathprocessor.PathProcessor{path.ProcessorName: processor},
			&pathprocessor.ProcessorInputParams{FromAddr: common.Address(from)})
		require.NoError(t, err)
	}

	sendErr := fmt.Errorf("%w: replacement transaction underpriced", transactions.ErrNonceTaken)
	transactor.EXPECT().AddSignatureToTransaction(gomock.Any(), gomock.Any(), gomock.Any()).Return(tx, nil)
	transactor.EXPECT().SendTransactionWithSignature(gomock.Any(), gomock.Any()).Return(types.Hash{}, sendErr)
	_, _, _, err := tm.SendRouterTransactions(context.Background())
	require.False(t, RouteNeedsReview(err))
	require.ErrorIs(t, err, sendErr)
}

func TestSentApprovalNonceForPath(t *testing.T) {
	newPath := func(uuid, processor string, chainID uint64) *routes.Path {
		return &routes.Path{RouterInputParamsUuid: uuid, ProcessorName: processor, FromChain: &params.Network{ChainID: chainID}}
	}
	tm := &TransactionManager{routerTransactions: []*wallettypes.RouterTransactionDetails{
		{RouterPath: newPath("1", "Hop", 1), ApprovalTxData: &wallettypes.TransactionData{
			SentHash: types.Hash{1}, Tx: gethtypes.NewTx(&gethtypes.DynamicFeeTx{Nonce: 178}),
		}},
		{RouterPath: newPath("1", "Hop", 10), ApprovalTxData: &wallettypes.TransactionData{}},
	}}

	require.Equal(t, uint64(178), uint64(*tm.SentApprovalNonceForPath(newPath("1", "Hop", 1))))
	require.Nil(t, tm.SentApprovalNonceForPath(newPath("1", "Hop", 10)), "approval not sent on this chain")
	require.Nil(t, tm.SentApprovalNonceForPath(newPath("1", "Paraswap", 1)), "another processor")
	require.Nil(t, tm.SentApprovalNonceForPath(newPath("2", "Hop", 1)), "another route")
}

// A swap whose approval was mined and whose main tx was then re-evaluated; the user signs it later.
func TestBuildSwapMainTxAfterApproval(t *testing.T) {
	tm, transactor := setupTestSuite(t) // the transactor mock fails the test if an approval is built
	transactor.EXPECT().IsNonceFree(uint64(1), gomock.Any(), uint64(8)).Return(true, nil).AnyTimes()
	ctrl := gomock.NewController(t)
	processor := mockpathprocessor.NewMockPathProcessor(ctrl)
	processors := map[string]pathprocessor.PathProcessor{pathprocessorcommon.ProcessorSwapParaswapName: processor}

	nonce := hexutil.Uint64(8)
	path := &routes.Path{
		ProcessorName:        pathprocessorcommon.ProcessorSwapParaswapName,
		FromChain:            &params.Network{ChainID: 1, EIP1559Enabled: true},
		ToChain:              &params.Network{ChainID: 1},
		ApprovalRequired:     true,
		TxNonce:              &nonce,
		TxGasAmount:          157500,
		EstimatedTxGasAmount: 150000,
	}
	route := routes.Route{path}
	tm.routerTransactions = []*wallettypes.RouterTransactionDetails{{
		RouterPath:     path,
		ApprovalTxData: &wallettypes.TransactionData{SentHash: types.Hash{1}, Tx: gethtypes.NewTx(&gethtypes.DynamicFeeTx{Nonce: 7})},
	}}
	inputParams := &pathprocessor.ProcessorInputParams{FromAddr: common.Address(tm.accountsDB.(*dummyAccountsStorage).account.Address)}
	now := time.Now()

	// 91 s after the re-evaluation, and the build-time re-estimate failed: review, keep the approval
	path.TxGasEstimatedAt = now.Add(-routes.GasEstimateMaxAge - time.Second)
	_, _, _, err := tm.BuildTransactionsFromRoute(route, processors, inputParams)
	require.ErrorIs(t, err, ErrRouteGasEstimateExpired)
	require.True(t, RouteNeedsReview(err))
	require.True(t, tm.ApprovalPlacedForPath(path))

	// the build-time re-estimate found more gas than the user confirmed: review again
	path.TxGasEstimatedAt = now
	path.EstimatedTxGasAmount = 160000
	_, _, _, err = tm.BuildTransactionsFromRoute(route, processors, inputParams)
	require.ErrorIs(t, err, ErrGasBelowEstimate)

	// the re-estimate still fits the confirmed gas: only the main tx is built, with that gas
	path.EstimatedTxGasAmount = 151000
	processor.EXPECT().BuildTransactionV2(gomock.Any(), int64(-1)).DoAndReturn(
		func(sendArgs *wallettypes.SendTxArgs, _ int64) (*gethtypes.Transaction, uint64, error) {
			require.Equal(t, uint64(157500), uint64(*sendArgs.Gas))
			return gethtypes.NewTx(&gethtypes.DynamicFeeTx{Nonce: uint64(nonce), Gas: uint64(*sendArgs.Gas)}), uint64(nonce), nil
		})
	signingDetails, _, _, err := tm.BuildTransactionsFromRoute(route, processors, inputParams)
	require.NoError(t, err)
	require.Len(t, signingDetails.Hashes, 1)
	require.Equal(t, signingDetails.Hashes[0], tm.routerTransactions[0].TxData.HashToSign)
	require.Equal(t, types.Hash{1}, tm.routerTransactions[0].ApprovalTxData.SentHash, "the placed approval is untouched")
}

func TestENSTxTarget(t *testing.T) {
	snt := common.HexToAddress("0x744d70FDBE2Ba4CF95131626614a1763DF805B9E")
	ensContract := common.HexToAddress("0xF29100983E058B709F3D539b0c765937B804AC15")

	for _, tc := range []struct {
		processor string
		token     common.Address
		expected  common.Address
	}{
		{pathprocessorcommon.ProcessorENSPublicKeyName, snt, ensContract},
		{pathprocessorcommon.ProcessorENSPublicKeyName, common.Address{}, ensContract},
		{pathprocessorcommon.ProcessorENSReleaseName, snt, ensContract},
		{pathprocessorcommon.ProcessorENSRegisterName, snt, snt},
	} {
		t.Run(tc.processor+"/"+tc.token.Hex(), func(t *testing.T) {
			ctrl := gomock.NewController(t)
			processor := mockpathprocessor.NewMockPathProcessor(ctrl)
			path := &routes.Path{
				ProcessorName:       tc.processor,
				FromChain:           &params.Network{ChainID: 1, EIP1559Enabled: true},
				ToChain:             &params.Network{ChainID: 1},
				FromToken:           &tokentypes.Token{Token: &tokenlist.Token{Address: tc.token}},
				UsedContractAddress: &ensContract,
			}
			processor.EXPECT().BuildTransactionV2(gomock.Any(), int64(-1)).DoAndReturn(
				func(sendArgs *wallettypes.SendTxArgs, _ int64) (*gethtypes.Transaction, uint64, error) {
					require.Equal(t, types.Address(tc.expected), *sendArgs.To)
					return gethtypes.NewTx(&gethtypes.DynamicFeeTx{}), 0, nil
				})

			_, err := buildTxForPath(path, map[string]pathprocessor.PathProcessor{tc.processor: processor}, map[uint64]int64{},
				gethtypes.LatestSignerForChainID(common.Big1), &pathprocessor.ProcessorInputParams{})
			require.NoError(t, err)
		})
	}
}

func TestENSTxWithoutContractAddressFails(t *testing.T) {
	snt := common.HexToAddress("0x744d70FDBE2Ba4CF95131626614a1763DF805B9E")
	for _, name := range []string{pathprocessorcommon.ProcessorENSPublicKeyName, pathprocessorcommon.ProcessorENSReleaseName} {
		t.Run(name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			processor := mockpathprocessor.NewMockPathProcessor(ctrl)
			path := &routes.Path{
				ProcessorName: name,
				FromChain:     &params.Network{ChainID: 1, EIP1559Enabled: true},
				ToChain:       &params.Network{ChainID: 1},
				FromToken:     &tokentypes.Token{Token: &tokenlist.Token{Address: snt}},
			}

			_, err := buildTxForPath(path, map[string]pathprocessor.PathProcessor{name: processor}, map[uint64]int64{},
				gethtypes.LatestSignerForChainID(common.Big1), &pathprocessor.ProcessorInputParams{})
			require.Error(t, err, "a tx to the request's own address would succeed without touching ENS")
		})
	}
}
