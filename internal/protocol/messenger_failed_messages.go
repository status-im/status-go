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
		attempts, err := m.messaging.SendAttempts(id)
		if err != nil {
			logger.Error("failed to count send attempts", zap.Error(err))
			continue
		}
		if attempts < failedAfterAttempts {
			continue
		}

		if edit := editFromRawMessage(raw); edit != nil {
			messageID = edit.MessageId
		}
		if err := m.persistence.SetMessageExpired(messageID); err != nil {
			logger.Error("failed to mark message as failed", zap.Error(err))
			continue
		}
		failed = append(failed, cryptotypes.FromHex(messageID))
	}
	return failed
}

// clearFailedEdit restores the status of the edited message once its latest
// edit is sent. It returns that message and its status, or nil if nothing changed.
func (m *Messenger) clearFailedEdit(editID string) (*common.Message, error) {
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
	_, pending, err := m.latestUnsentEdit(raw.LocalChatID, edit.MessageId)
	if err != nil {
		return nil, err
	}
	if pending != nil && pending.Clock > edit.Clock {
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
	editID, edit, err := m.latestUnsentEdit(message.LocalChatID, messageID)
	if err != nil {
		return err
	}
	if edit != nil {
		ids = append(ids, editID)
	}
	if len(ids) == 0 {
		return m.reSendRawMessage(ctx, messageID)
	}

	// Set before sending, so it can't overwrite the result.
	if err := m.UpdateMessageOutgoingStatus(messageID, common.OutgoingStatusSending); err != nil {
		return err
	}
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

func (m *Messenger) latestUnsentEdit(chatID, messageID string) (id string, latest *protobuf.EditMessage, err error) {
	payloads, err := m.persistence.UnsentRawMessagePayloads(chatID, protobuf.ApplicationMetadataMessage_EDIT_MESSAGE)
	if err != nil {
		return "", nil, err
	}
	for editID, payload := range payloads {
		edit := &protobuf.EditMessage{}
		if proto.Unmarshal(payload, edit) != nil || edit.MessageId != messageID {
			continue
		}
		if latest == nil || edit.Clock > latest.Clock {
			id, latest = editID, edit
		}
	}
	return id, latest, nil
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
