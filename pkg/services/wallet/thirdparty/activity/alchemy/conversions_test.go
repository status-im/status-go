package alchemy_test

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/pkg/services/wallet/bigint"
	"github.com/status-im/status-go/pkg/services/wallet/thirdparty/activity/alchemy"
)

func TestReceivedErc20Amount(t *testing.T) {
	account := common.HexToAddress("0x1111111111111111111111111111111111111111")
	router := common.HexToAddress("0x2222222222222222222222222222222222222222")
	usdc := common.HexToAddress("0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48")
	dai := common.HexToAddress("0x6b175474e89094c44da98b954eedeac495271d0f")
	swapHash := common.HexToHash("0x01")
	otherHash := common.HexToHash("0x02")

	erc20 := func(hash common.Hash, id string, contract common.Address, to common.Address, value int64) alchemy.Transfer {
		return alchemy.Transfer{
			Category:    alchemy.TransferCategoryErc20,
			FromAddress: router,
			ToAddress:   &to,
			UniqueID:    id,
			Hash:        hash,
			RawContract: alchemy.RawContract{
				Value:   &bigint.VarHexBigInt{Int: big.NewInt(value)},
				Address: &contract,
			},
		}
	}
	sentEth := alchemy.Transfer{
		Category:    alchemy.TransferCategoryExternal,
		FromAddress: account,
		ToAddress:   &router,
		UniqueID:    "eth",
		Hash:        swapHash,
		RawContract: alchemy.RawContract{Value: &bigint.VarHexBigInt{Int: big.NewInt(2000)}},
	}

	received := erc20(swapHash, "log:1", usdc, account, 4885480)

	require.Zero(t, alchemy.ReceivedErc20Amount(nil, swapHash, account, usdc).Sign())
	require.Zero(t, alchemy.ReceivedErc20Amount([]alchemy.Transfer{sentEth}, swapHash, account, usdc).Sign())
	require.Equal(t, big.NewInt(4885480), alchemy.ReceivedErc20Amount([]alchemy.Transfer{sentEth, received}, swapHash, account, usdc))

	t.Run("ignores other tokens, recipients and transactions", func(t *testing.T) {
		transfers := []alchemy.Transfer{
			erc20(swapHash, "log:2", dai, account, 7),
			erc20(swapHash, "log:3", usdc, router, 7),
			erc20(otherHash, "log:4", usdc, account, 7),
		}
		require.Zero(t, alchemy.ReceivedErc20Amount(transfers, swapHash, account, usdc).Sign())
	})

	t.Run("counts a transfer stored twice once", func(t *testing.T) {
		require.Equal(t, big.NewInt(4885480), alchemy.ReceivedErc20Amount([]alchemy.Transfer{received, received}, swapHash, account, usdc))
	})

	t.Run("sums separate transfers", func(t *testing.T) {
		transfers := []alchemy.Transfer{received, erc20(swapHash, "log:5", usdc, account, 20)}
		require.Equal(t, big.NewInt(4885500), alchemy.ReceivedErc20Amount(transfers, swapHash, account, usdc))
	})

}
