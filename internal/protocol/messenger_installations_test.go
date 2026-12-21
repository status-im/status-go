package protocol

import (
	"context"
	"errors"
	"image"
	"image/png"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/golang/protobuf/proto"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	multiaccountscommon "github.com/status-im/status-go/internal/db/multiaccounts/common"
	"github.com/status-im/status-go/internal/httpserver"
	"github.com/status-im/status-go/internal/images"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/testutils"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
	"github.com/status-im/status-go/pkg/services/browsers"
)

const statusChatID = "status"
const removedChatID = "deactivated"

func TestMessengerInstallationSuite(t *testing.T) {
	suite.Run(t, new(MessengerInstallationSuite))
}

type MessengerInstallationSuite struct {
	MessengerBaseTestSuite
}

func (s *MessengerInstallationSuite) TestIgnoreUntargetedNetworkInstallationAdvertisement() {
	state := s.m.buildMessageState()
	installation := &messagingtypes.Installation{ID: "other-installation"}
	state.AllInstallations.Store(installation.ID, installation)
	state.CurrentMessageState = &CurrentMessageState{WhisperTimestamp: 1}
	message := &protobuf.SyncPairInstallation{
		Clock:          1,
		InstallationId: installation.ID,
		Name:           "Old device",
		DeviceType:     "mobile",
	}

	s.Require().NoError(s.m.HandleSyncPairInstallation(context.Background(), state, message, &common.StatusMessage{}))
	s.Require().Nil(installation.InstallationMetadata)
	_, modified := state.ModifiedInstallations.Load(installation.ID)
	s.Require().False(modified)
}

func (s *MessengerInstallationSuite) TestRejectUntargetedNetworkInstallationSend() {
	_, err := s.m.SendPairInstallation(context.Background(), "", nil)
	s.Require().ErrorContains(err, "target installation ID is required")
}

func (s *MessengerInstallationSuite) TestInstallationActivityUpdatesExistingDevice() {
	metadata := &messagingtypes.InstallationMetadata{Name: "phone", DeviceType: "ios"}
	installation := &messagingtypes.Installation{ID: "phone", Timestamp: 100, Enabled: true, InstallationMetadata: metadata}
	s.m.allInstallations.Store(installation.ID, installation)

	response := &MessengerResponse{}
	s.m.handleInstallationActivities([]messagingtypes.InstallationActivity{
		{InstallationID: "unknown", Timestamp: 300},
		{InstallationID: "phone", Timestamp: 200},
		{InstallationID: "phone", Timestamp: 150},
	}, response)
	updated, ok := s.m.allInstallations.Load("phone")
	s.Require().True(ok)
	s.Require().Equal(int64(200), updated.Timestamp)
	s.Require().True(updated.Enabled)
	s.Require().Equal(metadata, updated.InstallationMetadata)
	s.Require().Equal([]*messagingtypes.Installation{updated}, response.Installations())
	s.Require().True(response.IsEmpty() == false)
	_, ok = s.m.modifiedInstallations.Load("phone")
	s.Require().False(ok)
	_, ok = s.m.allInstallations.Load("unknown")
	s.Require().False(ok)
}

func (s *MessengerInstallationSuite) TestInstallationActivityConcurrentMutations() {
	installation := &messagingtypes.Installation{
		ID: "phone", Enabled: true, Timestamp: 1,
		InstallationMetadata: &messagingtypes.InstallationMetadata{Name: "phone", DeviceType: "ios"},
	}
	_, err := s.m.messaging.AddInstallation(crypto.CompressPubkey(&s.m.identity.PublicKey), 1, installation, true)
	s.Require().NoError(err)
	s.m.allInstallations.Store(installation.ID, installation)
	s.Require().NoError(s.m.SetInstallationMetadata(installation.ID, installation.InstallationMetadata))

	for timestamp := int64(2); timestamp < 52; timestamp++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		var mutationErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			s.m.handleInstallationActivities([]messagingtypes.InstallationActivity{{
				InstallationID: installation.ID, Timestamp: timestamp,
			}}, &MessengerResponse{})
		}()
		go func() {
			defer wg.Done()
			<-start
			mutationErr = s.m.DisableInstallation(installation.ID)
		}()
		close(start)
		wg.Wait()
		s.Require().NoError(mutationErr)
		actual, ok := s.m.allInstallations.Load(installation.ID)
		s.Require().True(ok)
		s.Require().False(actual.Enabled)
		s.Require().Equal(timestamp, actual.Timestamp)
		s.Require().Equal("phone", actual.InstallationMetadata.Name)
		_, err = s.m.EnableInstallation(installation.ID)
		s.Require().NoError(err)
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	var deleteErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		s.m.handleInstallationActivities([]messagingtypes.InstallationActivity{{
			InstallationID: installation.ID, Timestamp: 100,
		}}, &MessengerResponse{})
	}()
	go func() {
		defer wg.Done()
		<-start
		deleteErr = s.m.DeleteInstallation(installation.ID)
	}()
	close(start)
	wg.Wait()
	s.Require().NoError(deleteErr)
	_, ok := s.m.allInstallations.Load(installation.ID)
	s.Require().False(ok)
	persisted, err := s.m.messaging.GetOurInstallations(&s.m.identity.PublicKey)
	s.Require().NoError(err)
	for _, entry := range persisted {
		s.Require().NotEqual(installation.ID, entry.ID)
	}
}

