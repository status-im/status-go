package backend

import (
	"github.com/status-im/status-go/internal/protocol/requests"
)

// logOutAtDBsOpening logs out the first login that opens its databases, then the client
// re-initializes like after its logout (InitializeApplication). It returns whether the
// logout ran.
func (s *LoginStateSuite) logOutAtDBsOpening() *bool {
	loggedOut := false
	dbsOpeningHook = func() {
		if loggedOut {
			return
		}
		loggedOut = true
		s.Require().NoError(s.backend.Logout())
		s.backend.UpdateRootDataDir(s.rootDir)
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
	loggedOut := s.logOutAtDBsOpening()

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

func (s *LoginStateSuite) TestAnAccountCreationLoggedOutWhileOpeningItsDatabasesClosesThem() {
	seq := s.acceptLogin()
	loggedOut := s.logOutAtDBsOpening()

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
	s.Require().Equal(LoginStateNone, s.backend.LoginState().State)

	s.createAccountAndLogin()
	s.Require().Equal(LoginStateLoggedIn, s.backend.LoginState().State, "the next login works")
}
