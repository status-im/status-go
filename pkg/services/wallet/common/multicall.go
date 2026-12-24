package common

import (
	"github.com/ethereum/go-ethereum/common"

	"github.com/status-im/go-wallet-sdk/pkg/contracts/multicall3"
)

// additionalMulticall3Addresses are deployments that go-wallet-sdk does not list yet.
var additionalMulticall3Addresses = map[uint64]common.Address{
	ZkSyncTestnet: common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11"),
}

// Multicall3Address returns the address of the Multicall3 contract on chainID.
func Multicall3Address(chainID uint64) (common.Address, bool) {
	if address, exists := multicall3.GetMulticall3Address(int64(chainID)); exists {
		return address, true
	}
	address, exists := additionalMulticall3Addresses[chainID]
	return address, exists
}
