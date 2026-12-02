package reliability

import (
	"database/sql"
	"fmt"
	"time"

	"github.com/waku-org/sds-go-bindings/sds"

	cryptotypes "github.com/status-im/status-go/internal/crypto/types"
	"github.com/status-im/status-go/pkg/messaging/types"
)

type SQLitePersistence struct {
	db  *sql.DB
	now func() time.Time
}

const pendingSDSHintRetention = 30 * 24 * time.Hour

var _ sds.PersistenceCallbacks = (*SQLitePersistence)(nil)
var _ SDSRetrievalHintPersistence = (*SQLitePersistence)(nil)

func NewSQLitePersistence(db *sql.DB) *SQLitePersistence {
	return &SQLitePersistence{db: db, now: time.Now}
}

// NewSQLiteRetrievalHintPersistence opens the hint store independently of an SDS manager.
func NewSQLiteRetrievalHintPersistence(db *sql.DB) SDSRetrievalHintPersistence {
	return NewSQLitePersistence(db)
}

func (p *SQLitePersistence) SaveChannelMeta(channelID string, meta []byte) error {
	_, err := p.db.Exec(
		`INSERT INTO sds_channel_metadata (channel_id, metadata)
		VALUES (?, ?)
		ON CONFLICT(channel_id) DO UPDATE SET metadata = excluded.metadata`,
		channelID, meta,
	)
	if err != nil {
		return fmt.Errorf("save SDS channel metadata: %w", err)
	}
	return nil
}

