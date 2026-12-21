package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

const pgNotifyChannel = "relief_events"

type sseMessage struct {
	Event string
	Toast string
}

func formatNotifyPayload(toast string) string {
	toast = strings.TrimSpace(strings.ReplaceAll(toast, "\n", " "))
	if toast == "" {
		return "state_changed"
	}
	return "state_changed|" + toast
}

func parseNotifyPayload(raw string) sseMessage {
	if raw == "" {
		return sseMessage{Event: "state_changed"}
	}
	if idx := strings.IndexByte(raw, '|'); idx != -1 {
		ev := raw[:idx]
		if ev == "" {
			ev = "state_changed"
		}
		return sseMessage{Event: ev, Toast: raw[idx+1:]}
	}
	return sseMessage{Event: raw}
}

type sseHub struct {
	mu         sync.RWMutex
	clients    map[chan string]struct{}
	msgClients map[chan sseMessage]struct{}
	metrics    *metrics
}

func newSSEHub(m *metrics) *sseHub {
	return &sseHub{
		clients:    make(map[chan string]struct{}),
		msgClients: make(map[chan sseMessage]struct{}),
		metrics:    m,
	}
}

func (h *sseHub) updateClientCountLocked() {
	if h.metrics != nil {
		h.metrics.sseClients.Store(int64(len(h.clients) + len(h.msgClients)))
	}
}

func (h *sseHub) subscribe() (chan string, func()) {
	ch := make(chan string, 16)
	h.mu.Lock()
	h.clients[ch] = struct{}{}
	h.updateClientCountLocked()
	h.mu.Unlock()

	return ch, func() {
		h.mu.Lock()
		delete(h.clients, ch)
		h.updateClientCountLocked()
		h.mu.Unlock()
	}
}

func (h *sseHub) subscribeMessages() (chan sseMessage, func()) {
	ch := make(chan sseMessage, 16)
	h.mu.Lock()
	h.msgClients[ch] = struct{}{}
	h.updateClientCountLocked()
	h.mu.Unlock()

	return ch, func() {
		h.mu.Lock()
		delete(h.msgClients, ch)
		h.updateClientCountLocked()
		h.mu.Unlock()
	}
}

// broadcast sends an event name to all connected SSE clients without blocking.
func (h *sseHub) broadcast(event string) {
	h.broadcastMessage(parseNotifyPayload(event))
}

func (h *sseHub) broadcastMessage(msg sseMessage) {
	if msg.Event == "" {
		msg.Event = "state_changed"
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.clients {
		select {
		case ch <- msg.Event:
		default:
		}
	}
	for ch := range h.msgClients {
		select {
		case ch <- msg:
		default:
		}
	}
}

func (h *sseHub) serveHTTP(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch, unsubscribe := h.subscribeMessages()
	defer unsubscribe()

	// Send an initial comment so the browser opens the stream immediately.
	if _, err := w.Write([]byte(": connected\n\n")); err != nil {
		return
	}
	flusher.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			dataMap := map[string]string{
				"ts": time.Now().UTC().Format(time.RFC3339),
			}
			if msg.Toast != "" {
				dataMap["toast"] = msg.Toast
			}
			payload, _ := json.Marshal(dataMap)
			if _, err := w.Write([]byte("event: " + msg.Event + "\ndata: " + string(payload) + "\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := w.Write([]byte(": ping\n\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// runPostgresListener keeps a dedicated PostgreSQL connection listening on
// relief_events so commits from any API replica fan out to this instance's SSE clients.
func runPostgresListener(ctx context.Context, dsn string, hub *sseHub, m *metrics, logger *slog.Logger) {
	for {
		if ctx.Err() != nil {
			logger.Info("pg_listener_stopped")
			return
		}

		conn, err := pgx.Connect(ctx, dsn)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			m.pgNotifyReconnect.Add(1)
			logger.Warn("pg_listener_connect_failed", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}

		if _, err := conn.Exec(ctx, "LISTEN "+pgNotifyChannel); err != nil {
			_ = conn.Close(context.Background())
			if ctx.Err() != nil {
				return
			}
			m.pgNotifyReconnect.Add(1)
			logger.Warn("pg_listener_listen_failed", "error", err)
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}

		logger.Info("pg_listener_connected", "channel", pgNotifyChannel)
		for {
			notification, err := conn.WaitForNotification(ctx)
			if err != nil {
				_ = conn.Close(context.Background())
				if ctx.Err() != nil {
					logger.Info("pg_listener_stopped")
					return
				}
				m.pgNotifyReconnect.Add(1)
				logger.Warn("pg_listener_disconnected", "error", err)
				break
			}
			m.pgNotifyReceived.Add(1)
			hub.broadcastMessage(parseNotifyPayload(notification.Payload))
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(1 * time.Second):
		}
	}
}
