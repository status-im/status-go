package backend

import (
	"github.com/status-im/status-go/internal/protocol/requests"
)

const rekeyedPassword = "rekeyed-password"

// restartingAfterReEncryption reports, once the re-encryption swapped the databases,
// that its node restart is under way.
func (s *LoginStateSuite) restartingAfterReEncryption(midway func()) func() bool {
	restarting := false
	reEncryptionCrashHook = func(stage string) error {
		if stage == "rekey:app-swapped" {
			restarting = true
			if midway != nil {
				midway()
			}
		}
		return nil
	}
	s.T().Cleanup(func() { reEncryptionCrashHook = nil })
	return func() bool { return restarting }
}

func (s *LoginStateSuite) TestTheReEncryptionRestartKeepsTheSession() {
	keyUID := s.createAccountAndLogin()
	var acceptErr error
	var midway LoginState
	s.restartingAfterReEncryption(func() {
		_, acceptErr = s.backend.AcceptLoginRequest()
		midway = s.backend.LoginState()
	})

	s.Require().NoError(s.backend.ChangeDatabasePassword(keyUID, testPassword, rekeyedPassword, true))

	s.Require().ErrorIs(acceptErr, ErrAlreadyLoggedIn, "the session continues across the internal logout")
	s.Require().Equal(LoginStateLoggedIn, midway.State, "LoginState agrees with the rejection")
	s.Require().Equal(uint64(1), midway.Seq)
	s.Require().NotNil(midway.Account)
	s.Require().Equal(keyUID, midway.Account.KeyUID)
	state := s.backend.LoginState()
	s.Require().Equal(LoginStateLoggedIn, state.State)
	s.Require().Equal(uint64(1), state.Seq)
	s.Require().Len(s.seenNodeLogins(), 1, "the restart sends no node.login")
}

func (s *LoginStateSuite) TestALogoutDuringReEncryptionIsNotUndoneByTheRestart() {
	keyUID := s.createAccountAndLogin()
	s.restartingAfterReEncryption(func() { s.Require().NoError(s.backend.Logout()) })

	s.Require().NoError(s.backend.ChangeDatabasePassword(keyUID, testPassword, rekeyedPassword, true))

	s.Require().Equal(LoginStateNone, s.backend.LoginState().State)
	s.Require().False(s.backend.IsNodeRunning(), "the restart doesn't bring back a session logged out meanwhile")
}

func (s *LoginStateSuite) TestALogoutDuringTheReEncryptionRestartTearsItDown() {
	keyUID := s.createAccountAndLogin()
	recorder := s.recordNodeStopped()
	var acceptErr error
	var during LoginState
	loggedOut := s.logOutAtDBsOpening(s.restartingAfterReEncryption(nil), true, func() {
		_, acceptErr = s.backend.AcceptLoginRequest()
		during = s.backend.LoginState()
		recorder.arm()
	})

	s.Require().NoError(s.backend.ChangeDatabasePassword(keyUID, testPassword, rekeyedPassword, true))
	s.Require().True(*loggedOut)
	s.Require().ErrorIs(acceptErr, ErrLoginInProgress, "no login is accepted while a logged out restart still runs")
	s.Require().Equal(LoginStateNone, during.State)
	s.Require().True(during.EndingLoggedOut, "the restart's teardown is exposed")
	s.Require().Equal([]bool{false}, recorder.seen(), "one node.stopped from the teardown, sent after the gate cleared")
	s.Require().False(s.backend.LoginState().EndingLoggedOut)
	s.Require().False(s.backend.IsNodeRunning(), "the restart keeps no node for a session logged out while it ran")
	s.requireDBsClosed()

	seq := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: rekeyedPassword}))
	state := s.backend.LoginState()
	s.Require().Equal(LoginStateLoggedIn, state.State)
	s.Require().Equal(seq, state.Seq)
	s.Require().True(s.backend.IsNodeRunning())
}

func (s *LoginStateSuite) TestALoggedOutReEncryptionRestartThatFailsLetsTheNextLoginIn() {
	keyUID := s.createAccountAndLogin()
	var acceptErr error
	loggedOut := s.logOutAtDBsOpening(s.restartingAfterReEncryption(nil), false, func() {
		_, acceptErr = s.backend.AcceptLoginRequest()
	})

	s.Require().NoError(s.backend.ChangeDatabasePassword(keyUID, testPassword, rekeyedPassword, true))
	s.Require().True(*loggedOut)
	s.Require().ErrorIs(acceptErr, ErrLoginInProgress)
	s.requireDBsClosed()

	s.backend.UpdateRootDataDir(s.rootDir)
	seq := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: rekeyedPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)
}

