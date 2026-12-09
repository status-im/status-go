package protocol

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	multiaccountscommon "github.com/status-im/status-go/internal/db/multiaccounts/common"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/pkg/messaging"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

func TestMessengerContactRequestSuite(t *testing.T) {
	suite.Run(t, new(MessengerContactRequestSuite))
}

type MessengerContactRequestSuite struct {
	MessengerBaseTestSuite
}

func (s *MessengerContactRequestSuite) findFirstByContentType(messages []*common.Message, contentType protobuf.ChatMessage_ContentType) *common.Message {
	return FindFirstByContentType(messages, contentType)
}

func (s *MessengerContactRequestSuite) sendContactRequestWithState(request *requests.SendContactRequest, messenger *Messenger, requestState common.ContactRequestState, mutualState bool) *MessengerResponse {
	s.T().Log("sendContactRequest", zap.String("sender", messenger.IdentityPublicKeyString()), zap.String("receiver", request.ID))

	// Send contact request
	resp, err := messenger.SendContactRequest(context.Background(), request)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check CR and mutual state update messages
	s.Require().Len(resp.Messages(), 2)

	mutualStateUpdate := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_SENT)
	s.Require().NotNil(mutualStateUpdate)

	s.Require().NotNil(mutualStateUpdate.ID)
	s.Require().Equal(mutualStateUpdate.From, messenger.myHexIdentity())
	s.Require().Equal(mutualStateUpdate.ChatId, request.ID)
	s.Require().Equal(mutualStateUpdate.Text, fmt.Sprintf(outgoingMutualStateEventSentDefaultText, request.ID))

	contactRequest := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequest)

	s.Require().Equal(requestState, contactRequest.ContactRequestState)
	s.Require().Equal(request.Message, contactRequest.Text)

	// Check pending notification
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(ActivityCenterNotificationTypeContactRequest, resp.ActivityCenterNotifications()[0].Type)
	s.Require().Equal(contactRequest.ID, resp.ActivityCenterNotifications()[0].Message.ID)
	s.Require().Equal(contactRequest.ContactRequestState, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Read, true)

	// Check contacts
	s.Require().Len(resp.Contacts, 1)
	contact := resp.Contacts[0]
	s.Require().Equal(mutualState, contact.Mutual())

	// Make sure it's not returned as coming from us
	contactRequests, _, err := messenger.PendingContactRequests("", 10)
	s.Require().NoError(err)
	if len(contactRequests) > 0 {
		s.Require().Equal(request.ID, contactRequests[0].LocalChatID)
	}

	// Make sure contact is added on the sender side
	addedContacts := messenger.AddedContacts()
	s.Require().Len(addedContacts, 1)
	s.Require().Equal(contacts.ContactRequestStateSent, addedContacts[0].ContactRequestLocalState)
	s.Require().NotNil(addedContacts[0].DisplayName)

	// Check contact's primary name matches notification's name
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Name, addedContacts[0].PrimaryName())

	// A contact request is a system message, not an own send
	chat, ok := messenger.allChats.Load(request.ID)
	s.Require().True(ok)
	s.Require().Equal(int64(0), chat.LastOwnMessageTimestamp)

	return resp
}

func (s *MessengerContactRequestSuite) sendContactRequest(request *requests.SendContactRequest, messenger *Messenger) *MessengerResponse {
	return s.sendContactRequestWithState(request, messenger, common.ContactRequestStatePending, false)
}

func (s *MessengerContactRequestSuite) receiveContactRequest(messageText string, theirMessenger *Messenger) *common.Message {
	s.T().Log("receiveContactRequest", zap.String("receiver", theirMessenger.IdentityPublicKeyString()))

	// Wait for the message to reach its destination
	resp, err := WaitOnMessengerResponse(
		theirMessenger,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) == 1 && len(r.Messages()) >= 2 && len(r.ActivityCenterNotifications()) == 1
		},
		"no messages",
	)

	// Check contact request has been received
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check CR and mutual state update messages
	s.Require().Len(resp.Messages(), 2)

	contactRequest := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequest)

	s.Require().Equal(common.ContactRequestStatePending, contactRequest.ContactRequestState)
	s.Require().Equal(messageText, contactRequest.Text)

	mutualStateUpdate := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_SENT)
	s.Require().NotNil(mutualStateUpdate)

	s.Require().Equal(mutualStateUpdate.From, contactRequest.From)
	s.Require().Equal(mutualStateUpdate.ChatId, contactRequest.From)
	s.Require().Equal(mutualStateUpdate.Text, fmt.Sprintf(incomingMutualStateEventSentDefaultText, contactRequest.From))

	// Check activity center notification is of the right type
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(ActivityCenterNotificationTypeContactRequest, resp.ActivityCenterNotifications()[0].Type)
	s.Require().Equal(contactRequest.ID, resp.ActivityCenterNotifications()[0].Message.ID)
	s.Require().Equal(contactRequest.ContactRequestState, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Read, false)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Accepted, false)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Dismissed, false)

	notifications, err := theirMessenger.ActivityCenterNotifications(ActivityCenterNotificationsRequest{
		Cursor:        "",
		Limit:         10,
		ActivityTypes: []ActivityCenterType{ActivityCenterNotificationTypeContactRequest},
		ReadType:      ActivityCenterQueryParamsReadUnread,
	},
	)
	s.Require().NoError(err)
	s.Require().Len(notifications.Notifications, 1)
	s.Require().Equal(contactRequest.ID, notifications.Notifications[0].Message.ID)
	s.Require().Equal(contactRequest.ContactRequestState, notifications.Notifications[0].Message.ContactRequestState)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	contact := resp.Contacts[0]
	s.Require().Equal(contacts.ContactRequestStateReceived, contact.ContactRequestRemoteState)

	// Check contact's primary name matches notification's name
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Name, contact.PrimaryName())

	// Make sure it's the latest pending contact requests
	contactRequests, _, err := theirMessenger.PendingContactRequests("", 10)
	s.Require().NoError(err)
	s.Require().Greater(len(contactRequests), 0)
	s.Require().Equal(contactRequests[0].ID, contactRequest.ID)

	// Confirm latest pending contact request
	resp, err = theirMessenger.GetLatestContactRequestForContact(contactRequest.From)
	s.Require().NoError(err)
	s.Require().Len(resp.Messages(), 1)
	s.Require().Equal(contactRequest.ID, resp.Messages()[0].ID)
	s.Require().Equal(common.ContactRequestStatePending, resp.Messages()[0].ContactRequestState)

	return contactRequest
}

// This function partially logs given MessengerResponse with description.
// This is helpful for testing response content during long tests.
// Logged contents: Messages, Contacts, ActivityCenterNotifications
func (s *MessengerContactRequestSuite) logResponse(response *MessengerResponse, description string) {
	s.T().Log("MessengerResponse", zap.String("description", description))

	for i, message := range response.Messages() {
		s.T().Log("message",
			zap.Int("index", i),
			zap.String("Text", message.Text),
			zap.Any("ContentType", message.ContentType),
		)
	}

	for i, contact := range response.Contacts {
		s.T().Log("contact",
			zap.Int("index", i),
			zap.Bool("Blocked", contact.Blocked),
			zap.Bool("Removed", contact.Removed),
			zap.Any("crRemoteState", contact.ContactRequestLocalState),
			zap.Any("crLocalState", contact.ContactRequestRemoteState),
		)
	}

	for i, notification := range response.ActivityCenterNotifications() {
		messageText := ""
		if notification.Message != nil {
			messageText = notification.Message.Text
		}
		s.T().Log("acNotification",
			zap.Int("index", i),
			zap.Any("id", notification.ID),
			zap.Any("Type", notification.Type),
			zap.String("Message", messageText),
			zap.String("Name", notification.Name),
			zap.String("Author", notification.Author),
		)
	}
}

