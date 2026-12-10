package protocol

import (
	"context"

	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/identity"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/pkg/pubsub"
)

func (s *MessengerPairingSuite) TestPairingReplaySendsNothing() {
	receiver := s.anotherMessenger()
	PairDevices(&s.Suite, receiver, s.m)

	response, err := s.m.CreateCommunity(&requests.CreateCommunity{
		Membership:  protobuf.CommunityPermissions_AUTO_ACCEPT,
		Name:        "status",
		Color:       "#ffffff",
		Description: "status community description",
	}, true)
	s.Require().NoError(err)
	s.Require().Len(response.Communities(), 1)
	communityID := response.Communities()[0].ID()
	s.Require().NoError(s.m.SetProfileShowcasePreferences(&identity.ProfileShowcasePreferences{}, false))

	var rawMessages []*protobuf.RawMessage
	types := map[protobuf.ApplicationMetadataMessage_Type]bool{}
	collector := func(_ context.Context, raw common.RawMessage) (common.RawMessage, error) {
		rawMessages = append(rawMessages, &protobuf.RawMessage{Payload: raw.Payload, MessageType: raw.MessageType})
		types[raw.MessageType] = true
		return raw, nil
	}
	s.Require().NoError(s.m.SyncDevices(context.Background(), "", "", false, collector))
	s.Require().True(types[protobuf.ApplicationMetadataMessage_SYNC_INSTALLATION_COMMUNITY])
	s.Require().True(types[protobuf.ApplicationMetadataMessage_SYNC_PROFILE_SHOWCASE_PREFERENCES])

	events, unsubscribe := pubsub.Subscribe[common.MessageEvent](receiver.sender.Publisher(), 100)
	defer unsubscribe()

	s.Require().NoError(receiver.HandleSyncRawMessages(rawMessages))

	community, err := receiver.communitiesManager.GetByID(communityID)
	s.Require().NoError(err)
	s.Require().True(community.Joined())

	for {
		select {
		case event := <-events:
			if event.ScheduledMessage != nil {
				s.Failf("replay sent a message", "type %s", event.ScheduledMessage.RawMessage.MessageType)
			}
		default:
			return
		}
	}
}
