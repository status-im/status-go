package waku

import (
	"github.com/libp2p/go-libp2p"
	"github.com/waku-org/go-waku/waku/v2/node"
)

// libp2pOptions returns go-waku's default libp2p options plus NAT handling.
// A light client runs no AutoNAT service, maps no ports and takes private
// reachability as given instead of probing for it. A filter push after the
// connection dropped can no longer redial the client; the next ping reopens it.
func libp2pOptions(lightClient bool) []libp2p.Option {
	opts := append([]libp2p.Option{}, node.DefaultLibP2POptions...)
	if !lightClient {
		return append(opts, libp2p.NATPortMap())
	}
	return append(opts, disableNATService, libp2p.ForceReachabilityPrivate())
}

// disableNATService undoes libp2p.EnableNATService from the go-waku defaults.
func disableNATService(cfg *libp2p.Config) error {
	cfg.AutoNATConfig.EnableService = false
	return nil
}
