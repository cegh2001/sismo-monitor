package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"sismo-monitor/internal/alert"
)

const sampleSGCFeedJSON = `{
	"type": "FeatureCollection",
	"features": [
		{
			"type": "Feature",
			"id": "SGC2026outcol",
			"geometry": {
				"type": "Point",
				"coordinates": [4.51, -74.18, 12.0]
			},
			"properties": {
				"mag": 3.4,
				"place": "Bogota, Colombia",
				"closerTowns": "Bogota a 5 km",
				"utcTime": "2026-12-20 12:00",
				"localTime": "2026-12-20 07:00"
			}
		},
		{
			"type": "Feature",
			"id": "SGC2026yyuqoz",
			"geometry": {
				"type": "Point",
				"coordinates": [7.0822, -71.9000, 0.0]
			},
			"properties": {
				"mag": 2.2,
				"place": "Venezuela - Colombia, Región Fronteriza",
				"closerTowns": "Saravena (Arauca) a 15 km",
				"utcTime": "2026-12-20 10:42",
				"localTime": "2026-12-20 05:42"
			}
		},
		{
			"type": "Feature",
			"id": "SGC2026venlocal",
			"geometry": {
				"type": "Point",
				"coordinates": [9.02, -70.57, 18.5]
			},
			"properties": {
				"mag": 3.8,
				"place": "Venezuela",
				"closerTowns": "Trujillo ( Venezuela) a 41 km, Barinas ( Venezuela) a 58 km",
				"utcTime": "",
				"localTime": "2026-12-20 08:15"
			}
		}
	]
}`

func TestParseSGCFeedJSON_Valid(t *testing.T) {
	events, err := parseSGCFeedJSON([]byte(sampleSGCFeedJSON), nil)
	if err != nil {
		t.Fatalf("parseSGCFeedJSON failed: %v", err)
	}

	// Only the 2 events inside Venezuela's bbox should remain (Bogota excluded).
	if len(events) != 2 {
		t.Fatalf("Expected 2 Venezuelan events, got %d", len(events))
	}

	e0 := events[0]
	if e0.ID != "sgc-SGC2026yyuqoz" {
		t.Errorf("Expected ID 'sgc-SGC2026yyuqoz', got %q", e0.ID)
	}
	if e0.Source != "SGC" {
		t.Errorf("Expected Source 'SGC', got %q", e0.Source)
	}
	if e0.Latitude != 7.0822 || e0.Longitude != -71.9000 {
		t.Errorf("Expected [lat,lon] = (7.0822, -71.9000), got (%f, %f)", e0.Latitude, e0.Longitude)
	}
	if e0.Depth != 0.0 {
		t.Errorf("Expected depth 0.0, got %.1f", e0.Depth)
	}
	if e0.Magnitude != 2.2 {
		t.Errorf("Expected magnitude 2.2, got %.1f", e0.Magnitude)
	}
	wantUTC := time.Date(2026, 12, 20, 10, 42, 0, 0, time.UTC)
	if !e0.Time.Equal(wantUTC) {
		t.Errorf("Expected UTC time %v, got %v", wantUTC, e0.Time)
	}

	// Second event tests "Venezuela" location refinement + localTime fallback (UTC-5 -> UTC).
	e1 := events[1]
	if e1.ID != "sgc-SGC2026venlocal" {
		t.Errorf("Expected ID 'sgc-SGC2026venlocal', got %q", e1.ID)
	}
	if e1.Location != "Trujillo, Venezuela (41 km)" {
		t.Errorf("Expected refined location 'Trujillo, Venezuela (41 km)', got %q", e1.Location)
	}
	if e1.Depth != 18.5 {
		t.Errorf("Expected depth 18.5, got %.1f", e1.Depth)
	}
	wantFromLocal := time.Date(2026, 12, 20, 13, 15, 0, 0, time.UTC)
	if !e1.Time.Equal(wantFromLocal) {
		t.Errorf("Expected localTime converted to UTC %v, got %v", wantFromLocal, e1.Time)
	}
}

func TestParseSGCFeedJSON_Invalid(t *testing.T) {
	if _, err := parseSGCFeedJSON([]byte("invalid json"), nil); err == nil {
		t.Error("Expected error for invalid JSON, got nil")
	}
	if _, err := parseSGCFeedJSON([]byte(`{"type":"Feature","features":[]}`), nil); err == nil {
		t.Error("Expected error for non-FeatureCollection GeoJSON type, got nil")
	}
}

func TestParseSGCFeedJSON_EmptyFeaturesIsValid(t *testing.T) {
	events, err := parseSGCFeedJSON([]byte(`{"type":"FeatureCollection","features":[]}`), nil)
	if err != nil {
		t.Fatalf("Expected nil error for empty FeatureCollection, got %v", err)
	}
	if len(events) != 0 {
		t.Errorf("Expected 0 events, got %d", len(events))
	}
}

