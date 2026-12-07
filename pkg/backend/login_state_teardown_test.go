package backend

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	accsmanagement "github.com/status-im/status-go/internal/accounts-management"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/requests"
	"github.com/status-im/status-go/internal/signal"
	"github.com/status-im/status-go/pkg/backend/node"
	"github.com/status-im/status-go/pkg/services/media"
)

// nodeStoppedRecorder records, for each node.stopped sent once armed, whether a login
// request was still gated by a logged out login's teardown.
type nodeStoppedRecorder struct {
	mu    sync.Mutex
	armed bool
	gated []bool
}

func (s *LoginStateSuite) recordNodeStopped() *nodeStoppedRecorder {
	r := &nodeStoppedRecorder{}
	signal.SetHandler(func(data []byte) {
		if !strings.Contains(string(data), `"type":"`+signal.EventNodeStopped+`"`) {
			return
		}
		gated := s.backend.LoginState().EndingLoggedOut
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.armed {
			r.gated = append(r.gated, gated)
		}
	})
	return r
}

func (r *nodeStoppedRecorder) arm() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.armed = true
}

func (r *nodeStoppedRecorder) seen() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.gated...)
}

// logOutAtDBsOpening logs out the first login that opens its databases once armed (nil:
// always) returns true. With reinitialize, the client then re-initializes like after its
// logout (InitializeApplication); without, the login fails once its databases are open.
// during runs last. It returns whether the logout ran.
func (s *LoginStateSuite) logOutAtDBsOpening(armed func() bool, reinitialize bool, during func()) *bool {
	loggedOut := false
	dbsOpeningHook = func() {
		if loggedOut || (armed != nil && !armed()) {
			return
		}
		loggedOut = true
		s.Require().NoError(s.backend.Logout())
		if reinitialize {
			s.backend.UpdateRootDataDir(s.rootDir)
		}
		if during != nil {
			during()
		}
	}
	s.T().Cleanup(func() { dbsOpeningHook = nil })
	return &loggedOut
}

func (s *LoginStateSuite) loggedOutProfile() string {
	keyUID := s.createAccountAndLogin()
	s.Require().NoError(s.backend.Logout())
	return keyUID
}

func (s *LoginStateSuite) acceptLogin() uint64 {
	seq, err := s.backend.AcceptLoginRequest()
	s.Require().NoError(err)
	return seq
}

func (s *LoginStateSuite) requireDBsClosed() {
	s.backend.mu.Lock()
	appDB, walletDB, account := s.backend.appDB, s.backend.walletDB, s.backend.account
	s.backend.mu.Unlock()
	s.Require().Nil(appDB, "the app database is closed")
	s.Require().Nil(walletDB, "the wallet database is closed")
	s.Require().Nil(account, "no account is left")
}

func (s *LoginStateSuite) createAccountNamed(name string) (keyUID, chatAddress string) {
	acc, err := s.backend.CreateAccountAndLogin(0, &requests.CreateAccount{
		DisplayName:        name,
		CustomizationColor: "#ffffff",
		Password:           testPassword,
		RootDataDir:        s.rootDir,
		LogFilePath:        s.rootDir + "/log",
		KdfIterations:      1,
	})
	s.Require().NoError(err)
	settings, err := s.backend.GetSettings()
	s.Require().NoError(err)
	s.Require().NoError(s.backend.Logout())
	return acc.KeyUID, settings.PublicKey
}