func (s *LoginStateSuite) TestTheReEncryptionRestartWindowGatesLoginsOnlyOnceLoggedOut() {
	tracker := loginStateTracker{}
	seq, err := tracker.begin(0, false)
	s.Require().NoError(err)
	s.Require().True(tracker.finish(seq, LoginStateLoggedIn, nil))

	s.Require().False(tracker.restartStarted(LoginStateLoggedIn, seq+1), "another session's restart doesn't start")
	s.Require().True(tracker.restartStarted(LoginStateLoggedIn, seq))
	_, err = tracker.accept()
	s.Require().ErrorIs(err, ErrAlreadyLoggedIn, "the session continues across the restart")

	tracker.endSession(seq + 1)
	s.Require().Equal(LoginStateLoggedIn, tracker.view().State, "another session's restart failure changes nothing")
	tracker.endSession(seq)
	s.Require().Equal(LoginStateNone, tracker.view().State)
	_, err = tracker.accept()
	s.Require().ErrorIs(err, ErrLoginInProgress, "a failed restart blocks logins until its teardown ends")
	_, err = tracker.begin(0, false)
	s.Require().ErrorIs(err, ErrLoginInProgress)

	tracker.restartEnded(seq)
	_, err = tracker.accept()
	s.Require().NoError(err)
}

func (s *LoginStateSuite) TestTheReEncryptionRestartStartsOnlyALoggedInSession() {
	tracker := loginStateTracker{}
	seq, err := tracker.begin(0, false)
	s.Require().NoError(err)
	s.Require().False(tracker.restartStarted(LoginStateInProgress, seq), "a login in progress has no node to restart")
	s.Require().Zero(tracker.restartSeq)

	s.Require().True(tracker.finish(seq, LoginStateNone, nil))
	s.Require().False(tracker.restartStarted(LoginStateNone, seq), "a failed login has no node to restart")
	s.Require().Zero(tracker.restartSeq)
	_, err = tracker.begin(0, false)
	s.Require().NoError(err, "no restart window gates the next login")
}

func (s *LoginStateSuite) TestTheDEKMigrationRestartKeepsTheSession() {
	keyUID := s.loggedOutProfile()
	demigrateProfileForTest(s.T(), s.backend, keyUID, testPassword)
	s.Require().NoError(s.backend.LoginAccount(0, &requests.Login{KeyUID: keyUID, Password: testPassword}))
	state := s.backend.LoginState()
	s.Require().Equal(LoginStateLoggedIn, state.State)
	migrating := false
	var acceptErr error
	reEncryptionCrashHook = func(stage string) error {
		if stage == "migrate:app-swapped" {
			migrating = true
			_, acceptErr = s.backend.AcceptLoginRequest()
		}
		return nil
	}
	s.T().Cleanup(func() { reEncryptionCrashHook = nil })

	s.Require().NoError(s.backend.ChangeDatabasePassword(keyUID, testPassword, rekeyedPassword, false))

	s.Require().True(migrating, "the password change migrates the legacy profile")
	s.Require().ErrorIs(acceptErr, ErrAlreadyLoggedIn, "the session continues across the migration's internal logout")
	after := s.backend.LoginState()
	s.Require().Equal(LoginStateLoggedIn, after.State)
	s.Require().Equal(state.Seq, after.Seq)
	s.Require().True(s.backend.IsNodeRunning(), "the migration restarts the node")
	s.Require().Len(s.seenNodeLogins(), 2, "the restart sends no node.login")
}

func (s *LoginStateSuite) TestAPairingLoginIsRefusedDuringTheReEncryptionRestart() {
	keyUID := s.createAccountAndLogin()
	restarting := s.restartingAfterReEncryption(nil)
	var beginErr error
	began := false
	dbsOpeningHook = func() {
		if began || !restarting() {
			return
		}
		began = true
		_, beginErr = s.backend.loginState.begin(0, true)
	}
	s.T().Cleanup(func() { dbsOpeningHook = nil })

	s.Require().NoError(s.backend.ChangeDatabasePassword(keyUID, testPassword, rekeyedPassword, true))

	s.Require().True(began)
	s.Require().ErrorIs(beginErr, ErrLoginInProgress, "no login begins while the session's node restarts")
	state := s.backend.LoginState()
	s.Require().Equal(LoginStateLoggedIn, state.State)
	s.Require().Equal(uint64(1), state.Seq)
}

