package protocol

import (
	"context"
	"math"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/ens"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/crypto/types"
	multiaccountscommon "github.com/status-im/status-go/internal/db/multiaccounts/common"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/protocol/requests"
)

// queuedENSName returns the ENS name awaiting on-chain verification for publicKey.
func queuedENSName(m *Messenger, publicKey string) string {
	records, err := ens.NewPersistence(m.database).GetENSToBeVerified(math.MaxInt64)
	if err != nil {
		return ""
	}
	for _, r := range records {
		if r.PublicKey == publicKey {
			return r.Name
		}
	}
	return ""
}

func TestMessengerContactUpdateSuite(t *testing.T) {
	suite.Run(t, new(MessengerContactUpdateSuite))
}

type MessengerContactUpdateSuite struct {
	MessengerBaseTestSuite
}

func (s *MessengerContactUpdateSuite) TestReceiveContactUpdate() {
	theirName := "ens-name.stateofus.eth"

	contactID := types.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))

	theirMessenger := s.newMessenger()

	// Set ENS name
	err := theirMessenger.settings.SaveSettingField(settings.PreferredName, theirName)
	s.Require().NoError(err)

	theirContactID := types.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))

	response, err := theirMessenger.AddContact(context.Background(), &requests.AddContact{ID: contactID})
	s.Require().NoError(err)
	s.Require().NotNil(response)

	s.Require().Len(response.Contacts, 1)
	contact := response.Contacts[0]
	// It should add the contact
	s.Require().True(contact.Added())

	// It should a one to one chat
	s.Require().Len(response.Chats(), 1)
	s.Require().False(response.Chats()[0].Active)

	//// It should a one to one chat
	//s.Require().Len(response.Chats(), 1)
	//s.Require().False(response.Chats()[0].Active)

	// Wait for the message to reach its destination
	response, err = WaitOnMessengerResponse(
		s.m,
		func(r *MessengerResponse) bool { return len(r.Contacts) > 0 },
		"contact request not received",
	)
	s.Require().NoError(err)

	receivedContact := response.Contacts[0]
	s.Require().Equal(theirName, receivedContact.EnsName)
	s.Require().False(receivedContact.ENSVerified)
	s.Require().Equal(theirName, queuedENSName(s.m, theirContactID), "the claimed name is queued for verification")
	s.Require().NotEmpty(receivedContact.LastUpdated)
	s.Require().True(receivedContact.HasAddedUs())

	newPicture := "new-picture"
	err = theirMessenger.SendContactUpdates(context.Background(), newEnsName, newPicture, multiaccountscommon.CustomizationColorRed)
	s.Require().NoError(err)

	// Wait for the message to reach its destination
	response, err = WaitOnMessengerResponse(
		s.m,
		func(r *MessengerResponse) bool {
			return len(r.Contacts) > 0 && response.Contacts[0].ID == theirContactID
		},
		"contact request not received",
	)

	s.Require().NoError(err)

	receivedContact = response.Contacts[0]
	s.Require().Equal(theirContactID, receivedContact.ID)
	s.Require().Equal(newEnsName, receivedContact.EnsName)
	s.Require().False(receivedContact.ENSVerified)
	s.Require().Equal(receivedContact.CustomizationColor, multiaccountscommon.CustomizationColorRed)
	s.Require().NotEmpty(receivedContact.LastUpdated)
}

func (s *MessengerContactUpdateSuite) TestAddContact() {
	contactID := types.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))

	theirMessenger := s.newMessenger()

	theirMessenger.account.CustomizationColor = multiaccountscommon.CustomizationColorSky
	response, err := theirMessenger.AddContact(context.Background(), &requests.AddContact{ID: contactID, CustomizationColor: string(multiaccountscommon.CustomizationColorRed)})
	s.Require().NoError(err)
	s.Require().NotNil(response)

	s.Require().Len(response.Contacts, 1)
	contact := response.Contacts[0]

	// It adds the one to one chat
	s.Require().Len(response.Chats(), 1)

	// It should add the contact
	s.Require().True(contact.Added())
	s.Require().Equal(contact.CustomizationColor, multiaccountscommon.CustomizationColorRed)

	// Wait for the message to reach its destination
	response, err = WaitOnMessengerResponse(
		s.m,
		func(r *MessengerResponse) bool { return len(r.Contacts) > 0 },
		"contact request not received",
	)
	s.Require().NoError(err)

	receivedContact := response.Contacts[0]
	s.Require().NotEmpty(receivedContact.LastUpdated)
	s.Require().Equal(receivedContact.CustomizationColor, multiaccountscommon.CustomizationColorSky)
}