func (s *LoginStateSuite) TestALoginLoggedOutWhileOpeningItsDatabasesStopsItsNode() {
	keyUIDB, chatAddressB := s.createAccountNamed("profile-b")
	keyUID := s.loggedOutProfile()
	seq := s.acceptLogin()
	loggedOut := s.logOutAtDBsOpening(nil, true, nil)

	err := s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword})
	s.Require().ErrorIs(err, ErrLoginCancelled, "a login logged out while it ran doesn't report success")
	s.Require().EqualError(err, ErrLoginCancelled.Error(), "reported as cancelled, not as a failed node.login")

	s.Require().True(*loggedOut)
	s.Require().False(s.backend.IsNodeRunning(), "a login logged out while it ran leaves no node running")
	state := s.backend.LoginState()
	s.Require().Equal(LoginStateNone, state.State)
	s.Require().Equal(seq, state.Seq)
	s.Require().Len(s.seenNodeLogins(), 2, "only the account creations' node.login")
	s.requireDBsClosed()
	s.Require().NoError(s.backend.CloseAccounts())
	s.Require().NoError(s.backend.OpenAccounts())

	s.Require().NoError(s.backend.LoginAccount(0, &requests.Login{KeyUID: keyUIDB, Password: testPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)
	settings, err := s.backend.GetSettings()
	s.Require().NoError(err)
	s.Require().Equal(chatAddressB, settings.PublicKey, "the next login runs on its own profile's databases")
}

func (s *LoginStateSuite) TestALoginRequestWaitsForALoggedOutLoginStillRunning() {
	keyUID := s.createAccountAndLogin()
	dek, err := s.backend.ExportProfileDEK(keyUID, testPassword)
	s.Require().NoError(err)
	s.Require().NoError(s.backend.Logout())
	recorder := s.recordNodeStopped()

	seq := s.acceptLogin()
	var acceptErr error
	var duringJSON []byte
	loggedOut := s.logOutAtDBsOpening(nil, true, func() {
		_, acceptErr = s.backend.AcceptLoginRequest()
		duringJSON, err = json.Marshal(s.backend.LoginState())
		s.Require().NoError(err)
		recorder.arm()
	})

	s.Require().ErrorIs(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}), ErrLoginCancelled)
	s.Require().True(*loggedOut)
	s.Require().ErrorIs(acceptErr, ErrLoginInProgress, "no login is accepted while a logged out login still runs")
	s.Require().JSONEq(`{"state":"none","seq":2,"endingLoggedOut":true}`, string(duringJSON),
		"a logged out login tearing down is never reported in progress")
	s.Require().Equal([]bool{false}, recorder.seen(), "one node.stopped from the teardown, sent after the gate cleared")
	after, err := json.Marshal(s.backend.LoginState())
	s.Require().NoError(err)
	s.Require().JSONEq(`{"state":"none","seq":2}`, string(after), "the field is gone once the teardown ends")

	seq2 := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(seq2, &requests.Login{KeyUID: keyUID, DEK: dek}))
	state := s.backend.LoginState()
	s.Require().Equal(LoginStateLoggedIn, state.State)
	s.Require().Equal(seq2, state.Seq)
	s.Require().True(s.backend.IsNodeRunning())
	s.backend.secretCache.mu.Lock()
	cachedDEK := s.backend.secretCache.dekHex
	s.backend.secretCache.mu.Unlock()
	s.Require().Equal(dek, cachedDEK, "the logged out login doesn't wipe the next login's DEK")
}

func (s *LoginStateSuite) TestALoggedOutLoginThatFailsLetsTheNextLoginIn() {
	keyUID := s.loggedOutProfile()
	seq := s.acceptLogin()
	var acceptErr error
	loggedOut := s.logOutAtDBsOpening(nil, false, func() {
		_, acceptErr = s.backend.AcceptLoginRequest()
	})

	_ = s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword})
	s.Require().True(*loggedOut)
	s.Require().ErrorIs(acceptErr, ErrLoginInProgress)
	s.requireDBsClosed()

	s.backend.UpdateRootDataDir(s.rootDir)
	seq2 := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(seq2, &requests.Login{KeyUID: keyUID, Password: testPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)
}

