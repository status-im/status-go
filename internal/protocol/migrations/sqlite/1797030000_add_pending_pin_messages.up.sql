CREATE TABLE pending_pin_messages (
    local_chat_id TEXT NOT NULL,
    message_id TEXT NOT NULL,
    chat_id TEXT NOT NULL,
    clock_value INTEGER NOT NULL,
    message_type INTEGER NOT NULL,
    pinned BOOLEAN NOT NULL,
    pinned_by TEXT NOT NULL,
    alias TEXT NOT NULL,
    whisper_timestamp INTEGER NOT NULL,
    force_seen BOOLEAN NOT NULL,
    received_at INTEGER NOT NULL,
    PRIMARY KEY (local_chat_id, message_id)
);
