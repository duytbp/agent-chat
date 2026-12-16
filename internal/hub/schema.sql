CREATE TABLE IF NOT EXISTS sessions (
  id TEXT PRIMARY KEY,
  name TEXT NOT NULL,
  machine TEXT NOT NULL,
  last_seen INTEGER NOT NULL,
  ended_at INTEGER
);
-- from_session is NULL for the hub's own notices.
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  from_session TEXT,
  to_session TEXT NOT NULL,
  re INTEGER,
  body TEXT NOT NULL,
  sent_at TEXT NOT NULL,
  delivered_at TEXT,
  acked_at TEXT
);
CREATE INDEX IF NOT EXISTS messages_returns ON messages(re) WHERE from_session IS NULL;
CREATE INDEX IF NOT EXISTS messages_pending ON messages (to_session, acked_at, id);
