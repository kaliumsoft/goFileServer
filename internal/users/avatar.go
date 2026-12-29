package users

import (
	"context"
	"database/sql"
	"errors"
)

// Avatar is a user's picture settings. Pictures are PNGs this server encoded.
type Avatar struct {
	Picture         []byte // uploaded; wins over Gravatar
	Gravatar        bool   // opted in
	GravatarPicture []byte // cached answer for GravatarHash; empty: Gravatar has none
	GravatarHash    string
	GravatarAt      int64 // unix seconds of that answer
}

// Avatar returns the user's settings; a user who never set any has the zero value.
func (s *Service) Avatar(ctx context.Context, userID int64) (a Avatar, err error) {
	err = s.DB.QueryRow(ctx, `SELECT picture, gravatar, gravatar_picture, gravatar_hash, gravatar_at FROM avatars WHERE user_id = ?`, userID).
		Scan(&a.Picture, &a.Gravatar, &a.GravatarPicture, &a.GravatarHash, &a.GravatarAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
	}
	return a, err
}

// SetPicture stores the uploaded picture; nil removes it.
func (s *Service) SetPicture(ctx context.Context, userID int64, picture []byte) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO avatars (user_id, picture) VALUES (?, ?) ON CONFLICT (user_id) DO UPDATE SET picture = excluded.picture`, userID, picture)
	return err
}

// SetGravatar turns Gravatar on or off and forgets what was cached from it.
func (s *Service) SetGravatar(ctx context.Context, userID int64, on bool) error {
	_, err := s.DB.Exec(ctx, `INSERT INTO avatars (user_id, gravatar) VALUES (?, ?) ON CONFLICT (user_id)
		DO UPDATE SET gravatar = excluded.gravatar, gravatar_picture = NULL, gravatar_hash = '', gravatar_at = 0`, userID, on)
	return err
}

// CacheGravatar saves an answer from Gravatar, unless the user turned it off meanwhile.
func (s *Service) CacheGravatar(ctx context.Context, userID int64, hash string, picture []byte, at int64) error {
	_, err := s.DB.Exec(ctx, `UPDATE avatars SET gravatar_picture = ?, gravatar_hash = ?, gravatar_at = ? WHERE user_id = ? AND gravatar = TRUE`, picture, hash, at, userID)
	return err
}