func (s *MessengerContactRequestSuite) acceptContactRequest(contactRequest *common.Message, sender *Messenger, receiver *Messenger) {
	s.T().Log("acceptContactRequest",
		zap.String("sender", sender.IdentityPublicKeyString()),
		zap.String("receiver", receiver.IdentityPublicKeyString()))

	// Accept contact request, receiver side
	resp, err := receiver.AcceptContactRequest(context.Background(), &requests.AcceptContactRequest{ID: cryptotypes.Hex2Bytes(contactRequest.ID), ContactID: contactRequest.From})
	s.Require().NoError(err)

	// Check updated contact request message and mutual state update
	s.Require().NotNil(resp)
	s.Require().Len(resp.Messages(), 2)

	contactRequestMsg := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)

	mutualStateUpdate := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_ACCEPTED)
	s.Require().NotNil(mutualStateUpdate)

	s.Require().Equal(contactRequestMsg.ID, contactRequest.ID)
	s.Require().Equal(common.ContactRequestStateAccepted, contactRequestMsg.ContactRequestState)

	s.Require().Equal(mutualStateUpdate.ChatId, contactRequestMsg.From)
	s.Require().Equal(mutualStateUpdate.From, contactRequestMsg.ChatId)
	s.Require().Equal(mutualStateUpdate.Text, fmt.Sprintf(outgoingMutualStateEventAcceptedDefaultText, contactRequestMsg.From))

	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].ID.String(), contactRequest.ID)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)
	s.Require().Equal(common.ContactRequestStateAccepted, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	s.Require().True(resp.Contacts[0].Mutual())

	// Check contact's primary name matches notification's name
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Name, resp.Contacts[0].PrimaryName())

	// Check we have active chat in the response
	s.Require().Len(resp.Chats(), 1)
	s.Require().True(resp.Chats()[0].Active)

	// Make sure the sender is added to our contacts
	addedContacts := receiver.AddedContacts()
	s.Require().Len(addedContacts, 1)

	// Make sure we consider them a mutual contact, receiver side
	mutualContacts := receiver.MutualContacts()
	s.Require().Len(mutualContacts, 1)

	// Confirm latest pending contact request
	resp, err = receiver.GetLatestContactRequestForContact(sender.IdentityPublicKeyString())
	s.Require().NoError(err)
	s.Require().Len(resp.Messages(), 1)
	s.Require().Equal(contactRequest.ID, resp.Messages()[0].ID)
	s.Require().Equal(common.ContactRequestStateAccepted, resp.Messages()[0].ContactRequestState)

	// Wait for the message to reach its destination
	resp, err = WaitOnMessengerResponse(sender,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) == 1 && len(r.Messages()) == 2
		},
		"contact request acceptance not received",
	)
	s.logResponse(resp, "acceptContactRequest")
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check activity center notification is of the right type
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(ActivityCenterNotificationTypeContactRequest, resp.ActivityCenterNotifications()[0].Type)
	s.Require().Equal(common.ContactRequestStateAccepted, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Read, true)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Accepted, true)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Dismissed, false)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)

	// Make sure the message is updated, sender side
	s.Require().Len(resp.Messages(), 2)

	contactRequestMsg = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)

	mutualStateUpdate = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_ACCEPTED)
	s.Require().NotNil(mutualStateUpdate)

	s.Require().Equal(contactRequest.ID, contactRequestMsg.ID)
	s.Require().Equal(contactRequest.Text, contactRequestMsg.Text)
	s.Require().Equal(common.ContactRequestStateAccepted, contactRequestMsg.ContactRequestState)

	s.Require().Equal(mutualStateUpdate.From, contactRequestMsg.ChatId)
	s.Require().Equal(mutualStateUpdate.ChatId, contactRequestMsg.ChatId)
	s.Require().Equal(mutualStateUpdate.Text, fmt.Sprintf(incomingMutualStateEventAcceptedDefaultText, contactRequestMsg.ChatId))

	// Make sure we consider them a mutual contact, sender side
	mutualContacts = s.m.MutualContacts()
	s.Require().Len(mutualContacts, 1)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	contact := resp.Contacts[0]
	s.Require().True(contact.Mutual())

	// Check contact's primary name matches notification's name
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Name, contact.PrimaryName())

	// Sender's side chat should be active after the accepting the CR
	chat, ok := s.m.allChats.Load(contact.ID)
	s.Require().True(ok)
	s.Require().NotNil(chat)
	s.Require().True(chat.Active)

	// Receiver's side chat should be also active after the accepting the CR
	myID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))
	chat, ok = receiver.allChats.Load(myID)
	s.Require().True(ok)
	s.Require().NotNil(chat)
	s.Require().True(chat.Active)
}

func (s *MessengerContactRequestSuite) checkMutualContact(messenger *Messenger, contactPublicKey string) {
	addedContacts := messenger.AddedContacts()
	s.Require().Len(addedContacts, 1)
	contact := addedContacts[0]
	s.Require().Equal(contactPublicKey, contact.ID)
	s.Require().True(contact.Mutual())
}

func (s *MessengerContactRequestSuite) createContactRequest(contactPublicKey string, messageText string) *requests.SendContactRequest {
	return &requests.SendContactRequest{
		ID:      contactPublicKey,
		Message: messageText,
	}
}

func (s *MessengerContactRequestSuite) declineContactRequest(contactRequest *common.Message, theirMessenger *Messenger) {
	// Dismiss contact request, receiver side
	resp, err := theirMessenger.DeclineContactRequest(context.Background(), &requests.DeclineContactRequest{ID: cryptotypes.Hex2Bytes(contactRequest.ID), ContactID: contactRequest.From})
	s.Require().NoError(err)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	s.Require().Equal(contacts.ContactRequestStateDismissed, resp.Contacts[0].ContactRequestLocalState)

	// Make sure the message is updated
	s.Require().NotNil(resp)
	s.Require().Len(resp.Messages(), 1)
	s.Require().Equal(resp.Messages()[0].ID, contactRequest.ID)
	s.Require().Equal(common.ContactRequestStateDismissed, resp.Messages()[0].ContactRequestState)

	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].ID.String(), contactRequest.ID)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Read, true)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Accepted, false)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Dismissed, true)
	s.Require().Equal(common.ContactRequestStateDismissed, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)

	// Check contact's primary name matches notification's name
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Name, resp.Contacts[0].PrimaryName())

	// Make sure the sender is not added to our contacts
	addedContacts := theirMessenger.AddedContacts()
	s.Require().Len(addedContacts, 0)
}

func (s *MessengerContactRequestSuite) retractContactRequest(contactID string, theirMessenger *Messenger) {
	resp, err := s.m.RetractContactRequest(&requests.RetractContactRequest{ID: cryptotypes.Hex2Bytes(contactID)})
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Require().Len(resp.Contacts, 1)
	s.Require().False(resp.Contacts[0].HasAddedUs())
	s.Require().False(resp.Contacts[0].Added())

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	s.Require().Equal(contacts.ContactRequestStateNone, resp.Contacts[0].ContactRequestLocalState)
	s.Require().Equal(contacts.ContactRequestStateNone, resp.Contacts[0].ContactRequestRemoteState)

	// Check outgoing mutual state message
	s.Require().Len(resp.Messages(), 1)
	mutualStateUpdate := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_REMOVED)
	s.Require().NotNil(mutualStateUpdate)

	myID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))
	s.Require().Equal(mutualStateUpdate.From, myID)
	s.Require().Equal(mutualStateUpdate.ChatId, contactID)
	s.Require().Equal(mutualStateUpdate.Text, fmt.Sprintf(outgoingMutualStateEventRemovedDefaultText, contactID))

	// Wait for the message to reach its destination
	resp, err = WaitOnMessengerResponse(
		theirMessenger,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) > 0 && len(r.ActivityCenterNotifications()) == 1
		},
		"no messages",
	)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Require().Len(resp.Contacts, 1)

	s.Require().Equal(myID, resp.Contacts[0].ID)

	s.Require().False(resp.Contacts[0].Added())
	s.Require().False(resp.Contacts[0].HasAddedUs())
	s.Require().Equal(contacts.ContactRequestStateNone, resp.Contacts[0].ContactRequestLocalState)
	s.Require().Equal(contacts.ContactRequestStateNone, resp.Contacts[0].ContactRequestRemoteState)

	// Check pending notification
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(ActivityCenterNotificationTypeContactRemoved, resp.ActivityCenterNotifications()[0].Type)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Read, false)

	// Check incoming mutual state message
	s.Require().Len(resp.Messages(), 1)
	mutualStateUpdate = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_REMOVED)
	s.Require().NotNil(mutualStateUpdate)

	s.Require().Equal(mutualStateUpdate.From, myID)
	s.Require().Equal(mutualStateUpdate.ChatId, myID)
	s.Require().Equal(mutualStateUpdate.Text, fmt.Sprintf(incomingMutualStateEventRemovedDefaultText, myID))
}

