package statusgo

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/internal/testutils"
	"github.com/status-im/status-go/pkg/backend"
)

type loginTest struct {
	pendingLogins []func() error
	nodeLogins    []string
}

// newLoginTest gives the test a fresh backend whose accepted logins wait in
// pendingLogins, and records each node.login.
func newLoginTest(t *testing.T) *loginTest {
	originalBackend, originalRunAsync := statusBackend, runAsync
	t.Cleanup(func() { statusBackend, runAsync = originalBackend, originalRunAsync })
	statusBackend = backend.NewStatusBackend(testutils.MustCreateTestLogger())

	lt := &loginTest{}
	runAsync = func(f func() error) <-chan error {
		lt.pendingLogins = append(lt.pendingLogins, f)
		return nil
	}
	signal.SetHandler(func(data []byte) {
		if strings.Contains(string(data), `"type":"`+signal.EventLoggedIn+`"`) {
			lt.nodeLogins = append(lt.nodeLogins, string(data))
		}
	})
	t.Cleanup(signal.ResetHandler)
	return lt
}

func requireAccepted(t *testing.T, response string, seq uint64) {
	var accepted LoginResponse
	require.NoError(t, json.Unmarshal([]byte(response), &accepted))
	require.Empty(t, accepted.Error)
	require.Equal(t, seq, accepted.Seq, "the accepted request returns its seq")
}

func requireRejected(t *testing.T, response string, err error) {
	var rejected APIResponse
	require.NoError(t, json.Unmarshal([]byte(response), &rejected))
	require.Equal(t, err.Error(), rejected.Error)
	require.NotContains(t, response, `"seq"`, "a rejected request has no seq")
}

func TestLoginAccountIsInProgressFromTheRequestUntilNodeLogin(t *testing.T) {
	lt := newLoginTest(t)
	request := `{"keyUid":"0x1234","password":"0xpassword","kdfIterations":1}`

	requireAccepted(t, loginAccount(request), 1)
	require.Len(t, lt.pendingLogins, 1, "the login runs asynchronously")
	require.JSONEq(t, `{"state":"inProgress","seq":1}`, getLoginState(),
		"in progress as soon as the request is accepted, before the login runs")

	requireRejected(t, loginAccount(request), backend.ErrLoginInProgress)
	require.JSONEq(t, `{"state":"inProgress","seq":1}`, getLoginState(), "a rejected request changes nothing")

	_ = lt.pendingLogins[0]()

	require.JSONEq(t, `{"state":"none","seq":1}`, getLoginState())
	require.Len(t, lt.nodeLogins, 1)
	require.Contains(t, lt.nodeLogins[0], `"seq":1`)
	require.Contains(t, lt.nodeLogins[0], `"error":`)
}

// loginEntryPoints are the mobile login entry points, each sent a request whose login
// fails.
func loginEntryPoints() map[string]func(t *testing.T) string {
	mnemonic := "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	account := `{"key-uid":"0x1234","kdfIterations":1}`
	failingCreate := func(t *testing.T, extra map[string]interface{}) string {
		notADir := filepath.Join(t.TempDir(), "file")
		require.NoError(t, os.WriteFile(notADir, nil, 0600))
		request := map[string]interface{}{
			"password":           "0xpassword",
			"customizationColor": "#ffffff",
			"rootDataDir":        notADir,
			"kdfIterations":      1,
		}
		for k, v := range extra {
			request[k] = v
		}
		data, err := json.Marshal(request)
		require.NoError(t, err)
		return string(data)
	}

	return map[string]func(t *testing.T) string{
		"CreateAccountAndLogin": func(t *testing.T) string {
			return createAccountAndLogin(failingCreate(t, nil))
		},
		"RestoreAccountAndLogin": func(t *testing.T) string {
			return restoreAccountAndLogin(failingCreate(t, map[string]interface{}{"mnemonic": mnemonic}))
		},
		"RestoreAccountAndLogin with keycard": func(t *testing.T) string {
			return restoreAccountAndLogin(failingCreate(t, map[string]interface{}{
				"keycard": map[string]interface{}{"whisperPrivateKey": "0x01"},
			}))
		},
		"LoginAccount": func(t *testing.T) string {
			return loginAccount(`{"keyUid":"0x1234","password":"0xpassword","kdfIterations":1}`)
		},
		"Login": func(t *testing.T) string {
			return Login(account, "0xpassword")
		},
		"LoginWithConfig": func(t *testing.T) string {
			return LoginWithConfig(account, "0xpassword", `{}`)
		},
		"LoginWithKeycard": func(t *testing.T) string {
			return LoginWithKeycard(account, "0xpassword", "not-hex", `{}`)
		},
	}
}

func TestEachFailedLoginEntryPointSendsOneNodeLogin(t *testing.T) {
	for name, request := range loginEntryPoints() {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)

			requireAccepted(t, request(t), 1)
			require.Len(t, lt.pendingLogins, 1, "the login runs asynchronously")
			require.JSONEq(t, `{"state":"inProgress","seq":1}`, getLoginState())

			_ = lt.pendingLogins[0]()

			require.JSONEq(t, `{"state":"none","seq":1}`, getLoginState())
			require.Len(t, lt.nodeLogins, 1, "one node.login per login")
			require.Contains(t, lt.nodeLogins[0], `"seq":1`)
			require.Contains(t, lt.nodeLogins[0], `"error":`)
		})
	}
}

func TestALoginLoggedOutBeforeItRunsIsCancelled(t *testing.T) {
	for name, request := range loginEntryPoints() {
		t.Run(name, func(t *testing.T) {
			lt := newLoginTest(t)

			requireAccepted(t, request(t), 1)
			require.Len(t, lt.pendingLogins, 1)

			var loggedOut LogoutResponse
			require.NoError(t, json.Unmarshal([]byte(logout()), &loggedOut))
			require.Empty(t, loggedOut.Error)

			require.ErrorIs(t, lt.pendingLogins[0](), backend.ErrLoginCancelled)

			require.JSONEq(t, `{"state":"none","seq":1}`, getLoginState(), "no new login is begun")
			require.Empty(t, lt.nodeLogins, "a cancelled login sends no node.login")
			require.False(t, statusBackend.IsNodeRunning())
			_, err := statusBackend.AcceptLoginRequest()
			require.NoError(t, err, "the cancelled login lets the next login in")
		})
	}
}

func TestASecondZeroOnboardedCreationIsRejectedWhileTheFirstRuns(t *testing.T) {
	lt := newLoginTest(t)
	request, err := json.Marshal(map[string]interface{}{
		"password":           "0xpassword",
		"customizationColor": "#ffffff",
		"rootDataDir":        t.TempDir(),
		"kdfIterations":      1,
		"zeroOnboarded":      true,
	})
	require.NoError(t, err)

	requireAccepted(t, createAccountAndLogin(string(request)), 1)
	requireRejected(t, createAccountAndLogin(string(request)), backend.ErrLoginInProgress)
	require.Len(t, lt.pendingLogins, 1, "only the first creation runs")
	require.JSONEq(t, `{"state":"inProgress","seq":1}`, getLoginState(), "the rejected request changes nothing")
}
