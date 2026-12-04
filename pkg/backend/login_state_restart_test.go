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
