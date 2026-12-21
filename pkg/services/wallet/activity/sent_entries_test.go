package activity

import (
	"context"
	"database/sql"
	"encoding/json"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	eth "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/status-im/status-go/params"
	ac "github.com/status-im/status-go/pkg/services/wallet/activity/common"
	"github.com/status-im/status-go/pkg/services/wallet/bigint"
	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
	pathProcessorCommon "github.com/status-im/status-go/pkg/services/wallet/router/pathprocessor/common"
	"github.com/status-im/status-go/pkg/services/wallet/router/routes"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty/activity/alchemy"
	wsdktypes "github.com/status-im/status-go/pkg/services/wallet/token/tokenlist"
	tokentypes "github.com/status-im/status-go/pkg/services/wallet/token/types"
)

func TestGetSentActivityTypeForSwapBridgeProcessors(t *testing.T) {
	for _, name := range []string{pathProcessorCommon.ProcessorLiFiName, pathProcessorCommon.ProcessorRelayName} {
		sameChain := &routes.Path{
			ProcessorName: name,
			FromChain:     &params.Network{ChainID: 1},
			ToChain:       &params.Network{ChainID: 1},
		}
		require.Equal(t, ac.SwapAT, getSentActivityType(sameChain, false), name)

		crossChain := &routes.Path{
			ProcessorName: name,
			FromChain:     &params.Network{ChainID: 1},
			ToChain:       &params.Network{ChainID: 10},
		}
		require.Equal(t, ac.BridgeAT, getSentActivityType(crossChain, false), name)
		require.Equal(t, ac.ApproveAT, getSentActivityType(crossChain, true), name)
	}
}

