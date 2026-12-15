package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// SIGTERM (here: the context) lets a request in flight finish, ends streams
// through drain, and returns without an error (#18).
func TestShutdownDrainsRequests(t *testing.T) {
	stop := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(400 * time.Millisecond)
		fmt.Fprint(w, "done")
	})
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		select {
		case <-stop:
		case <-r.Context().Done():
		}
	})
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, ln, mux, func() { close(stop) }, serveConfig{writeTimeout: time.Minute, shutdownTimeout: 3 * time.Second})
	}()
	base := "http://" + ln.Addr().String()

	stream, err := http.Get(base + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	slow := make(chan string, 1)
	go func() {
		res, err := http.Get(base + "/slow")
		if err != nil {
			slow <- err.Error()
			return
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		slow <- string(b)
	}()
	time.Sleep(100 * time.Millisecond) // the slow request is in its handler
	cancel()

	if got := <-slow; got != "done" {
		t.Errorf("the request in flight: %q, want done", got)
	}
	if _, err := io.ReadAll(stream.Body); err != nil {
		t.Errorf("the stream did not end cleanly: %v", err)
	}
	select {
	case err := <-served:
		if err != nil {
			t.Errorf("serve: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not return after shutdown")
	}
	if _, err := http.Get(base + "/slow"); err == nil {
		t.Error("the server still accepts connections after shutdown")
	}
}

// A client that never finishes its request headers is disconnected.
func TestSlowHeadersAreCutOff(t *testing.T) {
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serve(ctx, ln, http.NotFoundHandler(), func() {}, serveConfig{readHeaderTimeout: 200 * time.Millisecond, shutdownTimeout: time.Second}) //nolint:errcheck

	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: x\r\n")     // and never the final blank line
	conn.SetReadDeadline(time.Now().Add(3 * time.Second)) //nolint:errcheck
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err == nil && !strings.Contains(line, "408") {
		t.Fatalf("got %q, want the connection closed or 408", line)
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("the server kept a connection with unfinished headers open")
	}
}

// A stream outlives the write and read timeouts when its handler clears them.
func TestStreamsOutliveTheTimeouts(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		rc.SetWriteDeadline(time.Time{}) //nolint:errcheck
		rc.SetReadDeadline(time.Time{})  //nolint:errcheck
		for i := 0; i < 4; i++ {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
			fmt.Fprintf(w, "tick %d\n", i)
			w.(http.Flusher).Flush()
		}
	})
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go serve(ctx, ln, mux, func() {}, serveConfig{readTimeout: 300 * time.Millisecond, writeTimeout: 300 * time.Millisecond, shutdownTimeout: time.Second}) //nolint:errcheck

	res, err := http.Get("http://" + ln.Addr().String() + "/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if !strings.Contains(string(b), "tick 3") {
		t.Fatalf("the stream was cut: %q", b)
	}
}
