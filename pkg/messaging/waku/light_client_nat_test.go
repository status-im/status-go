package waku

import (
	"testing"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/stretchr/testify/require"
	"github.com/waku-org/go-waku/waku/v2/node"
)

func TestLibp2pOptionsNAT(t *testing.T) {
	apply := func(opts []libp2p.Option) libp2p.Config {
		var cfg libp2p.Config
		require.NoError(t, cfg.Apply(opts...))
		return cfg
	}

	full := apply(libp2pOptions(false))
	require.True(t, full.AutoNATConfig.EnableService)
	require.NotNil(t, full.NATManager)
	require.Nil(t, full.AutoNATConfig.ForceReachability)

	light := apply(libp2pOptions(true))
	require.False(t, light.AutoNATConfig.EnableService)
	require.Nil(t, light.NATManager)
	require.NotNil(t, light.AutoNATConfig.ForceReachability)
	require.Equal(t, network.ReachabilityPrivate, *light.AutoNATConfig.ForceReachability)

	defaults := len(node.DefaultLibP2POptions)
	libp2pOptions(true)
	libp2pOptions(false)
	require.Len(t, node.DefaultLibP2POptions, defaults)
}
