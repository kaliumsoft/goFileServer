package files

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"ncclone/internal/storage"
)

// acceptEmpty is the file an admin creates to open a storage that was emptied or replaced on purpose.
const acceptEmpty = storage.Internal + "/accept-empty"

// checkDisk refuses a local storage that looks like the bare mount point of an unmounted disk while the database
// knows files on it: opening it would drop their rows, and with them shares, favorites and versions.
// It returns the marker to delete once the storage is open, or "". Its errors never match fs.ErrNotExist,
// which callers would read as "the file was deleted".
func (s *Service) checkDisk(ctx context.Context, sid int64, config string) (marker string, err error) {
	var c struct{ Root string }
	if err := json.Unmarshal([]byte(config), &c); err != nil {
		return "", err
	}
	root := storage.LocalRoot(c.Root, s.DataDir)
	noInternal, empty, err := diskState(root)
	if err != nil || !noInternal && !empty {
		return "", err
	}
	// Files under .ncc (trash) and files moved to a tier storage explain an empty root, but not a missing .ncc.
	var known bool
	if err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM filecache WHERE storage_id = ? AND path <> '' AND (? OR path NOT LIKE '`+storage.Internal+`/%'
			AND NOT EXISTS(SELECT 1 FROM slm_tiered t WHERE t.storage_id = filecache.storage_id AND t.path = filecache.path)))
		OR EXISTS(SELECT 1 FROM slm_copies WHERE storage_id = ? AND state = 'verified')`, sid, noInternal, sid).Scan(&known); err != nil {
		return "", err
	}
	if !known {
		return "", nil
	}
	marker = filepath.Join(root, filepath.FromSlash(acceptEmpty))
	if _, err := os.Lstat(marker); err == nil {
		slog.Warn("opening an emptied storage because its marker file exists", "storage", sid, "root", root)
		return marker, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	return "", fmt.Errorf("%s is empty or has no %s folder, but the database lists files on it: mount its disk, or create %s to accept it as it is", root, storage.Internal, marker)
}

// diskState reports whether root has no .ncc folder, and whether it holds nothing at all: no files, trash, versions
// or staged data.
func diskState(root string) (noInternal, empty bool, err error) {
	ents, err := os.ReadDir(root)
	if errors.Is(err, fs.ErrNotExist) {
		return true, true, nil
	}
	if err != nil {
		return false, false, err
	}
	noInternal, empty = true, true
	for _, e := range ents {
		if e.Name() == storage.Internal {
			noInternal = false
		} else {
			empty = false
		}
	}
	if noInternal || !empty {
		return noInternal, empty, nil
	}
	// A crash can leave the only file in .ncc, where Recover needs it.
	dirs, err := os.ReadDir(filepath.Join(root, storage.Internal))
	if err != nil {
		return false, false, err
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		inside, err := os.ReadDir(filepath.Join(root, storage.Internal, d.Name()))
		if err != nil {
			return false, false, err
		}
		if len(inside) > 0 {
			return false, false, nil
		}
	}
	return false, true, nil
}