func TestInstallationActivityConcurrentPairMetadata(t *testing.T) {
	m := &Messenger{allInstallations: new(installationMap), logger: zap.NewNop(), installationID: "local"}
	m.allInstallations.Store("phone", &messagingtypes.Installation{ID: "phone", Timestamp: 1})
	state := &ReceivedMessageState{
		CurrentMessageState:   &CurrentMessageState{WhisperTimestamp: 1},
		AllInstallations:      m.allInstallations,
		ModifiedInstallations: new(stringBoolMap),
		TargetedInstallations: new(stringBoolMap),
	}
	message := &protobuf.SyncPairInstallation{
		Clock: 1, InstallationId: "phone", TargetInstallationId: "local", Name: "phone", DeviceType: "ios",
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	var pairErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for timestamp := int64(2); timestamp < 102; timestamp++ {
			m.handleInstallationActivities([]messagingtypes.InstallationActivity{{
				InstallationID: "phone", Timestamp: timestamp,
			}}, &MessengerResponse{})
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 100; i++ {
			if pairErr = m.HandleSyncPairInstallation(context.Background(), state, message, nil); pairErr != nil {
				return
			}
		}
	}()
	close(start)
	wg.Wait()
	require.NoError(t, pairErr)
	actual, ok := m.allInstallations.Load("phone")
	require.True(t, ok)
	require.EqualValues(t, 101, actual.Timestamp)
	require.Equal(t, "phone", actual.InstallationMetadata.Name)
}

func (s *MessengerInstallationSuite) TestReceiveInstallation() {
	theirMessenger := s.anotherMessenger()

	err := theirMessenger.SetInstallationMetadata(theirMessenger.installationID, &messagingtypes.InstallationMetadata{
		Name:       "their-name",
		DeviceType: "their-device-type",
	})
	s.Require().NoError(err)
	response, err := theirMessenger.SendPairInstallation(context.Background(), s.m.installationID, nil)
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Len(response.Chats(), 1)
	s.Require().False(response.Chats()[0].Active)

	// Wait for the message to reach its destination
	response, err = WaitOnMessengerResponse(
		s.m,
		func(r *MessengerResponse) bool { return len(r.Installations()) > 0 },
		"installation not received",
	)

	s.Require().NoError(err)
	actualInstallation := response.Installations()[0]
	s.Require().Equal(theirMessenger.installationID, actualInstallation.ID)
	s.Require().False(actualInstallation.Enabled)
	s.Require().NotNil(actualInstallation.InstallationMetadata)
	s.Require().Equal("their-name", actualInstallation.InstallationMetadata.Name)
	s.Require().Equal("their-device-type", actualInstallation.InstallationMetadata.DeviceType)

	_, err = s.m.EnableInstallation(theirMessenger.installationID)
	s.Require().NoError(err)

	contactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	contact, err := contacts.BuildContactFromPublicKey(&contactKey.PublicKey)
	s.Require().NoError(err)
	response, err = s.m.AddContact(context.Background(), &requests.AddContact{ID: contact.ID, CustomizationColor: string(multiaccountscommon.CustomizationColorRed)})
	s.Require().NoError(err)

	s.Require().Len(response.Contacts, 1)
	s.Require().Equal(response.Contacts[0].ID, contact.ID)
	s.Require().Equal(response.Contacts[0].CustomizationColor, multiaccountscommon.CustomizationColorRed)

	// Wait for the message to reach its destination
	response, err = WaitOnMessengerResponse(
		theirMessenger,
		func(r *MessengerResponse) bool { return len(r.Contacts) == 1 && r.Contacts[0].ID == contact.ID },
		"contact not received",
	)
	s.Require().NoError(err)

	actualContact := response.Contacts[0]
	s.Require().Equal(contact.ID, actualContact.ID)
	s.Require().True(actualContact.Added())

	// Simulate update from contact
	contact.LastUpdated = 10
	contact.DisplayName = "display-name"
	contact.CustomizationColor = multiaccountscommon.CustomizationColorRed

	s.Require().NoError(s.m.persistence.SaveContacts([]*contacts.Contact{contact}))
	// Trigger syncing of contact
	err = s.m.syncContact(context.Background(), contact, s.m.dispatchMessage)
	s.Require().NoError(err)

	// Wait for the message to reach its destination
	_, err = WaitOnMessengerResponse(
		theirMessenger,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) == 1 &&
				r.Contacts[0].ID == contact.ID &&
				// Make sure lastupdated is **not** synced
				actualContact.LastUpdated == 0 &&
				r.Contacts[0].DisplayName == "display-name" &&
				r.Contacts[0].CustomizationColor == multiaccountscommon.CustomizationColorRed
		},
		"contact not received",
	)
	s.Require().NoError(err)

	chat := CreatePublicChat(statusChatID, s.m.getTimesource())
	err = s.m.SaveChat(chat)
	s.Require().NoError(err)

	response, err = WaitOnMessengerResponse(
		theirMessenger,
		func(r *MessengerResponse) bool { return len(r.Chats()) > 0 },
		"sync chat not received",
	)

	s.Require().NoError(err)

	actualChat := response.Chats()[0]
	s.Require().Equal(statusChatID, actualChat.ID)
	s.Require().True(actualChat.Active)
}

