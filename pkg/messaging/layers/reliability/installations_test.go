package reliability

import (
	"errors"
	"testing"
	"time"

	"github.com/golang/protobuf/proto"
	mvdsproto "github.com/status-im/mvds/protobuf"
	mvdsstate "github.com/status-im/mvds/state"
	"github.com/stretchr/testify/require"

	datasyncpeer "github.com/status-im/status-go/pkg/messaging/layers/reliability/datasync/peer"
)

func TestInstallationPayloadSeparatesLegacyAndScopedACKs(t *testing.T) {
	r := newTestReliability(t)
	require.NoError(t, r.Start(noopDispatch))
	t.Cleanup(r.Close)

	first, err := r.QueueInstallationMessage("sender", "first", []byte("sync"))
	require.NoError(t, err)
	second, err := r.QueueInstallationMessage("sender", "second", []byte("sync"))
	require.NoError(t, err)
	legacyID, err := r.QueueLegacySelfMessage([]byte("sync"))
	require.NoError(t, err)
	require.NotEqual(t, first, second)
	require.NotEqual(t, first, legacyID)

	encoded, err := proto.Marshal(&mvdsproto.Payload{Acks: [][]byte{first[:], second[:], legacyID[:]}})
	require.NoError(t, err)
	scoped, legacy, err := r.ProcessInstallationPayload("sender", "first", encoded, true)
	require.NoError(t, err)
	require.Equal(t, [][]byte{first[:]}, scoped.Acks)
	require.Equal(t, [][]byte{legacyID[:]}, legacy.Acks)

	scoped, _, err = r.ProcessInstallationPayload("sender", "second", encoded, false)
	require.NoError(t, err)
	require.Empty(t, scoped.Acks)
}

func TestReportInstallationOnlineResetsPendingRetry(t *testing.T) {
	r := newTestReliability(t)
	attempts := make(chan struct{}, 10)
	require.NoError(t, r.Start(noopDispatch, func(mvdsstate.PeerID, []byte, [][]byte) error {
		attempts <- struct{}{}
		return errors.New("no bundle yet")
	}))
	t.Cleanup(r.Close)

	_, err := r.QueueInstallationMessage("local", "remote", []byte("payload"))
	require.NoError(t, err)

	select {
	case <-attempts:
	case <-time.After(5 * time.Second):
		t.Fatal("message was never dispatched")
	}

	peer := InstallationPeerID(&r.identity.PublicKey, "remote")
	sendEpoch := func() int64 {
		var epoch int64 = -1
		require.NoError(t, r.mvdsPersistence.StateStore().MapWithPeerId(peer, func(s mvdsstate.State) mvdsstate.State {
			epoch = s.SendEpoch
			return s
		}))
		return epoch
	}

	// The failed attempt pushes the next retry far into the future
	require.Eventually(t, func() bool { return sendEpoch() > 0 }, time.Second, 10*time.Millisecond)
	backedOff := sendEpoch()

	// A bundle arriving from the installation must bring the retry forward
	r.ReportInstallationOnline("remote", false)
	require.Eventually(t, func() bool { return sendEpoch() < backedOff }, 2*time.Second, 10*time.Millisecond)
}

func TestReportInstallationOnlineLegacyPeer(t *testing.T) {
	r := newTestReliability(t)
	legacy := datasyncpeer.PublicKeyToPeerID(r.identity.PublicKey)
	drain := func() (peers []mvdsstate.PeerID) {
		for {
			select {
			case e := <-r.mvdsStatusChangeEvent:
				peers = append(peers, e.PeerID)
			default:
				return peers
			}
		}
	}

	r.ReportInstallationOnline("remote", false)
	require.Equal(t, []mvdsstate.PeerID{InstallationPeerID(&r.identity.PublicKey, "remote")}, drain())

	r.ReportInstallationOnline("remote", true)
	require.Equal(t, []mvdsstate.PeerID{legacy}, drain())

	r.ReportInstallationOnline("remote", true)
	require.Empty(t, drain())

	// Another target can supply the last missing bundle during the first
	// target's lease, so it must also wake the shared queue.
	r.ReportInstallationOnline("another", true)
	require.Equal(t, []mvdsstate.PeerID{InstallationPeerID(&r.identity.PublicKey, "another"), legacy}, drain())
	r.ReportInstallationOnline("another", true)
	require.Empty(t, drain())
}

func TestReportInstallationOnlineDeduplicatesRepeatedMessages(t *testing.T) {
	r := newTestReliability(t)
	peer := InstallationPeerID(&r.identity.PublicKey, "remote")

	r.ReportInstallationOnline("remote", false)
	r.ReportInstallationOnline("remote", false)

	select {
	case event := <-r.mvdsStatusChangeEvent:
		require.Equal(t, peer, event.PeerID)
	default:
		t.Fatal("first notification was not queued")
	}
	select {
	case <-r.mvdsStatusChangeEvent:
		t.Fatal("duplicate notification was queued")
	default:
	}
}
