package ingest

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"sismo-monitor/internal/alert"
)

func TestEMSCMessageMapping(t *testing.T) {
	client := NewEMSCClient(nil)

	// Mock raw JSON payload from EMSC WS
	jsonPayload := `{
		"action": "create",
		"data": {
			"type": "Feature",
			"properties": {
				"unid": "20260710abc",
				"time": "2026-07-10T16:20:00.0Z",
				"mag": 5.8,
				"depth": 25.0,
				"flynn_region": "CARIBBEAN SEA",
				"lat": 10.80,
				"lon": -66.50
			},
			"geometry": {
				"type": "Point",
				"coordinates": [-66.50, 10.80]
			}
		}
	}`

	var msg alertMessage
	if err := json.Unmarshal([]byte(jsonPayload), &msg); err != nil {
		t.Fatalf("Failed to parse mock message: %v", err)
	}

	sismo := client.mapMessageToSismo(msg)

	if sismo.ID != "emsc-20260710abc" {
		t.Errorf("Expected ID 'emsc-20260710abc', got %q", sismo.ID)
	}
	if sismo.Source != "EMSC" {
		t.Errorf("Expected Source 'EMSC', got %q", sismo.Source)
	}
	if sismo.Magnitude != 5.8 {
		t.Errorf("Expected Magnitude 5.8, got %.1f", sismo.Magnitude)
	}
	if sismo.Depth != 25.0 {
		t.Errorf("Expected Depth 25.0, got %.1f", sismo.Depth)
	}
	if sismo.Location != "CARIBBEAN SEA" {
		t.Errorf("Expected location 'CARIBBEAN SEA', got %q", sismo.Location)
	}
	if sismo.Distance <= 0.0 {
		t.Errorf("Expected distance calculated, got %.1f", sismo.Distance)
	}
	if sismo.GridCell == "" || sismo.GridCell == "OUT_OF_BOUNDS" {
		t.Errorf("Expected valid GridCell, got %q", sismo.GridCell)
	}
}

func TestEMSCReconnection(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	var connectionCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connectionCount.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("Upgrade error: %v", err)
			return
		}
		// Immediately close connection to trigger client reconnect
		if err := conn.Close(); err != nil {
			t.Errorf("close EMSC test connection: %v", err)
		}
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)

	client := NewEMSCClient(nil)
	client.url = wsURL
	client.reconnectDelay = 1 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := make(chan alert.Sismo, 10)
	fastOut := make(chan alert.Sismo, 10)

	// Run Start in background
	go client.Start(ctx, out, fastOut)

	// Wait briefly to allow reconnection attempts
	time.Sleep(50 * time.Millisecond)
	cancel()

	if count := connectionCount.Load(); count < 2 {
		t.Errorf("Expected at least 2 connection attempts, got %d", count)
	}
}

func TestEMSCImmediateCloseAppliesExponentialBackoff(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	var connectionCount atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connectionCount.Add(1)
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		if err := conn.Close(); err != nil {
			t.Errorf("close EMSC test connection: %v", err)
		}
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)

	client := NewEMSCClient(nil)
	client.url = wsURL
	client.reconnectDelay = 30 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		client.Start(ctx, make(chan alert.Sismo, 10), nil)
	}()

	// With 30ms -> 60ms -> 120ms backoff on immediate disconnect, 150ms allows 2-4 attempts (not a spin-loop).
	time.Sleep(150 * time.Millisecond)
	cancel()
	<-done

	count := connectionCount.Load()
	if count < 2 || count > 4 {
		t.Errorf("Expected 2..4 connection attempts under backoff, got %d", count)
	}
}

func TestEMSCOutOfBoundsFiltering(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("Upgrade error: %v", err)
			return
		}
		defer func() {
			if err := conn.Close(); err != nil {
				t.Errorf("close EMSC test connection: %v", err)
			}
		}()

		msgInBounds := `{
			"action": "create",
			"data": {
				"properties": {
					"unid": "20260710xyz",
					"time": "2026-07-10T16:20:00.0Z",
					"mag": 4.5,
					"depth": 10.0,
					"flynn_region": "VENEZUELA",
					"lat": 10.80,
					"lon": -66.50
				}
			}
		}`

		msgOutOfBounds := `{
			"action": "create",
			"data": {
				"properties": {
					"unid": "20260710out",
					"time": "2026-07-10T16:22:00.0Z",
					"mag": 6.2,
					"depth": 15.0,
					"flynn_region": "JAPAN",
					"lat": 35.0,
					"lon": 135.0
				}
			}
		}`

		if err := conn.WriteMessage(websocket.TextMessage, []byte(msgInBounds)); err != nil {
			t.Errorf("write in-bounds EMSC message: %v", err)
		}
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msgOutOfBounds)); err != nil {
			t.Errorf("write out-of-bounds EMSC message: %v", err)
		}

		// Keep connection open until client disconnects or test cancels
		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)

	client := NewEMSCClient(nil)
	client.url = wsURL
	client.reconnectDelay = 1 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := make(chan alert.Sismo, 10)
	fastOut := make(chan alert.Sismo, 10)
	go client.Start(ctx, out, fastOut)

	time.Sleep(100 * time.Millisecond)

	if len(out) != 1 {
		t.Fatalf("Expected exactly 1 event dispatched, got %d", len(out))
	}

	ev := <-out
	if ev.ID != "emsc-20260710xyz" {
		t.Errorf("Expected event ID 'emsc-20260710xyz', got %q", ev.ID)
	}
}

