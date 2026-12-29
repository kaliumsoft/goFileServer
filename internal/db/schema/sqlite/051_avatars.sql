-- One row per user who uploaded a picture or turned Gravatar on. gravatar_picture caches what gravatar.com answered
-- for the email hash in gravatar_hash (NULL: it has none).
CREATE TABLE IF NOT EXISTS avatars (
  user_id INTEGER PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  picture BLOB,
  gravatar BOOLEAN NOT NULL DEFAULT FALSE,
  gravatar_picture BLOB,
  gravatar_hash TEXT NOT NULL DEFAULT '',
  gravatar_at INTEGER NOT NULL DEFAULT 0
);
