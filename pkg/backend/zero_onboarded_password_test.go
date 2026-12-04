package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/accounts-management/keystore/envelope"
	"github.com/status-im/status-go/internal/db/multiaccounts"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/testutils"
)

const (
	zeroOnboardedGeneratedPassword = "0x20756cad9b728c8225fd8cedb6badaf8731e174506950219ea657cd54f35f46c"
	zeroOnboardedNewPassword       = "0x8a1bd4a7dd2a3f4d6c7b10de1c7ddf6b1f6f1a2c9e7b2e5d9a7c3b1f0e2d4c6b"
)

func newCreateAccountRequest(t *testing.T, rootDir string, zeroOnboarded bool) *requests.CreateAccount {
	t.Helper()
	requestJSON := fmt.Sprintf(`{
		"rootDataDir": %q,
		"password": %q,
		"displayName": "",
		"customizationColor": "blue",
		"wakuV2Nameserver": "1.1.1.1",
		"logFilePath": %q,
		"logLevel": "INFO",
		"networkId": 1
	}`, rootDir, zeroOnboardedGeneratedPassword, rootDir)
	var request requests.CreateAccount
	require.NoError(t, json.Unmarshal([]byte(requestJSON), &request))
	request.ZeroOnboarded = zeroOnboarded
	return &request
}

func requireStoredZeroOnboarded(t *testing.T, b *StatusBackend, keyUID string, expected bool) {
	t.Helper()
	acc, err := b.multiaccountsDB.GetAccount(keyUID)
	require.NoError(t, err)
	require.Equal(t, expected, acc.ZeroOnboarded)
}

// Creating a profile takes seconds, so each kind is created once and every test gets its own copy.
type profileTemplate struct {
	once        sync.Once
	ready       bool
	dir         string
	keyUID, dek string
}

var profileTemplates = map[bool]*profileTemplate{false: {}, true: {}}

func TestMain(m *testing.M) {
	code := m.Run()
	for _, tpl := range profileTemplates {
		if tpl.dir != "" {
			_ = os.RemoveAll(tpl.dir)
		}
	}
	os.Exit(code)
}

// copiedProfile returns a backend on the test's own copy of a created profile, logged out.
func copiedProfile(t *testing.T, zeroOnboarded bool) (b *StatusBackend, keyUID, dek string) {
	t.Helper()
	tpl := profileTemplates[zeroOnboarded]
	tpl.once.Do(func() {
		dir, err := os.MkdirTemp("", "profile-template")
		require.NoError(t, err)
		tpl.dir = dir
		creator := NewStatusBackend(testutils.MustCreateTestLogger())
		acc, err := creator.CreateAccountAndLogin(0, newCreateAccountRequest(t, dir, zeroOnboarded))
		require.NoError(t, err)
		tpl.keyUID = acc.KeyUID
		tpl.dek, err = creator.ExportProfileDEK(acc.KeyUID, zeroOnboardedGeneratedPassword)
		require.NoError(t, err)
		require.NoError(t, creator.Logout())
		require.NoError(t, creator.CloseAccounts())
		tpl.ready = true
	})
	require.True(t, tpl.ready, "the template profile could not be created")

	rootDir := t.TempDir()
	require.NoError(t, os.CopyFS(rootDir, os.DirFS(tpl.dir)))
	b = NewStatusBackend(testutils.MustCreateTestLogger())
	b.UpdateRootDataDir(rootDir)
	require.NoError(t, b.OpenAccounts())
	requireStoredZeroOnboarded(t, b, tpl.keyUID, zeroOnboarded)
	return b, tpl.keyUID, tpl.dek
}

// zeroOnboardedProfileLoggedInWithDEK logs in with the DEK, as the app does on every start of such a profile.
func zeroOnboardedProfileLoggedInWithDEK(t *testing.T) (b *StatusBackend, keyUID, dek string) {
	t.Helper()
	b, keyUID, dek = copiedProfile(t, true)
	require.NoError(t, b.LoginAccount(0, &requests.Login{KeyUID: keyUID, DEK: dek}))
	active, err := b.GetActiveAccount()
	require.NoError(t, err)
	require.True(t, active.ZeroOnboarded)
	return b, keyUID, dek
}