func (s *LoginStateSuite) TestALogoutAndLoginDuringTheReEncryptionExportLeaveNoSessionWithoutANode() {
	keyUID := s.createAccountAndLogin()
	var acceptErr error
	var during LoginState
	loginDone := make(chan struct{})
	reEncryptionCrashHook = func(stage string) error {
		if stage != "rekey:keystore-reencrypted" {
			return nil
		}
		s.Require().NoError(s.backend.Logout())
		s.backend.UpdateRootDataDir(s.rootDir)
		var seq uint64
		seq, acceptErr = s.backend.AcceptLoginRequest()
		during = s.backend.LoginState()
		if acceptErr != nil {
			close(loginDone)
			return nil
		}
		// The login waits for the re-encryption at its profile repair.
		go func() {
			defer close(loginDone)
			_ = s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword})
		}()
		return nil
	}
	s.T().Cleanup(func() { reEncryptionCrashHook = nil })

	s.Require().NoError(s.backend.ChangeDatabasePassword(keyUID, testPassword, rekeyedPassword, true))
	<-loginDone

	s.Require().ErrorIs(acceptErr, ErrLoginInProgress, "no login is accepted while the re-encryption may swap the databases")
	s.Require().Equal(LoginStateNone, during.State)
	s.Require().True(during.EndingLoggedOut, "the logged out session ends with the re-encryption")
	state := s.backend.LoginState()
	s.Require().Equal(LoginStateNone, state.State, "no session is left logged in without a node")
	s.Require().False(state.EndingLoggedOut)
	s.Require().False(s.backend.IsNodeRunning())
	s.requireDBsClosed()

	seq := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: rekeyedPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)
	s.Require().True(s.backend.IsNodeRunning())
}

func (s *LoginStateSuite) TestALoginAfterALogoutAtTheDatabaseSwapIsRefused() {
	keyUID := s.createAccountAndLogin()
	var acceptErr error
	s.restartingAfterReEncryption(func() {
		s.Require().NoError(s.backend.Logout())
		s.backend.UpdateRootDataDir(s.rootDir)
		_, acceptErr = s.backend.AcceptLoginRequest()
	})

	s.Require().NoError(s.backend.ChangeDatabasePassword(keyUID, testPassword, rekeyedPassword, true))

	s.Require().ErrorIs(acceptErr, ErrLoginInProgress, "no login opens the databases the re-encryption swaps")
	s.Require().Equal(LoginStateNone, s.backend.LoginState().State)
	s.Require().False(s.backend.LoginState().EndingLoggedOut)
	s.Require().False(s.backend.IsNodeRunning())
	seq := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: rekeyedPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)
}

func (s *LoginStateSuite) TestTheReEncryptionRestartWindowOpensOnlyForALoggedInSession() {
	tracker := loginStateTracker{}
	seq, err := tracker.begin(0, false)
	s.Require().NoError(err)
	s.Require().True(tracker.finish(seq, LoginStateLoggedIn, nil))
	tracker.logOut()
	state, windowSeq := tracker.restartWindowStarted()
	s.Require().Equal(LoginStateNone, state)

	_, err = tracker.begin(0, false)
	s.Require().NoError(err, "with no session, the window gates no login")
	tracker.restartEnded(windowSeq)
}

func (s *LoginStateSuite) TestAMigrationWithAWrongOldPasswordClosesTheRestartWindow() {
	keyUID := s.loggedOutProfile()
	demigrateProfileForTest(s.T(), s.backend, keyUID, testPassword)
	s.Require().NoError(s.backend.LoginAccount(0, &requests.Login{KeyUID: keyUID, Password: testPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)

	s.Require().Error(s.backend.ChangeDatabasePassword(keyUID, "wrong-password", rekeyedPassword, false))
	s.Require().NoError(s.backend.Logout())
	s.backend.UpdateRootDataDir(s.rootDir)

	s.Require().False(s.backend.LoginState().EndingLoggedOut)
	seq := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)
}
