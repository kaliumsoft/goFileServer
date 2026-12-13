-- IdP admin grants expire: an admin granted by OIDC is honoured until admin_until (unix seconds). Set on each OIDC login.
-- Existing rows start at 0, so OIDC-only admins regain admin on their next OIDC login.
ALTER TABLE identities ADD COLUMN admin_until BIGINT NOT NULL DEFAULT 0;
