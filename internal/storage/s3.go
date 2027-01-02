package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3 stores files as objects; dirs are zero-byte "<key>/" markers or implied by key prefixes.
type S3 struct {
	c      *minio.Client
	core   *minio.Core
	bucket string
	prefix string // "" or "x/y/"
}

func (s *S3) BeginMultipart(ctx context.Context, p string) (string, error) {
	k, err := s.key(p)
	if err != nil {
		return "", err
	}
	return s.core.NewMultipartUpload(ctx, s.bucket, k, minio.PutObjectOptions{})
}

func (s *S3) UploadPart(ctx context.Context, p, uploadID string, number int, r io.Reader, size int64, digest string) (string, error) {
	k, err := s.key(p)
	if err != nil {
		return "", err
	}
	part, err := s.core.PutObjectPart(ctx, s.bucket, k, uploadID, number, r, size, minio.PutObjectPartOptions{Sha256Hex: digest})
	if err != nil {
		return "", uploadErr(err)
	}
	return part.ETag, nil
}

func (s *S3) CompleteMultipart(ctx context.Context, p, uploadID string, parts []MultipartPart) error {
	k, err := s.key(p)
	if err != nil {
		return err
	}
	complete := make([]minio.CompletePart, len(parts))
	for i, part := range parts {
		complete[i] = minio.CompletePart{PartNumber: part.Number, ETag: part.ETag}
	}
	_, err = s.core.CompleteMultipartUpload(ctx, s.bucket, k, uploadID, complete, minio.PutObjectOptions{})
	return uploadErr(err)
}

func uploadErr(err error) error {
	if err != nil && minio.ToErrorResponse(err).Code == "NoSuchUpload" {
		return fmt.Errorf("%w: %w", ErrUploadGone, err)
	}
	return err
}

func (s *S3) AbortMultipart(ctx context.Context, p, uploadID string) error {
	k, err := s.key(p)
	if err != nil {
		return err
	}
	err = s.core.AbortMultipartUpload(ctx, s.bucket, k, uploadID)
	// The bucket may have dropped the upload already, and then nothing is left to abort.
	if s3Err(err) != fs.ErrNotExist {
		return err
	}
	if err := s.missing(ctx, p); err != fs.ErrNotExist {
		return err
	}
	return nil
}

type s3Config struct {
	Endpoint, Bucket, Prefix, AccessKey, SecretKey, Region string
	UseSSL, PathStyle                                      bool
}

func NewS3(cfg s3Config) (*S3, error) {
	if cfg.Endpoint == "" || cfg.Bucket == "" {
		return nil, errors.New("s3: Endpoint and Bucket are required")
	}
	prefix := strings.Trim(cfg.Prefix, "/")
	if prefix != "" {
		if err := checkPath(prefix); err != nil {
			return nil, err
		}
		prefix += "/"
	}
	lookup := minio.BucketLookupAuto
	if cfg.PathStyle {
		lookup = minio.BucketLookupPath
	}
	c, err := minio.New(cfg.Endpoint, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, ""),
		Secure:       cfg.UseSSL,
		Region:       cfg.Region,
		BucketLookup: lookup,
	})
	if err != nil {
		return nil, err
	}
	return &S3{c: c, core: &minio.Core{Client: c}, bucket: cfg.Bucket, prefix: prefix}, nil
}

// checkPath rejects absolute paths and ".." segments so keys can't leave the prefix.
func checkPath(p string) error {
	if strings.HasPrefix(p, "/") {
		return fmt.Errorf("s3: invalid path %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return fmt.Errorf("s3: invalid path %q", p)
		}
	}
	return nil
}

// key maps a path to an object key ("" is the bare prefix).
func (s *S3) key(p string) (string, error) {
	if err := checkPath(p); err != nil {
		return "", err
	}
	return s.prefix + strings.Trim(p, "/"), nil
}

// dirPrefix is the listing prefix for the dir p.
func (s *S3) dirPrefix(p string) (string, error) {
	k, err := s.key(p)
	if err != nil {
		return "", err
	}
	if strings.Trim(p, "/") == "" {
		return s.prefix, nil
	}
	return k + "/", nil
}

func s3Err(err error) error {
	if err == nil {
		return nil
	}
	r := minio.ToErrorResponse(err)
	if r.Code == "NoSuchKey" || r.Code == "NotFound" || r.StatusCode == http.StatusNotFound {
		return fs.ErrNotExist
	}
	return err
}

