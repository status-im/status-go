package delivery

import (
	"fmt"

	"github.com/libp2p/go-libp2p/core/peer"

	bindings "github.com/logos-messaging/logos-delivery-go-bindings/pkg/messaging"

	"github.com/status-im/status-go/pkg/messaging/waku/fleets"
)

// builtinPresets are the fleets logos-delivery has a built-in preset for.
var builtinPresets = map[string]bool{
	fleets.StatusProd:    true,
	fleets.StatusStaging: true,
}

// RegisterPreset registers a logos-delivery preset named after the fleet, from
// the fleet's settings, unless logos-delivery has a built-in one for it.
func RegisterPreset(fleet string) error {
	if builtinPresets[fleet] {
		return nil
	}
	info, ok := fleets.Supported()[fleet]
	if !ok {
		return fmt.Errorf("unknown fleet %q", fleet)
	}
	if err := bindings.AddPreset(fleet, FleetPreset(info)); err != nil {
		return fmt.Errorf("register the logos-delivery preset of fleet %q: %w", fleet, err)
	}
	return nil
}

// FleetPreset is the logos-delivery preset of a fleet: the Status network
// settings with the fleet's cluster id, nodes and store nodes. Its waku and
// discv5 bootstrap nodes become entry nodes, which logos-delivery sorts by
// kind: enrtree URLs, ENRs and multiaddrs.
func FleetPreset(info fleets.Info) bindings.PresetFields {
	entryNodes := []string{}
	seen := map[string]bool{}
	for _, node := range append(append([]string{}, info.WakuNodes...), info.DiscV5BootstrapNodes...) {
		if !seen[node] {
			seen[node] = true
			entryNodes = append(entryNodes, node)
		}
	}

	storeNodes := []string{}
	for _, node := range info.StoreNodes {
		peerInfo, err := node.PeerInfo()
		if err != nil {
			continue
		}
		addrs, err := peer.AddrInfoToP2pAddrs(&peerInfo)
		if err != nil {
			continue
		}
		for _, addr := range addrs {
			storeNodes = append(storeNodes, addr.String())
		}
	}

	return bindings.PresetFields{
		"clusterId":         info.ClusterID,
		"maxMessageSize":    "1024KiB",
		"shardingConf":      []uint16{32},
		"extraListenShards": []uint16{64},
		"discv5Discovery":   true,
		"entryNodes":        entryNodes,
		"storeNodes":        storeNodes,
	}
}
