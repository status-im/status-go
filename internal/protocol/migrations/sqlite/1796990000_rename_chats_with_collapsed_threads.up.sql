ALTER TABLE collapsed_chat_threads RENAME TO chats_with_collapsed_threads;

DELETE FROM chats_with_collapsed_threads
WHERE NOT EXISTS (
    SELECT 1 FROM chats WHERE chats.id = chats_with_collapsed_threads.chat_id AND chats.active = 1
);
