-- Mailing the reader when forwarding goes wrong. (The loader splits this file
-- at every semicolon, comments included, so none appears outside a statement.)
--
-- notify_failures: the rule mails its owner about failures (on by default).
-- failing_since: when the current run of failed passes began, 0 while passes
--   succeed. A rule failing for long enough is reported once.
-- notified_problem: the rule-level problem already reported ('credentials',
--   'stalled' or empty), so each is mailed once until it clears.
ALTER TABLE plugin_forward_relay_rules ADD COLUMN IF NOT EXISTS notify_failures INTEGER NOT NULL DEFAULT 1;
ALTER TABLE plugin_forward_relay_rules ADD COLUMN IF NOT EXISTS failing_since INTEGER NOT NULL DEFAULT 0;
ALTER TABLE plugin_forward_relay_rules ADD COLUMN IF NOT EXISTS notified_problem TEXT NOT NULL DEFAULT '';

-- notified_at: when a failed message was reported. Messages that had already
-- failed before notices existed are counted as reported, so the first sweep
-- after the upgrade does not mail old news.
ALTER TABLE plugin_forward_relay_messages ADD COLUMN IF NOT EXISTS notified_at INTEGER NOT NULL DEFAULT 0;
UPDATE plugin_forward_relay_messages SET notified_at = 1 WHERE status = 'failed' AND notified_at = 0;
-- A rule already switched off for its password was visible on the page before
-- notices existed, and is not reported after the fact either.
UPDATE plugin_forward_relay_rules SET notified_problem = 'credentials' WHERE state = 'needs_credentials';

CREATE INDEX IF NOT EXISTS idx_plugin_forward_relay_messages_unreported
  ON plugin_forward_relay_messages(user_id, rule_id, id) WHERE status = 'failed' AND notified_at = 0;
