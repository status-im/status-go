package statusgo

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/pkg/backend"
	"github.com/status-im/status-go/pkg/services/pairing"
)

// A receive that fails after its own login logs that login out, so the next login
// works; one that fails without logging in keeps the session the client had.
func TestAFailedReceiveLogsOutOnlyTheLoginItStarted(t *testing.T) {
	const cs = "cs3:kDDauj5:Q4:uqnnMwVUfJc2Fkcaojet8F1ufKC3hZdGEt47joyBx9yd:BbnZ7Gc66t54a9kEFCf7FW8SGQuYypwHVeNkRYeNoqV6:XxovYsfDefUHFJy8U98wtV:3BM1jGMPFuHMhJqEB"
	receiverConfig := map[string]interface{}{
		"createAccount": map[string]interface{}{
			"rootDataDir":        t.TempDir(),
			"password":           "0xpassword",
			"customizationColor": "#ffffff",
			"displayName":        "receiver",
			"kdfIterations":      1,
		},
	}
	receiverClientConfig := map[string]interface{}{"receiverConfig": receiverConfig, "clientConfig": map[string]interface{}{}}
	v2Request, err := json.Marshal(map[string]interface{}{
		"connectionString":     cs,
		"receiverClientConfig": receiverClientConfig,
	})
	require.NoError(t, err)
	v1Config, err := json.Marshal(receiverClientConfig)
	require.NoError(t, err)
	receiveFailure := errors.New("receive failed")

	entryPoints := map[string]func() string{
		"InputConnectionStringForBootstrapping": func() string {
			return inputConnectionStringForBootstrapping(cs, string(v1Config))
		},
		"InputConnectionStringForBootstrappingV2": func() string {
			return inputConnectionStringForBootstrappingV2(string(v2Request))
		},
	}

	for name, receive := range entryPoints {
		for _, tc := range []struct {
			name       string
			logsIn     bool
			finalState backend.LoginStateKind
		}{
			{name: "the receive logged in", logsIn: true, finalState: backend.LoginStateNone},
			{name: "the receive didn't log in", finalState: backend.LoginStateLoggedIn},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				newLoginTest(t)
				rootDir := t.TempDir()
				statusBackend.UpdateRootDataDir(rootDir)
				require.NoError(t, statusBackend.OpenAccounts())
				acc, err := statusBackend.CreateAccountAndLogin(0, &requests.CreateAccount{
					DisplayName:        "receiver",
					CustomizationColor: "#ffffff",
					Password:           "0xpassword",
					RootDataDir:        rootDir,
					KdfIterations:      1,
				})
				require.NoError(t, err)
				if tc.logsIn {
					require.NoError(t, statusBackend.Logout())
				}
				t.Cleanup(func() { _ = statusBackend.Logout() })

				original := startUpReceivingClient
				t.Cleanup(func() { startUpReceivingClient = original })
				received := false
				startUpReceivingClient = func(b *backend.StatusBackend, _ string, _ *pairing.ReceiverClientConfig) error {
					received = true
					if tc.logsIn {
						require.NoError(t, b.StartNodeWithAccount(0, *acc, "0xpassword", nil, nil))
						require.Equal(t, backend.LoginStateLoggedIn, b.LoginState().State)
					}
					return receiveFailure
				}

				var response map[string]json.RawMessage
				require.NoError(t, json.Unmarshal([]byte(receive()), &response))
				require.True(t, received, "the receive ran")
				require.NotEqual(t, "null", string(response["error"]), "the failed receive returns its error")

				require.Equal(t, tc.finalState, statusBackend.LoginState().State)
				require.Equal(t, tc.finalState == backend.LoginStateLoggedIn, statusBackend.IsNodeRunning())
				require.False(t, statusBackend.LocalPairingStateManager.IsPairing())

				if tc.logsIn {
					seq, err := statusBackend.AcceptLoginRequest()
					require.NoError(t, err, "the next login is accepted")
					require.NoError(t, statusBackend.LoginAccount(seq, &requests.Login{KeyUID: acc.KeyUID, Password: "0xpassword"}))
					require.Equal(t, backend.LoginStateLoggedIn, statusBackend.LoginState().State)
				}
			})
		}
	}
}
