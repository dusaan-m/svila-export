package sse

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFormatMessageMultiLineHTML(t *testing.T) {
	html := "<div class=\"card\">\r\n  <span>50%</span>\r</div>"
	got := string(FormatMessage("job-progress-123\n", html))
	want := "event: job-progress-123\n" +
		"data: <div class=\"card\">\n" +
		"data:   <span>50%</span>\n" +
		"data: </div>\n\n"
	if got != want {
		t.Fatalf("FormatMessage mismatch:\ngot:\n%q\nwant:\n%q", got, want)
	}
}

func TestHubUserIsolationAndConcurrency(t *testing.T) {
	hub := NewHub()
	defer hub.Close()

	c1, u1 := hub.Subscribe("user-a")
	defer u1()
	c2, u2 := hub.Subscribe("user-b")
	defer u2()

	hub.Publish("user-a", "job-progress-1", "<p>hello\nworld</p>")

	select {
	case msg := <-c1.C:
		if !strings.Contains(string(msg), "event: job-progress-1\ndata: <p>hello\ndata: world</p>\n\n") {
			t.Fatalf("unexpected message for user-a: %q", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for user-a SSE message")
	}

	select {
	case msg := <-c2.C:
		t.Fatalf("user-b received event meant for user-a: %q", msg)
	default:
	}

	// Concurrent subscribe/publish/unsubscribe under -race
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, unsub := hub.Subscribe("race-user")
			defer unsub()
			hub.Publish("race-user", "ev", "line1\nline2")
			select {
			case <-c.C:
			default:
			}
		}(i)
	}
	wg.Wait()
}

func TestHubServeHTTPHeartbeatAndClose(t *testing.T) {
	hub := NewHub()
	hub.HeartbeatInterval = 25 * time.Millisecond

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hub.ServeHTTPForUser(w, r, "user-1")
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("GET SSE: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("unexpected Content-Type %q", ct)
	}
	if xab := resp.Header.Get("X-Accel-Buffering"); xab != "no" {
		t.Fatalf("expected X-Accel-Buffering=no, got %q", xab)
	}

	reader := bufio.NewReader(resp.Body)
	linesCh := make(chan string, 32)
	doneRead := make(chan struct{})
	go func() {
		defer close(doneRead)
		for {
			line, readErr := reader.ReadString('\n')
			if line != "" {
				linesCh <- line
			}
			if readErr != nil {
				return
			}
		}
	}()

	// Wait for initial ping + published event + heartbeat ping
	var seenRetry, seenPing, seenCustom bool
	hub.Publish("user-1", "job-card-9", "<div>ok</div>")

	deadline := time.After(1500 * time.Millisecond)
	pingCount := 0
	for !(seenRetry && seenPing && seenCustom && pingCount >= 2) {
		select {
		case line := <-linesCh:
			if strings.HasPrefix(line, "retry: 3000") {
				seenRetry = true
			}
			if strings.HasPrefix(line, "event: ping") {
				seenPing = true
				pingCount++
			}
			if strings.HasPrefix(line, "event: job-card-9") {
				seenCustom = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE frames (retry=%v ping=%v custom=%v pingCount=%d)",
				seenRetry, seenPing, seenCustom, pingCount)
		}
	}

	// Closing the hub must unblock the server handler promptly.
	hub.Close()
	select {
	case <-doneRead:
	case <-time.After(time.Second):
		t.Fatal("hub.Close() did not terminate open SSE response")
	}

	// Subscribing after Close returns an already-closed channel.
	closedClient, unsub := hub.Subscribe("user-1")
	defer unsub()
	if _, open := <-closedClient.C; open {
		t.Fatal("expected closed channel when subscribing to closed hub")
	}
}