func TestSGCScraperConditionalGet304(t *testing.T) {
	var requests atomic.Int32
	var seenIfNoneMatch string
	var seenIfModifiedSince string
	var seenUserAgent string
	var seenAccept string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenUserAgent = r.Header.Get("User-Agent")
		seenAccept = r.Header.Get("Accept")
		if requests.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("ETag", `"sgc-v1"`)
			w.Header().Set("Last-Modified", "Mon, 21 Dec 2026 02:26:35 GMT")
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte(sampleSGCFeedJSON)); err != nil {
				t.Errorf("write SGC response: %v", err)
			}
			return
		}
		seenIfNoneMatch = r.Header.Get("If-None-Match")
		seenIfModifiedSince = r.Header.Get("If-Modified-Since")
		w.WriteHeader(http.StatusNotModified)
	}))
	defer ts.Close()

	s := NewSGCScraper(nil)
	s.url = ts.URL

	out := make(chan alert.Sismo, 10)
	if err := s.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("First scrapeAndDispatch failed: %v", err)
	}
	if len(out) != 2 {
		t.Fatalf("Expected 2 events dispatched on first fetch, got %d", len(out))
	}
	<-out
	<-out

	if err := s.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("Second scrapeAndDispatch (304) failed: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Expected 0 events dispatched on 304, got %d", len(out))
	}
	if seenUserAgent != sgcUserAgent {
		t.Errorf("Expected User-Agent %q, got %q", sgcUserAgent, seenUserAgent)
	}
	if seenAccept != "application/json" {
		t.Errorf("Expected Accept 'application/json', got %q", seenAccept)
	}
	if seenIfNoneMatch != `"sgc-v1"` {
		t.Errorf("Expected If-None-Match '\"sgc-v1\"', got %q", seenIfNoneMatch)
	}
	if seenIfModifiedSince != "Mon, 21 Dec 2026 02:26:35 GMT" {
		t.Errorf("Expected If-Modified-Since header, got %q", seenIfModifiedSince)
	}
}

