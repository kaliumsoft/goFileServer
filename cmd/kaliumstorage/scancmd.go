package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"kaliumstorage/internal/users"
	"kaliumstorage/internal/vfs"
)

const scanUsage = `usage: kaliumstorage [-config file] scan [-u NAME | -m NAME|ID | -s ID] [-p PATH] [-v] [-P]
  -u, --user NAME      one user's home
  -m, --mount NAME|ID  one mount
  -s, --storage ID     one storage
  -p, --path PATH      one file or folder inside the chosen one
  -v, --verbose        list every file read
  -P, --progress       print the files and bytes read every few seconds
Reads every file of one user's home, one mount (name or id from mount list), one storage, or all of them
(mirror destinations excluded). It picks up files
added, changed or removed directly on disk or in the bucket, and records each file's SHA-256.
A file that no longer matches its recorded hash is listed and left untouched.
Like mount rescan, it is refused while a server uses the data folder: this process does not share the server's file locks.`

func scanCmd(cfgPath string, args []string, out io.Writer) error {
	f := flag.NewFlagSet("scan", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	var user, mount, sub string
	var storageID int64
	var verbose, progress bool
	for _, n := range []string{"u", "user"} {
		f.StringVar(&user, n, "", "")
	}
	for _, n := range []string{"s", "storage"} {
		f.Int64Var(&storageID, n, 0, "")
	}
	for _, n := range []string{"m", "mount"} {
		f.StringVar(&mount, n, "", "")
	}
	for _, n := range []string{"p", "path"} {
		f.StringVar(&sub, n, "", "")
	}
	for _, n := range []string{"v", "verbose"} {
		f.BoolVar(&verbose, n, false, "")
	}
	for _, n := range []string{"P", "progress"} {
		f.BoolVar(&progress, n, false, "")
	}
	err := f.Parse(args)
	chosen := 0
	for _, set := range []bool{user != "", mount != "", storageID != 0} {
		if set {
			chosen++
		}
	}
	if err != nil || f.NArg() != 0 || chosen > 1 || sub != "" && chosen == 0 {
		return errors.New(scanUsage)
	}
	return stopped(cfgPath, func(ctx context.Context, us *users.Service, vs *vfs.Service) error {
		id := storageID
		if mount != "" {
			var err error
			if id, err = mountStorage(ctx, vs, mount); err != nil {
				return err
			}
		}
		return scanRun(ctx, us, vs, user, id, sub, verbose, progress, out)
	})
}

var scanProgressEvery = 5 * time.Second

// mountStorage finds the storage of a mount given by id or by name, its path in the file tree.
func mountStorage(ctx context.Context, vs *vfs.Service, ref string) (int64, error) {
	ms, err := vs.Mounts(ctx)
	if err != nil {
		return 0, err
	}
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil {
		for _, m := range ms {
			if m.ID == id {
				return m.StorageID, nil
			}
		}
	}
	var found []vfs.Mount
	for _, m := range ms {
		if m.Point == strings.Trim(ref, "/") {
			found = append(found, m)
		}
	}
	switch len(found) {
	case 1:
		return found[0].StorageID, nil
	case 0:
		return 0, fmt.Errorf("no mount %q; see mount list", ref)
	}
	return 0, fmt.Errorf("%d mounts are named %q; give the id from mount list", len(found), ref)
}

func scanRun(ctx context.Context, us *users.Service, vs *vfs.Service, user string, storageID int64, sub string, verbose, progress bool, out io.Writer) error {
	var ids []int64
	switch {
	case user != "":
		u, err := us.ByName(ctx, user)
		if err != nil {
			return fmt.Errorf("user %q: %w", user, err)
		}
		ids = []int64{u.HomeStorageID}
	case storageID != 0:
		ids = []int64{storageID}
	default:
		rows, err := us.DB.Query(ctx, `SELECT id FROM storages WHERE slm_only = FALSE AND kind <> 'removed' ORDER BY id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		rows.Close()
	}
	problems := 0
	for _, id := range ids {
		var read []func(string, int64)
		if verbose || progress {
			fmt.Fprintf(out, "storage %d: scanning\n", id)
			var total, totalBytes, done, doneBytes int64
			if progress {
				p := strings.TrimPrefix(path.Clean("/"+sub), "/")
				if err := us.DB.QueryRow(ctx, `SELECT COUNT(*), COALESCE(SUM(size), 0) FROM filecache
					WHERE storage_id = ? AND is_dir = FALSE AND (? = '' OR path = ? OR substr(path, 1, ?) = ?)`,
					id, p, p, utf8.RuneCountInString(p)+1, p+"/").Scan(&total, &totalBytes); err != nil {
					return err
				}
			}
			last := time.Now()
			read = append(read, func(p string, size int64) {
				done++
				doneBytes += size
				if verbose {
					fmt.Fprintf(out, "storage %d: /%s\n", id, p)
				}
				// The totals are what the database knew before the scan, so new files can take the count past them.
				if progress && time.Since(last) >= scanProgressEvery {
					last = time.Now()
					fmt.Fprintf(out, "storage %d: progress %d/%d files, %d/%d MB\n", id, done, total, doneBytes/1e6, totalBytes/1e6)
				}
			})
		}
		st, err := vs.Files.Scan(ctx, id, sub, func(p, problem string) {
			fmt.Fprintf(out, "storage %d: /%s: %s\n", id, p, problem)
		}, read...)
		if err != nil {
			problems++
			fmt.Fprintf(out, "storage %d: %v\n", id, err)
			continue
		}
		problems += st.Mismatched + st.Failed
		fmt.Fprintf(out, "storage %d: %d files read, %d hashes recorded, %d mismatched, %d failed\n",
			id, st.Files, st.Recorded, st.Mismatched, st.Failed)
	}
	if problems > 0 {
		return fmt.Errorf("%d problems found", problems)
	}
	return nil
}
