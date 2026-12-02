CREATE TABLE sds_channel_history_ordered (
  insertion_seq INTEGER PRIMARY KEY,
  channel_id TEXT NOT NULL,
  message_id TEXT NOT NULL,
  lamport_timestamp INTEGER NOT NULL,
  message BLOB NOT NULL,
  UNIQUE (channel_id, message_id)
);

INSERT INTO sds_channel_history_ordered (insertion_seq, channel_id, message_id, lamport_timestamp, message)
SELECT rowid, channel_id, message_id, lamport_timestamp, message
FROM sds_channel_history;

DROP TABLE sds_channel_history;
ALTER TABLE sds_channel_history_ordered RENAME TO sds_channel_history;

CREATE INDEX sds_channel_history_order
  ON sds_channel_history (channel_id, insertion_seq);