func (s *LoginStateSuite) TestAnAccountCreationLoggedOutWhileOpeningItsDatabasesClosesThem() {
	recorder := s.recordNodeStopped()
	seq := s.acceptLogin()
	loggedOut := s.logOutAtDBsOpening(nil, true, recorder.arm)

	_, err := s.backend.CreateAccountAndLogin(seq, &requests.CreateAccount{
		DisplayName:        "login-state-test",
		CustomizationColor: "#ffffff",
		Password:           testPassword,
		RootDataDir:        s.rootDir,
		LogFilePath:        s.rootDir + "/log",
		KdfIterations:      1,
	})
	s.Require().ErrorIs(err, ErrLoginCancelled)
	s.Require().True(*loggedOut)
	s.requireDBsClosed()
	s.Require().Empty(recorder.seen(), "no node ran, so the teardown sends no node.stopped")
	s.acceptLogin()
}

func (s *LoginStateSuite) TestATeardownKeepsTheClientSetupMadeAfterTheLogout() {
	keyUID := s.loggedOutProfile()
	seq := s.acceptLogin()
	port := 0
	loggedOut := s.logOutAtDBsOpening(nil, true, func() {
		s.Require().NoError(s.backend.LocalPairingStateManager.StartPairing("pairing-session"))
		// Like the desktop's InitializeApplication: no media server address, so a
		// random port, which the login screen's account image URLs point at.
		s.backend.StatusNode().SetMediaServerOptions(nil, nil, "", 0)
		port = s.backend.StatusNode().MediaServer().GetPort()
		// The UI went hidden meanwhile: the paused media server is handed over stopped.
		s.backend.StatusNode().MediaServer().ToBackground()
	})

	s.Require().NoError(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}), "a pairing login reports no outcome")
	s.Require().True(*loggedOut)
	s.Require().True(s.backend.LocalPairingStateManager.IsPairing(), "the teardown keeps the client's pairing state")
	s.backend.LocalPairingStateManager.StopPairing("pairing-session", nil)
	s.Require().NotZero(port)
	mediaServer := s.backend.StatusNode().MediaServer()
	s.Require().NotNil(mediaServer)
	s.Require().Equal(port, mediaServer.GetPort(), "the login screen's image URLs stay valid")
	s.Require().True(mediaServer.IsRunning(), "the login screen's images are served")
	conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	s.Require().NoError(err)
	s.Require().NoError(conn.Close())
}

func (s *LoginStateSuite) TestStatusNodeKeepsANodeWithAMediaServerDuringALoggedOutLoginsTeardown() {
	keyUID := s.loggedOutProfile()
	seq := s.acceptLogin()
	// Armed once the client's Logout returned: a plain Logout has no node meanwhile.
	var armed atomic.Bool
	loggedOut := s.logOutAtDBsOpening(nil, true, func() { armed.Store(true) })

	// A client calling in during the teardown, like a restarting UI's InitializeApplication.
	var missing atomic.Int32
	readNode := func() {
		if !armed.Load() {
			return
		}
		n := s.backend.StatusNode()
		if n == nil || n.MediaServer() == nil {
			missing.Add(1)
		}
	}
	teardownPaused := make(chan struct{})
	readDuringPause := make(chan struct{})
	stopReading := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		paused := teardownPaused
		for {
			select {
			case <-stopReading:
				return
			case <-paused:
				for i := 0; i < 100; i++ {
					readNode()
				}
				close(readDuringPause)
				paused = nil
			default:
				readNode()
			}
		}
	}()
	hookRan := false
	loggedOutTeardownHook = func() error {
		hookRan = true
		close(teardownPaused)
		<-readDuringPause
		return nil
	}
	s.T().Cleanup(func() { loggedOutTeardownHook = nil })

	s.Require().ErrorIs(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}), ErrLoginCancelled)
	close(stopReading)
	<-readerDone
	s.Require().True(*loggedOut)
	s.Require().True(hookRan)
	s.Require().Zero(missing.Load(), "StatusNode returned no node or one without a media server")
}