func (s *MessengerInstallationSuite) TestSyncInstallation() {
	// add contact
	contactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)

	contact, err := contacts.BuildContactFromPublicKey(&contactKey.PublicKey)
	s.Require().NoError(err)

	// mock added as mutual contact
	contact.LastUpdated = 1
	contact.ContactRequestReceived(1)
	s.m.allContacts.Store(contact.ID, contact)

	contact.LocalNickname = "Test Nickname"
	_, err = s.m.AddContact(context.Background(), &requests.AddContact{ID: contact.ID, CustomizationColor: string(multiaccountscommon.CustomizationColorRed)})
	s.Require().NoError(err)
	_, err = s.m.SetContactLocalNickname(&requests.SetContactLocalNickname{ID: types.Hex2Bytes(contact.ID), Nickname: contact.LocalNickname})
	s.Require().NoError(err)

	//add bookmark
	bookmark := browsers.Bookmark{
		Name:    "status official site",
		URL:     "https://status.im",
		Removed: false,
	}
	_, err = s.m.browserDatabase.StoreBookmark(bookmark)
	s.Require().NoError(err)

	// add chat
	chat := CreatePublicChat(statusChatID, s.m.getTimesource())
	err = s.m.SaveChat(chat)
	s.Require().NoError(err)

	// Create group chat
	response, err := s.m.CreateGroupChatWithMembers(context.Background(), "group", []string{})
	s.NoError(err)
	s.Require().Len(response.Chats(), 1)

	ourGroupChat := response.Chats()[0]

	err = s.m.SaveChat(ourGroupChat)
	s.NoError(err)

	// Generate test image bigger than BannerDim
	testImage := image.NewRGBA(image.Rect(0, 0, 20, 10))

	tmpTestFilePath := s.T().TempDir() + "/test.png"
	file, err := os.Create(tmpTestFilePath)
	s.NoError(err)
	defer file.Close()

	err = png.Encode(file, testImage)
	s.Require().NoError(err)

	groupImg := images.CroppedImage{
		ImagePath: tmpTestFilePath,
		X:         1,
		Y:         1,
		Width:     10,
		Height:    5,
	}

	// Add image to chat
	response, err = s.m.EditGroupChat(context.Background(), ourGroupChat.ID, "test_admin_group", "#FF00FF", groupImg)
	s.Require().NoError(err)
	s.Require().Len(response.Chats(), 1)
	s.Require().Equal("test_admin_group", response.Chats()[0].Name)
	s.Require().Equal("#FF00FF", response.Chats()[0].Color)
	ourGroupChat = response.Chats()[0]

	// Create second group chat and deactivate it
	response, err = s.m.CreateGroupChatWithMembers(context.Background(), "deactivated-group", []string{})
	s.NoError(err)
	s.Require().Len(response.Chats(), 1)

	ourDeactivatedGroupChat := response.Chats()[0]
	err = s.m.SaveChat(ourDeactivatedGroupChat)
	s.NoError(err)
	_, err = s.m.deactivateChat(ourDeactivatedGroupChat.ID, 0, true, true)
	s.NoError(err)

	// Create Alice for the 1-1 chat
	alice := s.newMessenger()

	// Create 1-1 chat
	ourOneOneChat := CreateOneToOneChat("Our 1TO1", &alice.identity.PublicKey, alice.getTimesource())
	err = s.m.SaveChat(ourOneOneChat)
	s.Require().NoError(err)

	// add and deactivate chat
	chat2 := CreatePublicChat(removedChatID, s.m.getTimesource())
	chat2.DeletedAtClockValue = 1
	err = s.m.SaveChat(chat2)
	s.Require().NoError(err)
	_, err = s.m.deactivateChat(removedChatID, 0, true, true)
	s.Require().NoError(err)

	// pair
	theirMessenger := s.anotherMessenger()
	err = theirMessenger.SaveChat(chat2)
	s.Require().NoError(err)

	err = theirMessenger.SetInstallationMetadata(theirMessenger.installationID, &messagingtypes.InstallationMetadata{
		Name:       "their-name",
		DeviceType: "their-device-type",
	})
	s.Require().NoError(err)
	response, err = theirMessenger.SendPairInstallation(context.Background(), s.m.installationID, nil)
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Len(response.Chats(), 1)
	s.Require().False(response.Chats()[0].Active)

	// Wait for the message to reach its destination
	response, err = WaitOnMessengerResponse(
		s.m,
		func(r *MessengerResponse) bool { return len(r.Installations()) > 0 },
		"installation not received",
	)

	s.Require().NoError(err)
	actualInstallation := response.Installations()[0]
	s.Require().Equal(theirMessenger.installationID, actualInstallation.ID)
	s.Require().NotNil(actualInstallation.InstallationMetadata)
	s.Require().Equal("their-name", actualInstallation.InstallationMetadata.Name)
	s.Require().Equal("their-device-type", actualInstallation.InstallationMetadata.DeviceType)

	_, err = s.m.EnableInstallation(theirMessenger.installationID)
	s.Require().NoError(err)

	// sync
	err = s.m.SyncDevices(context.Background(), "ens-name", "profile-image", false, nil)
	s.Require().NoError(err)

	var allChats []*Chat
	var actualContact *contacts.Contact
	var bookmarks []*browsers.Bookmark
	// Wait for the message to reach its destination
	err = testutils.RetryWithBackOff(func() error {
		var err error
		response, err = theirMessenger.RetrieveAll()
		if err != nil {
			return err
		}

		allChats = append(allChats, response.Chats()...)
		for _, c := range response.Contacts {
			if c.LocalNickname == contact.LocalNickname {
				actualContact = c
				break
			}
		}
		bookmarks = append(bookmarks, response.GetBookmarks()...)

		if len(allChats) >= 5 && actualContact != nil && len(bookmarks) >= 1 {
			return nil
		}

		return errors.New("not received all chats & contacts & bookmarks yet")

	})

	s.Require().NoError(err)

	var statusChat *Chat
	var groupChat *Chat
	var removedGroupChat *Chat
	var oneToOneChat *Chat
	var removedChat *Chat
	for _, c := range allChats {
		if c.ID == statusChatID {
			statusChat = c
		}
		if c.ID == ourGroupChat.ID {
			groupChat = c
		}
		if c.ID == ourDeactivatedGroupChat.ID {
			removedGroupChat = c
		}
		if c.ID == ourOneOneChat.ID {
			oneToOneChat = c
		}
		if c.ID == removedChatID {
			removedChat = c
		}
	}

	s.Require().NotNil(statusChat)
	s.Require().NotNil(groupChat)
	s.Require().NotNil(removedGroupChat)
	s.Require().NotNil(oneToOneChat)

	s.Require().Equal(ourGroupChat.Name, groupChat.Name)
	s.Require().True(ourGroupChat.Active)

	s.Require().Equal(ourDeactivatedGroupChat.Name, removedGroupChat.Name)
	s.Require().False(removedGroupChat.Active)

	s.Require().Equal("", oneToOneChat.Name) // We set 1-1 chat names to "" because the name is not good
	s.Require().True(oneToOneChat.Active)

	s.Require().True(actualContact.Added())
	s.Require().Equal("Test Nickname", actualContact.LocalNickname)
	s.Require().Equal(multiaccountscommon.CustomizationColorRed, actualContact.CustomizationColor)
	s.Require().True(actualContact.HasAddedUs())
	s.Require().True(actualContact.Mutual())

	bookmarks, err = theirMessenger.browserDatabase.GetBookmarks()
	s.Require().NoError(err)
	s.Require().Equal(1, len(bookmarks))

	s.Require().NotNil(removedChat)
	s.Require().False(removedChat.Active)

}

