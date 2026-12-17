package protocol

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/status-im/status-go/internal/db/multiaccounts/accounts"
	protocolcommon "github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/testutils"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

const testDisplayName = "My New Display Name"

func TestMessengerProfileDisplayNameHandlerSuite(t *testing.T) {
	suite.Run(t, new(MessengerProfileDisplayNameHandlerSuite))
}

type MessengerProfileDisplayNameHandlerSuite struct {
	MessengerBaseTestSuite
}

func (s *MessengerProfileDisplayNameHandlerSuite) TestDisplayNameChange() {
	// check display name for the created instance
	displayName, err := s.m.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().Equal(DefaultProfileDisplayName, displayName)

	// add profile keypair
	profileKp, _, _, err := accounts.GetProfileKeypairForTest(true, false, false)
	s.Require().NoError(err)
	profileKp.KeyUID = s.m.account.KeyUID
	profileKp.Name = DefaultProfileDisplayName
	profileKp.Accounts[0].KeyUID = s.m.account.KeyUID

	err = s.m.settings.SaveOrUpdateKeypair(profileKp)
	s.Require().NoError(err)

	// check account is present in the db
	dbProfileKp, err := s.m.settings.GetKeypairByKeyUID(profileKp.KeyUID)
	s.Require().NoError(err)
	s.Require().True(accounts.SameKeypairs(profileKp, dbProfileKp))

	// save account will create the account
	err = s.m.multiAccounts.SaveAccount(*s.m.account)
	s.Require().NoError(err)
	// set new display name
	err = s.m.SetDisplayName(testDisplayName)
	s.Require().NoError(err)

	// set the same display name (should do nothing)
	err = s.m.SetDisplayName(testDisplayName)
	s.Require().NoError(err)

	// check display name after change - mutliaccount
	multiAcc, err := s.m.multiAccounts.GetAccount(s.m.account.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, multiAcc.Name)

	// check display name after change - settings
	displayName, err = s.m.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, displayName)

	// check display name after change - keypair
	dbProfileKp, err = s.m.settings.GetKeypairByKeyUID(profileKp.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, dbProfileKp.Name)
}

func (s *MessengerProfileDisplayNameHandlerSuite) TestDisplayNameSync() {
	// check display name for the created instance
	displayName, err := s.m.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().Equal(DefaultProfileDisplayName, displayName)

	// add profile keypair
	profileKp, _, _, err := accounts.GetProfileKeypairForTest(true, true, false)
	s.Require().NoError(err)
	profileKp.KeyUID = s.m.account.KeyUID
	profileKp.Name = DefaultProfileDisplayName
	profileKp.Accounts[0].KeyUID = s.m.account.KeyUID
	profileKp.Accounts[1].KeyUID = s.m.account.KeyUID

	err = s.m.settings.SaveOrUpdateKeypair(profileKp)
	s.Require().NoError(err, "profile keypair alicesDevice.settings.SaveOrUpdateKeypair")

	// check account is present in the db
	dbProfileKp, err := s.m.settings.GetKeypairByKeyUID(profileKp.KeyUID)
	s.Require().NoError(err)
	s.Require().True(accounts.SameKeypairs(profileKp, dbProfileKp))

	// Create new device and add main account to
	alicesOtherDevice := s.anotherMessenger()

	s.Require().NoError(alicesOtherDevice.multiAccounts.SaveAccount(*alicesOtherDevice.account))

	// Store only chat and default wallet account on other device
	profileKpOtherDevice, _, _, err := accounts.GetProfileKeypairForTest(true, true, false)
	s.Require().NoError(err)
	profileKpOtherDevice.KeyUID = s.m.account.KeyUID
	profileKpOtherDevice.Name = DefaultProfileDisplayName
	profileKpOtherDevice.Accounts[0].KeyUID = s.m.account.KeyUID
	profileKpOtherDevice.Accounts[1].KeyUID = s.m.account.KeyUID

	err = alicesOtherDevice.settings.SaveOrUpdateKeypair(profileKpOtherDevice)
	s.Require().NoError(err, "profile keypair alicesOtherDevice.settings.SaveOrUpdateKeypair")

	// Check account is present in the db
	dbProfileKp2, err := alicesOtherDevice.settings.GetKeypairByKeyUID(profileKpOtherDevice.KeyUID)
	s.Require().NoError(err)
	s.Require().True(accounts.SameKeypairs(profileKpOtherDevice, dbProfileKp2))

	// Pair devices
	im1 := &messagingtypes.InstallationMetadata{
		Name:       "alice's-other-device",
		DeviceType: "alice's-other-device-type",
	}
	err = alicesOtherDevice.SetInstallationMetadata(alicesOtherDevice.installationID, im1)
	s.Require().NoError(err)
	response, err := alicesOtherDevice.SendPairInstallation(context.Background(), s.m.installationID, nil)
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
	s.Require().Equal(alicesOtherDevice.installationID, actualInstallation.ID)
	s.Require().NotNil(actualInstallation.InstallationMetadata)
	s.Require().Equal("alice's-other-device", actualInstallation.InstallationMetadata.Name)
	s.Require().Equal("alice's-other-device-type", actualInstallation.InstallationMetadata.DeviceType)

	_, err = s.m.EnableInstallation(alicesOtherDevice.installationID)
	s.Require().NoError(err)

	// Set new display name on alice's device
	err = s.m.SetDisplayName(testDisplayName)
	s.Require().NoError(err)

	err = testutils.RetryWithBackOff(func() error {
		response, err := alicesOtherDevice.RetrieveAll()
		if err != nil {
			return err
		}

		foundKp := false
		for _, kp := range response.Keypairs {
			if kp.KeyUID == profileKp.KeyUID {
				foundKp = true
			}
		}

		foundSetting := false
		for _, s := range response.Settings {
			v, _ := s.Value.(string)
			if v == testDisplayName {
				foundSetting = true
			}
		}

		if foundKp && foundSetting {
			return nil
		}
		return errors.New("no sync data received")
	})
	s.Require().NoError(err)

	// check display name after change - mutliaccount
	multiAcc, err := alicesOtherDevice.multiAccounts.GetAccount(s.m.account.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, multiAcc.Name)

	// check display name after change - settings
	displayName, err = alicesOtherDevice.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, displayName)

	// check display name after change - keypair
	dbProfileKp, err = alicesOtherDevice.settings.GetKeypairByKeyUID(profileKp.KeyUID)
	s.Require().NoError(err)
	s.Require().Equal(testDisplayName, dbProfileKp.Name)
}

