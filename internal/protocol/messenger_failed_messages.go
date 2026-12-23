package protocol

import (
	"context"
	"database/sql"
	"errors"

	"github.com/golang/protobuf/proto"
	"go.uber.org/zap"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/internal/protocol/common"
	"github.com/status-im/status-go/internal/protocol/protobuf"
)

// failedAfterAttempts is how many sends of a reliable message must fail before
// the user sees it as failed. The second one is about 75 s after the first.
const failedAfterAttempts = 2

// markFailedMessages handles failed sends. A reliable message counts as failed
// after failedAfterAttempts if it never left the device; its retries go on. A
// failed edit marks the message it edits. It returns the IDs to report as failed.
func (m *Messenger) markFailedMessages(ids [][]byte) [][]byte {
	m.messageStatusMu.Lock()
	defer m.messageStatusMu.Unlock()

	failed := make([][]byte, 0, len(ids))
	for _, id := range ids {
		messageID := cryptotypes.EncodeHex(id)
		logger := m.logger.With(zap.String("messageID", messageID))

		raw, err := m.persistence.RawMessageByID(messageID)
		if err != nil {
			failed = append(failed, id)
			continue
		}
		if raw.ResendType != common.ResendTypeDataSync {
			message, err := m.persistence.MessageByID(messageID)
			if err != nil || message.OutgoingStatus != common.OutgoingStatusDelivered {
				failed = append(failed, id)
			}
			continue
		}
		if raw.Sent {
			continue
		}
		if ok, err := m.sendFailed(messageID); err != nil {
			logger.Error("failed to count send attempts", zap.Error(err))
			continue
		} else if !ok {
			continue
		}

		if edit := editFromRawMessage(raw); edit != nil {
			messageID = edit.MessageId
			latest, err := m.latestEdit(raw.LocalChatID, messageID)
			if err != nil {
				logger.Error("failed to get the latest edit", zap.Error(err))
				continue
			}
			if latest != nil && latest.id != raw.ID {
				continue // a newer edit replaces this one
			}
		}
		marked, err := m.persistence.SetMessageExpired(messageID, raw.ID)
		if err != nil {
			logger.Error("failed to mark message as failed", zap.Error(err))
		} else if marked {
			failed = append(failed, cryptotypes.FromHex(messageID))
		}
	}
	return failed
}

// sendFailed reports whether an unsent reliable message counts as failed: after
// failedAfterAttempts, or when it isn't queued, so nothing retries it.
func (m *Messenger) sendFailed(id string) (bool, error) {
	attempts, queued, err := m.messaging.SendAttempts(cryptotypes.FromHex(id))
	return err == nil && (!queued || attempts >= failedAfterAttempts), err
}

// hasFailedEdit reports whether a message shows as failed because of its latest
// edit. Progress of the message itself must not hide that.
func (m *Messenger) hasFailedEdit(messageID string) bool {
	message, err := m.persistence.MessageByID(messageID)
	if err != nil || message.OutgoingStatus != common.OutgoingStatusExpired {
		return false
	}
	edit, err := m.latestEdit(message.LocalChatID, messageID)
	if err != nil || edit == nil || edit.sent {
		return false
	}
	failed, err := m.sendFailed(edit.id)
	return err == nil && failed
}

// setDeliveredUnlessEditFailed returns false if the message shows as failed
// because of its edit.
func (m *Messenger) setDeliveredUnlessEditFailed(messageID string) bool {
	m.messageStatusMu.Lock()
	defer m.messageStatusMu.Unlock()

	if m.hasFailedEdit(messageID) {
		return false
	}
	if err := m.UpdateMessageOutgoingStatus(messageID, common.OutgoingStatusDelivered); err != nil {
		m.logger.Debug("Can't set message status as delivered", zap.Error(err))
	}
	return true
}

// handleEditSent updates the message whose edit was sent or confirmed.
func (m *Messenger) handleEditSent(editID string) {
	edited, err := m.clearFailedEdit(editID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			m.logger.Error("failed to clear a failed edit", zap.Error(err))
		}
		return
	}
	if edited == nil {
		return
	}
	if edited.OutgoingStatus == common.OutgoingStatusDelivered {
		if handler := m.config.messengerSignalsHandler; handler != nil {
			handler.MessageDelivered(edited.LocalChatID, edited.ID)
		}
	} else if c := m.config.envelopeEventsConfig; c != nil && c.EnvelopeEventsHandler != nil {
		c.EnvelopeEventsHandler.EnvelopeSent([][]byte{cryptotypes.FromHex(edited.ID)})
	}
}

