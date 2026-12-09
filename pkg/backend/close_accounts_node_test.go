package backend

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/testutils"
)

func TestCloseAccountsRefusesWhileTheNodeIsRunning(t *testing.T) {
	backend := NewStatusBackend(testutils.MustCreateTestLogger())
	backend.UpdateRootDataDir(t.TempDir())

	appDB, stopAppDB, err := setupTestDB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stopAppDB() })
	walletDB, stopWalletDB, err := setupTestWalletDB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stopWalletDB() })
	backend.StatusNode().SetAppDB(appDB)
	backend.StatusNode().SetWalletDB(walletDB)

	require.NoError(t, backend.OpenAccounts())
	require.NotNil(t, backend.GetMultiaccountDB())

	config, err := makeTestNodeConfig(t)
	require.NoError(t, err)
	require.NoError(t, backend.StartNode(config))
	t.Cleanup(func() { _ = backend.StopNode() })

	_, err = backend.GetActiveAccount()
	require.Error(t, err)

	err = backend.CloseAccounts()
	require.EqualError(t, err, "cannot close accounts while the node is running")
	require.NotNil(t, backend.GetMultiaccountDB())

	require.NoError(t, backend.StopNode())
	require.NoError(t, backend.CloseAccounts())
	require.Nil(t, backend.GetMultiaccountDB())
}