func (s *MessengerContactRequestSuite) syncInstallationContactV2FromContact(contact *contacts.Contact) protobuf.SyncInstallationContactV2 {
	return protobuf.SyncInstallationContactV2{
		LastUpdatedLocally:        contact.LastUpdatedLocally,
		LastUpdated:               contact.LastUpdated,
		Id:                        contact.ID,
		DisplayName:               contact.DisplayName,
		EnsName:                   contact.EnsName,
		LocalNickname:             contact.LocalNickname,
		Added:                     contact.Added(),
		Blocked:                   contact.Blocked,
		Muted:                     false,
		HasAddedUs:                contact.HasAddedUs(),
		Removed:                   contact.Removed,
		ContactRequestLocalState:  int64(contact.ContactRequestLocalState),
		ContactRequestRemoteState: int64(contact.ContactRequestRemoteState),
		ContactRequestRemoteClock: int64(contact.ContactRequestRemoteClock),
		ContactRequestLocalClock:  int64(contact.ContactRequestLocalClock),
		VerificationStatus:        int64(contact.VerificationStatus),
		TrustStatus:               int64(contact.TrustStatus),
	}
}

func (s *MessengerContactRequestSuite) TestReceiveAndAcceptContactRequest() { //nolint: unused
	messageText := "hello!"

	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, s.m)
	contactRequest := s.receiveContactRequest(messageText, theirMessenger)
	s.acceptContactRequest(contactRequest, s.m, theirMessenger)
}

func (s *MessengerContactRequestSuite) TestReceiveAndDismissContactRequest() {
	messageText := "hello!"

	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, s.m)
	contactRequest := s.receiveContactRequest(messageText, theirMessenger)
	s.declineContactRequest(contactRequest, theirMessenger)
}

func (s *MessengerContactRequestSuite) TestReceiveAcceptAndRetractContactRequest() { //nolint: unused
	messageText := "hello!"

	theirMessenger := s.newMessenger()

	s.Require().NoError(theirMessenger.settings.SaveSettingField(settings.MutualContactEnabled, true))

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, s.m)
	contactRequest := s.receiveContactRequest(messageText, theirMessenger)
	s.acceptContactRequest(contactRequest, s.m, theirMessenger)
	s.retractContactRequest(contactID, theirMessenger)
}

// The scenario tested is as follow:
//  1. Repeat 5 times:
//     2.1) Alice sends a contact request to Bob
//     2.2) Bob accepts the contact request
//     2.3) Alice removes bob from contacts
func (s *MessengerContactRequestSuite) TestAcceptCRRemoveAndRepeat() {
	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))

	for i := 0; i < 5; i++ {
		messageText := fmt.Sprintf("hello %d", i)
		request := &requests.SendContactRequest{
			ID:      contactID,
			Message: messageText,
		}
		s.sendContactRequest(request, s.m)
		contactRequest := s.receiveContactRequest(messageText, theirMessenger)
		s.acceptContactRequest(contactRequest, s.m, theirMessenger)
		s.retractContactRequest(contactID, theirMessenger)
	}
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob declines the contact request
// 3) Alice fails to send a new contact request to Bob
func (s *MessengerContactRequestSuite) TestAliceTriesToSpamBobWithContactRequests() {
	messageTextAlice := "You wanna play with fire, Bobby?!"
	alice := s.m

	bob := s.newMessenger()
	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))

	// Alice sends a contact request to Bob
	request := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageTextAlice,
	}
	s.sendContactRequest(request, alice)

	contactRequest := s.receiveContactRequest(messageTextAlice, bob)
	s.Require().NotNil(contactRequest)

	// Bob declines the contact request
	s.declineContactRequest(contactRequest, bob)

	// Alice sends a new contact request
	resp, err := alice.SendContactRequest(context.Background(), request)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check CR and mutual state update messages
	s.Require().Len(resp.Messages(), 2)

	contactRequest = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequest)

	s.Require().Equal(common.ContactRequestStatePending, contactRequest.ContactRequestState)
	s.Require().Equal(request.Message, contactRequest.Text)

	// We should not receive a CR or an AC notification from a rejected contact
	_, err = WaitOnMessengerResponse(
		bob,
		func(r *MessengerResponse) bool {
			return (len(r.Messages()) > 0 &&
				s.findFirstByContentType(r.Messages(), protobuf.ChatMessage_CONTACT_REQUEST) != nil) ||
				len(r.ActivityCenterNotifications()) > 0 ||
				len(r.Chats()) > 0
		},
		"no messages",
	)
	s.Require().Error(err)
	s.Require().ErrorContains(err, "no messages")
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob declines the contact request
// 3) Alice blocks Bob
// 4) Alice unblocks Bob (this retracts the contact request and allows sending a new one)
// 5) Alice sends a new contact request to Bob but Bob still doesn't get bothered
func (s *MessengerContactRequestSuite) TestAliceTriesToSpamBobWithContactRequestsByBlocking() {
	messageTextAlice := "You wanna play with fire, Bobby?!"
	alice := s.m

	bob := s.newMessenger()
	bobID := bob.IdentityPublicKeyString()

	// Alice sends a contact request to Bob
	request := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageTextAlice,
	}
	s.sendContactRequest(request, alice)

	contactRequest := s.receiveContactRequest(messageTextAlice, bob)
	s.Require().NotNil(contactRequest)

	// Bob declines the contact request
	s.declineContactRequest(contactRequest, bob)

	// Alice blocks Bob
	_, err := alice.BlockContact(context.Background(), bobID, false)
	s.Require().NoError(err)
	s.Require().Len(alice.BlockedContacts(), 1)
	s.Require().Equal(bobID, alice.BlockedContacts()[0].ID)

	// Alice unblocks Bob
	_, err = alice.UnblockContact(bobID)
	s.Require().NoError(err)
	s.Require().Len(alice.BlockedContacts(), 0)

	// Alice sends a new contact request
	resp, err := alice.SendContactRequest(context.Background(), request)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check CR and mutual state update messages
	s.Require().Len(resp.Messages(), 2)

	contactRequest = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequest)

	s.Require().Equal(common.ContactRequestStatePending, contactRequest.ContactRequestState)
	s.Require().Equal(request.Message, contactRequest.Text)

	// We should not receive a CR or an AC notification from a rejected contact
	_, err = WaitOnMessengerResponse(
		bob,
		func(r *MessengerResponse) bool {
			return (len(r.Messages()) > 0 &&
				s.findFirstByContentType(r.Messages(), protobuf.ChatMessage_CONTACT_REQUEST) != nil) ||
				len(r.ActivityCenterNotifications()) > 0 ||
				len(r.Chats()) > 0
		},
		"no messages",
	)
	s.Require().Error(err)
	s.Require().ErrorContains(err, "no messages")
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob accepts the contact
// 3) Bob accepts the contact request (again!)
// 4) No extra mesages on Alice's side
func (s *MessengerContactRequestSuite) TestAliceSeesOnlyOneAcceptFromBob() {
	messageTextAlice := "You wanna play with fire, Bobby?!"
	alice := s.m

	bob := s.newMessenger()

	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))

	// Alice sends a contact request to Bob
	request := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageTextAlice,
	}
	s.sendContactRequest(request, alice)

	contactRequest := s.receiveContactRequest(messageTextAlice, bob)
	s.Require().NotNil(contactRequest)

	// Bob accepts the contact request
	s.acceptContactRequest(contactRequest, alice, bob)

	// Accept contact request again
	secondAcceptResp, err := bob.AcceptContactRequest(context.Background(), &requests.AcceptContactRequest{ID: cryptotypes.Hex2Bytes(contactRequest.ID), ContactID: contactRequest.From})
	s.Require().NoError(err)
	s.Require().NotNil(secondAcceptResp)

	// A repeated accept must not produce a duplicate "accepted" system message.
	secondAcceptMutualStateUpdate := s.findFirstByContentType(secondAcceptResp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_ACCEPTED)
	s.Require().Nil(secondAcceptMutualStateUpdate)

	// Check we don't have extra messages on Alice's side
	resp, err := WaitOnMessengerResponse(alice,
		func(r *MessengerResponse) bool {
			return len(r.ActivityCenterNotifications()) == 1 && len(r.Messages()) == 1
		},
		"contact request acceptance not received",
	)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check activity center notification is of the right type
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(ActivityCenterNotificationTypeContactRequest, resp.ActivityCenterNotifications()[0].Type)
	s.Require().Equal(common.ContactRequestStateAccepted, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Read, true)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Accepted, true)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Dismissed, false)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)

	// Make sure the message is updated, sender side
	s.Require().Len(resp.Messages(), 1)

	contactRequest = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequest)

	s.Require().Equal(common.ContactRequestStateAccepted, contactRequest.ContactRequestState)
	s.Require().Equal(request.Message, contactRequest.Text)
}

