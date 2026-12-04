package backend

import (
	"errors"
	"sync"

	"go.uber.org/zap"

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
	// EndingLoggedOut is set, with state none, while a login logged out as it ran still
	// tears down. Login requests are refused with ErrLoginInProgress until then.
	// node.stopped follows the teardown only if its node ran.
	EndingLoggedOut bool `json:"endingLoggedOut,omitempty"`
}

type loginStateTracker struct {
	mu    sync.Mutex
	state LoginStateKind
	seq   uint64
	// account is a copy of the logged-in account, so reading the state needs neither the
	// backend's account nor its lock.
	account *multiaccounts.Account
	// orphanSeq is the seq of a login logged out while it ran, until its teardown ends.
	// No other login begins meanwhile: the orphan still opens and closes the backend's
	// databases, node and profile secret.
	orphanSeq uint64
	// orphanNodeRan is set when the orphan's node was stopped on a failure path, which
	// sends no node.stopped: its teardown sends it.
	orphanNodeRan bool
	// pairingSeq is the seq of the last login a local pairing receiver started.
	pairingSeq uint64
	// restartSeq is the seq of the session whose node the re-encryption restarts, from
	// before its export until the restart ends. A session ended meanwhile becomes the
	// orphan.
	restartSeq uint64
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
	if t.orphanSeq != 0 {
		return 0, ErrLoginInProgress
	}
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
// accepted (a pairing receiver's), it joins the login in progress or begins a new one,
// refused while a logged out login tears down or the re-encryption restarts the node.
func (t *loginStateTracker) begin(acceptedSeq uint64, pairing bool) (uint64, error) {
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
	if t.orphanSeq != 0 || t.restartSeq != 0 {
		return 0, ErrLoginInProgress
	}
	t.seq++
	t.state = LoginStateInProgress
	if pairing {
		t.pairingSeq = t.seq
	}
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

// loggedInByPairingSince reports whether the session is logged in with a pairing
// receiver's login started after seqBefore.
func (t *loginStateTracker) loggedInByPairingSince(seqBefore uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.state == LoginStateLoggedIn && t.seq == t.pairingSeq && t.pairingSeq > seqBefore
}

// endSession ends session seq, if still logged in, after its node failed to restart.
func (t *loginStateTracker) endSession(seq uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == LoginStateLoggedIn && t.seq == seq {
		t.state = LoginStateNone
		t.account = nil
		if t.restartSeq == seq {
			t.orphanSeq = seq
		}
	}
}

// logOut sets the state to none. A login in progress, or a session whose node the
// re-encryption restarts, becomes the orphan: it runs until it fails or finishes, then
// tears down what it opened.
func (t *loginStateTracker) logOut() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == LoginStateInProgress || (t.state == LoginStateLoggedIn && t.restartSeq == t.seq) {
		t.orphanSeq = t.seq
	}
	t.state = LoginStateNone
	t.account = nil
}

// orphaned reports whether seq is the login logged out while it ran, with no login begun
// since.
func (t *loginStateTracker) orphaned(seq uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.orphanSeq != 0 && t.orphanSeq == seq && t.seq == seq
}

func (t *loginStateTracker) orphanEnded(seq uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.orphanSeq == seq {
		t.orphanSeq = 0
		t.orphanNodeRan = false
	}
}

// orphanNodeStopped records that the node of orphan seq ran and was stopped.
func (t *loginStateTracker) orphanNodeStopped(seq uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.orphanSeq == seq {
		t.orphanNodeRan = true
	}
}

// orphanNodeWasStopped reports whether the node of orphan seq ran and was stopped.
func (t *loginStateTracker) orphanNodeWasStopped(seq uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.orphanSeq == seq && t.orphanNodeRan
}

// restartWindowStarted marks the logged-in session's node restart before the
// re-encryption exports the databases, and returns the state and seq it read. From then
// on no login begins, and a logout orphans the session until restartEnded. Two
// re-encryptions of one session share its seq, so the first restart's end also ends the
// second's window; the client never runs them concurrently.
func (t *loginStateTracker) restartWindowStarted() (LoginStateKind, uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state == LoginStateLoggedIn {
		t.restartSeq = t.seq
	}
	return t.stateLocked(), t.seq
}

// restartStarted marks the re-encryption restart of session seq, read as state before
// the re-encryption. It returns false, marking nothing, when that session wasn't logged
// in or changed since.
func (t *loginStateTracker) restartStarted(state LoginStateKind, seq uint64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if state != LoginStateLoggedIn || t.stateLocked() != state || t.seq != seq {
		return false
	}
	t.restartSeq = seq
	return true
}

// restartEnded ends the restart of session seq, and the orphan mark a logout or a
// restart failure set meanwhile.
func (t *loginStateTracker) restartEnded(seq uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.restartSeq == seq {
		t.restartSeq = 0
	}
	if t.orphanSeq == seq {
		t.orphanSeq = 0
		t.orphanNodeRan = false
	}
}

func (t *loginStateTracker) view() LoginState {
	t.mu.Lock()
	defer t.mu.Unlock()
	state := LoginState{State: t.stateLocked(), Seq: t.seq}
	switch state.State {
	case LoginStateLoggedIn:
		state.Account = copyAccount(t.account)
	case LoginStateNone:
		state.EndingLoggedOut = t.orphanSeq != 0
	}
	return state
}

func (t *loginStateTracker) refusesPairingReceive() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.orphanSeq != 0 || t.state == LoginStateInProgress
}

