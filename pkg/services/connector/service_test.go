package connector

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/pausable"
	persistence "github.com/status-im/status-go/pkg/services/connector/database"
)

func ephemeralBrowserClientID() string {
	return "status-desktop/dapp-browser" + persistence.EphemeralClientIDSuffix
}

func TestService_StartPurgesStaleEphemeralDAppsOnce(t *testing.T) {
	state := setupTests(t)

	require.NoError(t, persistence.UpsertDApp(state.walletDb, &persistence.DApp{
		URL: "https://stale.com", Name: "Stale", IconURL: "",
		ClientID:      ephemeralBrowserClientID(),
		SharedAccount: types.Address{}, ChainID: 0x1,
	}))

	require.NoError(t, state.service.Start())
	require.NoError(t, state.service.Stop())

	got, err := persistence.SelectDApp(state.walletDb, "https://stale.com", ephemeralBrowserClientID())
	require.NoError(t, err)
	require.Nil(t, got, "stale ephemeral row must be purged on first Start")
}

func TestService_StopPurgesEphemeralDApps(t *testing.T) {
	state := setupTests(t)

	require.NoError(t, state.service.Start())

	// Insert ephemeral row after Start (simulates a fresh incognito session).
	require.NoError(t, persistence.UpsertDApp(state.walletDb, &persistence.DApp{
		URL: "https://incognito-dapp2.com", Name: "Incognito DApp 2", IconURL: "",
		ClientID:      ephemeralBrowserClientID(),
		SharedAccount: types.Address{}, ChainID: 0x1,
	}))

	require.NoError(t, state.service.Stop())

	got, err := persistence.SelectDApp(state.walletDb, "https://incognito-dapp2.com", ephemeralBrowserClientID())
	require.NoError(t, err)
	require.Nil(t, got, "ephemeral dApp must be removed on service Stop")
}

func TestNewService(t *testing.T) {
	state := setupTests(t)

	assert.NotNil(t, state.service)
}

func TestService_Start(t *testing.T) {
	state := setupTests(t)

	err := state.service.Start()
	assert.NoError(t, err)
	t.Cleanup(func() {
		assert.NoError(t, state.service.Stop())
	})
}

func TestService_Stop(t *testing.T) {
	state := setupTests(t)

	err := state.service.Stop()
	assert.NoError(t, err)
}

func TestService_APIPointerStableAcrossPauseResume(t *testing.T) {
	state := setupTests(t)

	require.NoError(t, state.service.Start())
	apiBefore := state.service.APIs()[0].Service
	require.NoError(t, state.service.Pause())
	require.NoError(t, state.service.Resume())
	apiAfter := state.service.APIs()[0].Service
	require.Same(t, apiBefore, apiAfter)
	require.NoError(t, state.service.Stop())
}

func TestService_ProviderReturnsFreshClientAfterPauseResume(t *testing.T) {
	state := setupTests(t)

	require.NoError(t, state.service.Start())
	c1 := state.service.GetClient()
	require.NotNil(t, c1)
	require.NoError(t, state.service.Pause())
	require.Nil(t, state.service.GetClient())
	require.NoError(t, state.service.Resume())
	c2 := state.service.GetClient()
	require.NotNil(t, c2)
	require.NotSame(t, c1, c2)
	require.NoError(t, state.service.Stop())
}

func TestService_APIs(t *testing.T) {
	state := setupTests(t)

	apis := state.api.s.APIs()

	assert.Len(t, apis, 1)
	assert.Equal(t, "connector", apis[0].Namespace)
	assert.Equal(t, "0.1.0", apis[0].Version)
	assert.NotNil(t, apis[0].Service)
}

func TestService_PauseResumeBackground(t *testing.T) {
	state := setupTests(t)
	t.Cleanup(func() { _ = state.service.Stop() })

	require.NoError(t, state.service.Start())
	require.Equal(t, pausable.ServiceStateRunning, state.service.PausableState())

	require.NoError(t, state.service.Pause())
	require.True(t, state.service.paused)
	require.Equal(t, pausable.ServiceStatePaused, state.service.PausableState())

	require.NoError(t, state.service.Resume())
	require.False(t, state.service.paused)
	require.Equal(t, pausable.ServiceStateRunning, state.service.PausableState())

	require.NoError(t, state.service.Stop())
	require.Equal(t, pausable.ServiceStateStopped, state.service.PausableState())
}

func TestService_PauseResumePreservesEphemeralDApps(t *testing.T) {
	state := setupTests(t)

	t.Cleanup(func() { _ = state.service.Stop() })

	require.NoError(t, state.service.Start())

	require.NoError(t, persistence.UpsertDApp(state.walletDb, &persistence.DApp{
		URL: "https://pause-incognito.com", Name: "Pause Test", IconURL: "",
		ClientID:      ephemeralBrowserClientID(),
		SharedAccount: types.Address{}, ChainID: 0x1,
	}))

	require.NoError(t, state.service.Pause())

	got, err := persistence.SelectDApp(state.walletDb, "https://pause-incognito.com", ephemeralBrowserClientID())
	require.NoError(t, err)
	require.NotNil(t, got, "ephemeral dApp must survive Pause")

	require.NoError(t, state.service.Resume())

	got, err = persistence.SelectDApp(state.walletDb, "https://pause-incognito.com", ephemeralBrowserClientID())
	require.NoError(t, err)
	require.NotNil(t, got, "ephemeral dApp must survive Resume")
}