func (s *MessengerContactRequestSuite) TestReceiveAndAcceptContactRequestTwice() { //nolint: unused
	messageText := "hello!"

	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, s.m)
	contactRequest := s.receiveContactRequest(messageText, theirMessenger)
	s.acceptContactRequest(contactRequest, s.m, theirMessenger)

	// Resend contact request with higher clock value
	resp, err := s.m.SendContactRequest(context.Background(), request)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check CR and mutual state update messages
	s.Require().Len(resp.Messages(), 2)

	contactRequest = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequest)

	s.Require().Equal(common.ContactRequestStateAccepted, contactRequest.ContactRequestState)
	s.Require().Equal(request.Message, contactRequest.Text)

	// We should not receive a CR from a mutual contact
	_, err = WaitOnMessengerResponse(
		theirMessenger,
		func(r *MessengerResponse) bool {
			return len(r.Messages()) > 0 &&
				s.findFirstByContentType(r.Messages(), protobuf.ChatMessage_CONTACT_REQUEST) != nil
		},
		"no messages",
	)
	s.Require().Error(err)
	s.Require().ErrorContains(err, "no messages")
}

func (s *MessengerContactRequestSuite) TestAcceptLatestContactRequestForContact() {
	messageText := "hello!"

	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, s.m)
	contactRequest := s.receiveContactRequest(messageText, theirMessenger)

	// Accept latest contact request, receiver side
	myID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))
	resp, err := theirMessenger.AcceptLatestContactRequestForContact(context.Background(), &requests.AcceptLatestContactRequestForContact{ID: cryptotypes.Hex2Bytes(myID)})
	s.Require().NoError(err)

	// Make sure the message is updated
	s.Require().NotNil(resp)
	s.Require().Len(resp.Messages(), 2)

	contactRequestMsg := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)

	mutualStateUpdate := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_ACCEPTED)
	s.Require().NotNil(mutualStateUpdate)

	s.Require().Equal(contactRequestMsg.ID, contactRequest.ID)
	s.Require().Equal(common.ContactRequestStateAccepted, contactRequestMsg.ContactRequestState)

	s.Require().Equal(mutualStateUpdate.From, contactRequest.ChatId)
	s.Require().Equal(mutualStateUpdate.ChatId, contactRequest.From)

	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].ID.String(), contactRequest.ID)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)
	s.Require().Equal(common.ContactRequestStateAccepted, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	s.Require().True(resp.Contacts[0].Mutual())

	// Make sure the sender is added to our contacts
	addedContacts := theirMessenger.AddedContacts()
	s.Require().Len(addedContacts, 1)

	// Make sure we consider them a mutual contact, receiver side
	mutualContacts := theirMessenger.MutualContacts()
	s.Require().Len(mutualContacts, 1)

	// Wait for the message to reach its destination
	resp, err = WaitOnMessengerResponse(
		s.m,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) == 1 && len(r.Messages()) == 2 && len(r.ActivityCenterNotifications()) == 1
		},
		"no messages",
	)
	s.Require().NoError(err)

	// Make sure the message is updated, sender side
	s.Require().NotNil(resp)

	s.Require().Len(resp.Messages(), 2)

	contactRequestMsg = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)

	mutualStateUpdate = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_ACCEPTED)
	s.Require().NotNil(mutualStateUpdate)

	s.Require().Equal(common.ContactRequestStateAccepted, contactRequestMsg.ContactRequestState)

	s.Require().Equal(mutualStateUpdate.From, contactRequest.ChatId)
	s.Require().Equal(mutualStateUpdate.ChatId, contactRequest.ChatId)

	// Check activity center notification is of the right type
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(ActivityCenterNotificationTypeContactRequest, resp.ActivityCenterNotifications()[0].Type)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)
	s.Require().Equal(common.ContactRequestStateAccepted, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)

	// Make sure we consider them a mutual contact, sender side
	mutualContacts = s.m.MutualContacts()
	s.Require().Len(mutualContacts, 1)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	s.Require().True(resp.Contacts[0].Mutual())
}

func (s *MessengerContactRequestSuite) TestAcceptLatestContactRequestForContactWhenMessageMissing() {
	messageText := "hello!"

	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, s.m)
	contactRequest := s.receiveContactRequest(messageText, theirMessenger)

	err := theirMessenger.persistence.DeleteMessage(contactRequest.ID)
	s.Require().NoError(err)

	myID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))
	resp, err := theirMessenger.AcceptLatestContactRequestForContact(context.Background(), &requests.AcceptLatestContactRequestForContact{ID: cryptotypes.Hex2Bytes(myID)})
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	contactRequestMsg := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)
	s.Require().Equal(defaultContactRequestID(myID), contactRequestMsg.ID)
	s.Require().Equal(common.ContactRequestStateAccepted, contactRequestMsg.ContactRequestState)
}

func (s *MessengerContactRequestSuite) TestDismissLatestContactRequestForContact() {
	messageText := "hello!"

	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, s.m)
	contactRequest := s.receiveContactRequest(messageText, theirMessenger)

	// Dismiss latest contact request, receiver side
	myID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))
	resp, err := theirMessenger.DismissLatestContactRequestForContact(context.Background(), &requests.DismissLatestContactRequestForContact{ID: cryptotypes.Hex2Bytes(myID)})
	s.Require().NoError(err)

	// Make sure the message is updated
	s.Require().NotNil(resp)
	s.Require().Len(resp.Messages(), 1)
	s.Require().Equal(resp.Messages()[0].ID, contactRequest.ID)
	s.Require().Equal(common.ContactRequestStateDismissed, resp.Messages()[0].ContactRequestState)

	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].ID.String(), contactRequest.ID)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)
	s.Require().Equal(common.ContactRequestStateDismissed, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)
}

func (s *MessengerContactRequestSuite) TestDismissLatestContactRequestForContactWhenMessageMissing() {
	messageText := "hello!"

	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, s.m)
	contactRequest := s.receiveContactRequest(messageText, theirMessenger)

	err := theirMessenger.persistence.DeleteMessage(contactRequest.ID)
	s.Require().NoError(err)

	myID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))
	resp, err := theirMessenger.DismissLatestContactRequestForContact(context.Background(), &requests.DismissLatestContactRequestForContact{ID: cryptotypes.Hex2Bytes(myID)})
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	contactRequestMsg := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)
	s.Require().Equal(defaultContactRequestID(myID), contactRequestMsg.ID)
	s.Require().Equal(common.ContactRequestStateDismissed, contactRequestMsg.ContactRequestState)
}