func TestEMSCDualChannel_FastOutReceivesInBoundsEvent(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("Upgrade error: %v", err)
			return
		}
		defer func() {
			if err := conn.Close(); err != nil {
				t.Errorf("close EMSC test connection: %v", err)
			}
		}()

		msgInBounds := `{
			"action": "create",
			"data": {
				"properties": {
					"unid": "dual-1",
					"time": "2026-07-10T16:20:00.0Z",
					"mag": 5.5,
					"depth": 10.0,
					"flynn_region": "VENEZUELA",
					"lat": 10.80,
					"lon": -66.50
				}
			}
		}`
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msgInBounds)); err != nil {
			t.Errorf("write EMSC test message: %v", err)
		}

		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)
	client := NewEMSCClient(nil)
	client.url = wsURL
	client.reconnectDelay = 1 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := make(chan alert.Sismo, 10)
	fastOut := make(chan alert.Sismo, 10)
	go client.Start(ctx, out, fastOut)

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if len(out) >= 1 && len(fastOut) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if len(out) < 1 {
		t.Errorf("Expected out channel to receive event, got %d", len(out))
	}
	if len(fastOut) < 1 {
		t.Errorf("Expected fastOut channel to receive event, got %d", len(fastOut))
	}
	if got := <-fastOut; got.ID != "emsc-dual-1" {
		t.Errorf("Expected fastOut event ID 'emsc-dual-1', got %q", got.ID)
	}
}

func TestEMSCDualChannel_FastOutFullDropsToFastPathOnly(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("Upgrade error: %v", err)
			return
		}
		defer func() {
			if err := conn.Close(); err != nil {
				t.Errorf("close EMSC test connection: %v", err)
			}
		}()

		msgInBounds := `{
			"action": "create",
			"data": {
				"properties": {
					"unid": "drop-1",
					"time": "2026-07-10T16:20:00.0Z",
					"mag": 5.5,
					"depth": 10.0,
					"flynn_region": "VENEZUELA",
					"lat": 10.80,
					"lon": -66.50
				}
			}
		}`
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msgInBounds)); err != nil {
			t.Errorf("write EMSC test message: %v", err)
		}

		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)
	client := NewEMSCClient(nil)
	client.url = wsURL
	client.reconnectDelay = 1 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := make(chan alert.Sismo, 10)
	// fastOut is full from the start — every send must drop on the default branch
	fastOut := make(chan alert.Sismo, 1)
	fastOut <- alert.Sismo{ID: "prefilled"}

	go client.Start(ctx, out, fastOut)

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if len(out) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if len(out) < 1 {
		t.Errorf("Expected out channel to receive event even when fastOut is full, got %d", len(out))
	}
	if len(fastOut) != 1 {
		t.Errorf("Expected fastOut to remain at capacity 1 (no overflow), got %d", len(fastOut))
	}
	if got := <-fastOut; got.ID != "prefilled" {
		t.Errorf("Expected prefilled event in fastOut, got %q", got.ID)
	}
}

func TestEMSCDualChannel_NilFastOutIsNoOp(t *testing.T) {
	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool { return true },
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Logf("Upgrade error: %v", err)
			return
		}
		defer func() {
			if err := conn.Close(); err != nil {
				t.Errorf("close EMSC test connection: %v", err)
			}
		}()

		msgInBounds := `{
			"action": "create",
			"data": {
				"properties": {
					"unid": "nilfast-1",
					"time": "2026-07-10T16:20:00.0Z",
					"mag": 5.5,
					"depth": 10.0,
					"flynn_region": "VENEZUELA",
					"lat": 10.80,
					"lon": -66.50
				}
			}
		}`
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msgInBounds)); err != nil {
			t.Errorf("write EMSC test message: %v", err)
		}

		select {
		case <-r.Context().Done():
		case <-time.After(500 * time.Millisecond):
		}
	}))
	defer server.Close()

	wsURL := strings.Replace(server.URL, "http://", "ws://", 1)
	client := NewEMSCClient(nil)
	client.url = wsURL
	client.reconnectDelay = 1 * time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	out := make(chan alert.Sismo, 10)
	// fastOut is nil — Start must not block
	go client.Start(ctx, out, nil)

	deadline := time.Now().Add(1 * time.Second)
	for time.Now().Before(deadline) {
		if len(out) >= 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if len(out) < 1 {
		t.Errorf("Expected out channel to receive event when fastOut is nil, got %d", len(out))
	}
}
