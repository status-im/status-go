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
	PairDevices(&s.Suite, s.m, receiver)

	bob := s.newMessenger()
	_, err := bob.SendContactRequest(context.Background(), &requests.SendContactRequest{ID: s.m.IdentityPublicKeyString(), Message: "hello"})
	s.Require().NoError(err)
	received, err := WaitOnMessengerResponse(s.m, func(r *MessengerResponse) bool {
		return len(r.ActivityCenterNotifications()) > 0
	}, "contact request not received")
	s.Require().NoError(err)
	_, err = WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
		return len(r.ActivityCenterNotifications()) > 0
	}, "contact request not received by the paired device")
	s.Require().NoError(err)
	_, err = s.m.DeclineContactRequest(context.Background(), &requests.DeclineContactRequest{
		ID:        received.ActivityCenterNotifications()[0].ID,
		ContactID: bob.IdentityPublicKeyString(),
	})
	s.Require().NoError(err)
	_, err = WaitOnMessengerResponse(receiver, func(r *MessengerResponse) bool {
		for _, n := range r.ActivityCenterNotifications() {
			if n.Dismissed {
				return true
			}
		}
		return false
	}, "decline not synced to the paired device")
	s.Require().NoError(err)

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
	s.Require().True(types[protobuf.ApplicationMetadataMessage_SYNC_CONTACT_REQUEST_DECISION])

	receiver.paused.Store(true)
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
