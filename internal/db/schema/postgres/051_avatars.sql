-- One row per user who uploaded a picture or turned Gravatar on. gravatar_picture caches what gravatar.com answered
-- for the email hash in gravatar_hash (NULL: it has none).
CREATE TABLE IF NOT EXISTS avatars (
  user_id BIGINT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
  picture BYTEA,
  gravatar BOOLEAN NOT NULL DEFAULT FALSE,
  gravatar_picture BYTEA,
  gravatar_hash TEXT NOT NULL DEFAULT '',
  gravatar_at BIGINT NOT NULL DEFAULT 0
);
