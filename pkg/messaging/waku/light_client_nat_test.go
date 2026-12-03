package waku

import (
	"testing"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/stretchr/testify/suite"
	"github.com/waku-org/go-waku/waku/v2/node"
)

type Libp2pOptionsSuite struct {
	suite.Suite
}

func TestLibp2pOptionsSuite(t *testing.T) {
	suite.Run(t, new(Libp2pOptionsSuite))
}

func (s *Libp2pOptionsSuite) apply(opts []libp2p.Option) libp2p.Config {
	var cfg libp2p.Config
	s.Require().NoError(cfg.Apply(opts...))
	return cfg
}

func (s *Libp2pOptionsSuite) TestFullNodeKeepsNAT() {
	cfg := s.apply(libp2pOptions(false))
	s.True(cfg.AutoNATConfig.EnableService)
	s.NotNil(cfg.NATManager)
	s.Nil(cfg.AutoNATConfig.ForceReachability)
}

func (s *Libp2pOptionsSuite) TestLightClientDropsNAT() {
	cfg := s.apply(libp2pOptions(true))
	s.False(cfg.AutoNATConfig.EnableService)
	s.Nil(cfg.NATManager)
	s.Require().NotNil(cfg.AutoNATConfig.ForceReachability)
	s.Equal(network.ReachabilityPrivate, *cfg.AutoNATConfig.ForceReachability)
}

func (s *Libp2pOptionsSuite) TestDefaultsUntouched() {
	n := len(node.DefaultLibP2POptions)
	libp2pOptions(true)
	libp2pOptions(false)
	s.Len(node.DefaultLibP2POptions, n)
}
