package pairing

import (
	"errors"
	"runtime"

	"github.com/status-im/status-go/pkg/backend"
)

var (
	ErrResyncNotLoggedIn      = errors.New("resyncing requires a logged in profile")
	ErrResyncDifferentProfile = errors.New("can't pair different Status profiles")
	ErrResyncSameDevice       = errors.New("can't pair a device with itself")
)

// ResyncErrorCode lets clients tell user-facing resync failure reasons apart without parsing error messages.
type ResyncErrorCode string

const (
	ResyncErrorCodeNone             ResyncErrorCode = ""
	ResyncErrorCodeDifferentProfile ResyncErrorCode = "different-profile"
	ResyncErrorCodeSameDevice       ResyncErrorCode = "same-device"
	ResyncErrorCodeNotLoggedIn      ResyncErrorCode = "not-logged-in"
	ResyncErrorCodeGeneric          ResyncErrorCode = "generic"
)

func ResyncErrorCodeFor(err error) ResyncErrorCode {
	switch {
	case err == nil:
		return ResyncErrorCodeNone
	case errors.Is(err, ErrResyncDifferentProfile), errors.Is(err, ErrLoggedInKeyUIDConflict):
		return ResyncErrorCodeDifferentProfile
	case errors.Is(err, ErrResyncSameDevice):
		return ResyncErrorCodeSameDevice
	case errors.Is(err, ErrResyncNotLoggedIn):
		return ResyncErrorCodeNotLoggedIn
	default:
		return ResyncErrorCodeGeneric
	}
}

// validateResyncConnectionParams rejects a sender that is known, before any data is transferred, not to be
// another device of the logged in profile. Older senders don't advertise their keyUID/installationID; for them
// the keyUID check happens when the account payload is stored (ErrLoggedInKeyUIDConflict).
func validateResyncConnectionParams(cp *ConnectionParams, loggedInKeyUID, ownInstallationID string) error {
	if cp.KeyUID() != "" && cp.KeyUID() != loggedInKeyUID {
		return ErrResyncDifferentProfile
	}
	if cp.InstallationID() != "" && cp.InstallationID() == ownInstallationID {
		return ErrResyncSameDevice
	}
	return nil
}

// StartUpResyncingClient connects a logged in device, as a ReceiverClient, to the SenderServer of another device
// of the same profile. The received data is merged into the running profile, whether or not the two devices
// were paired before, and both installations end up paired. The receiving device stays logged in.
func StartUpResyncingClient(backend *backend.StatusBackend, cs string) error {
	activeAccount, err := backend.GetActiveAccount()
	if err != nil || activeAccount == nil {
		return ErrResyncNotLoggedIn
	}

	ccp := new(ConnectionParams)
	err = ccp.FromString(cs)
	if err != nil {
		return err
	}

	err = validateResyncConnectionParams(ccp, activeAccount.KeyUID, backend.InstallationID())
	if err != nil {
		return err
	}

	conf := &ReceiverClientConfig{
		ReceiverConfig: &ReceiverConfig{
			DeviceType:     runtime.GOOS,
			DB:             backend.GetMultiaccountDB(),
			LoggedInKeyUID: activeAccount.KeyUID,
			resync:         true,
		},
		ClientConfig: new(ClientConfig),
	}

	c, err := NewReceiverClient(backend, ccp, conf)
	if err != nil {
		return err
	}
	return c.receiveAll()
}
