package protocol

import (
	"context"
	"time"

	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
)

func (s *MessengerSuite) TestSendsBeforeStartRunOnceStarted() {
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

	s.m.sendsMu.Lock()
	s.m.sendsStarted = false
	s.m.sendsMu.Unlock()

	sent := make(chan struct{}, 1)
	s.Require().NoError(s.m.whenStarted(context.Background(), func(context.Context) error {
		sent <- struct{}{}
		return nil
	}))
	s.Require().NoError(s.m.publishContactCode())
	s.Require().NoError(s.m.sendToPairedDevices(context.Background(), common.RawMessage{}))
	s.Require().NoError(s.m.sendCurrentUserStatusToCommunity(context.Background(), community))

	s.Require().Len(s.m.pendingSends, 4)
	s.Require().Empty(sent)

	s.m.startPendingSends()
	s.Require().Empty(s.m.pendingSends)
	select {
	case <-sent:
	case <-time.After(5 * time.Second):
		s.Fail("the deferred send did not run after start")
	}

	s.Require().NoError(s.m.whenStarted(context.Background(), func(context.Context) error {
		sent <- struct{}{}
		return nil
	}))
	s.Require().Len(sent, 1)
}
