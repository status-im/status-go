package protocol

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/db/appdatabase"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/ens"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/protocol/sqlite"
	"github.com/status-im/status-go/internal/testutils"
)

func newENSVerificationMessenger(t *testing.T) (*Messenger, *ens.Persistence) {
	db, err := testutils.SetupTestMemorySQLDB(appdatabase.DbInitializer{})
	require.NoError(t, err)
	require.NoError(t, sqlite.Migrate(db))
	t.Cleanup(func() { _ = db.Close() })
	return &Messenger{
		logger:      zap.NewNop(),
		ensVerifier: ens.New(zap.NewNop(), &testTimeSource{}, db, "", ""),
	}, ens.NewPersistence(db)
}

func TestQueueENSVerificationKeepsNewerVerifiedName(t *testing.T) {
	m, persistence := newENSVerificationMessenger(t)
	_, err := persistence.AddRecord(ens.VerificationRecord{PublicKey: "0x01", Name: "bob.eth", Clock: 100}, 0)
	require.NoError(t, err)
	require.NoError(t, updateRecords(persistence, []*ens.VerificationRecord{{PublicKey: "0x01", Name: "bob.eth", Clock: 100, Verified: true}}))
	contact := &contacts.Contact{ID: "0x01", EnsName: "bob.eth", ENSVerified: true}

	m.queueENSVerification(contact, "alice.eth", 50)

	require.Equal(t, "bob.eth", contact.EnsName)
	require.True(t, contact.ENSVerified)
}

func TestQueueENSVerificationIgnoresInvalidName(t *testing.T) {
	m, _ := newENSVerificationMessenger(t)
	contact := &contacts.Contact{ID: "0x01", EnsName: "bob.eth", ENSVerified: true}

	m.queueENSVerification(contact, "not-an-ens-name", 50)

	require.Equal(t, "bob.eth", contact.EnsName)
	require.True(t, contact.ENSVerified)
}

func TestQueueENSVerificationSetsNewNameUnverified(t *testing.T) {
	m, _ := newENSVerificationMessenger(t)
	contact := &contacts.Contact{ID: "0x01"}

	m.queueENSVerification(contact, "alice.eth", 50)

	require.Equal(t, "alice.eth", contact.EnsName)
	require.False(t, contact.ENSVerified)
}

func TestHandleENSVerifiedSkipsUnchangedContacts(t *testing.T) {
	m := &Messenger{
		logger:      zap.NewNop(),
		allContacts: &contactMap{me: &contacts.Contact{ID: "me"}, logger: zap.NewNop()},
	}
	m.allContacts.Store("0x01", &contacts.Contact{ID: "0x01", EnsName: "alice.eth", ENSVerified: false})

	require.NotPanics(t, func() {
		m.handleENSVerified([]*ens.VerificationRecord{{PublicKey: "0x01", Name: "alice.eth", Verified: false}})
	}, "an unchanged contact is neither saved nor published")
}

func finalFailedENSRecord(t *testing.T, persistence *ens.Persistence, failedAgo time.Duration) {
	finalFailedENSRecordOf(t, persistence, "0x01", failedAgo)
}

func finalFailedENSRecordOf(t *testing.T, persistence *ens.Persistence, publicKey string, failedAgo time.Duration) {
	_, err := persistence.AddRecord(ens.VerificationRecord{PublicKey: publicKey, Name: "alice.eth", Clock: 100}, 0)
	require.NoError(t, err)
	require.NoError(t, updateRecords(persistence, []*ens.VerificationRecord{{
		PublicKey:           publicKey,
		Name:                "alice.eth",
		VerifiedAt:          uint64(time.Now().Add(-failedAgo).Unix()),
		VerificationRetries: 100,
	}}))
}

func dueENSNames(t *testing.T, persistence *ens.Persistence) []string {
	records, err := persistence.GetENSToBeVerified(uint64(time.Now().Unix()))
	require.NoError(t, err)
	var names []string
	for _, r := range records {
		names = append(names, r.Name)
	}
	return names
}

func TestClaimENSNameAgainADayAfterFinalFailureIsRechecked(t *testing.T) {
	m, persistence := newENSVerificationMessenger(t)
	finalFailedENSRecord(t, persistence, 25*time.Hour)
	contact := &contacts.Contact{ID: "0x01", EnsName: "alice.eth"}

	changed := m.claimENSName(contact, "alice.eth", 200)

	require.False(t, changed)
	require.Equal(t, []string{"alice.eth"}, dueENSNames(t, persistence))
}

func TestClaimENSNameAgainWithinADayOfFinalFailureIsNotRechecked(t *testing.T) {
	m, persistence := newENSVerificationMessenger(t)
	finalFailedENSRecord(t, persistence, time.Hour)
	contact := &contacts.Contact{ID: "0x01", EnsName: "alice.eth"}

	require.False(t, m.claimENSName(contact, "alice.eth", 200))
	require.Empty(t, dueENSNames(t, persistence))
}

func TestClaimVerifiedENSNameAgainChangesNothing(t *testing.T) {
	m, persistence := newENSVerificationMessenger(t)
	_, err := persistence.AddRecord(ens.VerificationRecord{PublicKey: "0x01", Name: "alice.eth", Clock: 100}, 0)
	require.NoError(t, err)
	require.NoError(t, updateRecords(persistence, []*ens.VerificationRecord{{PublicKey: "0x01", Name: "alice.eth", Verified: true}}))
	contact := &contacts.Contact{ID: "0x01", EnsName: "alice.eth", ENSVerified: true}

	require.False(t, m.claimENSName(contact, "alice.eth", 200))
	require.True(t, contact.ENSVerified)
}