func (s *MessengerInstallationSuite) TestSyncDevices_DoesNotSyncSelfAsContact() {
	s.m.SetLocalPairing(true)
	defer s.m.SetLocalPairing(false)

	canonicalSelfID := s.m.myHexIdentity()
	nonCanonicalSelfID := "0X" + strings.ToUpper(canonicalSelfID[2:])

	selfContact, err := contacts.BuildContactFromPublicKey(&s.m.identity.PublicKey)
	s.Require().NoError(err)
	selfContact.ContactRequestSent(1)

	nonCanonicalSelfContact, err := contacts.BuildContact(nonCanonicalSelfID, &s.m.identity.PublicKey)
	s.Require().NoError(err)
	nonCanonicalSelfContact.ContactRequestSent(1)

	otherContactKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	otherContact, err := contacts.BuildContactFromPublicKey(&otherContactKey.PublicKey)
	s.Require().NoError(err)
	otherContact.ContactRequestSent(1)

	s.m.allContacts.Store(selfContact.ID, selfContact)
	s.m.allContacts.Store(nonCanonicalSelfContact.ID, nonCanonicalSelfContact)
	s.m.allContacts.Store(otherContact.ID, otherContact)

	syncedContactIDs := map[string]int{}
	rawMessageHandler := func(_ context.Context, rawMessage common.RawMessage) (common.RawMessage, error) {
		if rawMessage.MessageType != protobuf.ApplicationMetadataMessage_SYNC_INSTALLATION_CONTACT_V2 {
			return rawMessage, nil
		}

		syncContact := &protobuf.SyncInstallationContactV2{}
		err := proto.Unmarshal(rawMessage.Payload, syncContact)
		s.Require().NoError(err)
		syncedContactIDs[syncContact.Id]++

		return rawMessage, nil
	}

	err = s.m.SyncDevices(context.Background(), "", "", false, rawMessageHandler)
	s.Require().NoError(err)

	s.Require().Zero(syncedContactIDs[canonicalSelfID])
	s.Require().Zero(syncedContactIDs[nonCanonicalSelfID])
	s.Require().Equal(1, syncedContactIDs[otherContact.ID])
}