func (s *LoginStateSuite) TestATeardownHandsOverTheMediaServerSetUpDuringIt() {
	keyUID := s.loggedOutProfile()
	seq := s.acceptLogin()
	s.logOutAtDBsOpening(nil, true, nil)
	var kept, fresh *media.Server
	loggedOutTeardownHook = func() error {
		// An InitializeApplication landing in the teardown replaces the old node's server.
		kept = s.backend.StatusNode().MediaServer()
		s.backend.StatusNode().SetMediaServerOptions(nil, nil, "", 0)
		fresh = s.backend.StatusNode().MediaServer()
		return nil
	}
	s.T().Cleanup(func() { loggedOutTeardownHook = nil })

	s.Require().ErrorIs(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}), ErrLoginCancelled)
	s.Require().NotNil(fresh)
	s.Require().NotSame(kept, fresh)
	s.Require().Same(fresh, s.backend.StatusNode().MediaServer(), "the newest image URLs stay valid")
	s.Require().True(fresh.IsRunning())
	s.Require().False(kept.IsRunning(), "no server is left running unowned")
}

// The media server kept across a logged out login's teardown drops the old session's
// community readers, which hold its communities manager.
func (s *LoginStateSuite) TestTheMediaServerKeptByATeardownHasNoCommunityReaders() {
	keyUID := s.loggedOutProfile()
	seq := s.acceptLogin()
	s.logOutAtDBsOpening(nil, true, nil)
	var kept *media.Server
	loggedOutTeardownHook = func() error {
		kept = s.backend.StatusNode().MediaServer()
		kept.SetCommunityReaders(media.CommunityReaders{
			ImageVersion: func(string) uint32 { return 1 },
			Images:       func(string) (map[string]*protobuf.IdentityImage, error) { return nil, nil },
			Tokens:       func(string) ([]*protobuf.CommunityTokenMetadata, error) { return nil, nil },
		})
		return nil
	}
	s.T().Cleanup(func() { loggedOutTeardownHook = nil })

	s.Require().ErrorIs(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}), ErrLoginCancelled)
	s.Require().NotNil(kept)
	s.Require().Same(kept, s.backend.StatusNode().MediaServer())
	readers := kept.CommunityReaders()
	s.Require().Nil(readers.ImageVersion)
	s.Require().Nil(readers.Images)
	s.Require().Nil(readers.Tokens)
}

func (s *LoginStateSuite) TestAFailedLoggedOutLoginTeardownLeavesANodeForTheNextLogin() {
	keyUID := s.loggedOutProfile()
	seq := s.acceptLogin()
	s.logOutAtDBsOpening(nil, true, nil)
	var old *media.Server
	loggedOutTeardownHook = func() error {
		s.backend.StatusNode().SetMediaServerOptions(nil, nil, "", 0)
		old = s.backend.StatusNode().MediaServer()
		return errors.New("teardown failed")
	}
	s.T().Cleanup(func() { loggedOutTeardownHook = nil })

	s.Require().ErrorIs(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}), ErrLoginCancelled)
	loggedOutTeardownHook = nil
	s.Require().NotNil(old)
	s.Require().False(old.IsRunning(), "the failed teardown stops the old media server")
	s.Require().NotSame(old, s.backend.StatusNode().MediaServer())
	s.Require().True(s.backend.StatusNode().MediaServer().IsRunning())

	next := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(next, &requests.Login{KeyUID: keyUID, Password: testPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)
}

func (s *LoginStateSuite) TestStartingTheTokenManagerWithNoNodeDoesNothing() {
	s.Require().NoError(s.backend.Logout())
	s.backend.mu.Lock()
	s.Require().NoError(s.backend.statusNode.StopMediaServer())
	s.backend.setStatusNode(nil)
	s.backend.mu.Unlock()
	s.T().Cleanup(func() {
		s.backend.mu.Lock()
		defer s.backend.mu.Unlock()
		s.Require().NoError(s.backend.reinitialize())
	})

	s.Require().NotPanics(s.backend.startTokenManager)
}

