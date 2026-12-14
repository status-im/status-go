package protocol

import "database/sql"

func (db *sqlitePersistence) SetChatThreadsCollapsed(chatID string, collapsed bool) error {
	tx, err := db.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	// Acquire the write lock before reading, even on a deferred connection.
	if collapsed {
		_, err = tx.Exec(`INSERT INTO chats_with_collapsed_threads(chat_id)
			SELECT id FROM chats WHERE id = ? AND active = 1
			ON CONFLICT(chat_id) DO NOTHING`, chatID)
	} else {
		err = clearChatThreadsCollapsed(tx, chatID)
	}
	if err != nil {
		return err
	}

	var active bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM chats WHERE id = ? AND active = 1)", chatID).Scan(&active); err != nil {
		return err
	}
	if !active {
		return ErrChatNotFound
	}
	return tx.Commit()
}

func clearChatThreadsCollapsed(tx *sql.Tx, chatID string) error {
	_, err := tx.Exec("DELETE FROM chats_with_collapsed_threads WHERE chat_id = ?", chatID)
	return err
}

func (db *sqlitePersistence) CollapsedChatThreads() ([]CollapsedChatThreads, error) {
	rows, err := db.db.Query(`SELECT collapsed.chat_id FROM chats_with_collapsed_threads AS collapsed
		JOIN chats ON chats.id = collapsed.chat_id WHERE chats.active = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var chats []CollapsedChatThreads
	for rows.Next() {
		var chat CollapsedChatThreads
		if err := rows.Scan(&chat.ChatID); err != nil {
			return nil, err
		}
		chats = append(chats, chat)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return chats, nil
}
