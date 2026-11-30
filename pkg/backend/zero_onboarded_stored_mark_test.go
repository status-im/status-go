package backend

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/accounts-management/keystore/envelope"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/testutils"
)

// Review reproduction: passes while a stored mark alone unlocks a regular profile.
func TestFlippedStoredMarkUnlocksRegularProfile(t *testing.T) {
	b := NewStatusBackend(testutils.MustCreateTestLogger())
	acc, err := b.CreateAccountAndLogin(newCreateAccountRequest(t, t.TempDir(), false))
	require.NoError(t, err)
	require.False(t, acc.ZeroOnboarded)
	realDEK, err := b.ExportProfileDEK(acc.KeyUID, zeroOnboardedGeneratedPassword)
	require.NoError(t, err)

	// accounts.sql is not encrypted, so this write needs no password
	_, err = b.multiaccountsDB.DB().Exec(`UPDATE accounts SET zeroOnboarded = 1 WHERE keyUid = ?`, acc.KeyUID)
	require.NoError(t, err)

	exported, err := b.ExportZeroOnboardedSessionDEK(acc.KeyUID)
	require.NoError(t, err)
	require.Equal(t, realDEK, exported)

	require.NoError(t, b.SetZeroOnboardedProfilePassword(acc.KeyUID, zeroOnboardedNewPassword))
	_, _, err = envelope.Unwrap(b.rootDataDir, acc.KeyUID, zeroOnboardedGeneratedPassword)
	require.ErrorIs(t, err, envelope.ErrInvalidKEK)
	require.NoError(t, b.Logout())
	require.NoError(t, b.LoginAccount(&requests.Login{KeyUID: acc.KeyUID, Password: zeroOnboardedNewPassword}))
	require.NoError(t, b.Logout())
}
