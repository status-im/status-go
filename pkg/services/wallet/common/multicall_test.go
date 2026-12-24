package common

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"

	"github.com/stretchr/testify/require"
)

// Balances and block numbers are read through Multicall3, so a network without
// a known address shows no balances.
func TestMulticall3Address_KnownForEveryNetwork(t *testing.T) {
	for _, chains := range []map[uint64]bool{SupportedNetworks, SupportedTestNetworks} {
		for chainID := range chains {
			if chainID == AnvilMainnet {
				continue // a local chain, its address comes from MulticallOverrides
			}
			_, exists := Multicall3Address(chainID)
			require.True(t, exists, "chain %d", chainID)
		}
	}
}

func TestMulticall3Address(t *testing.T) {
	canonical := common.HexToAddress("0xcA11bde05977b3631167028862bE2a173976CA11")
	// The older ZKsync chains have it at another address
	zkSyncEra := common.HexToAddress("0xF9cda624FBC7e059355ce98a31693d299FaCd963")

	for chainID, expected := range map[uint64]common.Address{
		EthereumMainnet: canonical,
		ZkSyncTestnet:   canonical,
		ZkSyncMainnet:   zkSyncEra,
	} {
		address, exists := Multicall3Address(chainID)
		require.True(t, exists)
		require.Equal(t, expected, address)
	}

	_, exists := Multicall3Address(UnknownChainID)
	require.False(t, exists)
}
