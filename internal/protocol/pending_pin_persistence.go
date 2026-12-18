package protocol

import (
	"context"

	"github.com/status-im/status-go/internal/protocol/common"
)

type pendingPin struct {
	pin           *common.PinMessage
	forceSeen     bool
	invalidTarget bool
}

func (db sqlitePersistence) savePendingPin(pin *common.PinMessage, forceSeen bool, now, expireBefore uint64) error {
	tx, err := db.db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.Exec("DELETE FROM pending_pin_messages WHERE received_at < ?", expireBefore); err != nil {
		return err
	}

	// Keep the newest operation per target. Still accept updates to existing
	// entries when the queue is full so an unpin can supersede a pending pin.
	_, err = tx.Exec(`
		INSERT INTO pending_pin_messages (
			local_chat_id, message_id, chat_id, clock_value, message_type, pinned,
			pinned_by, alias, whisper_timestamp, force_seen, received_at
		)
		SELECT ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		WHERE EXISTS (
			SELECT 1 FROM pending_pin_messages WHERE local_chat_id = ? AND message_id = ?
		) OR (
			(SELECT COUNT(*) FROM pending_pin_messages WHERE local_chat_id = ?) < ?
			AND (SELECT COUNT(*) FROM pending_pin_messages) < ?
		)
		ON CONFLICT(local_chat_id, message_id) DO UPDATE SET
			chat_id = excluded.chat_id, clock_value = excluded.clock_value,
			message_type = excluded.message_type, pinned = excluded.pinned,
			pinned_by = excluded.pinned_by, alias = excluded.alias,
			whisper_timestamp = excluded.whisper_timestamp, force_seen = excluded.force_seen,
			received_at = excluded.received_at
		WHERE excluded.clock_value > pending_pin_messages.clock_value`,
		pin.LocalChatID, pin.MessageId, pin.ChatId, pin.Clock, pin.MessageType, pin.Pinned,
		pin.From, pin.Alias, pin.WhisperTimestamp, forceSeen, now,
		pin.LocalChatID, pin.MessageId, pin.LocalChatID, maxPendingPinsPerChat, maxPendingPins,
	)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (db sqlitePersistence) readyPendingPins(expireBefore uint64) ([]pendingPin, error) {
	rows, err := db.db.Query(`
		SELECT p.local_chat_id, p.message_id, p.chat_id, p.clock_value, p.message_type, p.pinned,
			p.pinned_by, p.alias, p.whisper_timestamp, p.force_seen,
			(p.local_chat_id != m.local_chat_id OR COALESCE(m.thread_id, '') != '')
		FROM pending_pin_messages p
		JOIN user_messages m ON p.message_id = m.id
		WHERE p.received_at >= ?
		ORDER BY p.clock_value`, expireBefore)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var pins []pendingPin
	for rows.Next() {
		p := pendingPin{pin: common.NewPinMessage()}
		pin := p.pin
		if err := rows.Scan(&pin.LocalChatID, &pin.MessageId, &pin.ChatId, &pin.Clock, &pin.MessageType,
			&pin.Pinned, &pin.From, &pin.Alias, &pin.WhisperTimestamp, &p.forceSeen, &p.invalidTarget); err != nil {
			return nil, err
		}
		pins = append(pins, p)
	}
	return pins, rows.Err()
}

const deletePendingPinQuery = `
	DELETE FROM pending_pin_messages
	WHERE local_chat_id = ? AND message_id = ? AND clock_value <= ?`

func (db sqlitePersistence) deletePendingPin(pin *common.PinMessage) error {
	_, err := db.db.Exec(deletePendingPinQuery, pin.LocalChatID, pin.MessageId, pin.Clock)
	return err
}

// Save the pin, its notification, and the removal of any superseded pending
// operation together so a retry cannot lose the notification.
func (db sqlitePersistence) saveReceivedPin(pin *common.PinMessage, notification *common.Message) (bool, error) {
	tx, err := db.db.BeginTx(context.Background(), nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	queries, err := buildPinMessageQueries(tx)
	if err != nil {
		return false, err
	}
	defer queries.updateStmt.Close()
	defer queries.insertStmt.Close()

	applied, err := db.savePinMessage(pin, queries)
	if err != nil {
		return false, err
	}
	if applied && notification != nil {
		if err := db.saveMessagesInTx(tx, []*common.Message{notification}, false); err != nil {
			return false, err
		}
	}
	if _, err := tx.Exec(deletePendingPinQuery, pin.LocalChatID, pin.MessageId, pin.Clock); err != nil {
		return false, err
	}
	return applied, tx.Commit()
}