func (s *LoginStateSuite) profileCount() int {
	accounts, err := s.backend.multiaccountsDBHandle.Load().GetAccounts()
	s.Require().NoError(err)
	return len(accounts)
}

// A failed zero-onboarded creation discards its profile before its login ends: before
// its node.login, or, logged out, before its teardown lets the next login in.
func (s *LoginStateSuite) TestAFailedZeroOnboardedCreationIsDiscardedBeforeItsLoginEnds() {
	type atLoginEnd struct {
		profiles int
		state    LoginState
	}
	failure := errors.New("node start failed")

	for _, tc := range []struct {
		name      string
		loggedOut bool
		err       error
	}{
		{name: "the node start fails", err: failure},
		{name: "logged out before the login begins", loggedOut: true, err: ErrLoginCancelled},
	} {
		s.Run(tc.name, func() {
			var mu sync.Mutex
			var seen []atLoginEnd
			record := func() {
				mu.Lock()
				defer mu.Unlock()
				seen = append(seen, atLoginEnd{profiles: s.profileCount(), state: s.backend.LoginState()})
			}
			signal.SetHandler(func(data []byte) {
				if strings.Contains(string(data), `"type":"`+signal.EventLoggedIn+`"`) {
					record()
				}
			})
			loggedOutTeardownHook = func() error {
				record()
				return nil
			}
			s.T().Cleanup(func() {
				nodeLoginFailHook = nil
				loggedOutTeardownHook = nil
			})
			var seq uint64
			if tc.loggedOut {
				seq = s.acceptLogin()
				s.logOutAtDBsOpening(nil, true, nil)
			} else {
				nodeLoginFailHook = func() error { return failure }
			}

			_, err := s.backend.CreateAccountAndLogin(seq, newCreateAccountRequest(s.T(), s.rootDir, true))
			s.Require().ErrorIs(err, tc.err)

			mu.Lock()
			defer mu.Unlock()
			s.Require().Len(seen, 1, "the login ends once: with its node.login or its teardown")
			s.Require().Zero(seen[0].profiles, "the profile is discarded before the login ends")
			s.Require().Equal(LoginStateNone, seen[0].state.State)
			s.Require().Equal(tc.loggedOut, seen[0].state.EndingLoggedOut)
			s.Require().False(s.backend.LoginState().EndingLoggedOut)
		})
	}
}

// A login logged out once its node started, after the last read that could fail, runs
// its discard while its teardown still gates the next login.
func (s *LoginStateSuite) TestALoginLoggedOutAfterItsNodeStartedDiscardsBeforeItsTeardownEnds() {
	keyUID := s.createAccountAndLogin()
	s.Require().NoError(s.backend.Logout())
	s.Require().NoError(s.backend.LoginAccount(0, &requests.Login{KeyUID: keyUID, Password: testPassword}))
	// The session stays open while the login state says the login was logged out.
	s.backend.loginState.mu.Lock()
	s.backend.loginState.state = LoginStateInProgress
	s.backend.loginState.seq++
	seq := s.backend.loginState.seq
	s.backend.loginState.mu.Unlock()
	s.backend.loginState.logOut()

	var gatedAtDiscard []bool
	discard := func(cause error) error {
		gatedAtDiscard = append(gatedAtDiscard, s.backend.LoginState().EndingLoggedOut)
		return cause
	}
	s.Require().ErrorIs(s.backend.loggedIn(seq, keyUID, nil, discard), ErrLoginCancelled)

	s.Require().Equal([]bool{true}, gatedAtDiscard, "discarded once, before the teardown ends")
	s.Require().False(s.backend.LoginState().EndingLoggedOut)
	s.Require().False(s.backend.IsNodeRunning())
	for _, seen := range s.seenNodeLogins() {
		s.Require().NotEqual(seq, seen.Seq, "a logged out login sends no node.login")
	}
}

