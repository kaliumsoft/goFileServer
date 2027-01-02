package storage

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"syscall"
	"time"

	"go.opentelemetry.io/otel"
)

// Local stores files in a directory. os.Root confines every access to it (no ../ or symlink escape).
type Local struct{ root *os.Root }

func (l *Local) Close() error { return l.root.Close() }

// LocalRoot is the directory of a local storage; dataDir anchors a relative root.
func LocalRoot(root, dataDir string) string {
	if filepath.IsAbs(root) {
		return root
	}
	return filepath.Join(dataDir, root)
}

func NewLocal(root, dataDir string) (*Local, error) {
	root = LocalRoot(root, dataDir)
	if err := os.MkdirAll(filepath.Join(root, Internal, "tmp"), 0o750); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	return &Local{r}, nil
}

func name(p string) string {
	if p == "" {
		return "."
	}
	return p
}

func toInfo(fi fs.FileInfo) Info {
	return Info{Name: fi.Name(), IsDir: fi.IsDir(), Size: fi.Size(), MTime: fi.ModTime()}
}

func (l *Local) Stat(_ context.Context, p string) (Info, error) {
	fi, err := l.root.Stat(name(p))
	if err != nil {
		return Info{}, err
	}
	i := toInfo(fi)
	i.Name = path.Base(p)
	return i, nil
}

func (l *Local) List(_ context.Context, dir string) ([]Info, error) {
	f, err := l.root.Open(name(dir))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	ents, err := f.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	out := make([]Info, 0, len(ents))
	for _, e := range ents {
		if dir == "" && isInternal(e.Name()) {
			continue
		}
		if e.Type()&fs.ModeSymlink != 0 {
			continue // os.Root refuses to follow escaping links anyway; don't show them
		}
		fi, err := e.Info()
		if err != nil {
			continue // vanished between readdir and stat
		}
		out = append(out, toInfo(fi))
	}
	return out, nil
}

func (l *Local) Open(_ context.Context, p string) (io.ReadSeekCloser, error) {
	return l.root.Open(name(p))
}

func (l *Local) tmpName() string {
	b := make([]byte, 12)
	rand.Read(b)
	return Internal + "/tmp/" + hex.EncodeToString(b)
}

var tracer = otel.Tracer("kaliumstorage/storage")

func (l *Local) Write(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (Info, error) {
	tmp := l.tmpName()
	f, err := l.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o640)
	if err != nil {
		return Info{}, err
	}
	_, copySpan := tracer.Start(ctx, "storage.write.copy")
	n, err := io.Copy(f, r)
	copySpan.End()
	if err == nil && size >= 0 && n != size {
		err = io.ErrUnexpectedEOF
	}
	batch := batchFor(ctx, size)
	if err == nil && batch == nil && fsyncOn.Load() {
		_, span := tracer.Start(ctx, "storage.write.fsync")
		err = f.Sync()
		span.End()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && !mtime.IsZero() {
		_, span := tracer.Start(ctx, "storage.write.chtimes")
		err = l.root.Chtimes(tmp, mtime, mtime)
		span.End()
	}
	if err == nil {
		_, span := tracer.Start(ctx, "storage.write.rename")
		err = l.root.Rename(tmp, p)
		span.End()
	}
	if err == nil && batch == nil {
		err = l.syncDir(path.Dir(p)) // the file is in place and stays on error: Remove(tmp) below finds nothing
	}
	if err == nil && batch != nil {
		err = batch.add(l, p)
	}
	if err != nil {
		l.root.Remove(tmp)
		return Info{}, err
	}
	return l.Stat(ctx, p)
}

func (l *Local) Mkdir(_ context.Context, p string) error { return l.root.Mkdir(p, 0o750) }

func (l *Local) Remove(_ context.Context, p string) error { return l.root.RemoveAll(p) }

func (l *Local) Rename(ctx context.Context, from, to string) error {
	if err := l.root.Rename(from, to); err != nil {
		return err
	}
	// Not returned: callers take a failed local rename to have moved nothing.
	if err := l.syncDir(path.Dir(to)); err != nil {
		slog.WarnContext(ctx, "folder sync after rename", "path", to, "err", err)
	}
	return nil
}

// syncDir makes a rename into dir survive a power cut. Windows cannot fsync a folder.
func (l *Local) syncDir(dir string) error {
	if runtime.GOOS == "windows" || !fsyncOn.Load() {
		return nil
	}
	f, err := l.root.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	err = f.Sync()
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil // this filesystem cannot sync folders
	}
	return err
}

func (l *Local) Copy(ctx context.Context, from, to string) error {
	if err := ctx.Err(); err != nil { // a cancelled copy stops at the next file
		return err
	}
	fi, err := l.root.Stat(from)
	if err != nil {
		return err
	}
	if !fi.IsDir() {
		src, err := l.root.Open(from)
		if err != nil {
			return err
		}
		defer src.Close()
		_, err = l.Write(ctx, to, src, fi.Size(), fi.ModTime())
		if err == nil {
			Report(ctx, fi.Size())
		}
		return err
	}
	if err := l.root.Mkdir(to, 0o750); err != nil {
		return err
	}
	ents, err := l.List(ctx, from)
	if err != nil {
		return err
	}
	g := NewGroup(ctx)
	for _, e := range ents {
		if g.Failed() {
			break
		}
		from, to := path.Join(from, e.Name), path.Join(to, e.Name)
		if !e.IsDir && e.Size <= SmallFile {
			g.Go(func() error { return l.Copy(ctx, from, to) }) // small files in parallel: they are mostly latency
		} else if err := l.Copy(ctx, from, to); err != nil {
			g.Record(err)
		}
	}
	return g.Wait()
}
