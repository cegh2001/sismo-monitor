package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"sismo-monitor/internal/alert"
)

func TestHandleTestAlert(t *testing.T) {
	t.Run("Valid POST Request", func(t *testing.T) {
		out := make(chan alert.Sismo, 10)
		server := NewSimulationServer("8080", out, nil, nil)

		payload := TestAlertPayload{
			Magnitude: 5.5,
			Latitude:  10.60,
			Longitude: -66.93,
			Depth:     15.0,
			Location:  "La Guaira Test",
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "/test-alert", bytes.NewBuffer(body))
		w := httptest.NewRecorder()

		server.handleTestAlert(w, req)

		resp := w.Result()
		t.Cleanup(func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close simulation response: %v", err)
			}
		})

		if resp.StatusCode != http.StatusOK {
			t.Errorf("Expected status code 200, got %d", resp.StatusCode)
		}

		// Verify event was pushed to the channel
		select {
		case sismo := <-out:
			if sismo.Magnitude != 5.5 {
				t.Errorf("Expected magnitude 5.5, got %.1f", sismo.Magnitude)
			}
			if sismo.Location != "La Guaira Test" {
				t.Errorf("Expected location 'La Guaira Test', got %q", sismo.Location)
			}
			if sismo.Source != "Simulation" {
				t.Errorf("Expected source 'Simulation', got %q", sismo.Source)
			}
		default:
			t.Fatal("Expected sismo event in channel, but got none")
		}
	})

	t.Run("Method Not Allowed", func(t *testing.T) {
		out := make(chan alert.Sismo, 10)
		server := NewSimulationServer("8080", out, nil, nil)

		req := httptest.NewRequest(http.MethodGet, "/test-alert", nil)
		w := httptest.NewRecorder()

		server.handleTestAlert(w, req)

		resp := w.Result()
		t.Cleanup(func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close simulation response: %v", err)
			}
		})

		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("Expected status code 405, got %d", resp.StatusCode)
		}
	})

	t.Run("Invalid JSON", func(t *testing.T) {
		out := make(chan alert.Sismo, 10)
		server := NewSimulationServer("8080", out, nil, nil)

		req := httptest.NewRequest(http.MethodPost, "/test-alert", bytes.NewBufferString("{invalid-json"))
		w := httptest.NewRecorder()

		server.handleTestAlert(w, req)

		resp := w.Result()
		t.Cleanup(func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close simulation response: %v", err)
			}
		})

		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("Expected status code 400, got %d", resp.StatusCode)
		}
	})

	t.Run("Invalid Magnitude", func(t *testing.T) {
		out := make(chan alert.Sismo, 10)
		server := NewSimulationServer("8080", out, nil, nil)

		payload := TestAlertPayload{
			Magnitude: -1.0,
			Latitude:  10.60,
			Longitude: -66.93,
		}
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal payload: %v", err)
		}

		req := httptest.NewRequest(http.MethodPost, "/test-alert", bytes.NewBuffer(body))
		w := httptest.NewRecorder()

		server.handleTestAlert(w, req)

		resp := w.Result()
		t.Cleanup(func() {
			if err := resp.Body.Close(); err != nil {
				t.Errorf("close simulation response: %v", err)
			}
		})

		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("Expected status code 400, got %d", resp.StatusCode)
		}
	})
}

func TestSimulationServerGracefulShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Failed to allocate free port: %v", err)
	}
	port := fmt.Sprintf("%d", ln.Addr().(*net.TCPAddr).Port)
	if err := ln.Close(); err != nil {
		t.Fatalf("close listener: %v", err)
	}

	server := NewSimulationServer(port, make(chan alert.Sismo, 10), nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		errCh <- server.Start(ctx)
	}()

	healthURL := fmt.Sprintf("http://127.0.0.1:%s/health", port)
	deadline := time.Now().Add(2 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, err := http.Get(healthURL)
		if err == nil {
			if closeErr := resp.Body.Close(); closeErr != nil {
				t.Errorf("close health response: %v", closeErr)
			}
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("SimulationServer did not become ready on %s", healthURL)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Expected clean shutdown with nil error, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Timed out waiting for SimulationServer.Start to exit after cancel")
	}
}
