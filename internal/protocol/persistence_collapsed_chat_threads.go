package protocol

func (db *sqlitePersistence) SetChatThreadsCollapsed(chatID string, collapsed bool) error {
	tx, err := db.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var exists bool
	if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM chats WHERE id = ?)", chatID).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		return ErrChatNotFound
	}

	if collapsed {
		_, err = tx.Exec("INSERT INTO chats_with_collapsed_threads(chat_id) VALUES (?) ON CONFLICT(chat_id) DO NOTHING", chatID)
	} else {
		_, err = tx.Exec("DELETE FROM chats_with_collapsed_threads WHERE chat_id = ?", chatID)
	}
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (db *sqlitePersistence) CollapsedChatThreads() ([]CollapsedChatThreads, error) {
	rows, err := db.db.Query("SELECT chat_id FROM chats_with_collapsed_threads")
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