func regularProfileLoggedIn(t *testing.T) (b *StatusBackend, keyUID, dek string) {
	t.Helper()
	b, keyUID, dek = copiedProfile(t, false)
	require.NoError(t, b.LoginAccount(0, &requests.Login{KeyUID: keyUID, Password: zeroOnboardedGeneratedPassword}))
	return b, keyUID, dek
}

func TestZeroOnboardedProfileSetPassword(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)

	require.NoError(t, b.SetZeroOnboardedProfilePassword(keyUID, zeroOnboardedNewPassword))

	requireStoredZeroOnboarded(t, b, keyUID, false)
	active, err := b.GetActiveAccount()
	require.NoError(t, err)
	require.False(t, active.ZeroOnboarded)

	unwrapped, _, err := envelope.Unwrap(b.rootDataDir, keyUID, zeroOnboardedNewPassword)
	require.NoError(t, err)
	require.Equal(t, dek, unwrapped)
	_, _, err = envelope.Unwrap(b.rootDataDir, keyUID, zeroOnboardedGeneratedPassword)
	require.ErrorIs(t, err, envelope.ErrInvalidKEK)

	ok, err := b.VerifyProfilePassword(zeroOnboardedNewPassword)
	require.NoError(t, err)
	require.True(t, ok)

	require.Error(t, b.SetZeroOnboardedProfilePassword(keyUID, "0xanother"))

	require.NoError(t, b.Logout())
	require.NoError(t, b.LoginAccount(0, &requests.Login{KeyUID: keyUID, Password: zeroOnboardedNewPassword}))
	active, err = b.GetActiveAccount()
	require.NoError(t, err)
	require.False(t, active.ZeroOnboarded)
	require.NoError(t, b.Logout())
	require.NoError(t, b.LoginAccount(0, &requests.Login{KeyUID: keyUID, DEK: dek}))
	require.NoError(t, b.Logout())
}

func TestZeroOnboardedSetPasswordRefusedForWrongKeyUID(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()

	require.Error(t, b.SetZeroOnboardedProfilePassword("0xnot-the-active-profile", zeroOnboardedNewPassword))
	requireStoredZeroOnboarded(t, b, keyUID, true)
	unwrapped, _, err := envelope.Unwrap(b.rootDataDir, keyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)
	require.Equal(t, dek, unwrapped)
}

func TestZeroOnboardedSetPasswordRefusedWithoutSession(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	require.NoError(t, b.Logout())

	require.Error(t, b.SetZeroOnboardedProfilePassword(keyUID, zeroOnboardedNewPassword))
	requireStoredZeroOnboarded(t, b, keyUID, true)
	unwrapped, _, err := envelope.Unwrap(b.rootDataDir, keyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)
	require.Equal(t, dek, unwrapped)
}

func TestZeroOnboardedSetPasswordRefusedForRegularProfile(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := regularProfileLoggedIn(t)
	defer func() { require.NoError(t, b.Logout()) }()

	require.Error(t, b.SetZeroOnboardedProfilePassword(keyUID, zeroOnboardedNewPassword))
	_, _, err := envelope.Unwrap(b.rootDataDir, keyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)
}

func TestCreateZeroOnboardedRejectedWhenAccountExists(t *testing.T) {
	t.Parallel()
	b, _, _ := copiedProfile(t, false)

	_, err := b.CreateAccountAndLogin(0, newCreateAccountRequest(t, b.rootDataDir, true))
	require.ErrorIs(t, err, ErrZeroOnboardedProfileNotAllowed)
	accounts, err := b.GetAccounts()
	require.NoError(t, err)
	require.Len(t, accounts, 1)
}

func TestCreateZeroOnboardedRejectedForKeycard(t *testing.T) {
	t.Parallel()
	b := NewStatusBackend(testutils.MustCreateTestLogger())
	request := newCreateAccountRequest(t, t.TempDir(), true)
	request.KeycardInstanceUID = "keycard-instance"
	_, err := b.CreateAccountAndLogin(0, request)
	require.ErrorIs(t, err, ErrZeroOnboardedProfileNotAllowed)
}