func (s *MessengerInstallationSuite) TestSyncInstallationNewMessages() {
	bob1 := s.m
	bob2 := s.anotherMessenger()
	alice := s.newMessenger()

	err := bob2.SetInstallationMetadata(bob2.installationID, &messagingtypes.InstallationMetadata{
		Name:       "their-name",
		DeviceType: "their-device-type",
	})
	s.Require().NoError(err)
	response, err := bob2.SendPairInstallation(context.Background(), bob1.installationID, nil)
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Len(response.Chats(), 1)
	s.Require().False(response.Chats()[0].Active)

	// Wait for the message to reach its destination
	response, err = WaitOnMessengerResponse(
		bob1,
		func(r *MessengerResponse) bool { return len(r.Installations()) > 0 },
		"installation not received",
	)

	s.Require().NoError(err)
	actualInstallation := response.Installations()[0]
	s.Require().Equal(bob2.installationID, actualInstallation.ID)
	_, err = bob1.EnableInstallation(bob2.installationID)
	s.Require().NoError(err)

	// send a message from bob1 to alice, it should be received on both bob1 and bob2

	alicePkString := types.EncodeHex(crypto.FromECDSAPub(&alice.identity.PublicKey))
	chat := CreateOneToOneChat(alicePkString, &alice.identity.PublicKey, bob1.getTimesource())
	s.Require().NoError(bob1.SaveChat(chat))

	inputMessage := buildTestMessage(*chat)
	_, err = s.m.SendChatMessage(context.Background(), inputMessage)
	s.Require().NoError(err)

	// Wait for the message to reach its destination
	_, err = WaitOnMessengerResponse(
		bob2,
		func(r *MessengerResponse) bool { return len(r.Messages()) > 0 },
		"message not received",
	)
	s.Require().NoError(err)
}

func (s *MessengerInstallationSuite) TestInitInstallations() {
	m := s.anotherMessenger()

	// m.InitInstallations is already called when we set-up the messenger for
	// testing, thus this test has no act phase.
	// err = m.InitInstallations()

	// We get one installation when the messenger initializes installations
	// correctly.
	s.Require().Equal(1, m.allInstallations.Len())

	deviceName, err := httpserver.GetDeviceName()
	s.Require().NoError(err)
	installation, ok := m.allInstallations.Load(m.installationID)
	s.Require().True(ok)
	s.Require().Equal(deviceName+" ", installation.InstallationMetadata.Name)
	s.Require().Equal(runtime.GOOS, installation.InstallationMetadata.DeviceType)
}
