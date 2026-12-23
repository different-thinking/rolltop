CREATE TABLE IF NOT EXISTS plugin_oidc_links (
  user_id BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
  issuer TEXT NOT NULL,
  subject TEXT NOT NULL,
  created_at BIGINT NOT NULL,
  PRIMARY KEY (user_id, issuer),
  UNIQUE (issuer, subject)
);