func (s *MessengerContactRequestSuite) TestPairedDevicesRemoveContact() {
	messageText := "hello!"

	alice1 := s.m
	alice2 := s.anotherMessenger()
	prepAliceMessengersForPairing(&s.Suite, alice1, alice2)

	PairDevices(&s.Suite, alice1, alice2)
	PairDevices(&s.Suite, alice2, alice1)

	bob := s.newMessenger()

	// Alice sends a contact request to bob
	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageText,
	}
	s.sendContactRequest(request, alice1)
	contactRequest := s.receiveContactRequest(messageText, bob)
	s.acceptContactRequest(contactRequest, alice1, bob)

	// Wait for the message to reach its destination
	resp, err := WaitOnMessengerResponse(
		alice2,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) > 0
		},
		"no messages",
	)
	s.Require().NoError(err)

	// Make sure we consider them a mutual contact, sender side
	mutualContacts := alice2.MutualContacts()
	s.Require().Len(mutualContacts, 1)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	s.Require().True(resp.Contacts[0].Mutual())

	s.retractContactRequest(contactID, bob)

	// Check on alice2 side
	resp, err = WaitOnMessengerResponse(
		alice2,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) > 0
		},
		"no messages",
	)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Require().Len(resp.Contacts, 1)

	// Check the contact state is correctly set
	s.Require().Equal(contacts.ContactRequestStateNone, resp.Contacts[0].ContactRequestLocalState)
	s.Require().Equal(contacts.ContactRequestStateNone, resp.Contacts[0].ContactRequestRemoteState)
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob accepts the contact request
// 3) Alice restores state on a different device
// 4) Alice sends a contact request to bob
// Bob will need to help Alice recover her state, since as far as he can see
// that's an already accepted contact request
func (s *MessengerContactRequestSuite) TestAliceRecoverStateSendContactRequest() {
	messageText := "hello!"

	alice1 := s.m

	bob := s.newMessenger()

	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))

	// Alice sends a contact request to bob
	request := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageText,
	}
	s.sendContactRequest(request, alice1)

	contactRequest := s.receiveContactRequest(messageText, bob)
	s.Require().NotNil(contactRequest)

	// Bob accepts the contact request
	s.acceptContactRequest(contactRequest, alice1, bob)

	// Alice resets her device
	alice2 := s.anotherMessenger()

	// adds bob again to her device
	s.sendContactRequest(request, alice2)

	// Wait for the message to reach its destination
	_, err := WaitOnMessengerResponse(
		bob,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) > 0
		},
		"no messages",
	)
	s.Require().NoError(err)

	// Bob should be a mutual contact with alice, nothing has changed
	s.Require().Len(bob.MutualContacts(), 1)

	// Alice retrieves her messages, she should have been notified by
	// dear bobby that they were contacts
	resp, err := WaitOnMessengerResponse(
		alice2,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) > 0
		},
		"no messages",
	)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Require().Len(resp.Contacts, 1)

	// Check the contact state is correctly set
	s.Require().True(resp.Contacts[0].Mutual())
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob accepts the contact request
// 3) Alice restores state on a different device
// 4) Bob sends a message to alice
// Alice will show a contact request from bob
func (s *MessengerContactRequestSuite) TestAliceRecoverStateReceiveContactRequest() {
	messageText := "hello!"

	alice1 := s.m

	bob := s.newMessenger()

	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))

	// Alice sends a contact request to bob
	request := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageText,
	}
	s.sendContactRequest(request, alice1)

	contactRequest := s.receiveContactRequest(messageText, bob)
	s.Require().NotNil(contactRequest)

	// Bob accepts the contact request
	s.acceptContactRequest(contactRequest, alice1, bob)

	// Alice resets her device
	alice2 := s.anotherMessenger()

	// We want to facilitate the discovery of the x3dh bundle here, since bob does not know about alice device
	err := messaging.TestUtils{API: bob.messaging}.ProcessPublicBundle(bob.identity, alice2.messaging, alice2.identity)
	s.Require().NoError(err)

	// Bob sends a chat message to alice
	var chat Chat
	chats := bob.Chats()
	for i, c := range chats {
		if c.ID == alice1.myHexIdentity() && c.OneToOne() {
			chat = *chats[i]
		}
	}
	s.Require().NotNil(chat)

	inputMessage := buildTestMessage(chat)
	_, err = bob.SendChatMessage(context.Background(), inputMessage)
	s.NoError(err)

	// Alice retrieves the chat message, it should be
	resp, err := WaitOnMessengerResponse(
		alice2,
		func(r *MessengerResponse) bool {
			return len(r.ActivityCenterNotifications()) == 1
		},
		"no messages",
	)
	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.Require().Equal(ActivityCenterNotificationTypeContactRequest, resp.ActivityCenterNotifications()[0].Type)
	s.Require().Len(resp.Contacts, 1)

	// Check the contact state is correctly set
	s.Require().Equal(contacts.ContactRequestStateNone, resp.Contacts[0].ContactRequestLocalState)
	s.Require().Equal(contacts.ContactRequestStateReceived, resp.Contacts[0].ContactRequestRemoteState)
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob accepts the contact request
// 3) Bob goes offline
// 4) Alice retracts the contact request
// 5) Alice adds bob back to her contacts
// 6) Bob goes online, they receive 4 and 5 in the correct order
func (s *MessengerContactRequestSuite) TestAliceOfflineRetractsAndAddsCorrectOrder() {
	messageText := "hello!"

	alice1 := s.m

	bob := s.newMessenger()

	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))

	// Alice sends a contact request to bob
	request := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageText,
	}
	s.sendContactRequest(request, alice1)

	contactRequest := s.receiveContactRequest(messageText, bob)
	s.Require().NotNil(contactRequest)

	// Bob accepts the contact request
	s.acceptContactRequest(contactRequest, alice1, bob)

	// Alice removes Bob from contacts
	_, err := alice1.RetractContactRequest(&requests.RetractContactRequest{ID: cryptotypes.Hex2Bytes(bob.myHexIdentity())})
	s.Require().NoError(err)

	// Adds bob again to her device
	s.sendContactRequest(request, alice1)

	// Wait for the message to reach its destination
	_, err = WaitOnMessengerResponse(
		bob,
		func(r *MessengerResponse) bool {
			return len(r.ActivityCenterNotifications()) > 0
		},
		"no messages",
	)
	s.Require().NoError(err)
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob accepts the contact request
// 3) Bob goes offline
// 4) Alice retracts the contact request
// 5) Alice adds bob back to her contacts
// 6) Bob goes online, they receive 4 and 5 in the wrong order
func (s *MessengerContactRequestSuite) TestAliceOfflineRetractsAndAddsWrongOrder() {
	messageText := "hello!"

	alice1 := s.m

	bob := s.newMessenger()

	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))

	// Alice sends a contact request to bob
	request := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageText,
	}
	s.sendContactRequest(request, alice1)

	contactRequest := s.receiveContactRequest(messageText, bob)
	s.Require().NotNil(contactRequest)

	// Bob accepts the contact request
	s.acceptContactRequest(contactRequest, alice1, bob)

	// Alice removes Bob from contacts
	_, err := alice1.RetractContactRequest(&requests.RetractContactRequest{ID: cryptotypes.Hex2Bytes(bob.myHexIdentity())})
	s.Require().NoError(err)

	// Adds bob again to her device
	s.sendContactRequest(request, alice1)

	// Get alice perspective of bob
	bobFromAlice := alice1.AddedContacts()[0]

	// Get bob perspective of alice
	aliceFromBob := bob.MutualContacts()[0]

	s.Require().NotNil(bobFromAlice)
	s.Require().NotNil(aliceFromBob)

	// We can't simulate out-of-order messages easily, so we need to do
	// things manually here
	result := aliceFromBob.ContactRequestPropagatedStateReceived(bobFromAlice.ContactRequestPropagatedState())
	s.Require().True(result.NewContactRequestReceived())
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob accepts the contact request
// 3) Alice removes Bob from contacts
// 4) Make sure Alice and Bob are not mutual contacts
// 5) Alice sends new contact request
// 6) Bob accepts new contact request
func (s *MessengerContactRequestSuite) TestAliceResendsContactRequestAfterRemovingBobFromContacts() {
	messageTextFirst := "hello 1!"

	theirMessenger := s.newMessenger()

	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))

	// Alice sends a contact request to Bob
	request := &requests.SendContactRequest{
		ID:      contactID,
		Message: messageTextFirst,
	}
	s.sendContactRequest(request, s.m)

	// Bob accepts the contact request
	contactRequest := s.receiveContactRequest(messageTextFirst, theirMessenger)
	s.Require().NotNil(contactRequest)
	s.acceptContactRequest(contactRequest, s.m, theirMessenger)

	// Alice removes Bob from contacts
	s.retractContactRequest(contactID, theirMessenger)

	// Send new contact request
	messageTextSecond := "hello 2!"

	// Alice sends new contact request
	request = &requests.SendContactRequest{
		ID:      contactID,
		Message: messageTextSecond,
	}
	s.sendContactRequest(request, s.m)

	// Make sure bob and alice are not mutual after sending CR
	s.Require().Len(s.m.MutualContacts(), 0)
	s.Require().Len(theirMessenger.MutualContacts(), 0)

	// Bob accepts new contact request
	contactRequest = s.receiveContactRequest(messageTextSecond, theirMessenger)
	s.Require().NotNil(contactRequest)
	s.acceptContactRequest(contactRequest, s.m, theirMessenger)

	// Make sure bob and alice are not mutual after sending CR
	s.Require().Len(s.m.MutualContacts(), 1)
	s.Require().Len(theirMessenger.MutualContacts(), 1)
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob declines the contact request from Alice
// 3) Bob sends a contact request to Alice
// 4) Alice and Bob are mutual contacts (because Alice's CR is "pending" on her side), Both CRs are accepted
func (s *MessengerContactRequestSuite) TestBobSendsContactRequestAfterDecliningOneFromAlice() {
	messageTextAlice := "hello, Bobby!"

	alice := s.m

	bob := s.newMessenger()

	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))

	// Alice sends a contact request to bob
	requestFromAlice := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageTextAlice,
	}
	s.sendContactRequest(requestFromAlice, alice)

	contactRequest := s.receiveContactRequest(messageTextAlice, bob)
	s.Require().NotNil(contactRequest)

	// Bob declines the contact request
	s.declineContactRequest(contactRequest, bob)

	messageTextBob := "hello, Alice!"

	aliceID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&alice.identity.PublicKey))

	// Bob sends a contact request to Alice
	requestFromBob := &requests.SendContactRequest{
		ID:      aliceID,
		Message: messageTextBob,
	}
	resp := s.sendContactRequestWithState(requestFromBob, bob, common.ContactRequestStateAccepted, true)

	// Check CR message, it should be accepted
	s.Require().Len(resp.Messages(), 2)

	contactRequest = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequest)

	s.Require().Equal(common.ContactRequestStateAccepted, contactRequest.ContactRequestState)
	s.Require().Equal(requestFromBob.Message, contactRequest.Text)

	// Check pending notification
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(ActivityCenterNotificationTypeContactRequest, resp.ActivityCenterNotifications()[0].Type)
	s.Require().Equal(contactRequest.ID, resp.ActivityCenterNotifications()[0].Message.ID)
	s.Require().Equal(contactRequest.ContactRequestState, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Read, true)

	// Check contacts Bob's side
	s.Require().Len(resp.Contacts, 1)
	contact := resp.Contacts[0]
	s.Require().True(contact.Mutual())

	resp, err := WaitOnMessengerResponse(
		alice,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) == 1 && len(r.Messages()) >= 2 && len(r.ActivityCenterNotifications()) == 1
		},
		"no messages",
	)
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	contactRequest = s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequest)

	// Alice's contact request is marked as accepted
	s.Require().Equal(common.ContactRequestStateAccepted, contactRequest.ContactRequestState)
	s.Require().Equal(messageTextBob, contactRequest.Text)

	// Check activity center notification is of the right type and is is the Accepted satte as well
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(ActivityCenterNotificationTypeContactRequest, resp.ActivityCenterNotifications()[0].Type)
	s.Require().Equal(contactRequest.ContactRequestState, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)
	s.Require().Equal(true, resp.ActivityCenterNotifications()[0].Read)
	s.Require().Equal(false, resp.ActivityCenterNotifications()[0].Accepted)
	s.Require().Equal(false, resp.ActivityCenterNotifications()[0].Dismissed)
}

