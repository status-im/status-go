package backend

import (
	"errors"

	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/accounts-management/keystore/envelope"
	"github.com/status-im/status-go/internal/db/multiaccounts"
	"github.com/status-im/status-go/internal/protocol/requests"
)

var (
	ErrZeroOnboardedProfileNotAllowed = errors.New("zero-onboarded profile can only be created as the first, non-keycard profile")
	ErrNotZeroOnboardedProfile        = errors.New("profile is not zero-onboarded")
	ErrZeroOnboardedProfileNotActive  = errors.New("zero-onboarded profile is not the logged-in profile")
	ErrZeroOnboardedNoSessionSecret   = errors.New("zero-onboarded profile has no unlocked session secret")
	ErrZeroOnboardedRekeyPending      = errors.New("zero-onboarded profile has an interrupted rekey pending")
	ErrZeroOnboardedRekeyNotAllowed   = errors.New("zero-onboarded profile keeps its DEK until its password is set")
)

func (b *StatusBackend) validateZeroOnboardedCreation(request *requests.CreateAccount, keycardData *requests.KeycardData,
	restoreAccount bool) error {
	if !request.ZeroOnboarded {
		return nil
	}
	if restoreAccount || keycardData != nil || request.KeycardInstanceUID != "" {
		return ErrZeroOnboardedProfileNotAllowed
	}
	if err := b.OpenAccounts(); err != nil {
		return err
	}
	count, err := b.accountsCount()
	if err != nil {
		return err
	}
	if count > 0 {
		return ErrZeroOnboardedProfileNotAllowed
	}
	return nil
}

func (b *StatusBackend) accountsCount() (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB == nil {
		return 0, errors.New("accounts db wasn't initialized")
	}
	return b.multiaccountsDB.GetAccountsCount()
}

// SetZeroOnboardedProfilePassword re-wraps the session's DEK with newPassword; nothing is re-encrypted.
// The envelope is written before the mark is cleared. If clearing fails, the profile still opens with its DEK
// after a restart and a new call sets the password again.
func (b *StatusBackend) SetZeroOnboardedProfilePassword(keyUID, newPassword string) error {
	b.reEncryptionMu.Lock()
	defer b.reEncryptionMu.Unlock()
	// Held throughout, so logout and CloseAccounts wait for the call to finish.
	b.mu.Lock()
	defer b.mu.Unlock()

	dek, err := b.requireActiveZeroOnboarded(keyUID)
	if err != nil {
		return err
	}
	if envelope.PendingExists(b.rootDataDir, keyUID) {
		return ErrZeroOnboardedRekeyPending
	}
	dbKdfIterations, err := envelope.ReadDBKdfIterations(b.rootDataDir, keyUID)
	if err != nil {
		return err
	}

	if err := envelope.Write(b.rootDataDir, keyUID, dek, newPassword, dbKdfIterations); err != nil {
		return err
	}
	b.refreshSecretCacheKEK(keyUID, newPassword)
	return b.clearZeroOnboardedLocked(keyUID)
}

// saveZeroOnboardedAccount inserts the profile only if no other one exists, also against writers outside creation.
func (b *StatusBackend) saveZeroOnboardedAccount(account multiaccounts.Account) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB == nil {
		return errors.New("accounts db wasn't initialized")
	}
	err := b.multiaccountsDB.SaveFirstAccount(account)
	if errors.Is(err, multiaccounts.ErrOtherAccountsExist) {
		return ErrZeroOnboardedProfileNotAllowed
	}
	return err
}

// zeroOnboardedCreationFailHook, when set (tests only), fails creation right after the account row is saved.
var zeroOnboardedCreationFailHook func() error

// discardZeroOnboardedProfile deletes a profile whose creation failed after its row was saved; nothing could open it.
func (b *StatusBackend) discardZeroOnboardedProfile(keyUID string, cause error) error {
	err := b.StopNode()
	if err == nil {
		b.mu.Lock()
		b.AccountsManager().Logout()
		b.account = nil
		b.clearProfileSecretCache()
		err = b.closeDBs()
		b.mu.Unlock()
	}
	if err == nil {
		_, keystoreDir := DefaultKeystorePath(b.rootDataDir, keyUID)
		err = b.DeleteMultiaccount(keyUID, keystoreDir)
	}
	if err != nil {
		b.logger.Error("failed to discard the incomplete zero-onboarded profile", zap.Error(err))
	}
	return cause
}

