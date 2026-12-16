package ensresolver

import (
	"errors"

	"github.com/ethereum/go-ethereum/common"

	walletCommon "github.com/status-im/status-go/pkg/services/wallet/common"
)

var errorNotAvailableOnChainID = errors.New("nameWrapper contract address not available for chainID")

var contractAddressByChainID = map[uint64]common.Address{
	walletCommon.EthereumMainnet: common.HexToAddress("0xD4416b13d2b3a9aBae7AcD5D6C2BbDBE25686401"), // mainnet
	walletCommon.EthereumSepolia: common.HexToAddress("0x0635513f179D50A207757E05759CbD106d7dFcE8"), // sepolia testnet
}

// GetNameWrapperAddress returns the address of the ENS Name Wrapper contract for a given chain ID.
// source: https://docs.ens.domains/wrapper/contracts/
func NameWrapperContractAddress(chainID uint64) (common.Address, error) {
	addr, exists := contractAddressByChainID[chainID]
	if !exists {
		return *new(common.Address), errorNotAvailableOnChainID
	}
	return addr, nil
}

// ensV1ResolverByChainID is the read-only resolver through which ENSv2 serves names
// still held by the ENS v1 registry.
// source: https://github.com/ensdomains/contracts-v2/tree/main/contracts/docs/addresses
var ensV1ResolverByChainID = map[uint64]common.Address{
	walletCommon.EthereumMainnet: common.HexToAddress("0x394d8eb4a4fdf599384deab25f31d111d755c398"),
	walletCommon.EthereumSepolia: common.HexToAddress("0x551480f1492c616526badad2c84ae3e13524c9f6"),
}

// universalHelperByChainID finds owners of ENSv2 names.
// source: https://github.com/ensdomains/contracts-v2/tree/main/contracts/docs/addresses
var universalHelperByChainID = map[uint64]common.Address{
	walletCommon.EthereumMainnet: common.HexToAddress("0x46ae127d14683ac74ef151e46ae2117a1a25c676"),
	walletCommon.EthereumSepolia: common.HexToAddress("0x11965c28990f0004ee4bc83a00421bd6e1b8e4f1"),
}