func TestRestoreZeroOnboardedRejected(t *testing.T) {
	t.Parallel()
	b := NewStatusBackend(testutils.MustCreateTestLogger())
	request := &requests.RestoreAccount{
		Mnemonic:      "test test test test test test test test test test test junk",
		CreateAccount: *newCreateAccountRequest(t, t.TempDir(), true),
	}
	_, err := b.RestoreAccountAndLogin(0, request)
	require.ErrorIs(t, err, ErrZeroOnboardedProfileNotAllowed)
	require.NoError(t, b.OpenAccounts())
	accounts, err := b.GetAccounts()
	require.NoError(t, err)
	require.Empty(t, accounts)
}

// A kept mark would let SetZeroOnboardedProfilePassword replace the user's password (keycard conversion included).
func TestChangeDatabasePasswordClearsZeroOnboarded(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()

	require.NoError(t, b.ChangeDatabasePassword(keyUID, clientHashOf(dek), zeroOnboardedNewPassword, false))

	requireStoredZeroOnboarded(t, b, keyUID, false)
	active, err := b.GetActiveAccount()
	require.NoError(t, err)
	require.False(t, active.ZeroOnboarded)
	require.ErrorIs(t, b.SetZeroOnboardedProfilePassword(keyUID, "0xanother"), ErrNotZeroOnboardedProfile)
}

func TestChangeDatabasePasswordLeavesRegularProfileMarkAlone(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := regularProfileLoggedIn(t)
	defer func() { require.NoError(t, b.Logout()) }()

	_, err := b.multiaccountsDB.DB().Exec(`CREATE TRIGGER block_mark_write BEFORE UPDATE OF zeroOnboarded ON accounts
		BEGIN SELECT RAISE(ABORT, 'mark write blocked'); END`)
	require.NoError(t, err)

	require.NoError(t, b.ChangeDatabasePassword(keyUID, zeroOnboardedGeneratedPassword, zeroOnboardedNewPassword, false))
	_, _, err = envelope.Unwrap(b.rootDataDir, keyUID, zeroOnboardedNewPassword)
	require.NoError(t, err)
}

func blockZeroOnboardedMarkWrite(t *testing.T, b *StatusBackend) (unblock func()) {
	t.Helper()
	_, err := b.multiaccountsDB.DB().Exec(`CREATE TRIGGER block_mark_write BEFORE UPDATE OF zeroOnboarded ON accounts
		BEGIN SELECT RAISE(ABORT, 'mark write blocked'); END`)
	require.NoError(t, err)
	return func() {
		_, err := b.multiaccountsDB.DB().Exec(`DROP TRIGGER block_mark_write`)
		require.NoError(t, err)
	}
}

func requirePasswordlessCallsRefused(t *testing.T, b *StatusBackend, keyUID string) {
	t.Helper()
	_, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.ErrorIs(t, err, ErrNotZeroOnboardedProfile)
	require.ErrorIs(t, b.SetZeroOnboardedProfilePassword(keyUID, "0xreplaced"), ErrNotZeroOnboardedProfile)
}

// restartAndLoginWithDEK opens the data dir in a fresh backend, as after an app restart.
func restartAndLoginWithDEK(t *testing.T, rootDir, keyUID, dek string) *StatusBackend {
	t.Helper()
	restarted := NewStatusBackend(testutils.MustCreateTestLogger())
	restarted.UpdateRootDataDir(rootDir)
	require.NoError(t, restarted.OpenAccounts())
	require.NoError(t, restarted.LoginAccount(0, &requests.Login{KeyUID: keyUID, DEK: dek}))
	t.Cleanup(func() { require.NoError(t, restarted.Logout()) })
	return restarted
}

// A password that is set but whose mark couldn't be cleared ends password-less access at once, and the mark is
// dropped at the next login.
func TestZeroOnboardedSetPasswordMarkWriteFailure(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	rootDir := b.rootDataDir

	unblock := blockZeroOnboardedMarkWrite(t, b)
	require.Error(t, b.SetZeroOnboardedProfilePassword(keyUID, zeroOnboardedNewPassword))
	requireStoredZeroOnboarded(t, b, keyUID, true)
	requirePasswordlessCallsRefused(t, b, keyUID)
	unblock()
	require.NoError(t, b.Logout())

	restarted := restartAndLoginWithDEK(t, rootDir, keyUID, dek)
	requireStoredZeroOnboarded(t, restarted, keyUID, false)
	active, err := restarted.GetActiveAccount()
	require.NoError(t, err)
	require.False(t, active.ZeroOnboarded)
	unwrapped, _, err := envelope.Unwrap(rootDir, keyUID, zeroOnboardedNewPassword)
	require.NoError(t, err)
	require.Equal(t, dek, unwrapped)
}

