package protocol

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/suite"

	accsmanagementtypes "github.com/status-im/status-go/internal/accounts-management/types"
	"github.com/status-im/status-go/internal/db/multiaccounts/accounts"
	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/protocol/backupsync"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/syncing"
)

const (
	testGeneratedName = "Wobbly Calm Otter"
	testEnsName       = "alice.stateofus.eth"
)

func TestMessengerProfileNameSuite(t *testing.T) {
	suite.Run(t, new(MessengerProfileNameSuite))
}

// The profile name stored outside the encrypted profile database, which the login screen shows.
type MessengerProfileNameSuite struct {
	MessengerBaseTestSuite
}

func (s *MessengerProfileNameSuite) SetupTest() {
	s.setupMessaging()

	var err error
	appSettings := newTestSettings()
	appSettings.Name = testGeneratedName
	s.m, err = newRunningTestMessenger(s.T(), s.messagingEnv, testMessengerConfig{appSettings: appSettings})
	s.Require().NoError(err)

	profileKp, _, _, err := accounts.GetProfileKeypairForTest(true, false, false)
	s.Require().NoError(err)
	profileKp.KeyUID = s.m.account.KeyUID
	profileKp.Name = DefaultProfileDisplayName
	profileKp.Accounts[0].KeyUID = s.m.account.KeyUID
	s.Require().NoError(s.m.settings.SaveOrUpdateKeypair(profileKp))
	s.Require().NoError(s.m.multiAccounts.SaveAccount(*s.m.account))
}

func (s *MessengerProfileNameSuite) storedName() string {
	account, err := s.m.multiAccounts.GetAccount(s.m.account.KeyUID)
	s.Require().NoError(err)
	s.Require().NotNil(account)
	return account.Name
}

func (s *MessengerProfileNameSuite) eventuallyStored(name string) {
	s.Require().Eventually(func() bool { return s.storedName() == name }, 5*time.Second, 10*time.Millisecond)
}

func (s *MessengerProfileNameSuite) setPreferredName(name string) {
	s.Require().NoError(s.m.settings.SaveSettingField(settings.PreferredName, name))
}

func (s *MessengerProfileNameSuite) TestFollowsPreferredName() {
	s.Require().NoError(s.m.SetDisplayName(testDisplayName))
	s.Require().Equal(testDisplayName, s.storedName())

	s.setPreferredName(testEnsName)
	s.eventuallyStored(testEnsName)

	s.setPreferredName("other.eth")
	s.eventuallyStored("other.eth")

	// released
	s.setPreferredName("")
	s.eventuallyStored(testDisplayName)
}

func (s *MessengerProfileNameSuite) TestDisplayNameChangeKeepsPreferredName() {
	s.setPreferredName(testEnsName)
	s.eventuallyStored(testEnsName)

	// the profile keypair follows the display name, not the profile name
	s.Require().NoError(s.m.SetDisplayName(testDisplayName))
	s.Require().Equal(testEnsName, s.storedName())
	keypair, err := s.m.settings.GetKeypairByKeyUID(s.m.account.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, keypair.Name)
	s.Require().ErrorIs(s.m.UpdateKeypairName(s.m.account.KeyUID, testEnsName), ErrCannotChangeKeypairName)
	s.Require().NoError(s.m.UpdateKeypair(&accsmanagementtypes.Keypair{KeyUID: keypair.KeyUID, Name: testDisplayName}))
	s.Require().ErrorIs(s.m.UpdateKeypair(&accsmanagementtypes.Keypair{KeyUID: keypair.KeyUID, Name: testEnsName}), ErrCannotChangeKeypairName)
}

// The stored name is only a copy, so failing to write it must not stop a display name change halfway.
func (s *MessengerProfileNameSuite) TestFailedRefreshKeepsDisplayNameChange() {
	_, err := s.m.multiAccounts.DB().Exec(`CREATE TRIGGER fail_name_update BEFORE UPDATE OF name ON accounts
		BEGIN SELECT RAISE(ABORT, 'name update failed'); END`)
	s.Require().NoError(err)
	storedName := s.storedName()

	s.Require().NoError(s.m.SetDisplayName(testDisplayName))
	keypair, err := s.m.settings.GetKeypairByKeyUID(s.m.account.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, keypair.Name)

	s.Require().NoError(s.m.SaveSyncDisplayName("synced name", uint64(time.Now().Add(time.Hour).UnixMilli())))
	s.Require().Equal(storedName, s.storedName())
}

func (s *MessengerProfileNameSuite) TestFollowsDisplayNameSetting() {
	s.Require().NoError(s.m.settings.SaveSettingField(settings.DisplayName, testDisplayName))
	s.eventuallyStored(testDisplayName)
}

// A change made right before a logout may not reach the settings loop.
func (s *MessengerProfileNameSuite) TestRefreshedOnShutdown() {
	m, err := newRunningTestMessenger(s.T(), s.messagingEnv, testMessengerConfig{})
	s.Require().NoError(err)
	s.Require().NoError(m.multiAccounts.SaveAccount(*m.account))
	_, err = m.settings.GetDB().Exec("UPDATE settings SET preferred_name = ?", testEnsName)
	s.Require().NoError(err)

	s.Require().NoError(m.Shutdown())

	account, err := m.multiAccounts.GetAccount(m.account.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testEnsName, account.Name)
}

