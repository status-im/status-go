package protocol

func (db *sqlitePersistence) UpsertCollapsedChatThreads(chatID string, collapsed bool) error {
	if collapsed {
		_, err := db.db.Exec("INSERT INTO collapsed_chat_threads(chat_id) VALUES(?)", chatID)
		return err
	}

	_, err := db.db.Exec("DELETE FROM collapsed_chat_threads WHERE chat_id = ?", chatID)
	return err
}

func (db *sqlitePersistence) CollapsedChatThreads() ([]CollapsedChatThreads, error) {
	rows, err := db.db.Query("SELECT chat_id FROM collapsed_chat_threads")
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
