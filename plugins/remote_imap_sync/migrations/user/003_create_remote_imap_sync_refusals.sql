CREATE TABLE IF NOT EXISTS plugin_remote_imap_sync_refusals (
  user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  routine_id BIGINT NOT NULL,
  source_uidvalidity BIGINT NOT NULL,
  source_uid BIGINT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 1,
  first_refused_at BIGINT NOT NULL,
  last_refused_at BIGINT NOT NULL,
  skipped_at BIGINT NOT NULL DEFAULT 0,
  reason TEXT NOT NULL DEFAULT '',
  sender TEXT NOT NULL DEFAULT '',
  subject TEXT NOT NULL DEFAULT '',
  message_date BIGINT NOT NULL DEFAULT 0,
  size_bytes BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (user_id, routine_id, source_uidvalidity, source_uid),
  FOREIGN KEY (routine_id, user_id) REFERENCES plugin_remote_imap_sync_routines(id, user_id) ON DELETE CASCADE
);