func (s *MessengerContactRequestSuite) TestBuildContact() {
	contactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&contactKey.PublicKey))

	contact, err := s.m.BuildContact(&requests.BuildContact{PublicKey: contactID})
	s.Require().NoError(err)

	s.Require().Equal(contact.EnsName, "")
	s.Require().False(contact.ENSVerified)

	contact, err = s.m.BuildContact(&requests.BuildContact{PublicKey: contactID, ENSName: "foobar"})
	s.Require().NoError(err)

	s.Require().Equal(contact.EnsName, "foobar")
	s.Require().False(contact.ENSVerified)
}

func (s *MessengerContactRequestSuite) TestReceiveAcceptAndRetractContactRequestOutOfOrder() {
	message := protobuf.ChatMessage{
		Clock:       4,
		Timestamp:   1,
		Text:        "some text",
		ChatId:      crypto.PubkeyToHex(&s.m.identity.PublicKey),
		MessageType: protobuf.MessageType_ONE_TO_ONE,
		ContentType: protobuf.ChatMessage_CONTACT_REQUEST,
	}

	contactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	contact, err := contacts.BuildContactFromPublicKey(&contactKey.PublicKey)
	s.Require().NoError(err)

	state := s.m.buildMessageState()

	state.CurrentMessageState = &CurrentMessageState{
		PublicKey: &contactKey.PublicKey,
		MessageID: "0xa",
		StatusMessage: &common.StatusMessage{
			Message: messagingtypes.Message{
				TransportLayer: messagingtypes.TransportLayer{
					Message: &messagingtypes.ReceivedMessage{Timestamp: 1},
				},
				EncryptionLayer: messagingtypes.EncryptionLayer{},
			},
			ApplicationLayer: common.ApplicationLayer{
				ID: []byte("test-id"),
			},
		},
		Contact:          contact,
		WhisperTimestamp: 1,
	}

	response := state.Response
	err = s.m.HandleChatMessage(context.Background(), state, &message, nil, false)
	s.Require().NoError(err)
	s.Require().Len(response.ActivityCenterNotifications(), 1)
	allContacts := s.m.Contacts()
	s.Require().Len(allContacts, 1)
	s.Require().Equal(contacts.ContactRequestStateReceived, allContacts[0].ContactRequestRemoteState)

	retract := protobuf.RetractContactRequest{
		Clock: 2,
	}
	err = s.m.HandleRetractContactRequest(context.Background(), state, &retract, nil)
	s.Require().NoError(err)

	// Nothing should have changed
	allContacts = s.m.Contacts()
	s.Require().Len(allContacts, 1)
	s.Require().Equal(contacts.ContactRequestStateReceived, allContacts[0].ContactRequestRemoteState)
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob receives CR from Alice
// 3) Bob resets his device
// 4) Bob restores Alice's contact from backup, CR is created
// 5) Bob succesefully accepts restored contact request
// 6) Alice get notified properly
func (s *MessengerContactRequestSuite) TestBobRestoresIncomingContactRequestFromSyncInstallationContactV2() {
	messageText := "hello, Bobby!"

	alice := s.m
	alice.account.CustomizationColor = multiaccountscommon.CustomizationColorBeige

	bob1 := s.newMessenger()

	aliceID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&alice.identity.PublicKey))
	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob1.identity.PublicKey))

	// Alice sends a contact request to bob
	requestFromAlice := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageText,
	}
	s.sendContactRequest(requestFromAlice, alice)

	// Bob receives CR from Alice
	contactRequest := s.receiveContactRequest(messageText, bob1)
	s.Require().NotNil(contactRequest)

	// Bob resets his device
	bob2, err := newRunningTestMessenger(s.T(), s.messagingEnv, testMessengerConfig{privateKey: bob1.identity})
	s.Require().NoError(err)

	// Get bob perspective of alice for backup
	aliceFromBob := bob1.Contacts()[0]
	s.Require().Equal(aliceFromBob.CustomizationColor, alice.account.GetCustomizationColor())
	state := bob2.buildMessageState()

	// Restore alice's contact from backup
	sync := s.syncInstallationContactV2FromContact(aliceFromBob)
	err = bob2.HandleSyncInstallationContactV2(context.Background(), state, &sync, nil)
	s.Require().NoError(err)

	// Accept latest CR for a contact
	resp, err := bob2.AcceptLatestContactRequestForContact(context.Background(), &requests.AcceptLatestContactRequestForContact{ID: cryptotypes.Hex2Bytes(aliceID)})
	s.Require().NoError(err)
	s.Require().Len(resp.Contacts, 1)

	// Make sure the message is updated
	s.Require().NotNil(resp)
	s.Require().Len(resp.Messages(), 2)

	contactRequestMsg := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)

	// NOTE: We don't restore CR message
	// s.Require().Equal(resp.Messages()[0].ID, contactRequest.ID)
	s.Require().Equal(common.ContactRequestStateAccepted, contactRequestMsg.ContactRequestState)

	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)
	s.Require().Equal(common.ContactRequestStateAccepted, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	s.Require().True(resp.Contacts[0].Mutual())

	// Make sure the sender is added to our contacts
	addedContacts := bob2.AddedContacts()
	s.Require().Len(addedContacts, 1)

	// Make sure we consider them a mutual contact, receiver side
	mutualContacts := bob2.MutualContacts()
	s.Require().Len(mutualContacts, 1)
}

