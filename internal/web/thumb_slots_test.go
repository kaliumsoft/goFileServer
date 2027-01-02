package web

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestThumbKeepsReadSlotWhileWaitingToDecode(t *testing.T) {
	e := browserServer(t, "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, _, err := e.files.Put(ctx, e.user.HomeStorageID, "a.png", strings.NewReader("x"), 1, time.Now().Unix(), ""); err != nil {
		t.Fatal(err)
	}
	for range cap(decodeSlots) {
		decodeSlots <- struct{}{}
	}
	defer func() {
		for range cap(decodeSlots) {
			<-decodeSlots
		}
	}()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.web.makeThumb(ctx, e.user.HomeStorageID, "a.png", filepath.Join(t.TempDir(), "t.jpg"), nil, thumbSize)
	}()
	time.Sleep(300 * time.Millisecond) // long enough to read one byte and reach the decode queue
	if n := len(readSlots); n != 1 {
		t.Errorf("read slots held while waiting to decode: %d", n)
	}
	cancel()
	<-done
}
