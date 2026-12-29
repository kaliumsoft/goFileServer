package dav

import "mime"

// The container image has no /etc/mime.types and Go knows no video or audio types, so the apps would see
// application/octet-stream: no videos in their gallery and nothing to play.
func init() {
	for ext, t := range map[string]string{
		".mp4": "video/mp4", ".m4v": "video/mp4", ".mov": "video/quicktime", ".mkv": "video/x-matroska",
		".webm": "video/webm", ".avi": "video/x-msvideo", ".3gp": "video/3gpp",
		".mp3": "audio/mpeg", ".m4a": "audio/mp4", ".ogg": "audio/ogg", ".flac": "audio/flac", ".wav": "audio/wav",
		".heic": "image/heic",
	} {
		mime.AddExtensionType(ext, t) // fails only for a malformed type
	}
}
