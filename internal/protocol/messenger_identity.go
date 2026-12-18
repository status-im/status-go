package protocol

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/db/multiaccounts/settings"
	"github.com/status-im/status-go/internal/httpserver"
	protocolcommon "github.com/status-im/status-go/internal/protocol/common"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"
)

const (
	maxBioLength = 240
)

var ErrInvalidBioLength = errors.New("invalid bio length")
var ErrDisplayNameDupeOfCommunityMember = errors.New("display name duplicates on of community members")

func (m *Messenger) SetDisplayName(displayName string) error {
	currDisplayName, err := m.settings.DisplayName()
	if err != nil {
		return err
	}

	if currDisplayName == displayName {
		return nil // Do nothing
	}

	if err = protocolcommon.ValidateDisplayName(&displayName); err != nil {
		return err
	}

	if displayName != "" {
		isDupe, err := m.IsDisplayNameDupeOfCommunityMember(displayName)
		if err != nil {
			return err
		}

		if isDupe {
			return ErrDisplayNameDupeOfCommunityMember
		}
	}

	err = m.settings.SaveSettingField(settings.DisplayName, displayName)
	if err != nil {
		return err
	}

	m.refreshProfileName()

	err = m.UpdateKeypairName(m.account.KeyUID, displayName)
	if err != nil {
		return err
	}

	err = m.resetLastPublishedTimeForChatIdentity()
	if err != nil {
		return err
	}

	return m.publishContactCode()
}

func (m *Messenger) SaveSyncDisplayName(displayName string, clock uint64) error {
	err := m.settings.SaveSyncSetting(settings.DisplayName, displayName, clock)
	if err != nil {
		return err
	}

	m.refreshProfileName()
	return nil
}

// refreshProfileName stores the name shown on the login screen, where the settings can't be read:
// the preferred ENS name, else the display name, else the generated name. It is a copy that every
// login rebuilds, so a failure is only logged.
func (m *Messenger) refreshProfileName() {
	if err := m.storeProfileName(); err != nil {
		m.logger.Error("failed to refresh profile name", zap.Error(err))
	}
}

func (m *Messenger) storeProfileName() error {
	if m.account == nil || m.multiAccounts == nil {
		return nil
	}

	m.profileNameMutex.Lock()
	defer m.profileNameMutex.Unlock()

	name, err := m.settings.ProfileName()
	if err != nil {
		return err
	}
	if name == "" || name == m.account.Name {
		return nil
	}

	err = m.multiAccounts.UpdateName(m.account.KeyUID, name)
	if err != nil {
		return err
	}
	m.account.Name = name
	return nil
}

func ValidateBio(bio *string) error {
	if utf8.RuneCountInString(*bio) > maxBioLength {
		return ErrInvalidBioLength
	}
	return nil
}

func (m *Messenger) SetBio(bio string) error {
	currentBio, err := m.settings.Bio()
	if err != nil {
		return err
	}

	if currentBio == bio {
		return nil // Do nothing
	}

	if err = ValidateBio(&bio); err != nil {
		return err
	}

	if err = m.settings.SaveSettingField(settings.Bio, bio); err != nil {
		return err
	}

	if err = m.resetLastPublishedTimeForChatIdentity(); err != nil {
		return err
	}

	return m.publishContactCode()
}

func (m *Messenger) setInstallationHostname() error {
	imd, err := m.GetOurInstallationMetadata()
	if err != nil {
		return err
	}

	// If the name and device are already set, don't do anything
	if len(imd.Name) != 0 && len(imd.DeviceType) != 0 {
		return nil
	}

	if len(imd.Name) == 0 {
		deviceName, err := m.settings.DeviceName()
		if err != nil {
			return err
		}
		if deviceName != "" {
			imd.Name = deviceName
		} else {
			hn, err := httpserver.GetDeviceName()
			if err != nil {
				return err
			}
			// NOTE: imd.Name is always empty in this else branch, which leads to the
			// result of Sprintf having a trailing whitespace.
			imd.Name = fmt.Sprintf("%s %s", hn, imd.Name)
		}
	}

	if len(imd.DeviceType) == 0 {
		imd.DeviceType = runtime.GOOS
	}

	return m.setInstallationMetadata(m.installationID, imd)

}

func (m *Messenger) GetOurInstallationMetadata() (*messagingtypes.InstallationMetadata, error) {
	ourInstallation, ok := m.allInstallations.Load(m.installationID)
	if !ok {
		return nil, fmt.Errorf("messenger's installationID is not set or not loadable")
	}

	if ourInstallation.InstallationMetadata == nil {
		return new(messagingtypes.InstallationMetadata), nil
	}

	metadata := *ourInstallation.InstallationMetadata
	return &metadata, nil
}

func (m *Messenger) SetInstallationDeviceType(deviceType string) error {
	if strings.TrimSpace(deviceType) == "" {
		return errors.New("device type is empty")
	}

	imd, err := m.GetOurInstallationMetadata()
	if err != nil {
		return err
	}

	// If the name is already set, don't do anything
	if len(imd.DeviceType) != 0 {
		return nil
	}

	imd.DeviceType = deviceType
	return m.setInstallationMetadata(m.installationID, imd)
}
