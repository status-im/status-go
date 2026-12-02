CREATE TABLE IF NOT EXISTS processed_sds_messages (
  message_id TEXT PRIMARY KEY NOT NULL,
  processed_at INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_processed_sds_messages_processed_at
  ON processed_sds_messages (processed_at);
