package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

func TestServerShutdownWaitsForRequestsAndJanitor(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	address := make(chan string, 1)
	requestStarted := make(chan struct{})
	releaseRequest := make(chan struct{})
	janitorStarted := make(chan struct{})
	janitorStopped := make(chan struct{})
	releaseJanitor := make(chan struct{})
	shutdownStarted := make(chan struct{})
	t.Cleanup(func() {
		for _, ch := range []chan struct{}{releaseRequest, releaseJanitor} {
			select {
			case <-ch:
			default:
				close(ch)
			}
		}
	})
	srv := &http.Server{
		Addr: "127.0.0.1:0",
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(requestStarted)
			<-releaseRequest
			io.WriteString(w, "complete")
		}),
		BaseContext: func(l net.Listener) context.Context {
			address <- l.Addr().String()
			return context.Background()
		},
	}
	srv.RegisterOnShutdown(func() { close(shutdownStarted) })
	t.Cleanup(func() { srv.Close() })
	returned := make(chan error, 1)
	go func() {
		returned <- serve(ctx, srv, func(ctx context.Context) {
			close(janitorStarted)
			<-ctx.Done()
			<-releaseJanitor
			close(janitorStopped)
		})
	}()
	var addr string
	select {
	case addr = <-address:
	case <-time.After(5 * time.Second):
		t.Fatal("server did not start")
	}
	clientDone := make(chan error, 1)
	go func() {
		res, err := http.Get("http://" + addr)
		if err == nil {
			var body []byte
			body, err = io.ReadAll(res.Body)
			res.Body.Close()
			if err == nil && string(body) != "complete" {
				err = io.ErrUnexpectedEOF
			}
		}
		clientDone <- err
	}()
	waitShutdownSignal(t, requestStarted, "request start")
	waitShutdownSignal(t, janitorStarted, "janitor start")
	cancel()
	waitShutdownSignal(t, shutdownStarted, "shutdown start")
	select {
	case err := <-returned:
		t.Errorf("returned before request and janitor finished: %v", err)
		returned <- err
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseRequest)
	select {
	case err := <-clientDone:
		if err != nil {
			t.Errorf("in-flight request did not complete: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("in-flight request did not finish")
	}
	select {
	case err := <-returned:
		t.Errorf("returned before janitor finished: %v", err)
		returned <- err
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseJanitor)
	select {
	case err := <-returned:
		if err != nil {
			t.Errorf("shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not finish")
	}
	waitShutdownSignal(t, janitorStopped, "janitor exit")
}

func TestServerListenFailureStopsAndWaitsForJanitor(t *testing.T) {
	started := make(chan struct{})
	stopped := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := serve(ctx, &http.Server{Addr: "127.0.0.1:-1"}, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
		close(stopped)
	})
	if err == nil {
		t.Fatal("invalid listen address succeeded")
	}
	waitShutdownSignal(t, started, "janitor start")
	select {
	case <-stopped:
	default:
		t.Error("returned from listen failure before janitor stopped")
	}
}

func waitShutdownSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}