func TestSGCScraperCircuitBreaker(t *testing.T) {
	var hits atomic.Int32
	var shouldFail atomic.Bool
	shouldFail.Store(true)

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if shouldFail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"type":"FeatureCollection","features":[]}`)); err != nil {
			t.Errorf("write SGC response: %v", err)
		}
	}))
	defer ts.Close()

	s := NewSGCScraper(nil)
	s.url = ts.URL
	s.cooldownPeriod = 50 * time.Millisecond

	for i := 0; i < s.maxFails; i++ {
		if _, err := s.Scrape(context.Background()); err == nil {
			t.Fatalf("Expected error on failure %d", i+1)
		}
	}
	if hits.Load() != int32(s.maxFails) {
		t.Fatalf("Expected %d server hits, got %d", s.maxFails, hits.Load())
	}

	// Breaker is OPEN — next call must fail fast without hitting server.
	if _, err := s.Scrape(context.Background()); err == nil {
		t.Fatal("Expected circuit breaker OPEN error, got nil")
	}
	if hits.Load() != int32(s.maxFails) {
		t.Fatalf("Expected no server hit while breaker is OPEN, got %d", hits.Load())
	}

	// After cooldown elapses, a healthy test request transitions HALF_OPEN -> CLOSED.
	time.Sleep(60 * time.Millisecond)
	shouldFail.Store(false)
	if _, err := s.Scrape(context.Background()); err != nil {
		t.Fatalf("Expected HALF_OPEN test request to succeed, got %v", err)
	}
	if s.cbState != cbClosed {
		t.Errorf("Expected breaker state CLOSED after recovery, got %q", s.cbState)
	}
}

func TestSGCScraperDeduplicationRetention(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(sampleSGCFeedJSON)); err != nil {
			t.Errorf("write SGC response: %v", err)
		}
	}))
	defer ts.Close()

	s := NewSGCScraper(nil)
	s.url = ts.URL
	out := make(chan alert.Sismo, 10)

	// Simulate an event seen 3 days ago (older than 24h, younger than 5d feed window).
	s.seenEvents["sgc-SGC2026yyuqoz"] = time.Now().Add(-3 * 24 * time.Hour)

	if err := s.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("scrapeAndDispatch failed: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected only 1 unseen event (3-day-old seen ID retained), got %d", len(out))
	}
	got := <-out
	if got.ID != "sgc-SGC2026venlocal" {
		t.Errorf("Expected 'sgc-SGC2026venlocal', got %q", got.ID)
	}
}

func TestSGCScraperDispatchesRevision(t *testing.T) {
	var version atomic.Int32
	version.Store(1)

	v1 := `{"type":"FeatureCollection","features":[{"type":"Feature","id":"SGC2026rev1","geometry":{"type":"Point","coordinates":[6.89,-72.93,149.0]},"properties":{"mag":2.1,"place":"Santa Bárbara - Santander, Colombia","closerTowns":"Guaca (Santander) a 9 km","utcTime":"2026-12-22 16:26","localTime":"2026-12-22 11:26"}}]}`
	v2 := `{"type":"FeatureCollection","features":[{"type":"Feature","id":"SGC2026rev1","geometry":{"type":"Point","coordinates":[6.89,-72.93,149.0]},"properties":{"mag":2.2,"place":"Santa Bárbara - Santander, Colombia","closerTowns":"Guaca (Santander) a 9 km","utcTime":"2026-12-22 16:26","localTime":"2026-12-22 11:26"}}]}`

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		payload := v1
		if version.Load() == 2 {
			payload = v2
		}
		if _, err := w.Write([]byte(payload)); err != nil {
			t.Errorf("write SGC response: %v", err)
		}
	}))
	defer ts.Close()

	s := NewSGCScraper(nil)
	s.url = ts.URL
	out := make(chan alert.Sismo, 10)

	if err := s.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("first scrapeAndDispatch failed: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected 1 event on first fetch, got %d", len(out))
	}
	first := <-out
	if first.Magnitude != 2.1 {
		t.Fatalf("Expected initial magnitude 2.1, got %.1f", first.Magnitude)
	}

	// Unchanged repeat should not re-dispatch.
	if err := s.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("repeat scrapeAndDispatch failed: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Expected 0 events for unchanged repeat, got %d", len(out))
	}

	// Revised magnitude with same ID must re-dispatch.
	version.Store(2)
	if err := s.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("revised scrapeAndDispatch failed: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected 1 event for revised magnitude, got %d", len(out))
	}
	revised := <-out
	if revised.Magnitude != 2.2 {
		t.Errorf("Expected revised magnitude 2.2, got %.1f", revised.Magnitude)
	}
}

func TestParseSpecificLocation(t *testing.T) {
	t.Run("Venezuela format", func(t *testing.T) {
		res := parseSpecificLocation("Venezuela", "Municipios cercanos: Barinas ( Venezuela) a 44 km, Trujillo ( Venezuela) a 54 km")
		expected := "Barinas, Venezuela (44 km)"
		if res != expected {
			t.Errorf("Expected %q, got %q", expected, res)
		}
	})

	t.Run("nearest municipality wins", func(t *testing.T) {
		res := parseSpecificLocation("Venezuela", "Trujillo ( Venezuela) a 54 km, Barinas ( Venezuela) a 44 km")
		expected := "Barinas, Venezuela (44 km)"
		if res != expected {
			t.Errorf("Expected %q, got %q", expected, res)
		}
	})

	t.Run("place country fallback", func(t *testing.T) {
		res := parseSpecificLocation("Bogota, Colombia", "Bogota a 5 km")
		expected := "Bogota, Colombia (5 km)"
		if res != expected {
			t.Errorf("Expected %q, got %q", expected, res)
		}
	})

	t.Run("colombian department appends Colombia", func(t *testing.T) {
		res := parseSpecificLocation("Santa Bárbara - Santander, Colombia", "Guaca (Santander) a 9 km, Santa Bárbara (Santander) a 12 km")
		expected := "Guaca, Santander, Colombia (9 km)"
		if res != expected {
			t.Errorf("Expected %q, got %q", expected, res)
		}
	})

	t.Run("border event keeps department without guessing country", func(t *testing.T) {
		res := parseSpecificLocation("Venezuela - Colombia, Región Fronteriza", "Saravena (Arauca) a 15 km")
		expected := "Saravena, Arauca (15 km)"
		if res != expected {
			t.Errorf("Expected %q, got %q", expected, res)
		}
	})

	t.Run("empty nearby", func(t *testing.T) {
		res := parseSpecificLocation("Venezuela", "")
		expected := "Venezuela"
		if res != expected {
			t.Errorf("Expected %q, got %q", expected, res)
		}
	})
}

func TestValidateEvents(t *testing.T) {
	s := &SGCScraper{}

	t.Run("valid events", func(t *testing.T) {
		events := []alert.Sismo{
			{Magnitude: 4.5, Latitude: 10.7, Longitude: -62.5, Time: time.Now()},
			{Magnitude: 3.2, Latitude: 7.8, Longitude: -72.5, Time: time.Now()},
		}
		if err := s.validateEvents(events); err != nil {
			t.Errorf("Expected no error, got %v", err)
		}
	})

	t.Run("implausible magnitude", func(t *testing.T) {
		events := []alert.Sismo{
			{Magnitude: 15.0, Latitude: 10.7, Longitude: -62.5},
		}
		if err := s.validateEvents(events); err == nil {
			t.Error("Expected error for magnitude > 10")
		}
	})

	t.Run("implausible latitude", func(t *testing.T) {
		events := []alert.Sismo{
			{Magnitude: 4.5, Latitude: 95.0, Longitude: -62.5},
		}
		if err := s.validateEvents(events); err == nil {
			t.Error("Expected error for latitude > 90")
		}
	})

	t.Run("zero magnitude", func(t *testing.T) {
		events := []alert.Sismo{
			{Magnitude: 0.0, Latitude: 10.7, Longitude: -62.5},
		}
		if err := s.validateEvents(events); err == nil {
			t.Error("Expected error for magnitude <= 0")
		}
	})
}