func TestClaimNewENSNameChangesContact(t *testing.T) {
	m, _ := newENSVerificationMessenger(t)
	contact := &contacts.Contact{ID: "0x01", EnsName: "alice.eth"}

	require.True(t, m.claimENSName(contact, "bob.eth", 200))
	require.Equal(t, "bob.eth", contact.EnsName)
	require.False(t, m.claimENSName(contact, "", 300))
	require.Equal(t, "bob.eth", contact.EnsName)
}

func updateRecords(p *ens.Persistence, records []*ens.VerificationRecord) error {
	updated, err := p.UpdateRecords(records)
	if err == nil && len(updated) != len(records) {
		err = fmt.Errorf("updated %d of %d records", len(updated), len(records))
	}
	return err
}

func (s *MessengerContactRequestSuite) TestContactUpdateClaimingAFailedENSNameAgainRequeuesIt() {
	persistence := ens.NewPersistence(s.m.database)
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contact, err := contacts.BuildContactFromPublicKey(&key.PublicKey)
	s.Require().NoError(err)
	contact.EnsName = "alice.eth"
	s.m.allContacts.Store(contact.ID, contact)
	finalFailedENSRecordOf(s.T(), persistence, contact.ID, 25*time.Hour)

	state := s.m.buildMessageState()
	state.CurrentMessageState = &CurrentMessageState{Contact: contact, PublicKey: &key.PublicKey}
	s.Require().NoError(s.m.HandleContactUpdate(context.Background(), state, &protobuf.ContactUpdate{Clock: 200, EnsName: "alice.eth"}, nil))

	s.Require().Equal([]string{"alice.eth"}, dueENSNames(s.T(), persistence))
	s.Require().False(contact.ENSVerified)
}

func (s *MessengerContactRequestSuite) TestOneToOneChatWithAnENSNameKeepsTheContactForItsVerification() {
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	chatID := crypto.PubkeyToHex(&key.PublicKey)

	_, err = s.m.CreateOneToOneChat(&requests.CreateOneToOneChat{ID: crypto.PubkeyToHexBytes(&key.PublicKey), ENSName: "alice.eth"})
	s.Require().NoError(err)

	contact, ok := s.m.allContacts.Load(chatID)
	s.Require().True(ok, "the verifier's result must find the contact")
	s.Require().Equal("alice.eth", contact.EnsName)
	s.Require().False(contact.ENSVerified)
}

func (s *MessengerContactRequestSuite) TestChatMessageIsSentWhenTheENSNameCannotBeRead() {
	recipientKey, err := crypto.GenerateKey()
	s.Require().NoError(err)
	chat := CreateOneToOneChat(crypto.PubkeyToHex(&recipientKey.PublicKey), &recipientKey.PublicKey, s.m.getTimesource())
	s.Require().NoError(s.m.SaveChat(chat))
	_, err = s.m.database.Exec(`ALTER TABLE settings RENAME COLUMN preferred_name TO preferred_name_unreadable`)
	s.Require().NoError(err)
	_, err = s.m.settings.ENSName()
	s.Require().Error(err)

	message := common.NewMessage()
	message.ChatId = chat.ID
	message.Text = "hello"
	message.ContentType = protobuf.ChatMessage_TEXT_PLAIN
	_, err = s.m.SendChatMessage(context.Background(), message)

	s.Require().NoError(err, "the ENS name is optional metadata")
}

func (s *MessengerContactRequestSuite) TestENSVerdictAndANewClaimDoNotRace() {
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contact, err := contacts.BuildContactFromPublicKey(&key.PublicKey)
	s.Require().NoError(err)
	s.m.allContacts.Store(contact.ID, contact)

	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			s.m.handleENSVerified([]*ens.VerificationRecord{{PublicKey: contact.ID, Name: "alice.eth", Verified: i%2 == 0}})
		}
	}()
	for i := 0; i < 50; i++ {
		name := "alice.eth"
		if i%2 == 1 {
			name = "bob.eth"
		}
		s.m.claimENSName(contact, name, uint64(100+i))
	}
	<-done
}

func (s *MessengerContactRequestSuite) TestContactUpdateWithoutENSNameWithdrawsTheClaim() {
	persistence := ens.NewPersistence(s.m.database)
	key, err := crypto.GenerateKey()
	s.Require().NoError(err)
	contact, err := contacts.BuildContactFromPublicKey(&key.PublicKey)
	s.Require().NoError(err)
	_, err = persistence.AddRecord(ens.VerificationRecord{PublicKey: contact.ID, Name: "alice.eth", Clock: 100}, 0)
	s.Require().NoError(err)
	s.Require().NoError(updateRecords(persistence, []*ens.VerificationRecord{{PublicKey: contact.ID, Name: "alice.eth", Clock: 100, Verified: true}}))
	contact.EnsName, contact.ENSVerified, contact.LastUpdated = "alice.eth", true, 100
	s.m.allContacts.Store(contact.ID, contact)

	state := s.m.buildMessageState()
	state.CurrentMessageState = &CurrentMessageState{Contact: contact, PublicKey: &key.PublicKey}
	s.Require().NoError(s.m.HandleContactUpdate(context.Background(), state, &protobuf.ContactUpdate{Clock: 200}, nil))

	s.Require().Empty(contact.EnsName)
	record, err := persistence.GetVerifiedRecord(contact.ID)
	s.Require().NoError(err)
	s.Require().Nil(record, "the name must not come back after a restart")
}