func (s *MessengerProfileNameSuite) TestFallsBackToGeneratedName() {
	s.Require().NoError(s.m.SetDisplayName(testDisplayName))
	s.Require().NoError(s.m.SetDisplayName(""))
	s.Require().Equal(testGeneratedName, s.storedName())
}

func (s *MessengerProfileNameSuite) TestRefreshKeepsOtherAccountFields() {
	const loginTimestamp = int64(123456789)
	s.Require().NoError(s.m.multiAccounts.UpdateAccountTimestamp(s.m.account.KeyUID, loginTimestamp))

	s.Require().NoError(s.m.SaveSyncDisplayName(testDisplayName, 10))

	account, err := s.m.multiAccounts.GetAccount(s.m.account.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, account.Name)
	s.Require().Equal(loginTimestamp, account.Timestamp)
}

func (s *MessengerProfileNameSuite) handleSyncSetting(settingType protobuf.SyncSetting_Type, value string, clock uint64) {
	err := s.m.HandleSyncSetting(context.Background(), &ReceivedMessageState{Response: &MessengerResponse{}}, &protobuf.SyncSetting{
		Type:  settingType,
		Clock: clock,
		Value: &protobuf.SyncSetting_ValueString{ValueString: value},
	}, nil)
	s.Require().NoError(err)
}

func (s *MessengerProfileNameSuite) TestDeviceSync() {
	s.handleSyncSetting(protobuf.SyncSetting_PREFERRED_NAME, testEnsName, 10)
	s.eventuallyStored(testEnsName)

	s.handleSyncSetting(protobuf.SyncSetting_DISPLAY_NAME, testDisplayName, 20)
	s.Require().Equal(testEnsName, s.storedName())

	s.handleSyncSetting(protobuf.SyncSetting_PREFERRED_NAME, "", 30)
	s.eventuallyStored(testDisplayName)
}

func (s *MessengerProfileNameSuite) importBackup(settingsFirst bool, preferredNameClock, displayNameClock uint64) {
	importSettings := func() {
		_, err := syncing.ExtractAndSaveSyncSetting(s.m.settings, s.m.logger, &protobuf.SyncSetting{
			Type:  protobuf.SyncSetting_PREFERRED_NAME,
			Clock: preferredNameClock,
			Value: &protobuf.SyncSetting_ValueString{ValueString: testEnsName},
		})
		s.Require().NoError(err)
	}
	if settingsFirst {
		importSettings()
	}
	s.Require().NoError(s.m.handleBackedUpProfile(&protobuf.BackedUpProfile{
		KeyUid:           s.m.account.KeyUID,
		DisplayName:      testDisplayName,
		DisplayNameClock: displayNameClock,
	}, displayNameClock))
	if !settingsFirst {
		importSettings()
	}
}

func (s *MessengerProfileNameSuite) TestBackupSettingsBeforeProfile() {
	s.importBackup(true, 10, 20)
	s.eventuallyStored(testEnsName)
}

func (s *MessengerProfileNameSuite) TestBackupProfileBeforeSettings() {
	s.importBackup(false, 10, 20)
	s.eventuallyStored(testEnsName)
}

func (s *MessengerProfileNameSuite) TestBackupWithNewerPreferredName() {
	s.importBackup(true, 20, 10)
	s.eventuallyStored(testEnsName)
}

type backedUpProfileSignals struct {
	MessengerSignalsHandlerMock
	displayNames []string
}

func (h *backedUpProfileSignals) SendBackedUpProfile(response *backupsync.BackedUpDataResponse) {
	h.displayNames = append(h.displayNames, response.Profile.DisplayName)
}

func (s *MessengerProfileNameSuite) TestBackedUpProfileSignalCarriesDisplayName() {
	s.Require().NoError(s.m.settings.SaveSyncSetting(settings.DisplayName, testDisplayName, 20))
	s.setPreferredName(testEnsName)
	s.eventuallyStored(testEnsName)

	signals := &backedUpProfileSignals{}
	s.m.config.messengerSignalsHandler = signals
	defer func() { s.m.config.messengerSignalsHandler = nil }()

	for _, backup := range []*protobuf.BackedUpProfile{
		{DisplayName: "older name", DisplayNameClock: 10},
		{DisplayName: "invalid.eth", DisplayNameClock: 30},
	} {
		backup.KeyUid = s.m.account.KeyUID
		s.Require().NoError(s.m.handleBackedUpProfile(backup, backup.DisplayNameClock))
	}
	s.Require().Equal([]string{testDisplayName, testDisplayName}, signals.displayNames)
}

// Names stored before the stored name followed the preferred name are fixed by a login.
func (s *MessengerProfileNameSuite) TestRefreshedOnStart() {
	ensName := testEnsName
	appSettings := newTestSettings()
	appSettings.DisplayName = testDisplayName
	appSettings.PreferredName = &ensName

	m, err := newTestMessenger(s.T(), s.messagingEnv, testMessengerConfig{appSettings: appSettings})
	s.Require().NoError(err)
	m.account.Name = testDisplayName
	s.Require().NoError(m.multiAccounts.SaveAccount(*m.account))

	s.Require().NoError(m.messaging.Start())
	defer func() { s.Require().NoError(m.messaging.Stop()) }()
	_, err = m.Start()
	s.Require().NoError(err)
	defer func() { s.Require().NoError(m.Shutdown()) }()

	account, err := m.multiAccounts.GetAccount(m.account.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testEnsName, account.Name)
}
