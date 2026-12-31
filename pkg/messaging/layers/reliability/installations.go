package reliability

import (
	"bytes"
	"crypto/ecdsa"
	"database/sql"
	"errors"
	"time"

	mvdsnode "github.com/status-im/mvds/node"
	mvdsproto "github.com/status-im/mvds/protobuf"
	"github.com/status-im/mvds/state"
	"github.com/status-im/mvds/store"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability/datasync"
	datasyncpeer "github.com/status-im/status-go/pkg/messaging/layers/reliability/datasync/peer"
)

// Uncompressed public-key peer IDs start with 4. Installation IDs belong to a
// separate namespace in the same MVDS engine and SQLite stores.
const (
	installationPeerPrefix       = 1
	remoteInstallationPeerPrefix = 2
	compressedProfileKeySize     = 33
)

type InstallationDispatcher func(state.PeerID, []byte, [][]byte) error

func InstallationPeerID(profile *ecdsa.PublicKey, installation string) state.PeerID {
	var peer state.PeerID
	peer[0] = installationPeerPrefix
	copy(peer[1:], crypto.Keccak256(crypto.CompressPubkey(profile), []byte(installation)))
	return peer
}

// Remote installation peers carry the profile key so queued deliveries and
// ACKs can be dispatched after a restart without a separate routing table.
func RemoteInstallationPeerID(profile *ecdsa.PublicKey, installation string) state.PeerID {
	var peer state.PeerID
	peer[0] = remoteInstallationPeerPrefix
	copy(peer[1:], crypto.CompressPubkey(profile))
	copy(peer[1+compressedProfileKeySize:], crypto.Keccak256([]byte(installation)))
	return peer
}

func RemoteInstallationProfile(peer state.PeerID) (*ecdsa.PublicKey, error) {
	if peer[0] != remoteInstallationPeerPrefix {
		return nil, nil
	}
	return crypto.DecompressPubkey(peer[1 : 1+compressedProfileKeySize])
}

func remoteInstallationGroup(first, second state.PeerID) state.GroupID {
	if bytes.Compare(first[:], second[:]) > 0 {
		first, second = second, first
	}
	return datasync.ToGroupID(crypto.Keccak256([]byte("status-remote-installation-mvds"), first[:], second[:]))
}

func installationGroup(profile *ecdsa.PublicKey, first, second string) state.GroupID {
	if first > second {
		first, second = second, first
	}
	key := crypto.CompressPubkey(profile)
	firstPeer := InstallationPeerID(profile, first)
	secondPeer := InstallationPeerID(profile, second)
	return datasync.ToGroupID(crypto.Keccak256([]byte("status-installation-mvds"), key, firstPeer[:], secondPeer[:]))
}

func (r *Reliability) QueueInstallationMessage(local, remote string, message []byte) (state.MessageID, error) {
	group := installationGroup(&r.identity.PublicKey, local, remote)
	return r.queuePersistentMessage(group, InstallationPeerID(&r.identity.PublicKey, remote), message)
}

func (r *Reliability) QueueRemoteInstallationMessage(profile *ecdsa.PublicKey, local, remote string, message []byte) (state.MessageID, error) {
	localPeer := RemoteInstallationPeerID(&r.identity.PublicKey, local)
	remotePeer := RemoteInstallationPeerID(profile, remote)
	return r.queuePersistentMessage(remoteInstallationGroup(localPeer, remotePeer), remotePeer, message)
}

func (r *Reliability) QueueLegacySelfMessage(message []byte) (state.MessageID, error) {
	key := &r.identity.PublicKey
	return r.queuePersistentMessage(datasync.ToOneToOneGroupID(key, key), datasyncpeer.PublicKeyToPeerID(*key), message)
}

func (r *Reliability) queuePersistentMessage(group state.GroupID, peer state.PeerID, message []byte) (state.MessageID, error) {
	ds := r.datasync.Load()
	if ds == nil {
		// The persistent queue is available while the outbound loop is offline.
		var err error
		ds, err = r.newDataSync(datasync.DatasyncTicker)
		if err != nil {
			return state.MessageID{}, err
		}
		defer ds.Stop()
	}
	return queueMessage(ds, group, peer, message)
}

// ProcessInstallationPayload routes standard MVDS data and ACKs independently.
// A direct encryption session identifies the installation, while the group
// distinguishes a delivery queued by installation from a profile-wide send.
func (r *Reliability) ProcessInstallationPayload(local, remote string, encoded []byte, enabled bool) (scoped, legacy *mvdsproto.Payload, err error) {
	key := &r.identity.PublicKey
	group := installationGroup(key, local, remote)
	return r.processInstallationPayload(key, group, InstallationPeerID(key, remote), encoded, enabled)
}

func (r *Reliability) ProcessRemoteInstallationPayload(profile *ecdsa.PublicKey, local, remote string, encoded []byte) (scoped, legacy *mvdsproto.Payload, err error) {
	localPeer := RemoteInstallationPeerID(&r.identity.PublicKey, local)
	remotePeer := RemoteInstallationPeerID(profile, remote)
	return r.processInstallationPayload(profile, remoteInstallationGroup(localPeer, remotePeer), remotePeer, encoded, true)
}

