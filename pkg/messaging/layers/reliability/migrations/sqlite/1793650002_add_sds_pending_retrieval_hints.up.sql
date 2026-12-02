CREATE TABLE sds_pending_retrieval_hints (
  channel_id TEXT NOT NULL,
  message_id TEXT NOT NULL,
  envelope_hash BLOB NOT NULL,
  expires_at INTEGER NOT NULL,
  PRIMARY KEY (channel_id, message_id, envelope_hash)
);

CREATE INDEX sds_pending_retrieval_hints_expiry ON sds_pending_retrieval_hints (expires_at);
