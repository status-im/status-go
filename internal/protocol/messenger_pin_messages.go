package protocol

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	gethcommon "github.com/ethereum/go-ethereum/common"

	"github.com/status-im/status-go/internal/crypto"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/contacts"
	"github.com/status-im/status-go/internal/protocol/protobuf"
)

// SendPinMessage sends the PinMessage to the corresponding chat
func (m *Messenger) SendPinMessage(ctx context.Context, message *common.PinMessage) (*MessengerResponse, error) {
	m.mutex.Lock()
	defer m.mutex.Unlock()
	return m.sendPinMessage(ctx, message)
}

func (m *Messenger) validatePinMessageTarget(chatID, messageID string) error {
	target, err := m.persistence.MessageByID(messageID)
	if errors.Is(err, common.ErrRecordNotFound) {
		return ErrPinMessageTargetNotFound
	}
	if err != nil {
		return err
	}
	if target.LocalChatID != chatID {
		return ErrPinMessageTargetChatMismatch
	}
	if target.GetThreadId() != "" {
		return ErrThreadMessagePinningUnsupported
	}
	return nil
}

func (m *Messenger) sendPinMessage(ctx context.Context, message *common.PinMessage) (*MessengerResponse, error) {
	var response MessengerResponse

	// A valid added chat is required.
	chat, ok := m.allChats.Load(message.ChatId)
	if !ok {
		return nil, errors.New("chat not found")
	}
	if err := m.validatePinMessageTarget(chat.ID, message.MessageId); err != nil {
		return nil, err
	}

	err := m.handleStandaloneChatIdentity(chat)
	if err != nil {
		return nil, err
	}

	err = extendPinMessageFromChat(message, chat, &m.identity.PublicKey, m.getTimesource())
	if err != nil {
		return nil, err
	}

	message.ID, err = generatePinMessageID(&m.identity.PublicKey, message, chat)
	if err != nil {
		return nil, err
	}

	encodedMessage, err := m.encodeChatEntity(chat, message)
	if err != nil {
		return nil, err
	}

	rawMessage := common.RawMessage{
		LocalChatID:          chat.ID,
		Payload:              encodedMessage,
		MessageType:          protobuf.ApplicationMetadataMessage_PIN_MESSAGE,
		SkipGroupMessageWrap: true,
		ResendType:           chat.DefaultResendType(),
	}
	_, err = m.dispatchMessage(ctx, rawMessage)
	if err != nil {
		return nil, err
	}

	err = m.persistence.SavePinMessages([]*common.PinMessage{message})
	if err != nil {
		return nil, err
	}

	if message.Pinned {
		id, err := generatePinMessageNotificationID(&m.identity.PublicKey, message, chat)
		if err != nil {
			return nil, err
		}
		chatMessage := &common.Message{
			ChatMessage: &protobuf.ChatMessage{
				Clock:       message.Clock,
				Timestamp:   m.getTimesource().GetCurrentTime(),
				ChatId:      chat.ID,
				MessageType: message.MessageType,
				ResponseTo:  message.MessageId,
				ContentType: protobuf.ChatMessage_SYSTEM_MESSAGE_PINNED_MESSAGE,
			},
			WhisperTimestamp: m.getTimesource().GetCurrentTime(),
			ID:               id,
			LocalChatID:      chat.ID,
			From:             m.myHexIdentity(),
		}

		msg := []*common.Message{chatMessage}
		err = m.persistence.SaveMessages(msg)
		if err != nil {
			return nil, err
		}

		msg, err = m.pullMessagesAndResponsesFromDB(msg)
		if err != nil {
			return nil, err
		}

		response.SetMessages(msg)
		err = m.prepareMessages(response.messages)
		if err != nil {
			return nil, err
		}
	}

	response.AddPinMessage(message)
	response.AddChat(chat)
	return &response, m.saveChat(chat)
}

const (
	pendingPinTTL         = 30 * 24 * time.Hour
	maxPendingPins        = 1000
	maxPendingPinsPerChat = 100
)

func (m *Messenger) handlePinMessage(pinner *contacts.Contact, whisperTimestamp uint64, response *MessengerResponse, message *protobuf.PinMessage, forceSeen bool) error {
	publicKey, err := pinner.PublicKey()
	if err != nil {
		return err
	}
	pin := &common.PinMessage{
		PinMessage:       message,
		WhisperTimestamp: whisperTimestamp,
		From:             pinner.ID,
		SigPubKey:        publicKey,
		Alias:            pinner.Alias,
	}
	chat, err := m.matchChatEntity(pin, protobuf.ApplicationMetadataMessage_PIN_MESSAGE)
	if err != nil {
		return err
	}
	if chat.DeletedAtClockValue >= pin.Clock {
		return nil
	}
	pin.LocalChatID = chat.ID

	switch err := m.validatePinMessageTarget(chat.ID, pin.MessageId); {
	case err == nil:
		return m.applyReceivedPin(chat, response, pin, forceSeen)
	case errors.Is(err, ErrThreadMessagePinningUnsupported), errors.Is(err, ErrPinMessageTargetChatMismatch):
		return nil
	case errors.Is(err, ErrPinMessageTargetNotFound):
		// The wire pin has no thread ID. Wait until its target can be checked.
		now := m.getTimesource().GetCurrentTime()
		return m.persistence.savePendingPin(pin, forceSeen, now, pendingPinExpiration(now))
	default:
		return err
	}
}