// The scenario tested is as follow:
// 1) Alice sends a contact request to Bob
// 2) Bob receives CR from Alice
// 3) Alice resets her device
// 4) Alice restores Bob's contact from backup, CR is created
// 5) Bob accepts contact request
// 6) Alice get notified properly
func (s *MessengerContactRequestSuite) TestAliceRestoresOutgoingContactRequestFromSyncInstallationContactV2() {
	messageText := "hello, Bobby!"

	alice1 := s.m
	bob := s.newMessenger()

	aliceID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&alice1.identity.PublicKey))
	bobID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&bob.identity.PublicKey))

	// Alice sends a contact request to bob
	requestFromAlice := &requests.SendContactRequest{
		ID:      bobID,
		Message: messageText,
	}
	s.sendContactRequest(requestFromAlice, alice1)

	// Bob receives CR from Alice
	contactRequest := s.receiveContactRequest(messageText, bob)
	s.Require().NotNil(contactRequest)

	// Bob resets his device
	alice2 := s.anotherMessenger()

	// Get bob perspective of alice for backup
	bobFromAlice := alice1.Contacts()[0]
	state := alice2.buildMessageState()

	// Restore alice's contact from backup
	sync := s.syncInstallationContactV2FromContact(bobFromAlice)
	err := alice2.HandleSyncInstallationContactV2(context.Background(), state, &sync, nil)
	s.Require().NoError(err)

	// Accept latest CR for a contact
	resp, err := bob.AcceptLatestContactRequestForContact(context.Background(), &requests.AcceptLatestContactRequestForContact{ID: cryptotypes.Hex2Bytes(aliceID)})
	s.Require().NoError(err)

	// Make sure the message is updated
	s.Require().NotNil(resp)
	s.Require().Len(resp.Messages(), 2)

	contactRequestMsg := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)

	// NOTE: We don't restore CR message
	// s.Require().Equal(resp.Messages()[0].ID, contactRequest.ID)
	s.Require().Equal(common.ContactRequestStateAccepted, contactRequestMsg.ContactRequestState)

	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().NotNil(resp.ActivityCenterNotifications()[0].Message)
	s.Require().Equal(common.ContactRequestStateAccepted, resp.ActivityCenterNotifications()[0].Message.ContactRequestState)

	// Check the contact state is correctly set
	s.Require().Len(resp.Contacts, 1)
	s.Require().True(resp.Contacts[0].Mutual())

	// Make sure the sender is added to our contacts
	addedContacts := bob.AddedContacts()
	s.Require().Len(addedContacts, 1)

	// Make sure we consider them a mutual contact, receiver side
	mutualContacts := bob.MutualContacts()
	s.Require().Len(mutualContacts, 1)
}

/*
Makes Alice and Bob mutual contacts.
Verifies that Alice device-2 receives mutual contact information.
Contact request is sent from Alice device 1.
*/
func (s *MessengerContactRequestSuite) makeMutualContactsAndSync(alice1 *Messenger, alice2 *Messenger, bob *Messenger, messageText string) {
	bobPublicKey := bob.IdentityPublicKeyString()

	cr := s.createContactRequest(bobPublicKey, messageText)
	s.sendContactRequest(cr, alice1)
	receivedCR := s.receiveContactRequest(cr.Message, bob)
	s.acceptContactRequest(receivedCR, alice1, bob)
	s.checkMutualContact(alice1, bobPublicKey)

	// Wait for Alice-2 to sync new contact
	resp, _ := WaitOnMessengerResponse(alice2, func(r *MessengerResponse) bool {
		// FIXME: https://github.com/status-im/status-go/issues/3803
		// 		  No condition here. There are randomly received 1-3 messages.
		return false // len(r.Contacts) == 1 && len(r.Messages()) == 3
	}, "alice-2 didn't receive bob contact")
	s.logResponse(resp, "Wait for Alice-2 to sync new contact")
	s.Require().NotNil(resp)
	//s.Require().NoError(err)	// WARNING: Uncomment when bug fixed. https://github.com/status-im/status-go/issues/3803

	// Check that Alice-2 has Bob as a contact
	s.Require().Len(alice2.Contacts(), 1)
	s.Require().Equal(bobPublicKey, alice2.Contacts()[0].ID)

	// TODO: https://github.com/status-im/status-go/issues/3803
	// 		 Check response messages and AC notifications when
}

func (s *MessengerContactRequestSuite) blockContactAndSync(alice1 *Messenger, alice2 *Messenger, bob *Messenger) {
	bobPublicKey := bob.IdentityPublicKeyString()
	bobDisplayName, err := bob.settings.DisplayName()
	s.Require().NoError(err)

	// Alice-1 blocks Bob
	_, err = alice1.BlockContact(context.Background(), bobPublicKey, false)
	s.Require().NoError(err)
	s.Require().Len(alice1.BlockedContacts(), 1)
	s.Require().Equal(bobPublicKey, alice1.BlockedContacts()[0].ID)

	// Wait for Bob to receive message that he was removed as contact
	resp, err := WaitOnMessengerResponse(bob, func(r *MessengerResponse) bool {
		return len(r.Contacts) == 1 && len(r.Messages()) == 1
	}, "Bob didn't receive a message that he was removed as contact")

	s.Require().NoError(err)
	s.Require().NotNil(resp)
	s.logResponse(resp, "Wait for Bob to receive message that he was removed as contact")

	// Check response contacts
	s.Require().Len(resp.Contacts, 1)
	respContact := resp.Contacts[0]
	s.Require().Equal(respContact.ID, alice1.IdentityPublicKeyString())
	s.Require().Equal(contacts.ContactRequestStateNone, respContact.ContactRequestLocalState)
	s.Require().Equal(contacts.ContactRequestStateNone, respContact.ContactRequestRemoteState)

	// Check response messages
	s.Require().Len(resp.Messages(), 1)
	s.Require().Equal(resp.Messages()[0].Text, fmt.Sprintf(incomingMutualStateEventRemovedDefaultText, alice1.IdentityPublicKeyString()))

	// Check response AC notifications
	s.Require().Len(resp.ActivityCenterNotifications(), 1)
	s.Require().Equal(resp.ActivityCenterNotifications()[0].Type, ActivityCenterNotificationTypeContactRemoved)

	alice2.logger.Info("STARTING")
	// Wait for Alice-2 to sync Bob blocked state
	resp, err = WaitOnMessengerResponse(alice2, func(r *MessengerResponse) bool {
		return len(r.Contacts) == 1
	}, "Alice-2 didn't receive blocking bob")
	s.logResponse(resp, "Wait for Alice-2 to sync Bob blocked state")
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check that Bob contact is synced with correct display name and blocked
	s.Require().Len(alice2.Contacts(), 1)
	respContact = alice2.Contacts()[0]
	s.Require().True(respContact.Blocked)
	s.Require().True(respContact.Removed)
	s.Require().Equal(bobPublicKey, respContact.ID)
	s.Require().Equal(bobDisplayName, respContact.DisplayName)
	s.Require().Equal(contacts.ContactRequestStateDismissed, respContact.ContactRequestLocalState)
	s.Require().Equal(contacts.ContactRequestStateReceived, respContact.ContactRequestRemoteState)

	// Check chats list
	s.Require().Len(alice2.Chats(), 2)
}

func (s *MessengerContactRequestSuite) unblockContactAndSync(alice1 *Messenger, alice2 *Messenger, bob *Messenger) {
	bobPublicKey := bob.IdentityPublicKeyString()

	_, err := alice1.UnblockContact(bobPublicKey)
	s.Require().NoError(err)
	s.Require().Len(alice1.BlockedContacts(), 0)

	// Bob doesn't receive any message on blocking.
	// No response wait here.

	// Wait for Alice-2 to receive Bob unblocked state
	resp, err := WaitOnMessengerResponse(alice2, func(r *MessengerResponse) bool {
		return len(r.Contacts) == 1
	}, "Alice-2 didn't receive Bob unblocked state")
	s.logResponse(resp, "Wait for Alice-2 to receive Bob unblocked state")
	s.Require().NoError(err)
	s.Require().NotNil(resp)

	// Check that Alice-2 has Bob unblocked and removed
	s.Require().Len(alice2.Contacts(), 1)
	respContact := alice2.Contacts()[0]
	s.Require().Equal(bobPublicKey, respContact.ID)
	s.Require().False(respContact.Blocked)
	s.Require().True(respContact.Removed)
	s.Require().Equal(respContact.ContactRequestLocalState, contacts.ContactRequestStateNone)
	s.Require().Equal(respContact.ContactRequestRemoteState, contacts.ContactRequestStateNone)

	// Check chats list
	s.Require().Len(alice2.Chats(), 2)
}