func TestChangeDatabasePasswordMarkWriteFailure(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	rootDir := b.rootDataDir

	unblock := blockZeroOnboardedMarkWrite(t, b)
	require.Error(t, b.ChangeDatabasePassword(keyUID, clientHashOf(dek), zeroOnboardedNewPassword, false))
	requireStoredZeroOnboarded(t, b, keyUID, true)
	requirePasswordlessCallsRefused(t, b, keyUID)
	unblock()
	require.NoError(t, b.Logout())

	restarted := restartAndLoginWithDEK(t, rootDir, keyUID, dek)
	requireStoredZeroOnboarded(t, restarted, keyUID, false)
	_, _, err := envelope.Unwrap(rootDir, keyUID, zeroOnboardedNewPassword)
	require.NoError(t, err)
}

// The accounts database is unencrypted; setting the mark there must not unlock a regular profile.
func TestForgedZeroOnboardedMarkIgnored(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := regularProfileLoggedIn(t)
	rootDir := b.rootDataDir

	_, err := b.multiaccountsDB.DB().Exec(`UPDATE accounts SET zeroOnboarded = TRUE WHERE keyUid = ?`, keyUID)
	require.NoError(t, err)
	requirePasswordlessCallsRefused(t, b, keyUID)
	_, _, err = envelope.Unwrap(rootDir, keyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)
	require.NoError(t, b.Logout())

	restarted := restartAndLoginWithDEK(t, rootDir, keyUID, dek)
	requireStoredZeroOnboarded(t, restarted, keyUID, false)
}

// The mark must be cleared before the re-encryption lock is released, or SetZeroOnboardedProfilePassword could
// replace the password just changed.
func TestChangeDatabasePasswordClearsMarkUnderLock(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()

	restart, err := b.changeDatabasePasswordSerialized(keyUID, clientHashOf(dek), zeroOnboardedNewPassword, false)
	require.NoError(t, err)
	require.Nil(t, restart)
	requireStoredZeroOnboarded(t, b, keyUID, false)
	require.ErrorIs(t, b.SetZeroOnboardedProfilePassword(keyUID, "0xanother"), ErrNotZeroOnboardedProfile)
}

func TestSaveZeroOnboardedAccountRefusedWhenAnotherExists(t *testing.T) {
	t.Parallel()
	b := NewStatusBackend(testutils.MustCreateTestLogger())
	b.UpdateRootDataDir(t.TempDir())
	require.NoError(t, b.OpenAccounts())
	require.NoError(t, b.SaveAccount(multiaccounts.Account{Name: "regular", KeyUID: "0xregular"}))

	err := b.saveZeroOnboardedAccount(multiaccounts.Account{Name: "zero", KeyUID: "0xzero", ZeroOnboarded: true})
	require.ErrorIs(t, err, ErrZeroOnboardedProfileNotAllowed)
	accounts, err := b.GetAccounts()
	require.NoError(t, err)
	require.Len(t, accounts, 1)
}

func TestGetActiveAccountReturnsSnapshot(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()

	snapshot, err := b.GetActiveAccount()
	require.NoError(t, err)

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = json.Marshal(snapshot)
	}()
	require.NoError(t, b.SetZeroOnboardedProfilePassword(keyUID, zeroOnboardedNewPassword))
	<-done

	require.True(t, snapshot.ZeroOnboarded)
	active, err := b.GetActiveAccount()
	require.NoError(t, err)
	require.False(t, active.ZeroOnboarded)
}

