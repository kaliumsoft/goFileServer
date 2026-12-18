package web

import (
	"context"
	"net/http"
	"sync"
	"testing"
)

// Parallel guesses at one link may not pass its count together: at most 30 reach the password check.
func TestParallelLinkGuessesStayWithinLimit(t *testing.T) {
	e := browserServer(t, "")
	ctx := context.Background()
	if _, err := e.users.Create(ctx, "sharer", "Sharer", "", "sharer-long-password", false); err != nil {
		t.Fatal(err)
	}
	sharer, _ := e.users.ByName(ctx, "sharer")
	if _, err := e.web.FS.Mkdir(ctx, sharer, "gift"); err != nil {
		t.Fatal(err)
	}
	sh, err := e.web.FS.CreateShare(ctx, sharer, "gift", "link", "", 1, 0, "link-secret-123")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make(chan int, 100)
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes <- e.request("POST", "/s/"+sh.Token, form("password", "wrong"), false).Code
		}()
	}
	wg.Wait()
	close(codes)
	wrong := 0
	for c := range codes {
		if c == http.StatusForbidden {
			wrong++
		}
	}
	if wrong > 30 {
		t.Fatalf("%d guesses reached the password check, limit 30", wrong)
	}
}
