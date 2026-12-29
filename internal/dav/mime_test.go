package dav

import "testing"

func TestVideoTypes(t *testing.T) {
	for name, want := range map[string]string{"a.mp4": "video/mp4", "a.MOV": "video/quicktime", "a.mkv": "video/x-matroska"} {
		if got := contentType(name); got != want {
			t.Errorf("%s: %s", name, got)
		}
	}
}
