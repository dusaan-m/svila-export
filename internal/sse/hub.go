package sse

import (
	"bytes"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultHeartbeatInterval is the keep-alive ping interval for SSE streams.
	DefaultHeartbeatInterval = 20 * time.Second
	// DefaultBufferSize is the per-subscriber message buffer capacity.
	DefaultBufferSize = 64
)

type Client struct {
	C chan []byte
}

type Hub struct {
	HeartbeatInterval time.Duration
	BufferSize        int

	mu        sync.RWMutex
	clients   map[string]map[*Client]struct{}
	done      chan struct{}
	closeOnce sync.Once
	closed    bool
}

func NewHub() *Hub {
	return &Hub{
		HeartbeatInterval: DefaultHeartbeatInterval,
		BufferSize:        DefaultBufferSize,
		clients:           make(map[string]map[*Client]struct{}),
		done:              make(chan struct{}),
	}
}

func FormatMessage(event, data string) []byte {
	var buf bytes.Buffer

	cleanEvent := strings.Map(func(r rune) rune {
		if r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, event)
	if cleanEvent != "" {
		buf.WriteString("event: ")
		buf.WriteString(cleanEvent)
		buf.WriteByte('\n')
	}

	normalized := strings.ReplaceAll(data, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		buf.WriteString("data: ")
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	buf.WriteByte('\n')
	return buf.Bytes()
}

// If the hub is already closed, Subscribe returns a client with a closed channel.
func (h *Hub) Subscribe(userID string) (*Client, func()) {
	bufSize := h.BufferSize
	if bufSize <= 0 {
		bufSize = DefaultBufferSize
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	if h.closed {
		closedCh := make(chan []byte)
		close(closedCh)
		return &Client{C: closedCh}, func() {}
	}

	if h.clients == nil {
		h.clients = make(map[string]map[*Client]struct{})
	}
	set := h.clients[userID]
	if set == nil {
		set = make(map[*Client]struct{})
		h.clients[userID] = set
	}

	client := &Client{C: make(chan []byte, bufSize)}
	set[client] = struct{}{}

	var once sync.Once
	unsubscribe := func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if userSet := h.clients[userID]; userSet != nil {
				delete(userSet, client)
				if len(userSet) == 0 {
					delete(h.clients, userID)
				}
			}
		})
	}
	return client, unsubscribe
}

func (h *Hub) Publish(userID, event, data string) {
	msg := FormatMessage(event, data)

	h.mu.RLock()
	defer h.mu.RUnlock()

	if h.closed || h.clients == nil {
		return
	}
	for client := range h.clients[userID] {
		select {
		case client.C <- msg:
		default:
			// Drop on full buffer so slow mobile clients never stall transfer workers.
		}
	}
}

func (h *Hub) Close() {
	h.closeOnce.Do(func() {
		h.mu.Lock()
		h.closed = true
		h.clients = nil
		h.mu.Unlock()
		if h.done != nil {
			close(h.done)
		}
	})
}

func (h *Hub) ServeHTTPForUser(w http.ResponseWriter, r *http.Request, userID string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		// Non-fatal: continue with server's default write deadline if clearing is unsupported.
		_ = err
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	client, unsubscribe := h.Subscribe(userID)
	defer unsubscribe()

	writeFrame := func(payload []byte) bool {
		if _, err := w.Write(payload); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	// Advise EventSource reconnect delay and send an initial ping so mobile clients mark the stream open.
	if !writeFrame([]byte("retry: 3000\n")) {
		return
	}
	if !writeFrame(FormatMessage("ping", strconv.FormatInt(time.Now().Unix(), 10))) {
		return
	}

	hb := h.HeartbeatInterval
	if hb <= 0 {
		hb = DefaultHeartbeatInterval
	}
	ticker := time.NewTicker(hb)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-h.done:
			return
		case msg, open := <-client.C:
			if !open {
				return
			}
			if !writeFrame(msg) {
				return
			}
		case <-ticker.C:
			if !writeFrame(FormatMessage("ping", strconv.FormatInt(time.Now().Unix(), 10))) {
				return
			}
		}
	}
}