// statObject is StatObject with a deleted object reported as fs.ErrNotExist: in a versioned bucket some services
// answer HEAD of a delete marker with 405, not 404, and do not all say that it is a delete marker.
func (s *S3) statObject(ctx context.Context, k string) (minio.ObjectInfo, error) {
	oi, err := s.c.StatObject(ctx, s.bucket, k, minio.StatObjectOptions{})
	if err != nil && oi.IsDeleteMarker {
		err = fs.ErrNotExist
	} else if minio.ToErrorResponse(err).StatusCode == http.StatusMethodNotAllowed && s.unlisted(ctx, k) {
		err = fs.ErrNotExist
	}
	return oi, err
}

// unlisted reports that a listing, which leaves out deleted objects, surely does not have the key k.
func (s *S3) unlisted(ctx context.Context, k string) bool {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// k sorts first among the keys that start with it.
	for o := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: k, Recursive: true, MaxKeys: 1}) {
		return o.Err == nil && o.Key != k
	}
	return ctx.Err() == nil
}

func (s *S3) Close() error { return nil }

func (s *S3) Stat(ctx context.Context, p string) (Info, error) {
	k, err := s.key(p)
	if err != nil {
		return Info{}, err
	}
	if p == "" {
		return Info{Name: ".", IsDir: true}, nil
	}
	oi, err := s.statObject(ctx, k)
	if err == nil {
		return Info{Name: path.Base(k), Size: oi.Size, MTime: oi.LastModified, ETag: strings.ToLower(strings.Trim(oi.ETag, `"`))}, nil
	}
	if s3Err(err) != fs.ErrNotExist {
		return Info{}, err
	}
	// Not a file: a dir if the marker exists or any key lives below it. The listing stops early, so cancel it on return.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for o := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: k + "/", MaxKeys: 1}) {
		if o.Err != nil {
			return Info{}, o.Err
		}
		return Info{Name: path.Base(k), IsDir: true, MTime: o.LastModified}, nil
	}
	return Info{}, fs.ErrNotExist
}

// listableName refuses names that keys made outside KaliumStorage (like "pre/../x") would give: they must not become a
// path that leaves the folder.
func listableName(n string) bool {
	return n != "" && n != "." && n != ".." && !strings.Contains(n, "/")
}

func (s *S3) List(ctx context.Context, dir string) ([]Info, error) {
	pre, err := s.dirPrefix(dir)
	if err != nil {
		return nil, err
	}
	var out []Info
	for o := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: pre, WithMetadata: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		if o.Key == pre {
			continue // the dir's own marker
		}
		n := strings.TrimPrefix(o.Key, pre)
		if dir == "" && isInternal(strings.TrimSuffix(n, "/")) {
			continue // hidden like the local backend
		}
		if !listableName(strings.TrimSuffix(n, "/")) {
			continue
		}
		if strings.HasSuffix(n, "/") {
			out = append(out, Info{Name: strings.TrimSuffix(n, "/"), IsDir: true, MTime: o.LastModified})
		} else {
			out = append(out, Info{Name: n, Size: o.Size, MTime: o.LastModified})
		}
	}
	if len(out) == 0 && dir != "" {
		if _, err := s.Stat(ctx, dir); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *S3) Open(ctx context.Context, p string) (io.ReadSeekCloser, error) {
	k, err := s.key(p)
	if err != nil {
		return nil, err
	}
	o, err := s.c.GetObject(ctx, s.bucket, k, minio.GetObjectOptions{})
	if err != nil {
		if s3Err(err) == fs.ErrNotExist {
			return nil, s.missing(ctx, p)
		}
		return nil, err
	}
	if _, err := o.Stat(); err != nil { // GetObject is lazy; surface NoSuchKey now
		o.Close()
		if s3Err(err) == fs.ErrNotExist {
			return nil, s.missing(ctx, p)
		}
		return nil, err
	}
	return o, nil
}

// missing tells a missing object from a missing bucket, which a bodyless 404 cannot: only the listing in Stat can.
func (s *S3) missing(ctx context.Context, p string) error {
	if _, err := s.Stat(ctx, p); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return fs.ErrNotExist
}

func (s *S3) Write(ctx context.Context, p string, r io.Reader, size int64, mtime time.Time) (Info, error) {
	k, err := s.key(p)
	if err != nil || p == "" {
		return Info{}, errors.Join(err, errors.New("s3: invalid write path"))
	}
	if mtime.IsZero() {
		mtime = time.Now()
	}
	opts := minio.PutObjectOptions{UserMetadata: map[string]string{"Mtime": strconv.FormatInt(mtime.Unix(), 10)}}
	if size < 0 {
		opts.PartSize = 16 << 20
	}
	if _, err := s.c.PutObject(ctx, s.bucket, k, r, size, opts); err != nil {
		return Info{}, err
	}
	return s.Stat(ctx, p)
}

func (s *S3) Mkdir(ctx context.Context, p string) error {
	pre, err := s.dirPrefix(p)
	if err != nil || p == "" {
		return err
	}
	_, err = s.c.PutObject(ctx, s.bucket, pre, strings.NewReader(""), 0, minio.PutObjectOptions{})
	return err
}