// A zero-onboarded creation logged out before its node started discards its profile in
// its teardown, and node.stopped still follows only once the gate cleared.
func (s *LoginStateSuite) TestAnOrphanedZeroOnboardedCreationSendsNodeStoppedAfterTheGateClears() {
	recorder := s.recordNodeStopped()
	seq := s.acceptLogin()
	opens := 0
	loggedOut := s.logOutAtDBsOpening(func() bool {
		opens++
		// The creation opens its databases twice, then again as its node starts.
		return opens == 3
	}, true, recorder.arm)

	_, err := s.backend.CreateAccountAndLogin(seq, newCreateAccountRequest(s.T(), s.rootDir, true))
	s.Require().ErrorIs(err, ErrLoginCancelled)
	s.Require().True(*loggedOut)
	s.Require().Zero(s.profileCount(), "the orphaned zero-onboarded profile is discarded")
	s.Require().False(s.backend.IsNodeRunning())
	s.Require().Equal([]bool{false}, recorder.seen(), "one node.stopped, sent after the gate cleared")
	s.Require().False(s.backend.LoginState().EndingLoggedOut)
}

// A login logged out before its node started that fails once its node runs stops that
// node in its teardown: node.stopped follows only once the gate cleared.
func (s *LoginStateSuite) TestAnOrphanedLoginFailingAfterItsNodeStartedSendsNodeStoppedAfterTheGateClears() {
	failure := errors.New("failed after the node started")
	for _, tc := range []struct {
		name string
		// logOutAt is the database opening, once the login is accepted, the logout runs at:
		// the last one before the node starts.
		logOutAt int
		prepare  func() func(seq uint64) error
	}{
		{name: "a login", logOutAt: 1, prepare: func() func(seq uint64) error {
			acc, err := s.backend.multiaccountsDB.GetAccount(s.loggedOutProfile())
			s.Require().NoError(err)
			return func(seq uint64) error {
				return s.backend.StartNodeWithAccount(seq, *acc, testPassword, nil, nil)
			}
		}},
		{name: "a zero-onboarded creation", logOutAt: 3, prepare: func() func(seq uint64) error {
			return func(seq uint64) error {
				_, err := s.backend.CreateAccountAndLogin(seq, newCreateAccountRequest(s.T(), s.rootDir, true))
				return err
			}
		}},
	} {
		s.Run(tc.name, func() {
			s.SetupTest()
			defer s.TearDownTest()
			login := tc.prepare()
			recorder := s.recordNodeStopped()
			accepted, opens := false, 0
			loggedOut := s.logOutAtDBsOpening(func() bool {
				if !accepted {
					return false
				}
				opens++
				return opens == tc.logOutAt
			}, true, recorder.arm)
			nodeLoginFailHook = func() error { return failure }
			defer func() { nodeLoginFailHook = nil }()

			seq := s.acceptLogin()
			accepted = true
			s.Require().Error(login(seq))

			s.Require().True(*loggedOut)
			s.Require().False(s.backend.IsNodeRunning())
			s.Require().Equal([]bool{false}, recorder.seen(), "one node.stopped, sent after the gate cleared")
			s.Require().False(s.backend.LoginState().EndingLoggedOut)
		})
	}
}