// clearFailedEdit restores the status of the edited message once its latest
// edit is sent. It returns that message and its status, or nil if nothing changed.
func (m *Messenger) clearFailedEdit(editID string) (*common.Message, error) {
	m.messageStatusMu.Lock()
	defer m.messageStatusMu.Unlock()

	raw, err := m.persistence.RawMessageByID(editID)
	if err != nil {
		return nil, err
	}
	edit := editFromRawMessage(raw)
	if edit == nil {
		return nil, nil
	}
	message, err := m.persistence.MessageByID(edit.MessageId)
	if err != nil {
		return nil, err
	}
	if message.OutgoingStatus != common.OutgoingStatusExpired && message.OutgoingStatus != common.OutgoingStatusSending {
		return nil, nil
	}
	original, err := m.persistence.RawMessageByID(edit.MessageId)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if original != nil && !original.Sent {
		return nil, nil // the message itself still has to be sent
	}
	latest, err := m.latestEdit(raw.LocalChatID, edit.MessageId)
	if err != nil {
		return nil, err
	}
	if latest != nil && !latest.sent && latest.id != editID {
		return nil, nil
	}

	confirmed, err := m.messaging.IsMessageConfirmed(cryptotypes.FromHex(edit.MessageId))
	if err != nil {
		return nil, err
	}
	message.OutgoingStatus = common.OutgoingStatusSent
	if confirmed {
		message.OutgoingStatus = common.OutgoingStatusDelivered
	}
	return message, m.persistence.UpdateMessageOutgoingStatus(message.ID, message.OutgoingStatus)
}

// ReSendChatMessage sends a failed message again. A reliable message or its
// failed edit is still queued, so that copy goes out now, with a new backoff.
func (m *Messenger) ReSendChatMessage(ctx context.Context, messageID string) error {
	message, err := m.persistence.MessageByID(messageID)
	if err != nil {
		return m.reSendRawMessage(ctx, messageID)
	}
	raw, err := m.persistence.RawMessageByID(messageID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if raw != nil && raw.ResendType != common.ResendTypeDataSync {
		return m.reSendRawMessage(ctx, messageID)
	}

	var ids []string
	if raw != nil && !raw.Sent {
		ids = append(ids, messageID)
	}
	edit, err := m.latestEdit(message.LocalChatID, messageID)
	if err != nil {
		return err
	}
	if edit != nil && !edit.sent {
		ids = append(ids, edit.id)
	}
	if len(ids) == 0 {
		return m.reSendRawMessage(ctx, messageID)
	}

	// Set before sending, so it can't overwrite the result.
	if err := m.UpdateMessageOutgoingStatus(messageID, common.OutgoingStatusSending); err != nil {
		return err
	}
	if err := m.retryNow(ctx, ids); err != nil {
		if _, statusErr := m.persistence.SetMessageExpired(messageID, ids[len(ids)-1]); statusErr != nil {
			m.logger.Error("failed to mark message as failed", zap.Error(statusErr))
		}
		return err
	}
	return nil
}

func (m *Messenger) retryNow(ctx context.Context, ids []string) error {
	for _, id := range ids {
		queued, err := m.messaging.RetryNow(cryptotypes.FromHex(id))
		if err != nil {
			return err
		}
		if !queued { // its retries ran out
			if err := m.reSendRawMessage(ctx, id); err != nil {
				return err
			}
		}
	}
	return nil
}

type ownEdit struct {
	id    string
	clock uint64
	sent  bool
}

// latestEdit returns the user's latest edit of a message, or nil.
func (m *Messenger) latestEdit(chatID, messageID string) (*ownEdit, error) {
	raws, err := m.persistence.RawMessagesByChat(chatID, protobuf.ApplicationMetadataMessage_EDIT_MESSAGE)
	if err != nil {
		return nil, err
	}
	var latest *ownEdit
	for _, raw := range raws {
		edit := &protobuf.EditMessage{}
		if proto.Unmarshal(raw.Payload, edit) != nil || edit.MessageId != messageID {
			continue
		}
		if latest == nil || edit.Clock > latest.clock {
			latest = &ownEdit{id: raw.ID, clock: edit.Clock, sent: raw.Sent}
		}
	}
	return latest, nil
}

func editFromRawMessage(raw *common.RawMessage) *protobuf.EditMessage {
	if raw.MessageType != protobuf.ApplicationMetadataMessage_EDIT_MESSAGE {
		return nil
	}
	edit := &protobuf.EditMessage{}
	if proto.Unmarshal(raw.Payload, edit) != nil || edit.MessageId == "" {
		return nil
	}
	return edit
}