// A new DEK can't open with the client's stored one, so a marked profile keeps its DEK until the password is set.
func TestChangeDatabasePasswordRekeyRefusedWhileMarked(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)

	err := b.ChangeDatabasePassword(keyUID, clientHashOf(dek), zeroOnboardedNewPassword, true)
	require.ErrorIs(t, err, ErrZeroOnboardedRekeyNotAllowed)
	requireStoredZeroOnboarded(t, b, keyUID, true)
	unwrapped, _, err := envelope.Unwrap(b.rootDataDir, keyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)
	require.Equal(t, dek, unwrapped)

	require.NoError(t, b.Logout())
	require.NoError(t, b.LoginAccount(0, &requests.Login{KeyUID: keyUID, DEK: dek}))
	require.NoError(t, b.Logout())
}

// Teardown either waits for the call or makes it fail with an error; the stored state matches the outcome.
func TestZeroOnboardedSetPasswordRacesTeardown(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	rootDir := b.rootDataDir

	result := make(chan error, 1)
	go func() {
		result <- b.SetZeroOnboardedProfilePassword(keyUID, zeroOnboardedNewPassword)
	}()
	require.NoError(t, b.Logout())
	require.NoError(t, b.CloseAccounts())
	err := <-result

	require.NoError(t, b.OpenAccounts())
	if err == nil {
		requireStoredZeroOnboarded(t, b, keyUID, false)
		unwrapped, _, uerr := envelope.Unwrap(rootDir, keyUID, zeroOnboardedNewPassword)
		require.NoError(t, uerr)
		require.Equal(t, dek, unwrapped)
		return
	}
	require.ErrorIs(t, err, ErrZeroOnboardedProfileNotActive)
	requireStoredZeroOnboarded(t, b, keyUID, true)
	unwrapped, _, uerr := envelope.Unwrap(rootDir, keyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, uerr)
	require.Equal(t, dek, unwrapped)
}

// The losing request is turned away before it touches anything, so the winning profile stays usable.
func TestConcurrentZeroOnboardedCreation(t *testing.T) {
	t.Parallel()
	rootDir := t.TempDir()
	b := NewStatusBackend(testutils.MustCreateTestLogger())

	type outcome struct {
		acc *multiaccounts.Account
		err error
	}
	results := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		go func() {
			acc, err := b.CreateAccountAndLogin(0, newCreateAccountRequest(t, rootDir, true))
			results <- outcome{acc, err}
		}()
	}
	first, second := <-results, <-results
	winner, loser := first, second
	if first.err != nil {
		winner, loser = second, first
	}
	require.NoError(t, winner.err)
	require.ErrorIs(t, loser.err, ErrZeroOnboardedProfileNotAllowed)

	accounts, err := b.GetAccounts()
	require.NoError(t, err)
	require.Len(t, accounts, 1)
	active, err := b.GetActiveAccount()
	require.NoError(t, err)
	require.Equal(t, winner.acc.KeyUID, active.KeyUID)

	dek, err := b.ExportProfileDEK(winner.acc.KeyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)
	require.NoError(t, b.Logout())
	require.NoError(t, b.LoginAccount(0, &requests.Login{KeyUID: winner.acc.KeyUID, DEK: dek}))
	require.NoError(t, b.Logout())
}

func setZeroOnboardedCreationFailHook(t *testing.T, hook func() error) {
	t.Helper()
	zeroOnboardedCreationFailHook = hook
	t.Cleanup(func() { zeroOnboardedCreationFailHook = nil })
}

// requireUsableZeroOnboardedProfile creates a zero-onboarded profile and reopens it with its DEK.
func requireUsableZeroOnboardedProfile(t *testing.T, b *StatusBackend, rootDir string) {
	t.Helper()
	acc, err := b.CreateAccountAndLogin(0, newCreateAccountRequest(t, rootDir, true))
	require.NoError(t, err)
	dek, err := b.ExportProfileDEK(acc.KeyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)
	require.NoError(t, b.Logout())
	require.NoError(t, b.LoginAccount(0, &requests.Login{KeyUID: acc.KeyUID, DEK: dek}))
	require.NoError(t, b.Logout())
}