func (b *StatusBackend) isZeroOnboarded(keyUID string) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.multiaccountsDB == nil {
		return false, errors.New("accounts db wasn't initialized")
	}
	acc, err := b.multiaccountsDB.GetAccount(keyUID)
	if err != nil || acc == nil {
		return false, err
	}
	return acc.ZeroOnboarded, nil
}

// ExportZeroOnboardedSessionDEK returns the logged-in zero-onboarded profile's DEK; refused for every other profile.
func (b *StatusBackend) ExportZeroOnboardedSessionDEK(keyUID string) (string, error) {
	b.reEncryptionMu.Lock()
	defer b.reEncryptionMu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()

	dek, err := b.requireActiveZeroOnboarded(keyUID)
	if err != nil {
		return "", err
	}
	if envelope.PendingExists(b.rootDataDir, keyUID) {
		return "", ErrZeroOnboardedRekeyPending
	}
	return dek, nil
}

// requireActiveZeroOnboarded is security-critical (its callers skip the password); hold reEncryptionMu and b.mu while
// relying on it, so logout and CloseAccounts can't run in between. It returns the session DEK. The stored mark counts only together with the envelope tag made from that DEK: the
// accounts database is unencrypted, and a password change drops the tag in the same write that commits the password.
func (b *StatusBackend) requireActiveZeroOnboarded(keyUID string) (string, error) {
	if b.account == nil || b.account.KeyUID != keyUID || b.multiaccountsDB == nil {
		return "", ErrZeroOnboardedProfileNotActive
	}
	acc, err := b.multiaccountsDB.GetAccount(keyUID)
	if err != nil {
		return "", err
	}
	if acc == nil || !acc.ZeroOnboarded || acc.KeycardPairing != "" {
		return "", ErrNotZeroOnboardedProfile
	}
	dek, ok := b.sessionSecret(keyUID)
	if !ok {
		return "", ErrZeroOnboardedNoSessionSecret
	}
	tagged, err := envelope.HasZeroOnboardedTag(b.rootDataDir, keyUID, dek)
	if err != nil {
		return "", err
	}
	if !tagged {
		return "", ErrNotZeroOnboardedProfile
	}
	return dek, nil
}

// dropUnbackedZeroOnboardedMark clears a mark the envelope no longer backs, e.g. left by a password change that
// couldn't clear it, so the profile shows as a regular one from this login on.
func (b *StatusBackend) dropUnbackedZeroOnboardedMark(acc *multiaccounts.Account) {
	if !acc.ZeroOnboarded {
		return
	}
	dek, ok := b.sessionSecret(acc.KeyUID)
	if !ok {
		return
	}
	if tagged, err := envelope.HasZeroOnboardedTag(b.rootDataDir, acc.KeyUID, dek); err != nil || tagged {
		return
	}
	if err := b.multiaccountsDB.ClearZeroOnboarded(acc.KeyUID); err != nil {
		b.logger.Error("failed to clear the zero-onboarded mark", zap.Error(err))
		return
	}
	acc.ZeroOnboarded = false
}

func (b *StatusBackend) clearZeroOnboarded(keyUID string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.clearZeroOnboardedLocked(keyUID)
}

// clearZeroOnboardedLocked is called with b.mu held.
func (b *StatusBackend) clearZeroOnboardedLocked(keyUID string) error {
	if b.multiaccountsDB == nil {
		return errors.New("accounts db wasn't initialized")
	}
	if err := b.multiaccountsDB.ClearZeroOnboarded(keyUID); err != nil {
		return err
	}
	// GetActiveAccount (Android resume) reads the session copy.
	if b.account != nil && b.account.KeyUID == keyUID {
		b.account.ZeroOnboarded = false
		b.loginState.refreshAccount(b.account)
	}
	return nil
}
