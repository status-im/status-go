package protocol

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/panics"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/protobuf"
	"github.com/status-im/status-go/internal/protocol/v1"
	messagingtypes "github.com/status-im/status-go/pkg/messaging/types"

	"github.com/golang/protobuf/proto"
	"github.com/pkg/errors"
	"go.uber.org/zap"
)

// watchExpiredMessages regularly checks for expired emojis and invoke their resending
func (m *Messenger) watchExpiredMessages() {
	m.logger.Debug("watching expired messages")
	m.shutdownWaitGroup.Add(1)
	go func() {
		defer panics.LogOnPanic()
		defer m.shutdownWaitGroup.Done()
		for {
			select {
			case <-time.After(time.Second):
				if m.isPaused() {
					continue
				}
				if m.Online() {
					err := m.resendExpiredMessages()
					if err != nil {
						m.logger.Debug("failed to resend expired message", zap.Error(err))
					}
				}
			case <-m.quit:
				return
			}
		}
	}()
}

func (m *Messenger) resendExpiredMessages() error {
	if !m.Online() {
		return errors.New("messenger is offline")
	}
	ids, err := m.persistence.ExpiredMessagesIDs(m.config.messageResendMaxCount)
	if err != nil {
		return errors.Wrapf(err, "Can't get expired reactions from db")
	}

	for _, id := range ids {
		message, shouldResend, err := m.processMessageID(id)
		if err != nil {
			m.logger.Error("Error processing message ID when trying resend raw message", zap.String("id", id), zap.Error(err))
		} else if shouldResend {
			m.logger.Debug("Resent raw message",
				zap.String("id", id),
				zap.Any("message type", message.MessageType),
				zap.Int("send count", message.SendCount),
			)
		}
	}
	return nil
}

func (m *Messenger) processMessageID(id string) (*common.RawMessage, bool, error) {
	rawMessage, err := m.persistence.RawMessageByID(id)
	if err != nil {
		return nil, false, errors.Wrap(err, "Can't get raw message by ID")
	}

	shouldResend := m.shouldResendMessage(rawMessage, m.getTimesource())
	if !shouldResend {
		return rawMessage, false, nil
	}

	switch rawMessage.ResendMethod {
	case common.ResendMethodSendCommunityMessage:
		err = m.handleSendCommunityMessage(rawMessage)
	case common.ResendMethodSendPrivate:
		err = m.handleSendPrivateMessage(rawMessage)
	case common.ResendMethodSendPairInstallation:
		var pairing protobuf.SyncPairInstallation
		if proto.Unmarshal(rawMessage.Payload, &pairing) != nil || pairing.GetTargetInstallationId() == "" {
			// Retire legacy advertisements and invalid payloads so they cannot keep retrying.
			return rawMessage, false, m.persistence.deleteRawMessage(id)
		}
		*rawMessage, err = m.dispatchPairInstallationMessage(context.Background(), *rawMessage)
	case common.ResendMethodDynamic:
		shouldResend, err = m.handleOtherResendMethods(rawMessage)
	default:
		err = errors.New("Unknown resend method")
	}
	return rawMessage, shouldResend, err
}

func (m *Messenger) handleSendCommunityMessage(rawMessage *common.RawMessage) error {
	_, err := m.sender.SendCommunity(context.TODO(), rawMessage)
	if err != nil {
		err = errors.Wrap(err, "Can't resend message with SendCommunityMessage")
	}
	m.upsertRawMessageToWatch(rawMessage)
	return err
}

func (m *Messenger) handleSendPrivateMessage(rawMessage *common.RawMessage) error {
	if len(rawMessage.Recipients) == 0 {
		m.logger.Error("No recipients to resend message", zap.String("id", rawMessage.ID))
		m.upsertRawMessageToWatch(rawMessage)
		return errors.New("No recipients to resend message with SendPrivate")
	}

	var err error
	for _, r := range rawMessage.Recipients {
		_, err = m.sender.SendPrivate(context.TODO(), r, rawMessage)
		if err != nil {
			err = errors.Wrap(err, fmt.Sprintf("Can't resend message with SendPrivate to %s", crypto.PubkeyToHex(r)))
		}
	}

	m.upsertRawMessageToWatch(rawMessage)
	return err
}

