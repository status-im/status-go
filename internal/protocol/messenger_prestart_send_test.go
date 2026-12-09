package protocol

import (
	"context"

	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
)

// Before Start there is no node to send through. Contact-code publication is
// remembered and consumed by the first online transition after Start.
func (s *MessengerSuite) TestNothingIsSentBeforeMessengerStart() {
	description := &requests.CreateCommunity{
		Membership:  protobuf.CommunityPermissions_AUTO_ACCEPT,
		Name:        "status",
		Color:       "#ffffff",
		Description: "status community description",
	}
	response, err := s.m.CreateCommunity(description, true)
	s.Require().NoError(err)
	s.Require().NotEmpty(response.Communities())
	community := response.Communities()[0]

	started := s.m.started
	s.m.started = false
	defer func() { s.m.started = started }()

	s.Require().NoError(s.m.publishContactCode())
	s.Require().True(s.m.shouldPublishContactCode)
	s.Require().NoError(s.m.sendToPairedDevices(context.Background(), common.RawMessage{}))
	s.Require().NoError(s.m.sendCurrentUserStatusToCommunity(context.Background(), community))
	s.Require().True(s.m.shouldPublishContactCode)

	s.m.started = true
	s.Require().NoError(s.m.publishContactCode())
	s.Require().True(s.m.shouldPublishContactCode)

	s.m.handleConnectionChange(true)
	s.Require().False(s.m.shouldPublishContactCode)
	s.m.handleConnectionChange(true)
	s.Require().False(s.m.shouldPublishContactCode)
}
