package files

import (
	"path"
	"strings"
)

// PreviewMaxBytes is the largest image a thumbnail is made from.
const PreviewMaxBytes = 20 << 20

// Previewable reports whether thumbnails are made for a file of this name and size. WebP, HEIC and SVG are not decoded.
func Previewable(name string, size int64) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".png", ".jpg", ".jpeg", ".gif":
		return size <= PreviewMaxBytes
	}
	return false
}