func (m *Messenger) handleOtherResendMethods(rawMessage *common.RawMessage) (bool, error) {
	chat, ok := m.allChats.Load(rawMessage.LocalChatID)
	if !ok {
		m.logger.Error("Can't find chat with id", zap.String("id", rawMessage.LocalChatID))
		return false, nil // Continue with next message if chat not found
	}

	if !(chat.Public() || chat.CommunityChat()) {
		return false, nil // Only resend for public or community chats
	}

	if ok {
		err := m.persistence.SaveRawMessage(rawMessage)
		if err != nil {
			m.logger.Error("Can't save raw message marked as expired", zap.Error(err))
			return true, err
		}
	}
	return true, m.reSendRawMessage(context.Background(), rawMessage.ID)
}

func (m *Messenger) shouldResendMessage(message *common.RawMessage, t common.TimeSource) bool {
	//exponential backoff depends on how many attempts to send message already made
	power := math.Pow(2, float64(message.SendCount-1))
	backoff := uint64(power) * uint64(m.config.messageResendMinDelay.Milliseconds())
	backoffElapsed := t.GetCurrentTime() > (message.LastSent + backoff)

	return backoffElapsed
}

// pull a message from the database and send it again
func (m *Messenger) reSendRawMessage(ctx context.Context, messageID string) error {
	message, err := m.persistence.RawMessageByID(messageID)
	if err != nil {
		return err
	}

	chat, ok := m.allChats.Load(message.LocalChatID)
	if !ok {
		return errors.New("chat not found")
	}

	_, err = m.dispatchMessage(ctx, common.RawMessage{
		LocalChatID: chat.ID,
		Payload:     message.Payload,
		PubsubTopic: message.PubsubTopic,
		MessageType: message.MessageType,
		Recipients:  message.Recipients,
		ResendType:  message.ResendType,
		SendCount:   message.SendCount,

		SkipGroupMessageWrap: message.SkipGroupMessageWrap,
	})
	return err
}

// UpsertRawMessageToWatch insert/update the rawMessage to the database, resend it if necessary.
// relate watch method: Messenger#watchExpiredMessages
func (m *Messenger) UpsertRawMessageToWatch(rawMessage *common.RawMessage) (*common.RawMessage, error) {
	rawMessage.SendCount++
	rawMessage.LastSent = m.getTimesource().GetCurrentTime()
	err := m.persistence.SaveRawMessage(rawMessage)
	if err != nil {
		return nil, err
	}
	return rawMessage, nil
}

// validateRawMessage checks if the rawMessage ID matches the calculated one
// otherwise, it means the message was modified and this shouldn't happen
func (s *Messenger) validateRawMessage(rawMessage *common.RawMessage) error {
	if len(rawMessage.ID) == 0 {
		return nil
	}

	wrappedMessage, err := protocol.WrapIntoAppLayerMessage(rawMessage.Payload, rawMessage.MessageType, rawMessage.Sender)
	if err != nil {
		return err
	}

	messageID := messagingtypes.MessageID(&rawMessage.Sender.PublicKey, wrappedMessage)

	return common.EnsureMessageIDIntegrity(messageID.String(), rawMessage)
}

// AddRawMessageToWatch check if RawMessage is correct and insert the rawMessage to the database
// relate watch method: Messenger#watchExpiredMessages
func (m *Messenger) AddRawMessageToWatch(rawMessage *common.RawMessage) (*common.RawMessage, error) {
	if err := m.validateRawMessage(rawMessage); err != nil {
		m.logger.Error("Can't add raw message to watch", zap.String("messageID", rawMessage.ID), zap.Error(err))
		return nil, err
	}
	return m.UpsertRawMessageToWatch(rawMessage)
}

func (m *Messenger) upsertRawMessageToWatch(rawMessage *common.RawMessage) {
	_, err := m.UpsertRawMessageToWatch(rawMessage)
	if err != nil {
		// this is unlikely to happen, but we should log it
		m.logger.Error("Can't upsert raw message after SendCommunityMessage", zap.Error(err), zap.String("id", rawMessage.ID))
	}
}

func (m *Messenger) RawMessagesIDsByType(t protobuf.ApplicationMetadataMessage_Type) ([]string, error) {
	return m.persistence.RawMessagesIDsByType(t)
}

func (m *Messenger) RawMessageByID(id string) (*common.RawMessage, error) {
	return m.persistence.RawMessageByID(id)
}

func (m *Messenger) UpdateRawMessageSent(id string, sent bool) error {
	return m.persistence.UpdateRawMessageSent(id, sent)
}

func (m *Messenger) UpdateRawMessageLastSent(id string, lastSent uint64) error {
	return m.persistence.UpdateRawMessageLastSent(id, lastSent)
}
