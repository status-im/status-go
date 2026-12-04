-- Whether the parent message author was notified that someone else started
-- this thread. Existing threads are treated as already notified.
ALTER TABLE threads ADD COLUMN parent_author_notified BOOLEAN NOT NULL DEFAULT FALSE;
UPDATE threads SET parent_author_notified = TRUE;
