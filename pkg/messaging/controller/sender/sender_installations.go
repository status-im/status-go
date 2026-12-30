package sender

import (
	"crypto/ecdsa"

	"github.com/golang/protobuf/proto"
	"github.com/status-im/mvds/state"
	"go.uber.org/zap"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/pkg/messaging/common"
	"github.com/status-im/status-go/pkg/messaging/layers/encryption"
	"github.com/status-im/status-go/pkg/messaging/layers/encryption/multidevice"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability"
	"github.com/status-im/status-go/pkg/messaging/layers/reliability/datasync"
	"github.com/status-im/status-go/pkg/messaging/types"
)

func (s *Sender) scheduleInstallationSend(params types.SendPrivateParams, messageID []byte) error {
	s.installationSendMu.Lock()
	defer s.installationSendMu.Unlock()

	devices := s.stack.Encryption.GetMultiDevice()
	installations, err := devices.GetOurInstallations(&s.identity.PublicKey)
	if err != nil {
		return err
	}
	local := devices.InstallationID()
	useLegacy := false
	for _, installation := range installations {
		if installation.ID == local || !installation.Enabled {
			continue
		}
		if installation.Version < encryption.InstallationMVDSVersion {
			useLegacy = true
			continue
		}
		id, err := s.stack.Reliability.QueueInstallationMessage(local, installation.ID, params.Payload)
		if err != nil {
			return err
		}
		if params.TrackSelfDelivery {
			peer := reliability.InstallationPeerID(&s.identity.PublicKey, installation.ID)
			err = s.confirmations.InsertPendingConfirmation(&common.MessageConfirmation{
				MessageID: messageID, DataSyncID: id[:], PublicKey: peer[:],
			})
			if err != nil {
				return err
			}
		}
	}

	if useLegacy {
		id, err := s.stack.Reliability.QueueLegacySelfMessage(params.Payload)
		if err != nil {
			return err
		}
		if params.TrackSelfDelivery {
			return s.confirmations.InsertPendingConfirmation(&common.MessageConfirmation{
				MessageID: messageID, DataSyncID: id[:], PublicKey: crypto.CompressPubkey(params.Recipient),
			})
		}
	}
	return nil
}

// Keep the profile-wide route for recipients whose bundles are unknown or who
// still have installations that use the legacy MVDS wire behavior.
func (s *Sender) scheduleRemoteInstallationSends(params types.SendPrivateParams, messageID []byte) (useLegacy bool, err error) {
	s.installationSendMu.Lock()
	defer s.installationSendMu.Unlock()

	devices := s.stack.Encryption.GetMultiDevice()
	installations, err := devices.GetInstallations(params.Recipient)
	if err != nil {
		return false, err
	}
	var queued bool
	for _, installation := range installations {
		if !installation.Enabled {
			continue
		}
		if installation.Version < encryption.RemoteInstallationMVDSVersion {
			useLegacy = true
			continue
		}
		id, err := s.stack.Reliability.QueueRemoteInstallationMessage(params.Recipient, devices.InstallationID(), installation.ID, params.Payload)
		if err != nil {
			return false, err
		}
		peer := reliability.RemoteInstallationPeerID(params.Recipient, installation.ID)
		err = s.confirmations.InsertPendingConfirmation(&common.MessageConfirmation{
			MessageID: messageID, DataSyncID: id[:], PublicKey: peer[:],
		})
		if err != nil {
			return false, err
		}
		queued = true
	}
	return useLegacy || !queued, nil
}

func (s *Sender) SendInstallationReliability(peer state.PeerID, payload []byte, messages [][]byte) (err error) {
	defer func() {
		if err != nil {
			s.publishFailedMessages(messages)
		}
	}()
	s.installationSendMu.Lock()
	defer s.installationSendMu.Unlock()

	profile, err := reliability.RemoteInstallationProfile(peer)
	if err != nil {
		return err
	}
	if profile != nil {
		return s.sendRemoteInstallationReliability(profile, peer, payload, messages)
	}

	devices := s.stack.Encryption.GetMultiDevice()
	local := devices.InstallationID()
	installations, err := devices.GetOurInstallations(&s.identity.PublicKey)
	if err != nil {
		return err
	}
	for _, installation := range installations {
		if installation.ID == local ||
			installation.Version < encryption.InstallationMVDSVersion ||
			reliability.InstallationPeerID(&s.identity.PublicKey, installation.ID) != peer {
			continue
		}
		if !installation.Enabled {
			// Legacy pairing can be one-way. Reply to a known installation's
			// inbound data, while only enabled devices receive outbound data.
			packet, err := datasync.DecodePayload(payload)
			if err != nil || len(packet.Acks) == 0 {
				return err
			}
			packet.Messages = nil
			packet.Offers = nil
			packet.Requests = nil
			payload, err = proto.Marshal(&packet)
			if err != nil {
				return err
			}
			messages = nil
		}
		spec, err := s.stack.Encryption.BuildInstallationMessage(s.identity, []*multidevice.Installation{installation}, payload)
		if err != nil {
			return err
		}
		// The target may have missed the negotiation that installed our
		// shared topic. Use the profile's partitioned topic with per-device encryption.
		spec.AgreedSecret = false
		return s.sendReliableEnvelope(&s.identity.PublicKey, spec, messages)
	}
	return nil
}

func (s *Sender) sendRemoteInstallationReliability(profile *ecdsa.PublicKey, peer state.PeerID, payload []byte, messages [][]byte) error {
	installations, err := s.stack.Encryption.GetMultiDevice().GetInstallations(profile)
	if err != nil {
		return err
	}
	for _, installation := range installations {
		if !installation.Enabled || reliability.RemoteInstallationPeerID(profile, installation.ID) != peer {
			continue
		}
		spec, err := s.stack.Encryption.BuildMessageForInstallations(s.identity, profile, []*multidevice.Installation{installation}, payload)
		if err != nil {
			return err
		}
		// Use the profile's partitioned topic even when this device has yet to
		// negotiate or subscribe to the shared topic.
		spec.AgreedSecret = false
		return s.sendReliableEnvelope(profile, spec, messages)
	}
	s.logger.Debug("remote installation no longer available for MVDS delivery", zap.String("recipient", crypto.PubkeyToHex(profile)))
	return nil
}

func (s *Sender) sendLegacySelfMessages(payload []byte, messages [][]byte) error {
	devices := s.stack.Encryption.GetMultiDevice()
	installations, err := devices.GetOurInstallations(&s.identity.PublicKey)
	if err != nil {
		return err
	}
	local := devices.InstallationID()
	var enabled, legacy []*multidevice.Installation
	for _, installation := range installations {
		if !installation.Enabled || installation.ID == local {
			continue
		}
		enabled = append(enabled, installation)
		if installation.Version < encryption.InstallationMVDSVersion {
			legacy = append(legacy, installation)
		}
	}

	// If all targets have upgraded, finish delivering entries already in the
	// legacy queue using their original wire format and ID.
	targets := legacy
	if len(targets) == 0 {
		targets = enabled
	}
	if len(targets) == 0 {
		return nil
	}
	spec, err := s.stack.Encryption.BuildInstallationMessage(s.identity, targets, payload)
	if err != nil {
		return err
	}
	spec.AgreedSecret = false
	return s.sendReliableEnvelope(&s.identity.PublicKey, spec, messages)
}

func (s *Sender) DropInstallationMessages(installation string) {
	s.installationSendMu.Lock()
	defer s.installationSendMu.Unlock()
	s.stack.Reliability.DropInstallationMessages(installation)
}