// AcceptLoginRequest marks a login in progress with the next seq and returns it. Login
// API entry points call it before the login runs asynchronously. It rejects the request,
// changing nothing, while a login is in progress or a session is logged in.
func (b *StatusBackend) AcceptLoginRequest() (uint64, error) {
	return b.loginState.accept()
}

// CheckLoginRequest returns ErrLoginCancelled when the request accepted as seq was
// logged out since, so an entry point can stop before any work of the login. Such a
// login opened nothing, so it has nothing to tear down.
func (b *StatusBackend) CheckLoginRequest(seq uint64) error {
	if _, err := b.loginState.begin(seq, false); err != nil {
		b.loginState.orphanEnded(seq)
		return err
	}
	return nil
}

// loginStarted begins the login of the request accepted as acceptedSeq, or, with 0, a
// login never accepted. A request logged out since may have opened its databases ahead
// of the login: they are torn down, after failing, when set, ran.
func (b *StatusBackend) loginStarted(acceptedSeq uint64, failing func(error) error) (uint64, error) {
	seq, err := b.loginState.begin(acceptedSeq, b.LocalPairingStateManager.IsPairing())
	if err != nil && failing != nil {
		err = failing(err)
	}
	if errors.Is(err, ErrLoginCancelled) {
		b.endLoggedOutLogin(acceptedSeq, nil)
	}
	return seq, err
}

// loginFinished sets the outcome of login seq. It returns false, changing nothing, when
// seq is no longer the login in progress. A login logged out while it ran runs discard,
// when set, then tears down what it opened.
func (b *StatusBackend) loginFinished(seq uint64, err error, discard func(error) error) bool {
	var finished bool
	if err != nil {
		finished = b.loginState.finish(seq, LoginStateNone, nil)
	} else {
		finished = b.loginState.finish(seq, LoginStateLoggedIn, b.sessionAccount())
	}
	if !finished {
		b.endLoggedOutLogin(seq, discard)
	}
	return finished
}

// pairingLoginFinished sets the outcome of a login run during local pairing, which
// sends no node.login.
func (b *StatusBackend) pairingLoginFinished(seq uint64, err error, discard func(error) error) {
	if b.loginFinished(seq, err, discard) && err == nil {
		b.startTokenManager()
	}
}

// endLoggedOutLogin tears down login seq if it is the login logged out while it ran,
// then lets the next login begin.
func (b *StatusBackend) endLoggedOutLogin(seq uint64, discard func(error) error) {
	if !b.loginState.orphaned(seq) {
		return
	}
	nodeRan := b.loginState.orphanNodeWasStopped(seq)
	defer func() {
		b.loginState.orphanEnded(seq)
		b.sendTeardownNodeStopped(nodeRan)
	}()
	b.logger.Warn("login ended after it was logged out, tearing down its session", zap.Uint64("seq", seq))
	if discard != nil {
		// Stopped here, so the discard sends no node.stopped while the gate is up.
		if b.stopLoggedOutNode() {
			nodeRan = true
		}
		_ = discard(ErrLoginCancelled)
	}
	if b.tearDownLoggedOutSession() {
		nodeRan = true
	}
}

// stopLoggedOutNode stops the node of a login logged out while it ran, sending no
// node.stopped, and reports whether it ran.
func (b *StatusBackend) stopLoggedOutNode() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	nodeRan, err := b.stopRunningNode()
	if err != nil {
		b.logger.Error("failed to stop a logged out login's node", zap.Error(err))
	}
	return nodeRan
}

// stopFailedLoginNode stops the node of failed login seq. A login logged out while it
// ran sends no node.stopped here: its teardown does, once the next login can begin.
func (b *StatusBackend) stopFailedLoginNode(seq uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loginState.orphaned(seq) {
		_ = b.stopNode()
		return
	}
	nodeRan, err := b.stopRunningNode()
	if err != nil {
		b.logger.Error("failed to stop a logged out login's node", zap.Error(err))
	}
	if nodeRan {
		b.loginState.orphanNodeStopped(seq)
	}
}

// sendTeardownNodeStopped sends the node.stopped of a teardown whose node ran, unless
// pairing.
func (b *StatusBackend) sendTeardownNodeStopped(nodeRan bool) {
	if nodeRan && !b.LocalPairingStateManager.IsPairing() {
		signal.SendNodeStopped()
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
	return b.loginFailed(seq, err, nil)
}

// loginFailed is LoginFailed running discard, when set, in the teardown of a login
// logged out while it ran.
func (b *StatusBackend) loginFailed(seq uint64, err error, discard func(error) error) error {
	if b.loginFinished(seq, err, discard) {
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

// CheckPairingReceive returns ErrLoginInProgress while a login is in progress or a
// logged out login still tears down: a pairing receiver opens databases and applies
// sync data to the active account, which would be the other login's.
//
// It checks at the receive's start only: the receiver's own login begins after the
// transfer, so a login accepted meanwhile is joined by it, not refused. A receive while
// logged in takes over the session, and its failure cleanup stops that session's node,
// as on develop.
func (b *StatusBackend) CheckPairingReceive() error {
	if b.loginState.refusesPairingReceive() {
		return ErrLoginInProgress
	}
	return nil
}

// EndPairingLogin logs out the login a local pairing receiver started after seqBefore,
// the seq read before the receive, if there is one. Pairing logins send no node.login,
// so a session left logged in after a failed receive would be a login nobody sees
// finish, and every later login would be refused. Any other session is kept: the check
// and the logout both hold the backend lock, which every other logout takes.
func (b *StatusBackend) EndPairingLogin(seqBefore uint64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loginState.loggedInByPairingSince(seqBefore) {
		return nil
	}
	_, err := b.logoutLocked(false, false)
	return err
}