func (s *MessengerContactUpdateSuite) TestAddContactWithENS() {
	contactID := types.EncodeHex(crypto.FromECDSAPub(&s.m.identity.PublicKey))
	ensName := "blah.stateofus.eth"

	theirMessenger := s.newMessenger()

	response, err := theirMessenger.AddContact(context.Background(), &requests.AddContact{ID: contactID, ENSName: ensName})
	s.Require().NoError(err)
	s.Require().NotNil(response)
	s.Require().Len(response.Contacts, 1)
	s.Require().Equal(ensName, response.Contacts[0].EnsName)
	s.Require().False(response.Contacts[0].ENSVerified, "a claimed ENS name is verified on-chain, not trusted")

	s.Require().Len(response.Contacts, 1)
	contact := response.Contacts[0]

	// It adds the one to one chat
	s.Require().Len(response.Chats(), 1)

	// It should add the contact
	s.Require().True(contact.Added())

	// Wait for the message to reach its destination
	response, err = WaitOnMessengerResponse(
		s.m,
		func(r *MessengerResponse) bool { return len(r.Contacts) > 0 },
		"contact request not received",
	)
	s.Require().NoError(err)

	receivedContact := response.Contacts[0]
	s.Require().NotEmpty(receivedContact.LastUpdated)
}

func (s *MessengerContactUpdateSuite) sendChatMessageWithPreferredName(preferredName string) string {
	theirMessenger := s.newMessenger()
	s.Require().NoError(theirMessenger.settings.SaveSettingField(settings.PreferredName, preferredName))

	chat := CreateOneToOneChat(preferredName, &s.m.identity.PublicKey, theirMessenger.getTimesource())
	s.Require().NoError(theirMessenger.SaveChat(chat))
	_, err := theirMessenger.SendChatMessage(context.Background(), buildTestMessage(*chat))
	s.Require().NoError(err)

	_, err = WaitOnMessengerResponse(
		s.m,
		func(r *MessengerResponse) bool { return len(r.Messages()) > 0 },
		"chat message not received",
	)
	s.Require().NoError(err)
	return types.EncodeHex(crypto.FromECDSAPub(&theirMessenger.identity.PublicKey))
}

func (s *MessengerContactUpdateSuite) TestChatMessageCarriesSenderENSName() {
	theirName := "sender.stateofus.eth"
	theirContactID := s.sendChatMessageWithPreferredName(theirName)
	s.Require().Equal(theirName, queuedENSName(s.m, theirContactID), "a stranger's claimed name is queued for verification")

	contact, ok := s.m.allContacts.Load(theirContactID)
	s.Require().True(ok)
	s.Require().Equal(theirName, contact.EnsName)
	s.Require().False(contact.ENSVerified)
}

func (s *MessengerContactUpdateSuite) TestChatMessageWithoutENSNameCarriesNone() {
	theirContactID := s.sendChatMessageWithPreferredName("not-an-ens-name")
	s.Require().Empty(queuedENSName(s.m, theirContactID))
}

func (s *MessengerContactUpdateSuite) TestVerdictForAbandonedNameIsIgnored() {
	contact := &contacts.Contact{ID: "0xabandoned", EnsName: "current.eth"}
	s.m.allContacts.Store(contact.ID, contact)

	s.m.handleENSVerified([]*ens.VerificationRecord{{PublicKey: contact.ID, Name: "previous.eth", Verified: true}})
	s.Require().Equal("current.eth", contact.EnsName)
	s.Require().False(contact.ENSVerified)

	s.m.handleENSVerified([]*ens.VerificationRecord{{PublicKey: contact.ID, Name: "current.eth", Verified: true}})
	s.Require().True(contact.ENSVerified)
}
