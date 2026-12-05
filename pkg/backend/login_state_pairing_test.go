package backend

import (
	"errors"

	"github.com/status-im/status-go/internal/protocol/requests"
)

func (s *LoginStateSuite) TestAFailedPairingReceiveLogsOutItsLogin() {
	keyUID := s.loggedOutProfile()
	acc, err := s.backend.multiaccountsDB.GetAccount(keyUID)
	s.Require().NoError(err)

	seqBefore := s.backend.LoginState().Seq
	s.Require().NoError(s.backend.LocalPairingStateManager.StartPairing("pairing-session"))
	s.Require().NoError(s.backend.StartNodeWithAccount(0, *acc, testPassword, nil, nil))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State)

	s.Require().NoError(s.backend.EndPairingLogin(seqBefore))
	s.backend.LocalPairingStateManager.StopPairing("pairing-session", errors.New("receive failed"))

	state := s.backend.LoginState()
	s.Require().Equal(LoginStateNone, state.State)
	s.Require().Equal(uint64(2), state.Seq)
	s.Require().Len(s.seenNodeLogins(), 1, "a pairing login sends no node.login")
	s.Require().NoError(s.backend.LoginAccount(s.acceptLogin(), &requests.Login{KeyUID: keyUID, Password: testPassword}))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State, "the next login works")
}

func (s *LoginStateSuite) TestAFailedPairingReceiveKeepsALoginItDidNotStart() {
	keyUID := s.createAccountAndLogin()
	seqBefore := s.backend.LoginState().Seq
	s.Require().NoError(s.backend.LocalPairingStateManager.StartPairing("pairing-session"))
	s.Require().NoError(s.backend.EndPairingLogin(seqBefore))
	s.backend.LocalPairingStateManager.StopPairing("pairing-session", errors.New("receive failed"))
	state := s.backend.LoginState()
	s.Require().Equal(LoginStateLoggedIn, state.State, "an earlier session is kept")
	s.Require().Equal(seqBefore, state.Seq)

	s.Require().NoError(s.backend.Logout())
	seqBefore = s.backend.LoginState().Seq
	s.Require().NoError(s.backend.LocalPairingStateManager.StartPairing("pairing-session"))
	seq := s.acceptLogin()
	s.Require().NoError(s.backend.LoginAccount(seq, &requests.Login{KeyUID: keyUID, Password: testPassword}))
	s.Require().NoError(s.backend.EndPairingLogin(seqBefore))
	s.backend.LocalPairingStateManager.StopPairing("pairing-session", errors.New("receive failed"))
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State, "the client's login during the pairing is kept")
}