// keysUnder lists the key and size of every object of p: the object itself plus everything below p/.
func (s *S3) keysUnder(ctx context.Context, p string) ([]minio.ObjectInfo, error) {
	k, err := s.key(p)
	if err != nil {
		return nil, err
	}
	var objects []minio.ObjectInfo
	if p != "" {
		if oi, err := s.statObject(ctx, k); err == nil {
			// Key and size only: a version ID would make Remove delete that version for good.
			objects = append(objects, minio.ObjectInfo{Key: k, Size: oi.Size})
		} else if s3Err(err) != fs.ErrNotExist {
			return nil, err
		}
	}
	pre, _ := s.dirPrefix(p)
	for o := range s.c.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: pre, Recursive: true}) {
		if o.Err != nil {
			return nil, o.Err
		}
		objects = append(objects, minio.ObjectInfo{Key: o.Key, Size: o.Size})
	}
	return objects, nil
}

var _ ObjectRemover = (*S3)(nil)

// RemoveObject deletes the object at p only. Remove also deletes everything below p.
func (s *S3) RemoveObject(ctx context.Context, p string) error {
	k, err := s.key(p)
	if err != nil || p == "" {
		return errors.Join(err, fs.ErrInvalid)
	}
	return s.c.RemoveObject(ctx, s.bucket, k, minio.RemoveObjectOptions{})
}

func (s *S3) Remove(ctx context.Context, p string) error {
	if p == "" { // the storage root: deleting it would delete every object of the storage, so refuse
		return fmt.Errorf("s3 remove: refusing to delete the storage root: %w", fs.ErrInvalid)
	}
	objects, err := s.keysUnder(ctx, p)
	if err != nil {
		return err
	}
	return s.removeObjects(ctx, objects)
}

func (s *S3) removeObjects(ctx context.Context, objects []minio.ObjectInfo) error {
	ch := make(chan minio.ObjectInfo)
	go func() {
		defer close(ch)
		for _, o := range objects {
			select {
			case ch <- o:
			case <-ctx.Done():
				return
			}
		}
	}()
	var first error
	for e := range s.c.RemoveObjects(ctx, s.bucket, ch, minio.RemoveObjectsOptions{}) {
		if first == nil {
			first = e.Err
		}
	}
	if first == nil {
		first = ctx.Err() // a cancelled batch can end without an error while keys remain
	}
	return first
}

// maxSingleCopy is the largest object one copy request takes. A variable so that a test can reach the multipart path.
var maxSingleCopy int64 = 5 << 30

func (s *S3) copyKey(ctx context.Context, from, to string, size int64) error {
	// ComposeObject copies in parts even when one request would do, which changes the ETag that proves the
	// content. It is only for objects over the single-request limit.
	dst := minio.CopyDestOptions{Bucket: s.bucket, Object: to}
	src := minio.CopySrcOptions{Bucket: s.bucket, Object: from}
	var err error
	if size <= maxSingleCopy {
		_, err = s.c.CopyObject(ctx, dst, src)
	} else {
		_, err = s.c.ComposeObject(ctx, dst, src)
	}
	return err
}

func (s *S3) Copy(ctx context.Context, from, to string) error {
	fk, err := s.key(from)
	if err != nil {
		return err
	}
	tk, err := s.key(to)
	if err != nil {
		return err
	}
	objects, err := s.keysUnder(ctx, from)
	if err != nil {
		return err
	}
	if len(objects) == 0 {
		return fs.ErrNotExist
	}
	for _, o := range objects {
		k := o.Key
		err = s.copyKey(ctx, k, tk+strings.TrimPrefix(k, fk), o.Size)
		if err != nil {
			return err
		}
		Report(ctx, o.Size)
	}
	return nil
}

func (s *S3) Rename(ctx context.Context, from, to string) error {
	// Copy-then-remove would delete the copies when to is from itself or inside it (a local rename fails there).
	if from == "" || to == from || strings.HasPrefix(to, from+"/") {
		return fmt.Errorf("s3 rename: cannot move %q onto itself or into its own folder: %w", from, fs.ErrInvalid)
	}
	if err := s.Copy(ctx, from, to); err != nil {
		return err
	}
	if err := s.Remove(ctx, from); err != nil {
		return errors.Join(ErrSourceLeft, err)
	}
	return nil
}

// OpenS3 opens the bucket that the config of an "s3" storages row describes.
func OpenS3(config string) (Backend, error) {
	var c s3Config
	if err := json.Unmarshal([]byte(config), &c); err != nil {
		return nil, errors.New("s3: invalid config JSON")
	}
	return NewS3(c)
}
