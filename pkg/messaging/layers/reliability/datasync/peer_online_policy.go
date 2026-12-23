package datasync

import (
	"math"
	"time"

	mvdsnode "github.com/status-im/mvds/node"
	"github.com/status-im/mvds/state"
)

// Give data and ACKs time to cross both receiver processing windows before a
// reconnect notification can bring a retry forward. Normal due retries keep
// their existing deadlines.
const peerOnlineACKGrace = 5 * time.Second

type peerOnlinePersistence struct {
	mvdsnode.Persistence
	epochDuration time.Duration
	currentEpoch  func() (int64, bool)
}

type peerOnlineSyncState struct {
	state.SyncState
	epochDuration time.Duration
	currentEpoch  func() (int64, bool)
}

// WithPeerOnlineResetPolicy protects pending sends independently of diagnostics.
// The epoch source becomes available after MVDS node construction, before Start.
func WithPeerOnlineResetPolicy(persistence mvdsnode.Persistence, epochDuration time.Duration, currentEpoch func() (int64, bool)) mvdsnode.Persistence {
	return &peerOnlinePersistence{Persistence: persistence, epochDuration: epochDuration, currentEpoch: currentEpoch}
}

func ackGraceCycles(epochDuration time.Duration) int64 {
	return int64((peerOnlineACKGrace-1)/epochDuration) + 1
}

// BringFirstRetriesForward schedules the first retry of every message sent
// exactly once for right after the ACK grace. Used on reconnect: a message whose
// only send went out as the connection dropped would otherwise wait for its
// full first backoff. Later retries and unsent messages keep their deadlines,
// and no deadline is ever postponed.
func BringFirstRetriesForward(store state.SyncState, epoch int64, epochDuration time.Duration) error {
	minimumEpoch := epoch + ackGraceCycles(epochDuration)
	return store.Map(math.MaxInt64, func(s state.State) state.State {
		if s.SendCount == 1 && s.SendEpoch > minimumEpoch {
			s.SendEpoch = minimumEpoch
		}
		return s
	})
}

// HasEarlySends reports whether any message waits for its first send or its
// first retry.
func HasEarlySends(store state.SyncState) (bool, error) {
	states, err := store.All(math.MaxInt64)
	if err != nil {
		return false, err
	}
	for _, s := range states {
		if s.SendCount <= 1 {
			return true, nil
		}
	}
	return false, nil
}

// SendAttempts returns how often the most attempted of the given messages was sent.
func SendAttempts(store state.SyncState, ids map[state.MessageID]struct{}) (uint64, error) {
	states, err := store.All(math.MaxInt64)
	if err != nil {
		return 0, err
	}
	var attempts uint64
	for _, s := range states {
		if _, ok := ids[s.MessageID]; ok {
			attempts = max(attempts, s.SendCount)
		}
	}
	return attempts, nil
}

// RestartRetries makes the given messages due at epoch, as if they were never
// sent, and returns the ones that are still queued.
func RestartRetries(store state.SyncState, ids map[state.MessageID]struct{}, epoch int64) (map[state.MessageID]struct{}, error) {
	queued := make(map[state.MessageID]struct{})
	err := store.Map(math.MaxInt64, func(s state.State) state.State {
		if _, ok := ids[s.MessageID]; ok {
			queued[s.MessageID] = struct{}{}
			s.SendCount = 0
			s.SendEpoch = min(s.SendEpoch, epoch)
		}
		return s
	})
	return queued, err
}

func (p *peerOnlinePersistence) StateStore() state.SyncState {
	return &peerOnlineSyncState{SyncState: p.Persistence.StateStore(), epochDuration: p.epochDuration, currentEpoch: p.currentEpoch}
}

func (s *peerOnlineSyncState) MapWithPeerId(peer state.PeerID, process func(state.State) state.State) error {
	// In the pinned MVDS version this operation is used only by resetPeerEpoch.
	return s.SyncState.MapWithPeerId(peer, func(previous state.State) state.State {
		// A presence update must not change a never-sent message's first deadline.
		if previous.SendCount == 0 {
			return previous
		}
		if s.epochDuration <= 0 || s.currentEpoch == nil {
			return previous
		}
		epoch, available := s.currentEpoch()
		if !available {
			return previous
		}
		next := process(previous)
		minimumEpoch := epoch + ackGraceCycles(s.epochDuration)
		if next.SendEpoch < minimumEpoch {
			next.SendEpoch = minimumEpoch
		}
		// Recovery can accelerate an old retry, but must never postpone an
		// existing deadline, including one already due within the grace window.
		if next.SendEpoch > previous.SendEpoch {
			next.SendEpoch = previous.SendEpoch
		}
		return next
	})
}
