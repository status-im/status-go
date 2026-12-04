package backend

import (
	"errors"
	"sync"

	"github.com/status-im/status-go/internal/db/multiaccounts"
	"github.com/status-im/status-go/internal/signal"
)

type LoginStateKind string

const (
	LoginStateNone       LoginStateKind = "none"
	LoginStateInProgress LoginStateKind = "inProgress"
	LoginStateLoggedIn   LoginStateKind = "loggedIn"
)

var (
	ErrLoginInProgress = errors.New("a login is already in progress")
	ErrAlreadyLoggedIn = errors.New("already logged in")
	ErrLoginCancelled  = errors.New("login cancelled")
)

// LoginState is in progress from an accepted login request until its node.login,
// whoever sent the request, so a client can wait for or adopt a login it didn't start.
// Seq numbers the logins of this status-go process and is stamped on each node.login.
// It restarts at 0 with the process: never persist it. Account is set only when logged in.
type LoginState struct {
	State   LoginStateKind         `json:"state"`
	Seq     uint64                 `json:"seq"`
	Account *multiaccounts.Account `json:"account,omitempty"`
}

type loginStateTracker struct {
	mu    sync.Mutex
	state LoginStateKind
	seq   uint64
	// account is a copy of the logged-in account, so reading the state needs neither the
	// backend's account nor its lock.
	account *multiaccounts.Account
}

func copyAccount(acc *multiaccounts.Account) *multiaccounts.Account {
	if acc == nil {
		return nil
	}
	c := *acc
	return &c
}

// stateLocked is the state, none before the first login.
func (t *loginStateTracker) stateLocked() LoginStateKind {
	if t.state == "" {
		return LoginStateNone
	}
	return t.state
}

func (t *loginStateTracker) accept() (uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch t.stateLocked() {
	case LoginStateInProgress:
		return 0, ErrLoginInProgress
	case LoginStateLoggedIn:
		return 0, ErrAlreadyLoggedIn
	}
	t.seq++
	t.state = LoginStateInProgress
	return t.seq, nil
}

// begin starts the login of the request accepted as acceptedSeq, or returns
// ErrLoginCancelled if that request was logged out since. With 0, for a login never
// accepted (a pairing receiver's), it joins the login in progress or begins a new one.
func (t *loginStateTracker) begin(acceptedSeq uint64) (uint64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if acceptedSeq != 0 {
		if t.seq != acceptedSeq || t.state != LoginStateInProgress {
			return 0, ErrLoginCancelled
		}
		return acceptedSeq, nil
	}
	if t.state == LoginStateInProgress {
		return t.seq, nil
	}
	t.seq++
	t.state = LoginStateInProgress
	return t.seq, nil
}

// finish sets the outcome of login seq. Only that login, while still in progress, can
// finish: otherwise it returns false and changes nothing.
func (t *loginStateTracker) finish(seq uint64, state LoginStateKind, acc *multiaccounts.Account) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.seq != seq || t.state != LoginStateInProgress {
		return false
	}
	t.state = state
	t.account = nil
	if state == LoginStateLoggedIn {
		t.account = copyAccount(acc)
	}
	return true
}

func (t *loginStateTracker) refreshAccount(acc *multiaccounts.Account) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == LoginStateLoggedIn && t.account != nil && acc != nil && t.account.KeyUID == acc.KeyUID {
		t.account = copyAccount(acc)
	}
}

func (t *loginStateTracker) logOut() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.state = LoginStateNone
	t.account = nil
}

func (t *loginStateTracker) view() LoginState {
	t.mu.Lock()
	defer t.mu.Unlock()
	state := LoginState{State: t.stateLocked(), Seq: t.seq}
	if state.State == LoginStateLoggedIn {
		state.Account = copyAccount(t.account)
	}
	return state
}

// AcceptLoginRequest marks a login in progress with the next seq and returns it. Login
// API entry points call it before the login runs asynchronously. It rejects the request,
// changing nothing, while a login is in progress or a session is logged in.
func (b *StatusBackend) AcceptLoginRequest() (uint64, error) {
	return b.loginState.accept()
}

// CheckLoginRequest returns ErrLoginCancelled when the request accepted as seq was
// logged out since, so an entry point can stop before any work of the login.
func (b *StatusBackend) CheckLoginRequest(seq uint64) error {
	_, err := b.loginState.begin(seq)
	return err
}

// loginStarted begins the login of the request accepted as acceptedSeq, or, with 0, a
// login never accepted.
func (b *StatusBackend) loginStarted(acceptedSeq uint64) (uint64, error) {
	return b.loginState.begin(acceptedSeq)
}

// loginFinished sets the outcome of login seq. It returns false, changing nothing, when
// seq is no longer the login in progress.
func (b *StatusBackend) loginFinished(seq uint64, err error) bool {
	if err != nil {
		return b.loginState.finish(seq, LoginStateNone, nil)
	}
	return b.loginState.finish(seq, LoginStateLoggedIn, b.sessionAccount())
}

// pairingLoginFinished sets the outcome of a login run during local pairing, which
// sends no node.login.
func (b *StatusBackend) pairingLoginFinished(seq uint64, err error) {
	if b.loginFinished(seq, err) && err == nil {
		b.statusNode.StartTokenManager()
	}
}

func (b *StatusBackend) sessionAccount() *multiaccounts.Account {
	b.mu.Lock()
	defer b.mu.Unlock()
	return copyAccount(b.account)
}

// LoginFailed sets login seq back to none and sends its node.login with err. A login
// that already finished, or was logged out, sends nothing. It returns err.
func (b *StatusBackend) LoginFailed(seq uint64, err error) error {
	if b.loginFinished(seq, err) {
		signal.SendLoggedIn(seq, nil, nil, nil, err)
	}
	return err
}

// LoginState never takes the backend lock, which a logout holds for its whole teardown.
// When logged in, the account is read from the multiaccounts database, which the
// messenger updates after login (name, images, color), or else is the copy taken at login.
func (b *StatusBackend) LoginState() LoginState {
	state := b.loginState.view()
	if state.Account == nil {
		return state
	}
	db := b.multiaccountsDBHandle.Load()
	if db == nil {
		return state
	}
	acc, err := db.GetAccount(state.Account.KeyUID)
	if err != nil || acc == nil || acc.KeyUID != state.Account.KeyUID {
		return state
	}
	state.Account = acc
	return state
}
