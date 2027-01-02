// Package storage holds the byte backends (local disk, S3).
// Paths are slash-separated, relative to the storage root, "" is the root.
// The DB (package files) owns identity and ETags; backends only hold bytes.
package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"time"
)

// Internal is the reserved top-level folder for versions, trash and temp files.
const Internal = ".kaliumstorage"

func isInternal(name string) bool { return name == Internal || name == LegacyInternal }

// ErrSourceLeft marks a failed rename whose copy at the destination is complete.
var ErrSourceLeft = errors.New("everything was copied, but the source could not be removed completely")

// ErrUploadGone marks a multipart upload that the store no longer knows, so it cannot be resumed.
var ErrUploadGone = errors.New("the multipart upload no longer exists")

type Info struct {
	Name  string
	IsDir bool
	Size  int64
	MTime time.Time
	ETag  string // without quotes, lower case; "" when the backend has none
}

type Backend interface {
	Stat(ctx context.Context, p string) (Info, error) // fs.ErrNotExist when missing
	List(ctx context.Context, dir string) ([]Info, error)
	Open(ctx context.Context, p string) (io.ReadSeekCloser, error)
	// Write replaces p atomically with r; size is -1 if unknown. mtime zero = now.
	Write(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (Info, error)
	Mkdir(ctx context.Context, p string) error
	Remove(ctx context.Context, p string) error // recursive
	Rename(ctx context.Context, from, to string) error
	Copy(ctx context.Context, from, to string) error // recursive
	Close() error
}

// Multipart is an optional resumable object-upload capability.
type Multipart interface {
	BeginMultipart(ctx context.Context, p string) (uploadID string, err error)
	UploadPart(ctx context.Context, p, uploadID string, number int, r io.Reader, size int64, sha256 string) (etag string, err error)
	CompleteMultipart(ctx context.Context, p, uploadID string, parts []MultipartPart) error
	AbortMultipart(ctx context.Context, p, uploadID string) error
}

// ObjectRemover is the optional capability to delete one object and nothing below its name. Object stores need it
// where Backend.Remove would be too much: there a name can be both an object and a folder.
type ObjectRemover interface {
	RemoveObject(ctx context.Context, p string) error
}

type MultipartPart struct {
	Number int
	ETag   string
}

// openers holds every storage kind this version can open.
var openers = map[string]func(config, dataDir string) (Backend, error){
	"local": func(config, dataDir string) (Backend, error) {
		var c struct{ Root string }
		if err := json.Unmarshal([]byte(config), &c); err != nil {
			return nil, err
		}
		return NewLocal(c.Root, dataDir)
	},
	"s3": func(config, _ string) (Backend, error) { return OpenS3(config) },
}

// Kinds returns the values of storages.kind that Open knows.
func Kinds() []string { return slices.Sorted(maps.Keys(openers)) }

// Open builds a backend from a storages row. dataDir anchors relative local roots.
func Open(kind, config, dataDir string) (Backend, error) {
	if open := openers[kind]; open != nil {
		return open(config, dataDir)
	}
	return nil, fmt.Errorf("unknown storage kind %q", kind)
}