func TestFailedZeroOnboardedCreationIsDiscarded(t *testing.T) {
	rootDir := t.TempDir()
	b := NewStatusBackend(testutils.MustCreateTestLogger())

	var keyUID string
	failure := errors.New("initialization failed")
	setZeroOnboardedCreationFailHook(t, func() error {
		accounts, err := b.multiaccountsDB.GetAccounts()
		require.NoError(t, err)
		require.Len(t, accounts, 1)
		keyUID = accounts[0].KeyUID
		return failure
	})
	_, err := b.CreateAccountAndLogin(0, newCreateAccountRequest(t, rootDir, true))
	require.ErrorIs(t, err, failure)
	require.NotEmpty(t, keyUID)

	accounts, err := b.GetAccounts()
	require.NoError(t, err)
	require.Empty(t, accounts)
	require.False(t, envelope.Exists(rootDir, keyUID))
	_, keystoreDir := DefaultKeystorePath(rootDir, keyUID)
	_, err = os.Stat(keystoreDir)
	require.True(t, os.IsNotExist(err))
	_, err = b.GetActiveAccount()
	require.Error(t, err)

	zeroOnboardedCreationFailHook = nil
	requireUsableZeroOnboardedProfile(t, b, rootDir)
}

func TestZeroOnboardedCreationRetryableAfterRestart(t *testing.T) {
	rootDir := t.TempDir()
	b := NewStatusBackend(testutils.MustCreateTestLogger())
	setZeroOnboardedCreationFailHook(t, func() error { return errors.New("initialization failed") })
	_, err := b.CreateAccountAndLogin(0, newCreateAccountRequest(t, rootDir, true))
	require.Error(t, err)
	zeroOnboardedCreationFailHook = nil

	restarted := NewStatusBackend(testutils.MustCreateTestLogger())
	requireUsableZeroOnboardedProfile(t, restarted, rootDir)
}