func (s *MessengerProfileDisplayNameHandlerSuite) TestDisplayNameRestrictions() {
	// check display name for the created instance
	displayName, err := s.m.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().Equal(DefaultProfileDisplayName, displayName)

	// add profile keypair
	profileKp, _, _, err := accounts.GetProfileKeypairForTest(true, false, false)
	s.Require().NoError(err)
	profileKp.KeyUID = s.m.account.KeyUID
	profileKp.Name = DefaultProfileDisplayName
	profileKp.Accounts[0].KeyUID = s.m.account.KeyUID

	err = s.m.settings.SaveOrUpdateKeypair(profileKp)
	s.Require().NoError(err)

	setInvalidName := func(invalidName string, expectedErr error) {
		err = s.m.SetDisplayName(invalidName)
		s.Require().ErrorIs(err, expectedErr)
	}

	setInvalidName("dot.not", protocolcommon.ErrInvalidDisplayNameRegExp)
	setInvalidName("t", protocolcommon.ErrInvalidDisplayNameLength)
	setInvalidName("tt", protocolcommon.ErrInvalidDisplayNameLength)
	setInvalidName("ttt", protocolcommon.ErrInvalidDisplayNameLength)
	setInvalidName("tttt", protocolcommon.ErrInvalidDisplayNameLength)
	setInvalidName("name is bigger than 24 symb", protocolcommon.ErrInvalidDisplayNameLength)

	err = s.m.SetDisplayName("name with space")
	s.Require().NoError(err)
	displayName, err = s.m.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().Equal("name with space", displayName)

	// letters/digits of any script are accepted, length is counted in runes
	err = s.m.SetDisplayName("Ђорђе Ћурчић 我的名字")
	s.Require().NoError(err)
	displayName, err = s.m.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().Equal("Ђорђе Ћурчић 我的名字", displayName)
}

func (s *MessengerProfileDisplayNameHandlerSuite) TestSetEmptyDisplayNameSkipsDupeCheck() {
	// add profile keypair
	profileKp, _, _, err := accounts.GetProfileKeypairForTest(true, false, false)
	s.Require().NoError(err)
	profileKp.KeyUID = s.m.account.KeyUID
	profileKp.Name = DefaultProfileDisplayName
	profileKp.Accounts[0].KeyUID = s.m.account.KeyUID

	err = s.m.settings.SaveOrUpdateKeypair(profileKp)
	s.Require().NoError(err)

	// save account will create the account
	err = s.m.multiAccounts.SaveAccount(*s.m.account)
	s.Require().NoError(err)

	// Setting an empty display name should succeed without triggering
	// the community member dupe check (ErrDisplayNameDupeOfCommunityMember).
	err = s.m.SetDisplayName("")
	s.Require().NoError(err)

	displayName, err := s.m.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().Equal("", displayName)
}

func (s *MessengerProfileDisplayNameHandlerSuite) TestSaveAccountWhenEnsNameIsSet() {
	// try to manually set display name to ens name (will fail)
	err := s.m.SetDisplayName("godfrain.stateofus.eth")
	s.Require().Error(err)

	displayName, err := s.m.settings.DisplayName()
	s.Require().NoError(err)
	s.Require().NotEqual("godfrain.stateofus.eth", displayName)

	// Set the preffered name to ens name (will work)
	err = s.m.settings.SaveSetting("preferred-name", "godfrain.stateofus.eth")
	s.Require().NoError(err)

	// check preffered name for the created instance
	displayName, err = s.m.settings.GetPreferredUsername()
	s.Require().NoError(err)
	s.Require().Equal("godfrain.stateofus.eth", displayName)

	// add profile keypair
	profileKp, _, _, err := accounts.GetProfileKeypairForTest(true, false, false)
	s.Require().NoError(err)
	profileKp.KeyUID = s.m.account.KeyUID
	profileKp.Name = DefaultProfileDisplayName
	profileKp.Accounts[0].KeyUID = s.m.account.KeyUID

	err = s.m.settings.SaveOrUpdateKeypair(profileKp)
	s.Require().NoError(err)

	// check account is present in the db
	dbProfileKp, err := s.m.settings.GetKeypairByKeyUID(profileKp.KeyUID)
	s.Require().NoError(err)
	s.Require().True(accounts.SameKeypairs(profileKp, dbProfileKp))

	// save account will create the account
	err = s.m.multiAccounts.SaveAccount(*s.m.account)
	s.Require().NoError(err)
}
