package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"sismo-monitor/internal/alert"
)

func TestUSGSClientParsingAndFiltering(t *testing.T) {
	// Mock GeoJSON response.
	// Contains:
	// 1. One event inside Venezuela (Lat: 10.5, Lon: -66.9)
	// 2. One event outside Venezuela (Lat: 40.7128, Lon: -74.0060)
	mockGeoJSON := `{
		"type": "FeatureCollection",
		"features": [
			{
				"type": "Feature",
				"properties": {
					"mag": 3.2,
					"place": "10km N of Caracas, Venezuela",
					"time": 1720645000000,
					"url": "https://earthquake.usgs.gov/event1",
					"detail": "https://earthquake.usgs.gov/detail1",
					"title": "M 3.2 - 10km N of Caracas"
				},
				"geometry": {
					"type": "Point",
					"coordinates": [-66.9, 10.5, 12.4]
				},
				"id": "us1000abc"
			},
			{
				"type": "Feature",
				"properties": {
					"mag": 4.5,
					"place": "New York, USA",
					"time": 1720646000000,
					"url": "https://earthquake.usgs.gov/event2",
					"detail": "https://earthquake.usgs.gov/detail2",
					"title": "M 4.5 - New York"
				},
				"geometry": {
					"type": "Point",
					"coordinates": [-74.0060, 40.7128, 5.0]
				},
				"id": "us1000def"
			}
		]
	}`

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(mockGeoJSON)); err != nil {
			t.Errorf("write USGS response: %v", err)
		}
	}))
	defer ts.Close()

	client := NewUSGSClient(ts.URL, nil, nil)
	events, err := client.Fetch(context.Background())
	if err != nil {
		t.Fatalf("Fetch failed: %v", err)
	}

	// The New York event should be filtered out because it is OUT_OF_BOUNDS.
	if len(events) != 1 {
		t.Fatalf("Expected 1 event (Venezuelan only), got %d", len(events))
	}

	e := events[0]
	if e.ID != "usgs-us1000abc" {
		t.Errorf("Expected ID 'usgs-us1000abc', got %q", e.ID)
	}
	if e.Magnitude != 3.2 {
		t.Errorf("Expected Magnitude 3.2, got %.1f", e.Magnitude)
	}
	if e.Latitude != 10.5 || e.Longitude != -66.9 {
		t.Errorf("Expected Lat/Lon (10.5, -66.9), got (%.2f, %.2f)", e.Latitude, e.Longitude)
	}
	if e.Depth != 12.4 {
		t.Errorf("Expected Depth 12.4, got %.1f", e.Depth)
	}
	if e.Location != "10km N of Caracas, Venezuela" {
		t.Errorf("Expected Place '10km N of Caracas, Venezuela', got %q", e.Location)
	}
	if e.GridCell == "" || e.GridCell == "OUT_OF_BOUNDS" {
		t.Errorf("Expected valid GridCell, got %q", e.GridCell)
	}
}

func TestUSGSClientDeduplication(t *testing.T) {
	mockGeoJSON := `{
		"type": "FeatureCollection",
		"features": [
			{
				"type": "Feature",
				"properties": {
					"mag": 2.8,
					"place": "Maracaibo, Venezuela",
					"time": 1720645000000,
					"url": "https://earthquake.usgs.gov/event1",
					"detail": "https://earthquake.usgs.gov/detail1",
					"title": "M 2.8 - Maracaibo"
				},
				"geometry": {
					"type": "Point",
					"coordinates": [-71.6, 10.6, 10.0]
				},
				"id": "us123"
			}
		]
	}`

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(mockGeoJSON)); err != nil {
			t.Errorf("write USGS response: %v", err)
		}
	}))
	defer ts.Close()

	client := NewUSGSClient(ts.URL, nil, nil)
	out := make(chan alert.Sismo, 10)

	// First fetch should dispatch the event
	if err := client.fetchAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("first USGS fetch: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected 1 event dispatched, got %d", len(out))
	}
	<-out

	// Second fetch should deduplicate it
	if err := client.fetchAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("second USGS fetch: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Expected 0 events dispatched (deduplicated), got %d", len(out))
	}
}

func TestUSGSClientConditionalGet304(t *testing.T) {
	mockGeoJSON := `{
		"type": "FeatureCollection",
		"features": [
			{
				"type": "Feature",
				"properties": {
					"mag": 3.1,
					"place": "La Guaira, Venezuela",
					"time": 1720645000000
				},
				"geometry": {
					"type": "Point",
					"coordinates": [-66.93, 10.60, 10.0]
				},
				"id": "us304"
			}
		]
	}`

	var requests int
	var seenIfNoneMatch string
	var seenIfModifiedSince string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"usgs-v1"`)
			w.Header().Set("Last-Modified", "Mon, 01 Jan 2026 00:00:00 GMT")
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte(mockGeoJSON)); err != nil {
				t.Errorf("write USGS response: %v", err)
			}
			return
		}
		seenIfNoneMatch = r.Header.Get("If-None-Match")
		seenIfModifiedSince = r.Header.Get("If-Modified-Since")
		w.WriteHeader(http.StatusNotModified)
	}))
	defer ts.Close()

	client := NewUSGSClient(ts.URL, nil, nil)
	out := make(chan alert.Sismo, 10)

	if err := client.fetchAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("First fetchAndDispatch failed: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected 1 event on first fetch, got %d", len(out))
	}
	<-out

	if err := client.fetchAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("Second fetchAndDispatch (304) failed: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Expected 0 events on 304 response, got %d", len(out))
	}
	if seenIfNoneMatch != `"usgs-v1"` {
		t.Errorf("Expected If-None-Match '\"usgs-v1\"', got %q", seenIfNoneMatch)
	}
	if seenIfModifiedSince != "Mon, 01 Jan 2026 00:00:00 GMT" {
		t.Errorf("Expected If-Modified-Since header, got %q", seenIfModifiedSince)
	}
}

func TestUSGSClientDispatchesRevision(t *testing.T) {
	v1 := `{"type":"FeatureCollection","features":[{"type":"Feature","id":"usrev1","properties":{"mag":2.8,"place":"Maracaibo, Venezuela","time":1720645000000},"geometry":{"type":"Point","coordinates":[-71.6,10.6,10.0]}}]}`
	v2 := `{"type":"FeatureCollection","features":[{"type":"Feature","id":"usrev1","properties":{"mag":3.0,"place":"Maracaibo, Venezuela","time":1720645000000},"geometry":{"type":"Point","coordinates":[-71.6,10.6,10.0]}}]}`
	var revised atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		payload := v1
		if revised.Load() {
			payload = v2
		}
		if _, err := w.Write([]byte(payload)); err != nil {
			t.Errorf("write USGS response: %v", err)
		}
	}))
	defer ts.Close()

	client := NewUSGSClient(ts.URL, nil, nil)
	out := make(chan alert.Sismo, 10)

	if err := client.fetchAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("first fetchAndDispatch failed: %v", err)
	}
	<-out

	if err := client.fetchAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("repeat fetchAndDispatch failed: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Expected 0 events on unchanged repeat, got %d", len(out))
	}

	revised.Store(true)
	if err := client.fetchAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("revised fetchAndDispatch failed: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected 1 event for revised magnitude, got %d", len(out))
	}
	if got := <-out; got.Magnitude != 3.0 {
		t.Errorf("Expected revised magnitude 3.0, got %.1f", got.Magnitude)
	}
}