func pendingPinExpiration(now uint64) uint64 {
	ttl := uint64(pendingPinTTL.Milliseconds())
	if now <= ttl {
		return 0
	}
	return now - ttl
}

func (m *Messenger) saveReceivedMessages(response *MessengerResponse) error {
	if messages := response.Messages(); len(messages) > 0 {
		if err := m.SaveMessages(messages); err != nil {
			return err
		}
	}
	return m.resolvePendingPins(response)
}

func (m *Messenger) resolvePendingPins(response *MessengerResponse) error {
	pins, err := m.persistence.readyPendingPins(pendingPinExpiration(m.getTimesource().GetCurrentTime()))
	if err != nil {
		return err
	}
	for _, pending := range pins {
		pin := pending.pin
		if pending.invalidTarget {
			if err := m.persistence.deletePendingPin(pin); err != nil {
				return err
			}
			continue
		}
		chat, ok := m.allChats.Load(pin.LocalChatID)
		if !ok {
			continue
		}
		if chat.DeletedAtClockValue >= pin.Clock {
			if err := m.persistence.deletePendingPin(pin); err != nil {
				return err
			}
			continue
		}
		if err := m.applyReceivedPin(chat, response, pin, pending.forceSeen); err != nil {
			return err
		}
	}
	return nil
}

func (m *Messenger) applyReceivedPin(chat *Chat, response *MessengerResponse, pin *common.PinMessage, forceSeen bool) error {
	var err error
	pin.ID, err = generatePinMessageID(&m.identity.PublicKey, pin, chat)
	if err != nil {
		return err
	}

	var systemMessage *common.Message
	if pin.Pinned {
		id, err := generatePinMessageNotificationID(&m.identity.PublicKey, pin, chat)
		if err != nil {
			return err
		}
		systemMessage = &common.Message{
			ChatMessage: &protobuf.ChatMessage{
				Clock:       pin.Clock,
				Timestamp:   pin.WhisperTimestamp,
				ChatId:      chat.ID,
				MessageType: pin.MessageType,
				ResponseTo:  pin.MessageId,
				ContentType: protobuf.ChatMessage_SYSTEM_MESSAGE_PINNED_MESSAGE,
			},
			WhisperTimestamp: pin.WhisperTimestamp,
			ID:               id,
			LocalChatID:      chat.ID,
			From:             pin.From,
			Seen:             forceSeen,
		}
	}

	applied, err := m.persistence.saveReceivedPin(pin, systemMessage)
	if err != nil || !applied {
		return err
	}
	if chat.OneToOne() {
		if pin.From == m.myHexIdentity() {
			chat.Active = true
		} else {
			m.activateChatForContact(chat)
		}
	}

	if systemMessage != nil {
		response.AddMessage(systemMessage)
		chat.UnviewedMessagesCount++
	}
	if chat.LastClockValue < pin.Clock {
		chat.LastClockValue = pin.Clock
	}
	response.AddPinMessage(pin)
	response.AddChat(chat)
	m.allChats.Store(chat.ID, chat)
	return nil
}

func (m *Messenger) PinnedMessageByChatID(chatID, cursor string, limit int) ([]*common.PinnedMessage, string, error) {
	pinnedMsgs, cursor, err := m.persistence.PinnedMessageByChatID(chatID, cursor, limit)

	if err != nil {
		return nil, "", err
	}

	for idx := range pinnedMsgs {
		err = m.prepareMessage(pinnedMsgs[idx].Message, m.httpServer)
		if err != nil {
			return nil, "", err
		}
	}
	return pinnedMsgs, cursor, nil
}

func (m *Messenger) SavePinMessages(messages []*common.PinMessage) error {
	return m.persistence.SavePinMessages(messages)
}

func generatePinMessageID(pubKey *ecdsa.PublicKey, pm *common.PinMessage, chat *Chat) (string, error) {
	data, err := pinMessageBaseID(pubKey, pm, chat)
	if err != nil {
		return "", err
	}

	id := sha256.Sum256(data)
	idString := fmt.Sprintf("%x", id)

	return idString, nil
}

func pinMessageBaseID(pubKey *ecdsa.PublicKey, pm *common.PinMessage, chat *Chat) ([]byte, error) {
	data := gethcommon.FromHex(pm.MessageId)

	switch {
	case chat.ChatType == ChatTypeOneToOne:
		ourPubKey := crypto.FromECDSAPub(pubKey)
		tmpPubKey, err := chat.PublicKey()
		if err != nil {
			return nil, err
		}
		theirPubKey := crypto.FromECDSAPub(tmpPubKey)

		if bytes.Compare(ourPubKey, theirPubKey) < 0 {
			data = append(data, ourPubKey...)   // our key
			data = append(data, theirPubKey...) // their key
		} else {
			data = append(data, theirPubKey...) // their key
			data = append(data, ourPubKey...)   // our key
		}
	default:
		data = append(data, []byte(chat.ID)...)
	}

	return data, nil
}

func generatePinMessageNotificationID(pubKey *ecdsa.PublicKey, pm *common.PinMessage, chat *Chat) (string, error) {
	data, err := pinMessageBaseID(pubKey, pm, chat)
	if err != nil {
		return "", err
	}

	clockBytes := make([]byte, 8)
	binary.LittleEndian.PutUint64(clockBytes, pm.Clock)
	data = append(data, clockBytes...)

	id := sha256.Sum256(data)
	idString := fmt.Sprintf("%x", id)

	return idString, nil
}