func (p *SQLitePersistence) UpdateHistory(channelID string, update sds.HistoryUpdate) error {
	tx, err := p.db.Begin()
	if err != nil {
		return fmt.Errorf("begin SDS history update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := time.Now().Unix()
	for _, messageID := range update.Evict {
		if messageID == "" {
			return fmt.Errorf("evict SDS history: empty message ID")
		}
		if _, err = tx.Exec(
			`DELETE FROM sds_channel_history WHERE channel_id = ? AND message_id = ?`,
			channelID, messageID,
		); err != nil {
			return fmt.Errorf("evict SDS history message %q: %w", messageID, err)
		}
		if _, err = tx.Exec(
			`DELETE FROM sds_retrieval_hints WHERE channel_id = ? AND message_id = ?`,
			channelID, messageID,
		); err != nil {
			return fmt.Errorf("evict SDS retrieval hints for message %q: %w", messageID, err)
		}
		if err := deletePendingSDSRetrievalHints(tx, channelID, messageID); err != nil {
			return err
		}
	}
	for _, message := range update.Append {
		if message.MessageID == "" {
			return fmt.Errorf("append SDS history: empty message ID")
		}
		if len(message.Data) == 0 {
			return fmt.Errorf("append SDS history message %q: empty serialized message", message.MessageID)
		}
		if _, err = tx.Exec(
			`INSERT INTO sds_channel_history (channel_id, message_id, lamport_timestamp, message)
			VALUES (?, ?, ?, ?)
			ON CONFLICT(channel_id, message_id) DO UPDATE SET
				lamport_timestamp = excluded.lamport_timestamp,
				message = excluded.message`,
			channelID, message.MessageID, message.LamportTimestamp, message.Data,
		); err != nil {
			return fmt.Errorf("append SDS history message %q: %w", message.MessageID, err)
		}
		if _, err := tx.Exec(`
			INSERT OR IGNORE INTO sds_retrieval_hints (channel_id, message_id, envelope_hash)
			SELECT channel_id, message_id, envelope_hash FROM sds_pending_retrieval_hints
			WHERE channel_id = ? AND message_id = ? AND expires_at > ?`, channelID, message.MessageID, now); err != nil {
			return fmt.Errorf("promote pending SDS retrieval hints for message %q: %w", message.MessageID, err)
		}
		if err := deletePendingSDSRetrievalHints(tx, channelID, message.MessageID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit SDS history update: %w", err)
	}
	return nil
}

func deletePendingSDSRetrievalHints(tx *sql.Tx, channelID, messageID string) error {
	if _, err := tx.Exec(`DELETE FROM sds_pending_retrieval_hints WHERE channel_id = ? AND message_id = ?`,
		channelID, messageID); err != nil {
		return fmt.Errorf("delete pending SDS retrieval hints for message %q: %w", messageID, err)
	}
	return nil
}

func (p *SQLitePersistence) LoadChannel(channelID string) (sds.ChannelData, error) {
	data := sds.ChannelData{
		Meta:           []byte{},
		MessageHistory: make([][]byte, 0),
	}
	err := p.db.QueryRow(
		`SELECT metadata FROM sds_channel_metadata WHERE channel_id = ?`,
		channelID,
	).Scan(&data.Meta)
	if err != nil && err != sql.ErrNoRows {
		return sds.ChannelData{}, fmt.Errorf("load SDS channel metadata: %w", err)
	}

	// Native SDS rebuilds its FIFO history in the order returned here.
	rows, err := p.db.Query(
		`SELECT message FROM sds_channel_history
		WHERE channel_id = ?
		ORDER BY insertion_seq`,
		channelID,
	)
	if err != nil {
		return sds.ChannelData{}, fmt.Errorf("load SDS message history: %w", err)
	}
	for rows.Next() {
		var message []byte
		if err := rows.Scan(&message); err != nil {
			_ = rows.Close()
			return sds.ChannelData{}, fmt.Errorf("scan SDS message history: %w", err)
		}
		data.MessageHistory = append(data.MessageHistory, message)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return sds.ChannelData{}, fmt.Errorf("read SDS message history: %w", err)
	}
	if err := rows.Close(); err != nil {
		return sds.ChannelData{}, fmt.Errorf("close SDS message history query: %w", err)
	}
	return data, nil
}

func (p *SQLitePersistence) DropChannel(channelID string) error {
	tx, err := p.db.Begin()
	if err != nil {
		return fmt.Errorf("begin SDS channel drop: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM sds_channel_history WHERE channel_id = ?`,
		channelID,
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("drop SDS channel history: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM sds_retrieval_hints WHERE channel_id = ?`,
		channelID,
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("drop SDS retrieval hints: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM sds_pending_retrieval_hints WHERE channel_id = ?`, channelID); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("drop pending SDS retrieval hints: %w", err)
	}
	if _, err := tx.Exec(
		`DELETE FROM sds_channel_metadata WHERE channel_id = ?`,
		channelID,
	); err != nil {
		_ = tx.Rollback()
		return fmt.Errorf("drop SDS channel metadata: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit SDS channel drop: %w", err)
	}
	return nil
}

func (p *SQLitePersistence) SaveSDSMessageReceived(channelID, messageID string, envelopeHashes [][]byte) error {
	if channelID == "" {
		return fmt.Errorf("save received SDS message: empty channel ID")
	}
	messageIDBytes, err := decodeSDSReceiptMessageID(messageID)
	if err != nil {
		return fmt.Errorf("save received SDS message: %w", err)
	}
	tx, err := p.db.Begin()
	if err != nil {
		return fmt.Errorf("begin received SDS message save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	now := p.now()
	_, err = tx.Exec(
		`INSERT OR IGNORE INTO sds_received_messages (channel_id, message_id, received_at) VALUES (?, ?, ?)`,
		channelID, messageIDBytes, now.Unix(),
	)
	if err != nil {
		return fmt.Errorf("save received SDS message: %w", err)
	}
	if err := saveSDSRetrievalHints(tx, channelID, messageID, envelopeHashes, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit received SDS message save: %w", err)
	}
	return nil
}

func (p *SQLitePersistence) IsSDSMessageReceived(channelID, messageID string) (bool, error) {
	if channelID == "" {
		return false, fmt.Errorf("check received SDS message: empty channel ID")
	}
	messageIDBytes, err := decodeSDSReceiptMessageID(messageID)
	if err != nil {
		return false, fmt.Errorf("check received SDS message: %w", err)
	}
	var received bool
	err = p.db.QueryRow(
		`SELECT EXISTS(SELECT 1 FROM sds_received_messages
		 WHERE channel_id = ? AND message_id = ? AND received_at > ?)`,
		channelID, messageIDBytes, p.now().Add(-types.StoreMessageRetention).Unix(),
	).Scan(&received)
	if err != nil {
		return false, fmt.Errorf("check received SDS message: %w", err)
	}
	return received, nil
}

func decodeSDSReceiptMessageID(messageID string) ([]byte, error) {
	decoded, err := cryptotypes.DecodeHex(messageID)
	if err != nil {
		return nil, fmt.Errorf("invalid message ID: %w", err)
	}
	if len(decoded) != 32 {
		return nil, fmt.Errorf("invalid message ID length: got %d bytes, want 32", len(decoded))
	}
	return decoded, nil
}

func (p *SQLitePersistence) DeleteExpiredSDSReceivedMessages() error {
	_, err := p.db.Exec(
		`DELETE FROM sds_received_messages WHERE received_at <= ?`,
		p.now().Add(-types.StoreMessageRetention).Unix(),
	)
	if err != nil {
		return fmt.Errorf("delete expired received SDS messages: %w", err)
	}
	return nil
}

func (p *SQLitePersistence) SaveSDSRetrievalHints(channelID, messageID string, envelopeHashes [][]byte) error {
	tx, err := p.db.Begin()
	if err != nil {
		return fmt.Errorf("begin SDS retrieval hint save: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := saveSDSRetrievalHints(tx, channelID, messageID, envelopeHashes, p.now()); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit SDS retrieval hint save: %w", err)
	}
	return nil
}

func saveSDSRetrievalHints(tx *sql.Tx, channelID, messageID string, envelopeHashes [][]byte, now time.Time) error {
	if channelID == "" {
		return fmt.Errorf("save SDS retrieval hints: empty channel ID")
	}
	if messageID == "" {
		return fmt.Errorf("save SDS retrieval hints: empty message ID")
	}
	if len(envelopeHashes) == 0 {
		return fmt.Errorf("save SDS retrieval hints for message %q: no envelope hashes", messageID)
	}
	for _, hash := range envelopeHashes {
		if len(hash) == 0 {
			return fmt.Errorf("save SDS retrieval hints for message %q: empty envelope hash", messageID)
		}
	}

	// Start with a write so history cannot change between the lookup and insert.
	if _, err := tx.Exec(`DELETE FROM sds_pending_retrieval_hints WHERE expires_at <= ?`, now.Unix()); err != nil {
		return fmt.Errorf("expire pending SDS retrieval hints: %w", err)
	}
	var inHistory bool
	if err := tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM sds_channel_history WHERE channel_id = ? AND message_id = ?
	)`, channelID, messageID).Scan(&inHistory); err != nil {
		return fmt.Errorf("check SDS history for retrieval hints for message %q: %w", messageID, err)
	}
	if inHistory {
		for _, hash := range envelopeHashes {
			if _, err := tx.Exec(`
				INSERT OR IGNORE INTO sds_retrieval_hints (channel_id, message_id, envelope_hash)
				VALUES (?, ?, ?)`, channelID, messageID, hash); err != nil {
				return fmt.Errorf("save SDS retrieval hint for message %q: %w", messageID, err)
			}
		}
	} else if err := stagePendingSDSRetrievalHints(tx, channelID, messageID, envelopeHashes, now.Add(pendingSDSHintRetention).Unix()); err != nil {
		return err
	}
	return nil
}

func stagePendingSDSRetrievalHints(tx *sql.Tx, channelID, messageID string, hashes [][]byte, expiresAt int64) error {
	// Preserve the first complete set of segment hashes until it expires or is promoted.
	var staged bool
	err := tx.QueryRow(`SELECT EXISTS (
		SELECT 1 FROM sds_pending_retrieval_hints WHERE channel_id = ? AND message_id = ?
	)`, channelID, messageID).Scan(&staged)
	if err != nil {
		return fmt.Errorf("check pending SDS retrieval hints for message %q: %w", messageID, err)
	}
	if staged {
		return nil
	}
	for _, hash := range hashes {
		if _, err := tx.Exec(
			`INSERT OR IGNORE INTO sds_pending_retrieval_hints (channel_id, message_id, envelope_hash, expires_at)
			VALUES (?, ?, ?, ?)`, channelID, messageID, hash, expiresAt,
		); err != nil {
			return fmt.Errorf("stage SDS retrieval hint for message %q: %w", messageID, err)
		}
	}
	return nil
}

func (p *SQLitePersistence) LoadSDSRetrievalHints(channelID, messageID string) ([][]byte, error) {
	if channelID == "" {
		return nil, fmt.Errorf("load SDS retrieval hints: empty channel ID")
	}
	if messageID == "" {
		return nil, fmt.Errorf("load SDS retrieval hints: empty message ID")
	}
	rows, err := p.db.Query(
		`SELECT envelope_hash FROM sds_retrieval_hints
		WHERE channel_id = ? AND message_id = ? ORDER BY envelope_hash`,
		channelID, messageID,
	)
	if err != nil {
		return nil, fmt.Errorf("load SDS retrieval hints for channel %q message %q: %w", channelID, messageID, err)
	}

	var hashes [][]byte
	for rows.Next() {
		var hash []byte
		if err := rows.Scan(&hash); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("scan SDS retrieval hint for message %q: %w", messageID, err)
		}
		hashes = append(hashes, hash)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("read SDS retrieval hints for message %q: %w", messageID, err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("close SDS retrieval hint query for message %q: %w", messageID, err)
	}
	return hashes, nil
}