func (r *Reliability) processInstallationPayload(profile *ecdsa.PublicKey, scopedGroup state.GroupID, scopedPeer state.PeerID, encoded []byte, enabled bool) (scoped, legacy *mvdsproto.Payload, err error) {
	ds := r.datasync.Load()
	if ds == nil {
		return nil, nil, errNotStarted
	}
	payload, err := datasync.DecodePayload(encoded)
	if err != nil {
		return nil, nil, err
	}
	if !payload.IsValid() {
		return nil, nil, errors.New("invalid MVDS payload")
	}

	legacyPeer := datasyncpeer.PublicKeyToPeerID(*profile)
	legacyGroup := datasync.ToOneToOneGroupID(&r.identity.PublicKey, profile)
	scoped = &mvdsproto.Payload{}
	legacy = &mvdsproto.Payload{
		Offers: payload.Offers, Requests: payload.Requests, GroupOffers: payload.GroupOffers,
	}
	for _, message := range payload.Messages {
		if message == nil {
			continue
		}
		switch {
		case bytes.Equal(message.GroupId, scopedGroup[:]):
			scoped.Messages = append(scoped.Messages, message)
		case bytes.Equal(message.GroupId, legacyGroup[:]):
			legacy.Messages = append(legacy.Messages, message)
		}
	}

	// An ACK carries only an MVDS message ID. Look up its group so an
	// upgraded installation can still ACK pending profile-wide deliveries.
	messages := r.mvdsPersistence.MessageStore()
	for _, ack := range payload.Acks {
		var id state.MessageID
		if len(ack) != len(id) {
			continue
		}
		copy(id[:], ack)
		message, err := messages.Get(id)
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, store.ErrMessageNotFound) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		switch {
		case enabled && bytes.Equal(message.GroupId, scopedGroup[:]):
			scoped.Acks = append(scoped.Acks, ack)
		case bytes.Equal(message.GroupId, legacyGroup[:]):
			legacy.Acks = append(legacy.Acks, ack)
		}
	}

	if scoped.IsValid() {
		err := ensurePeerInGroup(ds, scopedGroup, scopedPeer)
		if err != nil {
			return nil, nil, err
		}
		if _, err = ds.ProcessPayload(scopedPeer, scoped); err != nil {
			return nil, nil, err
		}
		r.peerActivity.record(scopedPeer, time.Now())
	}
	if legacy.IsValid() {
		if _, err = ds.ProcessPayload(legacyPeer, legacy); err != nil {
			return nil, nil, err
		}
		r.peerActivity.record(legacyPeer, time.Now())
	}
	return scoped, legacy, nil
}

// ReportInstallationOnline brings forward pending retries for one of our own
// installations, e.g. when its prekey bundle arrives after sends failed for lack of it.
// The profile-wide peer holds the legacy self-sends, so it is only reset when
// the installation is a target of that route; otherwise retries toward other
// (possibly offline) legacy devices would be spent for nothing.
func (r *Reliability) ReportInstallationOnline(installation string, includeLegacyPeer bool) {
	now := time.Now()
	eventTime := uint64(now.Unix())
	scopedPeer := InstallationPeerID(&r.identity.PublicKey, installation)
	report := func(activity *peerActivity, target, peer state.PeerID) {
		reason := activity.reportOnline(target, now, func() bool {
			select {
			case r.mvdsStatusChangeEvent <- mvdsnode.PeerStatusChangeEvent{
				PeerID: peer, Status: mvdsnode.OnlineStatus, EventTime: eventTime,
			}:
				return true
			default:
				return false
			}
		})
		if reason == "queue_full" {
			r.logger.Debug("mvdsStatusChangeEvent channel is full")
		}
	}

	report(&r.peerActivity, scopedPeer, scopedPeer)
	if includeLegacyPeer {
		// Each target can independently make the shared legacy queue sendable.
		legacyPeer := datasyncpeer.PublicKeyToPeerID(r.identity.PublicKey)
		report(&r.legacyTargetActivity, scopedPeer, legacyPeer)
	}
}

// DropInstallationMessages removes pending retries when a device is disabled
// or deleted. Dispatch also checks that the installation remains enabled.
func (r *Reliability) DropInstallationMessages(installation string) {
	peer := InstallationPeerID(&r.identity.PublicKey, installation)
	store := r.mvdsPersistence.StateStore()
	for {
		var pending []state.MessageID
		err := store.MapWithPeerId(peer, func(item state.State) state.State {
			pending = append(pending, item.MessageID)
			return item
		})
		if err != nil {
			r.logger.Warn("failed to list installation retries", zap.Error(err))
			return
		}
		if len(pending) == 0 {
			return
		}
		for _, id := range pending {
			if err := store.Remove(id, peer); err != nil && !errors.Is(err, state.ErrStateNotFound) {
				r.logger.Warn("failed to remove installation retry", zap.Error(err))
				return
			}
		}
	}
}