func TestSentSwapShowsIndexedReceivedAmount(t *testing.T) {
	const timestamp = 1700000000
	usdc := &tokentypes.Token{Token: &wsdktypes.Token{
		Address: eth.HexToAddress("0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"),
		ChainID: 1,
	}}
	sold := big.NewInt(2_000_000_000_000_000)
	quoted := big.NewInt(4_890_435)
	received := big.NewInt(4_885_480)

	tx := createEthereumTransaction(TestExternalAddr, sold)
	hash := tx.Hash()

	saveSent := func(t *testing.T, db *sql.DB, toToken *tokentypes.Token) {
		path := createRouterPath(TestEthereumChainToken, toToken, sold)
		path.ProcessorName = pathProcessorCommon.ProcessorRelayName
		path.ToChain = &params.Network{ChainID: toToken.ChainID}
		path.AmountOut = (*hexutil.Big)(quoted)
		input := createRouteInputParams("uuid", TestSenderAddr, TestSenderAddr, sold, TestEthereumChainToken.Key(), toToken.Key())
		saveRouteData(t, db, input, path, createTransactionData(TestSenderAddr, TestExternalAddr, sold, hash, tx))
		saveTrackedTransaction(t, db, TestEthereumChainToken.ChainID, hash, timestamp)
	}

	saveIndexedErc20 := func(t *testing.T, db *sql.DB, contract eth.Address, value *big.Int) {
		transfer := alchemy.Transfer{
			Category:    alchemy.TransferCategoryErc20,
			BlockNum:    &bigint.VarHexBigInt{Int: big.NewInt(TestBlockNumber)},
			FromAddress: TestExternalAddr,
			ToAddress:   &TestSenderAddr,
			UniqueID:    hash.Hex() + ":log:1",
			Hash:        hash,
			RawContract: alchemy.RawContract{Value: &bigint.VarHexBigInt{Int: value}, Address: &contract},
			Metadata:    alchemy.Metadata{BlockTimestamp: time.Unix(timestamp, 0)},
		}
		require.NoError(t, alchemy.NewPersistence(db).SaveTransfers([]alchemy.Transfer{transfer}, 1, TestSenderAddr))
	}

	swapEntry := func(t *testing.T, db *sql.DB) Entry {
		deps := FilterDependencies{db: db, tokenSymbols: func(tokens []ac.Token) []string { return make([]string, len(tokens)) }}
		ids, err := getTransactionsOrder(context.Background(), db, []eth.Address{TestSenderAddr}, []walletCommon.ChainID{1}, Filter{}, DefaultOffset, DefaultLimit)
		require.NoError(t, err)
		entries, err := getEntriesByTransactionIDs(context.Background(), deps, ids)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, ac.SwapAT, entries[0].activityType)
		require.NotNil(t, entries[0].tokenIn)
		require.Equal(t, ac.Erc20, entries[0].tokenIn.TokenType)
		return entries[0]
	}

	amountIn := func(t *testing.T, db *sql.DB) *big.Int {
		return swapEntry(t, db).amountIn.ToInt()
	}

	t.Run("quote until the transfers are indexed", func(t *testing.T) {
		db, cleanup := setupTestDB(t)
		defer cleanup()
		saveSent(t, db, usdc)
		entry := swapEntry(t, db)
		require.Equal(t, usdc.Address, entry.tokenIn.Address)
		require.Equal(t, quoted, entry.amountIn.ToInt())
	})

	t.Run("received amount once indexed", func(t *testing.T) {
		db, cleanup := setupTestDB(t)
		defer cleanup()
		saveSent(t, db, usdc)
		insertTestAlchemyTransfer(t, db, TestSenderAddr, hash, timestamp, 0.002, TestEthereumChainToken, TestSenderAddr, TestExternalAddr)
		saveIndexedErc20(t, db, usdc.Address, received)
		entry := swapEntry(t, db)
		require.Equal(t, usdc.Address, entry.tokenIn.Address)
		require.Equal(t, received, entry.amountIn.ToInt())
		require.NotEqual(t, quoted, entry.amountIn.ToInt())

		payload, err := json.Marshal(&entry)
		require.NoError(t, err)
		var decoded struct {
			ActivityType ac.Type   `json:"activityType"`
			AmountIn     string    `json:"amountIn"`
			TokenIn      *ac.Token `json:"tokenIn"`
		}
		require.NoError(t, json.Unmarshal(payload, &decoded))
		require.Equal(t, ac.SwapAT, decoded.ActivityType)
		require.NotNil(t, decoded.TokenIn)
		require.Equal(t, usdc.Address, decoded.TokenIn.Address)
		require.Equal(t, hexutil.EncodeBig(received), decoded.AmountIn)
	})

	t.Run("quote when another token arrived", func(t *testing.T) {
		db, cleanup := setupTestDB(t)
		defer cleanup()
		saveSent(t, db, usdc)
		saveIndexedErc20(t, db, TestExternalAddr2, received)
		require.Equal(t, quoted, amountIn(t, db))
	})

	t.Run("quote when a stored transfer cannot be read", func(t *testing.T) {
		db, cleanup := setupTestDB(t)
		defer cleanup()
		saveSent(t, db, usdc)
		_, err := db.Exec("INSERT INTO fetched_alchemy_transfers (transfer, chain_id, address) VALUES (?, 1, ?)",
			`{"hash":"`+hash.Hex()+`","from":1}`, TestSenderAddr)
		require.NoError(t, err)
		require.Equal(t, quoted, amountIn(t, db))
	})

	t.Run("quote for a native output", func(t *testing.T) {
		db, cleanup := setupTestDB(t)
		defer cleanup()
		saveSent(t, db, TestEthereumChainToken)
		saveIndexedErc20(t, db, TestEthereumChainToken.Address, received)

		deps := FilterDependencies{db: db, tokenSymbols: func(tokens []ac.Token) []string { return make([]string, len(tokens)) }}
		ids, err := getTransactionsOrder(context.Background(), db, []eth.Address{TestSenderAddr}, []walletCommon.ChainID{1}, Filter{}, DefaultOffset, DefaultLimit)
		require.NoError(t, err)
		entries, err := getEntriesByTransactionIDs(context.Background(), deps, ids)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, ac.SwapAT, entries[0].activityType)
		require.Equal(t, quoted, entries[0].amountIn.ToInt())
	})

	t.Run("bridge keeps the quote", func(t *testing.T) {
		db, cleanup := setupTestDB(t)
		defer cleanup()
		bridged := &tokentypes.Token{Token: &wsdktypes.Token{Address: usdc.Address, ChainID: 10}}
		saveSent(t, db, bridged)
		saveIndexedErc20(t, db, usdc.Address, received)

		deps := FilterDependencies{db: db, tokenSymbols: func(tokens []ac.Token) []string { return make([]string, len(tokens)) }}
		ids, err := getTransactionsOrder(context.Background(), db, []eth.Address{TestSenderAddr}, []walletCommon.ChainID{1}, Filter{}, DefaultOffset, DefaultLimit)
		require.NoError(t, err)
		entries, err := getEntriesByTransactionIDs(context.Background(), deps, ids)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, ac.BridgeAT, entries[0].activityType)
		require.Equal(t, quoted, entries[0].amountIn.ToInt())
	})
}

func TestGetSentSwapProvider(t *testing.T) {
	for _, name := range []string{
		pathProcessorCommon.ProcessorRelayName,
		pathProcessorCommon.ProcessorLiFiName,
		pathProcessorCommon.ProcessorSwapParaswapName,
	} {
		provider := getSentSwapProvider(&routes.Path{ProcessorName: name})
		require.NotNil(t, provider, name)
		require.Equal(t, name, *provider)
	}

	for _, name := range []string{
		pathProcessorCommon.ProcessorTransferName,
		pathProcessorCommon.ProcessorBridgeHopName,
		pathProcessorCommon.ProcessorERC721Name,
		"",
	} {
		require.Nil(t, getSentSwapProvider(&routes.Path{ProcessorName: name}), name)
	}
}
