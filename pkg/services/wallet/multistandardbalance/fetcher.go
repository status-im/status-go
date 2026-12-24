package multistandardbalance

//go:generate go tool mockgen -package=mock_multistandardbalance -source=fetcher.go -destination=mock/fetcher.go

import (
	"context"
	"errors"
	"strconv"

	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/go-wallet-sdk/pkg/balance/multistandardfetcher"
	"github.com/status-im/go-wallet-sdk/pkg/multicall"

	"github.com/status-im/status-go/internal/rpc/chain/ethclient"
	walletcommon "github.com/status-im/status-go/pkg/services/wallet/common"
)

// DefaultBatchSize is the maximum number of Multicall3 calls per RPC request.
// More than 2700 calls produces >1MB request body and proxy returns 413
const DefaultBatchSize = 2500

type EthClientGetter interface {
	EthClient(chainID uint64) (ethclient.EthClientInterface, error)
}

type Fetcher struct {
	ethClientGetter    EthClientGetter
	batchSize          int
	multicallOverrides map[uint64]common.Address
}

func NewFetcher(ethClientGetter EthClientGetter, batchSize int, multicallOverrides map[uint64]common.Address) *Fetcher {
	return &Fetcher{
		ethClientGetter:    ethClientGetter,
		batchSize:          batchSize,
		multicallOverrides: multicallOverrides,
	}
}

func (f *Fetcher) getMulticall3Address(chainID uint64) (common.Address, bool) {
	multicallAddr, exists := f.multicallOverrides[chainID]
	if exists {
		return multicallAddr, true
	}
	return walletcommon.Multicall3Address(chainID)
}

func (f *Fetcher) FetchBalances(ctx context.Context, chainID uint64, config multistandardfetcher.FetchConfig) (<-chan multistandardfetcher.FetchResult, error) {
	ethClient, err := f.ethClientGetter.EthClient(chainID)
	if err != nil {
		return nil, err
	}

	// Get multicall3 contract address
	multicallAddr, exists := f.getMulticall3Address(chainID)
	if !exists {
		return nil, errors.New("Multicall3 not supported on chain ID " + strconv.Itoa(int(chainID)))
	}

	resultsCh := multistandardfetcher.FetchBalances(ctx, multicallAddr, multicall.NewDirectCaller(multicallAddr, ethClient), config, f.batchSize)

	return resultsCh, nil
}
