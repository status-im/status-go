CREATE TABLE collapsed_chat_threads (
  chat_id VARCHAR NOT NULL,
  UNIQUE(chat_id) ON CONFLICT REPLACE
);