func TestCloseAccountsWaitsForZeroOnboardedCreation(t *testing.T) {
	b := NewStatusBackend(testutils.MustCreateTestLogger())
	saved, release := make(chan struct{}), make(chan struct{})
	setZeroOnboardedCreationFailHook(t, func() error {
		close(saved)
		<-release
		return nil
	})

	created := make(chan error, 1)
	go func() {
		_, err := b.CreateAccountAndLogin(0, newCreateAccountRequest(t, t.TempDir(), true))
		created <- err
	}()
	<-saved
	closed := make(chan error, 1)
	go func() { closed <- b.CloseAccounts() }()
	select {
	case <-closed:
		t.Fatal("CloseAccounts returned while the profile was being created")
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	require.NoError(t, <-created)
	require.Error(t, <-closed, "the created profile is active")
	require.NotNil(t, b.GetMultiaccountDB())
	require.NoError(t, b.Logout())
}

func TestExportZeroOnboardedSessionDEK(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()

	exported, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.NoError(t, err)
	require.Equal(t, dek, exported)
}

// The app may lose the generated password before it stored the DEK, while this first session stays up.
func TestExportZeroOnboardedSessionDEKRightAfterCreation(t *testing.T) {
	t.Parallel()
	b := NewStatusBackend(testutils.MustCreateTestLogger())
	acc, err := b.CreateAccountAndLogin(0, newCreateAccountRequest(t, t.TempDir(), true))
	require.NoError(t, err)

	exported, err := b.ExportZeroOnboardedSessionDEK(acc.KeyUID)
	require.NoError(t, err)
	dek, err := b.ExportProfileDEK(acc.KeyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)
	require.Equal(t, dek, exported)

	require.NoError(t, b.Logout())
	require.NoError(t, b.LoginAccount(0, &requests.Login{KeyUID: acc.KeyUID, DEK: exported}))
	require.NoError(t, b.Logout())
}

func TestExportZeroOnboardedSessionDEKRefusedForWrongKeyUID(t *testing.T) {
	t.Parallel()
	b, _, _ := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()

	exported, err := b.ExportZeroOnboardedSessionDEK("0xnot-the-active-profile")
	require.ErrorIs(t, err, ErrZeroOnboardedProfileNotActive)
	require.Empty(t, exported)
}

func TestExportZeroOnboardedSessionDEKRefusedWithoutSession(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := zeroOnboardedProfileLoggedInWithDEK(t)
	require.NoError(t, b.Logout())

	exported, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.ErrorIs(t, err, ErrZeroOnboardedProfileNotActive)
	require.Empty(t, exported)
}

func TestExportZeroOnboardedSessionDEKRefusedForRegularProfile(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := regularProfileLoggedIn(t)
	defer func() { require.NoError(t, b.Logout()) }()

	exported, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.ErrorIs(t, err, ErrNotZeroOnboardedProfile)
	require.Empty(t, exported)
}

func TestExportZeroOnboardedSessionDEKRefusedOncePasswordSet(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()
	require.NoError(t, b.SetZeroOnboardedProfilePassword(keyUID, zeroOnboardedNewPassword))

	exported, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.ErrorIs(t, err, ErrNotZeroOnboardedProfile)
	require.Empty(t, exported)
}

func TestExportZeroOnboardedSessionDEKRefusedOncePasswordChanged(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()
	require.NoError(t, b.ChangeDatabasePassword(keyUID, clientHashOf(dek), zeroOnboardedNewPassword, false))

	exported, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.ErrorIs(t, err, ErrNotZeroOnboardedProfile)
	require.Empty(t, exported)
}

// The stored mark is the authority: a session copy alone must not unlock the export.
func TestExportZeroOnboardedSessionDEKRefusedWhenStoredMarkCleared(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()
	require.NoError(t, b.multiaccountsDB.ClearZeroOnboarded(keyUID))

	exported, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.ErrorIs(t, err, ErrNotZeroOnboardedProfile)
	require.Empty(t, exported)
}

func TestExportZeroOnboardedSessionDEKRefusedForKeycardProfile(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()
	_, err := b.multiaccountsDB.DB().Exec(`UPDATE accounts SET keycardPairing = ? WHERE keyUid = ?`, "pairing", keyUID)
	require.NoError(t, err)

	exported, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.ErrorIs(t, err, ErrNotZeroOnboardedProfile)
	require.Empty(t, exported)
}

// The session's DEK may be replaced once the interrupted rekey completes
func TestExportZeroOnboardedSessionDEKRefusedWithRekeyPending(t *testing.T) {
	t.Parallel()
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()
	require.NoError(t, envelope.WritePending(b.rootDataDir, keyUID, dek, zeroOnboardedNewPassword, 3200))

	exported, err := b.ExportZeroOnboardedSessionDEK(keyUID)
	require.ErrorIs(t, err, ErrZeroOnboardedRekeyPending)
	require.Empty(t, exported)
}

// An export that overlaps a password change waits for it to finish, mark included, and is then refused.
func TestExportWaitsForPasswordChange(t *testing.T) {
	b, keyUID, dek := zeroOnboardedProfileLoggedInWithDEK(t)
	defer func() { require.NoError(t, b.Logout()) }()

	paused := make(chan struct{})
	resume := make(chan struct{})
	reEncryptionCrashHook = func(stage string) error {
		if stage == "change-password:before-mark-clear" {
			close(paused)
			<-resume
		}
		return nil
	}
	t.Cleanup(func() { reEncryptionCrashHook = nil })

	changed := make(chan error, 1)
	go func() {
		changed <- b.ChangeDatabasePassword(keyUID, clientHashOf(dek), zeroOnboardedNewPassword, false)
	}()
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatal("the password change never reached the mark update")
	}

	exported := make(chan error, 1)
	go func() {
		_, err := b.ExportZeroOnboardedSessionDEK(keyUID)
		exported <- err
	}()
	select {
	case err := <-exported:
		t.Fatalf("export returned during the password change: %v", err)
	case <-time.After(200 * time.Millisecond):
	}

	close(resume)
	require.NoError(t, <-changed)
	require.ErrorIs(t, <-exported, ErrNotZeroOnboardedProfile)
	requireStoredZeroOnboarded(t, b, keyUID, false)
}

// LoginState falls back to the copy taken at login when the accounts database can't be read.
func TestZeroOnboardedSetPasswordRefreshesTheLoginStateAccount(t *testing.T) {
	t.Parallel()
	b, keyUID, _ := zeroOnboardedProfileLoggedInWithDEK(t)
	require.True(t, b.loginState.view().Account.ZeroOnboarded)

	require.NoError(t, b.SetZeroOnboardedProfilePassword(keyUID, zeroOnboardedNewPassword))

	require.False(t, b.loginState.view().Account.ZeroOnboarded)
	require.NoError(t, b.Logout())
}
