package vfs

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"ncclone/internal/users"
)

const activityKeepDays = 90 // shortcut: fixed retention, make it a config value if anyone needs a different one

// ActivityEntry is one line of a user's feed.
type ActivityEntry struct {
	ID                int64
	Actor, Kind, Path string
	IsDir             bool
	At                int64
}

// note records an event for the actor, and for the owner of the storage when someone else acted there.
// A failing feed must never fail the file operation, so errors are only logged. Callers hold the locks of the storages they changed.
func (s *Service) note(ctx context.Context, actor *users.User, kind, viewPath string, n *Node) {
	if s.NoActivity {
		return
	}
	isDir := n != nil && n.Entry != nil && n.Entry.IsDir
	rows := []struct {
		user int64
		path string
	}{{actor.ID, viewPath}}
	if n != nil && n.OwnerID > 0 && n.OwnerID != actor.ID && n.Entry != nil {
		rows = append(rows, struct {
			user int64
			path string
		}{n.OwnerID, n.Entry.Path}) // in the owner's home the physical path is the view path
	}
	for _, r := range rows {
		if _, err := s.Files.DB.Exec(ctx, `INSERT INTO activity (user_id, actor_name, kind, path, is_dir, created_at) VALUES (?, ?, ?, ?, ?, ?)`,
			r.user, actor.Username, kind, r.path, isDir, time.Now().Unix()); err != nil {
			slog.WarnContext(ctx, "activity not recorded", "err", err)
		}
	}
}

// activitySearchWindow caps how many rows one search page reads. A substring search cannot use an index, so without
// it a rare term would read every row of a busy user; the page then offers to search further back.
var activitySearchWindow = 20000 // a var only so a test can make it small

// Activity returns u's events newest first. before > 0 starts below that id (older page); after > 0 returns the
// events just above that id instead (newer page, still newest first). q keeps only events whose item, person or
// action contains it. Callers fetch limit+1 to detect another page. A search reads at most activitySearchWindow
// rows; when it stopped there, stop is the id to continue from (as before, or as after for a newer page), else 0.
// Every query walks the (user_id, id) index, with a plain range so the planner can seek instead of scan.
func (s *Service) Activity(ctx context.Context, u *users.User, limit int, before, after int64, q string) (out []ActivityEntry, stop int64, err error) {
	where, args := "user_id = ?", []any{u.ID}
	order, cmp := "DESC", ">="
	if after > 0 {
		where, args, order, cmp = where+" AND id > ?", append(args, after), "ASC", "<=" // the page just above, flipped back below
	} else if before > 0 {
		where, args = where+" AND id < ?", append(args, before)
	}
	if q != "" {
		err := s.Files.DB.QueryRow(ctx, `SELECT id FROM activity WHERE `+where+` ORDER BY id `+order+` LIMIT 1 OFFSET ?`,
			append(args, activitySearchWindow-1)...).Scan(&stop)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, 0, err
		}
		if stop != 0 {
			where, args = where+" AND id "+cmp+" ?", append(args, stop)
		}
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(strings.ToLower(q)) + "%"
		where += ` AND (LOWER(path) LIKE ? ESCAPE '\' OR LOWER(actor_name) LIKE ? ESCAPE '\' OR LOWER(kind) LIKE ? ESCAPE '\')`
		args = append(args, like, like, like)
	}
	rows, err := s.Files.DB.Query(ctx, `SELECT id, actor_name, kind, path, is_dir, created_at FROM activity WHERE `+where+` ORDER BY id `+order+` LIMIT ?`,
		append(args, limit)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var e ActivityEntry
		if err := rows.Scan(&e.ID, &e.Actor, &e.Kind, &e.Path, &e.IsDir, &e.At); err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	if len(out) == limit {
		stop = 0 // a full page: the caller pages by the rows themselves
	}
	if after > 0 {
		slices.Reverse(out)
	}
	return out, stop, rows.Err()
}

// Notification is an in-app message for one user.
type Notification struct {
	ID            int64
	Message, Link string
	At            int64
	Unread        bool
}

// notify queues a message for a user. Like note, it only logs failures.
func (s *Service) notify(ctx context.Context, userID int64, message, link string) {
	if _, err := s.Files.DB.Exec(ctx, `INSERT INTO notifications (user_id, message, link, created_at) VALUES (?, ?, ?, ?)`, userID, message, link, time.Now().Unix()); err != nil {
		slog.WarnContext(ctx, "notification not recorded", "err", err)
	}
}

// Notifications returns u's newest messages; UnreadNotifications counts the ones not yet seen.
func (s *Service) Notifications(ctx context.Context, u *users.User, limit int) ([]Notification, error) {
	rows, err := s.Files.DB.Query(ctx, `SELECT id, message, link, created_at, seen_at = 0 FROM notifications WHERE user_id = ? ORDER BY id DESC LIMIT ?`, u.ID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Notification
	for rows.Next() {
		var n Notification
		if err := rows.Scan(&n.ID, &n.Message, &n.Link, &n.At, &n.Unread); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

func (s *Service) UnreadNotifications(ctx context.Context, u *users.User) (n int, err error) {
	err = s.Files.DB.QueryRow(ctx, `SELECT COUNT(*) FROM notifications WHERE user_id = ? AND seen_at = 0`, u.ID).Scan(&n)
	return
}

func (s *Service) MarkNotificationsSeen(ctx context.Context, u *users.User) error {
	_, err := s.Files.DB.Exec(ctx, `UPDATE notifications SET seen_at = ? WHERE user_id = ? AND seen_at = 0`, time.Now().Unix(), u.ID)
	return err
}