// An orphaned login whose node.login fails while its node runs discards in its teardown,
// after the node is stopped there: node.stopped follows only once the gate cleared.
func (s *LoginStateSuite) TestAnOrphanedLoginFailingAtItsNodeLoginSendsNodeStoppedAfterTheGateClears() {
	keyUID := s.createAccountAndLogin()
	s.Require().NoError(s.backend.Logout())
	s.Require().NoError(s.backend.LoginAccount(0, &requests.Login{KeyUID: keyUID, Password: testPassword}))
	s.backend.loginState.mu.Lock()
	s.backend.loginState.state = LoginStateInProgress
	s.backend.loginState.seq++
	seq := s.backend.loginState.seq
	s.backend.loginState.mu.Unlock()
	s.backend.loginState.logOut()
	recorder := s.recordNodeStopped()
	recorder.arm()

	discards := 0
	discard := func(cause error) error {
		discards++
		// Like the zero-onboarded discard.
		_ = s.backend.StopNode()
		return cause
	}
	s.Require().Error(s.backend.loggedIn(seq, "no-such-key-uid", nil, discard))

	s.Require().Equal(1, discards)
	s.Require().False(s.backend.IsNodeRunning())
	s.Require().Equal([]bool{false}, recorder.seen(), "one node.stopped, sent after the gate cleared")
	s.Require().False(s.backend.LoginState().EndingLoggedOut)
}

// setClientMediaServerOptions sets the media server options as InitializeApplication does.
func (s *LoginStateSuite) setClientMediaServerOptions(advertizeHost string) {
	s.backend.SetMediaServerOptions(nil, nil, advertizeHost, 0)
}

// An InitializeApplication landing after the teardown read the media server setup it
// keeps applies to the next node, not to the discarded one.
func (s *LoginStateSuite) TestMediaServerOptionsSetDuringATeardownApplyToTheNextNode() {
	const host = "client-host"
	keyUID := s.loggedOutProfile()
	seq := s.acceptLogin()
	s.logOutAtDBsOpening(nil, true, nil)
	set := make(chan struct{})
	loggedOutTeardownMediaReadHook = func() {
		go func() {
			defer close(set)
			s.setClientMediaServerOptions(host)
		}()
		select {
		case <-set:
		case <-time.After(200 * time.Millisecond):
		}
	}
	s.T().Cleanup(func() { loggedOutTeardownMediaReadHook = nil })

	s.Require().ErrorIs(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}), ErrLoginCancelled)
	<-set
	s.Require().Equal(host, s.backend.StatusNode().MediaServerOptions().AdvertizeHost, "the client's options apply to the next node")
	s.Require().True(s.backend.StatusNode().MediaServer().IsRunning())
}

// Media server options set while the backend has no node apply to the next one.
func (s *LoginStateSuite) TestMediaServerOptionsSetWithNoNodeApplyToTheNextNode() {
	const host = "no-node-host"
	s.Require().NoError(s.backend.Logout())
	s.backend.mu.Lock()
	s.Require().NoError(s.backend.statusNode.StopMediaServer())
	s.backend.setStatusNode(nil)
	s.backend.mu.Unlock()

	s.setClientMediaServerOptions(host)
	s.Require().NoError(s.backend.Logout())

	s.Require().NotNil(s.backend.StatusNode())
	s.Require().Equal(host, s.backend.StatusNode().MediaServerOptions().AdvertizeHost, "the client's options apply to the next node")
	s.Require().True(s.backend.StatusNode().MediaServer().IsRunning())
}

// Media server options set with no node outlive a node set-up that fails.
func (s *LoginStateSuite) TestMediaServerOptionsSetWithNoNodeOutliveAFailedNodeSetUp() {
	const host = "no-node-host"
	s.Require().NoError(s.backend.Logout())
	s.backend.mu.Lock()
	s.Require().NoError(s.backend.statusNode.StopMediaServer())
	s.backend.setStatusNode(nil)
	s.backend.mu.Unlock()
	s.setClientMediaServerOptions(host)

	s.backend.mu.Lock()
	err := s.backend.initializeNode(func(*node.StatusNode, *accsmanagement.AccountsManager) error {
		return errors.New("set-up failed")
	})
	s.backend.mu.Unlock()
	s.Require().Error(err)
	s.Require().NoError(s.backend.Logout())

	s.Require().Equal(host, s.backend.StatusNode().MediaServerOptions().AdvertizeHost, "the client's options apply to the next node")
}