func (s *MessengerContactRequestSuite) TestBlockedContactSyncing() {

	// Setup Bob
	bob := s.newMessenger()
	_ = bob.SetDisplayName("bob-1")
	s.T().Log("Bob account set up", zap.String("publicKey", bob.IdentityPublicKeyString()))

	// Setup Alice-1
	alice1 := s.m
	s.T().Log("Alice account set up", zap.String("publicKey", alice1.IdentityPublicKeyString()))

	// Setup Alice-2
	alice2 := s.anotherMessenger()

	// Pair alice-1 <-> alice-2
	// NOTE: This doesn't include initial data sync. Local pairing could be used.
	s.T().Log("pairing Alice-1 and Alice-2")
	prepAliceMessengersForPairing(&s.Suite, alice1, alice2)
	PairDevices(&s.Suite, alice1, alice2)
	PairDevices(&s.Suite, alice2, alice1)
	s.T().Log("pairing Alice-1 and Alice-2 finished")

	// Loop cr-block-unblock. Some bugs happen at second iteration.
	for i := 0; i < 2; i++ {
		crText := fmt.Sprintf("hello-%d", i)
		s.makeMutualContactsAndSync(alice1, alice2, bob, crText)
		s.blockContactAndSync(alice1, alice2, bob)
		s.unblockContactAndSync(alice1, alice2, bob)
	}
}

func (s *MessengerContactRequestSuite) TestAcceptContactWithoutRequest() { //nolint: unused
	theirMessenger := s.newMessenger()

	// Send contact request but don't wait to receive it
	request := &requests.SendContactRequest{
		ID:      theirMessenger.myHexIdentity(),
		Message: "hello!",
	}
	s.sendContactRequest(request, s.m)

	contactRequest, err := s.m.createDefaultContactRequest(s.m.selfContact, s.m.getTimesource().GetCurrentTime())
	s.Require().NoError(err)
	resp, err := theirMessenger.AcceptContactRequest(context.Background(), &requests.AcceptContactRequest{ID: cryptotypes.Hex2Bytes(contactRequest.ID), ContactID: contactRequest.From})
	s.Require().NoError(err)
	// Check updated contact request message and mutual state update
	s.Require().NotNil(resp)
	s.Require().Len(resp.Messages(), 2)

	contactRequestMsg := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_CONTACT_REQUEST)
	s.Require().NotNil(contactRequestMsg)

	mutualStateUpdate := s.findFirstByContentType(resp.Messages(), protobuf.ChatMessage_SYSTEM_MESSAGE_MUTUAL_EVENT_ACCEPTED)
	s.Require().NotNil(mutualStateUpdate)

	s.Require().Equal(contactRequestMsg.ID, contactRequest.ID)
	s.Require().Equal(common.ContactRequestStateAccepted, contactRequestMsg.ContactRequestState)

	s.Require().Equal(mutualStateUpdate.ChatId, contactRequestMsg.From)
	s.Require().Equal(mutualStateUpdate.Text, fmt.Sprintf(outgoingMutualStateEventAcceptedDefaultText, contactRequestMsg.From))
}

func (s *MessengerContactRequestSuite) TestCannotSendContactRequestToSelf() {
	request := &requests.SendContactRequest{
		ID:      s.m.IdentityPublicKeyString(),
		Message: "hello me",
	}

	resp, err := s.m.SendContactRequest(context.Background(), request)
	s.Require().ErrorIs(err, ErrSendContactRequestToSelf)
	s.Require().Nil(resp)

	pendingRequests, _, err := s.m.PendingContactRequests("", 10)
	s.Require().NoError(err)
	s.Require().Len(pendingRequests, 0)
}

// A paired device whose clock is behind ours blocks and then unblocks a contact.
// The unblock must win, so the block has to keep that device's clock.
func (s *MessengerContactRequestSuite) TestSyncInstallationContactV2_UnblockFromDeviceWithSlowerClock() {
	contactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&contactKey.PublicKey))

	clock := uint64(time.Now().UnixMilli()) - 60_000
	handle := func(sync *protobuf.SyncInstallationContactV2) {
		sync.Id = contactID
		sync.LastUpdated = clock
		err := s.m.HandleSyncInstallationContactV2(context.Background(), s.m.buildMessageState(), sync, nil)
		s.Require().NoError(err)
	}

	handle(&protobuf.SyncInstallationContactV2{
		Added:                     true,
		HasAddedUs:                true,
		ContactRequestLocalState:  int64(contacts.ContactRequestStateSent),
		ContactRequestLocalClock:  int64(clock),
		ContactRequestRemoteState: int64(contacts.ContactRequestStateReceived),
		ContactRequestRemoteClock: int64(clock),
		LastUpdatedLocally:        clock,
	})

	clock += 10
	handle(&protobuf.SyncInstallationContactV2{
		Blocked:                   true,
		Removed:                   true,
		ContactRequestLocalState:  int64(contacts.ContactRequestStateDismissed),
		ContactRequestLocalClock:  int64(clock),
		ContactRequestRemoteState: int64(contacts.ContactRequestStateReceived),
		ContactRequestRemoteClock: int64(clock),
		LastUpdatedLocally:        clock,
	})
	contact, ok := s.m.allContacts.Load(contactID)
	s.Require().True(ok)
	s.Require().True(contact.Blocked)

	clock += 10
	handle(&protobuf.SyncInstallationContactV2{
		Removed:                   true,
		ContactRequestLocalState:  int64(contacts.ContactRequestStateNone),
		ContactRequestLocalClock:  int64(clock),
		ContactRequestRemoteState: int64(contacts.ContactRequestStateNone),
		ContactRequestRemoteClock: int64(clock),
		LastUpdatedLocally:        clock,
	})
	contact, ok = s.m.allContacts.Load(contactID)
	s.Require().True(ok)
	s.Require().False(contact.Blocked)
	s.Require().Equal(contacts.ContactRequestStateNone, contact.ContactRequestLocalState)
	s.Require().Equal(contacts.ContactRequestStateNone, contact.ContactRequestRemoteState)
}

func (s *MessengerContactRequestSuite) TestSyncInstallationContactV2_IgnoresNonCanonicalSelfID() {
	state := s.m.buildMessageState()

	canonicalSelfID := s.m.myHexIdentity()
	nonCanonicalSelfID := "0X" + strings.ToUpper(canonicalSelfID[2:])

	s.Require().NotEqual(canonicalSelfID, nonCanonicalSelfID)
	s.Require().Equal(strings.ToLower(canonicalSelfID), strings.ToLower(nonCanonicalSelfID))

	sync := &protobuf.SyncInstallationContactV2{
		Id:                        nonCanonicalSelfID,
		Added:                     true,
		ContactRequestLocalState:  int64(contacts.ContactRequestStateSent),
		ContactRequestLocalClock:  1,
		ContactRequestRemoteState: int64(contacts.ContactRequestStateNone),
		ContactRequestRemoteClock: 0,
		LastUpdated:               1,
		LastUpdatedLocally:        1,
	}

	err := s.m.HandleSyncInstallationContactV2(context.Background(), state, sync, nil)
	s.Require().NoError(err)

	// Regression: this sync payload represents ourselves and must be ignored.
	s.Require().Len(state.Response.Messages(), 0)
	s.Require().Len(state.Response.ActivityCenterNotifications(), 0)

	pendingRequests, _, err := s.m.PendingContactRequests("", 10)
	s.Require().NoError(err)
	s.Require().Len(pendingRequests, 0)
}

func (s *MessengerContactRequestSuite) TestSyncedContactENSNameIsVerifiedNotTrusted() {
	contactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contactID := cryptotypes.EncodeHex(crypto.FromECDSAPub(&contactKey.PublicKey))
	ensName := "synced.stateofus.eth"

	sync := &protobuf.SyncInstallationContactV2{
		Id:                 contactID,
		EnsName:            ensName,
		Added:              true,
		LastUpdated:        1,
		LastUpdatedLocally: 1,
	}
	s.Require().NoError(s.m.HandleSyncInstallationContactV2(context.Background(), s.m.buildMessageState(), sync, nil))

	contact, ok := s.m.allContacts.Load(contactID)
	s.Require().True(ok)
	s.Require().Equal(ensName, contact.EnsName)
	s.Require().False(contact.ENSVerified, "a synced ENS name is verified on-chain, not trusted")
	s.Require().Equal(ensName, queuedENSName(s.m, contactID))
}
