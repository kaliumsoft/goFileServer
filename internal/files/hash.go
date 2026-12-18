package files

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
)

// hashed returns r and a func giving the SHA-256 of what was written from it.
// A seekable reader is hashed up front and passed on unwrapped, so backends can still seek it.
func hashed(r io.Reader) (io.Reader, func() string, error) {
	h := sha256.New()
	sum := func() string { return hex.EncodeToString(h.Sum(nil)) }
	s, ok := r.(io.ReadSeeker)
	if !ok {
		return io.TeeReader(r, h), sum, nil
	}
	at, err := s.Seek(0, io.SeekCurrent)
	if err != nil {
		return nil, nil, err
	}
	if _, err := io.Copy(h, s); err != nil {
		return nil, nil, err
	}
	_, err = s.Seek(at, io.SeekStart)
	return r, sum, err
}
