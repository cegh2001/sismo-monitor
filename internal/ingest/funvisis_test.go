package ingest

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"sismo-monitor/internal/alert"
)

func TestFunvisisHTMLParser(t *testing.T) {
	scraper := NewFunvisisScraper(nil, nil)

	// Mock HTML representing the typical Funvisis structure
	mockHTML := `
	<html>
		<body>
			<table class="recent-sismos">
				<thead>
					<tr>
						<th>Fecha (HLV)</th>
						<th>Hora (HLV)</th>
						<th>Latitud</th>
						<th>Longitud</th>
						<th>Profundidad (km)</th>
						<th>Magnitud (Mw)</th>
						<th>Localizacion</th>
					</tr>
				</thead>
				<tbody>
					<tr>
						<td>10-07-2026</td>
						<td>16:20:45</td>
						<td>10.65</td>
						<td>-66.90</td>
						<td>12.5</td>
						<td>3.5</td>
						<td>10 km al norte de La Guaira</td>
					</tr>
					<tr>
						<td>10-07-2026</td>
						<td>15:10:00</td>
						<td>10.50</td>
						<td>-66.95</td>
						<td>5.0</td>
						<td>2.8</td>
						<td>Caracas Valley</td>
					</tr>
				</tbody>
			</table>
		</body>
	</html>
	`

	events, err := scraper.ParseHTML(mockHTML)
	if err != nil {
		t.Fatalf("Failed to parse HTML: %v", err)
	}

	if len(events) != 2 {
		t.Fatalf("Expected 2 events, got %d", len(events))
	}

	e := events[0]
	if e.Magnitude != 3.5 {
		t.Errorf("Expected Magnitude 3.5, got %.1f", e.Magnitude)
	}
	if e.Latitude != 10.65 || e.Longitude != -66.90 {
		t.Errorf("Expected Lat/Lon (10.65, -66.90), got (%.2f, %.2f)", e.Latitude, e.Longitude)
	}
	if e.Depth != 12.5 {
		t.Errorf("Expected Depth 12.5, got %.1f", e.Depth)
	}
	if e.Location != "10 km al norte de La Guaira" {
		t.Errorf("Expected Location '10 km al norte de La Guaira', got %q", e.Location)
	}
	if e.Source != "Funvisis" {
		t.Errorf("Expected Source 'Funvisis', got %q", e.Source)
	}
	if e.GridCell == "" || e.GridCell == "OUT_OF_BOUNDS" {
		t.Errorf("Expected valid GridCell, got %q", e.GridCell)
	}

	// Test fallback parser
	_, err = scraper.ParseHTMLFallback("")
	if err == nil {
		t.Fatalf("Expected ParseHTMLFallback to return an error, but got nil")
	}
}

func TestFunvisisJSONParser(t *testing.T) {
	scraper := NewFunvisisScraper(nil, nil)

	mockJSON := `
	{
		"type": "FeatureCollection",
		"features": [
			{
				"type": "Feature",
				"geometry": {
					"type": "Point",
					"coordinates": [-66.90, 10.65]
				},
				"properties": {
					"phoneFormatted": "12.5 km",
					"phone": "3.5",
					"address": "10 km al norte de La Guaira",
					"city": "16:20:45",
					"country": "Venezuela",
					"postalCode": "10-07-2026",
					"state": "12.5 km",
					"lat": "10.65",
					"long": "-66.90"
				}
			}
		]
	}
	`

	events, err := scraper.ParseJSON(mockJSON)
	if err != nil {
		t.Fatalf("Failed to parse JSON: %v", err)
	}

	if len(events) != 1 {
		t.Fatalf("Expected 1 event, got %d", len(events))
	}

	e := events[0]
	if e.Magnitude != 3.5 {
		t.Errorf("Expected Magnitude 3.5, got %.1f", e.Magnitude)
	}
	if e.Latitude != 10.65 || e.Longitude != -66.90 {
		t.Errorf("Expected Lat/Lon (10.65, -66.90), got (%.2f, %.2f)", e.Latitude, e.Longitude)
	}
	if e.Depth != 12.5 {
		t.Errorf("Expected Depth 12.5, got %.1f", e.Depth)
	}
	if e.Location != "10 km al norte de La Guaira" {
		t.Errorf("Expected Location '10 km al norte de La Guaira', got %q", e.Location)
	}
	if e.GridCell == "" || e.GridCell == "OUT_OF_BOUNDS" {
		t.Errorf("Expected valid GridCell, got %q", e.GridCell)
	}
}

func TestFunvisisDeduplication(t *testing.T) {
	mockJSON := `
	{
		"type": "FeatureCollection",
		"features": [
			{
				"type": "Feature",
				"geometry": {
					"type": "Point",
					"coordinates": [-66.90, 10.65]
				},
				"properties": {
					"phoneFormatted": "12.5 km",
					"phone": "3.5",
					"address": "10 km al norte de La Guaira",
					"city": "16:20:45",
					"country": "Venezuela",
					"postalCode": "10-07-2026",
					"state": "12.5 km",
					"lat": "10.65",
					"long": "-66.90"
				}
			}
		]
	}
	`

	// Setup mock server
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(mockJSON)); err != nil {
			t.Errorf("write Funvisis response: %v", err)
		}
	}))
	defer server.Close()

	scraper := NewFunvisisScraper(nil, nil)
	scraper.url = server.URL

	out := make(chan alert.Sismo, 10)

	// First scrape should dispatch the event
	if err := scraper.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("first Funvisis scrape: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected 1 event on first scrape, got %d", len(out))
	}
	ev1 := <-out

	// Second scrape should NOT dispatch any event (since it's a duplicate)
	if err := scraper.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("second Funvisis scrape: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Expected 0 events on second scrape (deduplicated), got %d", len(out))
	}

	// Now modify the server response to have a new event
	mockJSON2 := `
	{
		"type": "FeatureCollection",
		"features": [
			{
				"type": "Feature",
				"geometry": {
					"type": "Point",
					"coordinates": [-66.90, 10.65]
				},
				"properties": {
					"phoneFormatted": "12.5 km",
					"phone": "3.5",
					"address": "10 km al norte de La Guaira",
					"city": "16:20:45",
					"country": "Venezuela",
					"postalCode": "10-07-2026",
					"state": "12.5 km",
					"lat": "10.65",
					"long": "-66.90"
				}
			},
			{
				"type": "Feature",
				"geometry": {
					"type": "Point",
					"coordinates": [-66.95, 10.50]
				},
				"properties": {
					"phoneFormatted": "5.0 km",
					"phone": "2.8",
					"address": "Caracas Valley",
					"city": "15:10:00",
					"country": "Venezuela",
					"postalCode": "10-07-2026",
					"state": "5.0 km",
					"lat": "10.50",
					"long": "-66.95"
				}
			}
		]
	}
	`

	// Update server response
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(mockJSON2)); err != nil {
			t.Errorf("write Funvisis response: %v", err)
		}
	})

	// Third scrape should only dispatch the new event
	if err := scraper.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("Funvisis scrape: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected 1 new event on third scrape, got %d", len(out))
	}
	ev2 := <-out
	if ev2.ID == ev1.ID {
		t.Errorf("Expected different event ID for the new event, but got same: %s", ev2.ID)
	}
}

func TestFunvisisSorting(t *testing.T) {
	// mockJSON contains 3 events: newest first (18:00:00), then middle (15:00:00), then oldest (12:00:00)
	mockJSON := `
	{
		"type": "FeatureCollection",
		"features": [
			{
				"type": "Feature",
				"geometry": {"type": "Point", "coordinates": [-66.90, 10.65]},
				"properties": {
					"phone": "3.0",
					"address": "Newest Event",
					"city": "18:00:00",
					"postalCode": "10-07-2026",
					"lat": "10.65",
					"long": "-66.90"
				}
			},
			{
				"type": "Feature",
				"geometry": {"type": "Point", "coordinates": [-66.90, 10.65]},
				"properties": {
					"phone": "2.0",
					"address": "Middle Event",
					"city": "15:00:00",
					"postalCode": "10-07-2026",
					"lat": "10.65",
					"long": "-66.90"
				}
			},
			{
				"type": "Feature",
				"geometry": {"type": "Point", "coordinates": [-66.90, 10.65]},
				"properties": {
					"phone": "1.0",
					"address": "Oldest Event",
					"city": "12:00:00",
					"postalCode": "10-07-2026",
					"lat": "10.65",
					"long": "-66.90"
				}
			}
		]
	}
	`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(mockJSON)); err != nil {
			t.Errorf("write Funvisis response: %v", err)
		}
	}))
	defer server.Close()

	scraper := NewFunvisisScraper(nil, nil)
	scraper.url = server.URL

	out := make(chan alert.Sismo, 10)

	if err := scraper.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("Funvisis scrape: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("Expected 3 events dispatched, got %d", len(out))
	}

	ev1 := <-out // Should be oldest (12:00:00)
	ev2 := <-out // Should be middle (15:00:00)
	ev3 := <-out // Should be newest (18:00:00)

	if ev1.Location != "Oldest Event" {
		t.Errorf("Expected first dispatched event to be 'Oldest Event', got %q", ev1.Location)
	}
	if ev2.Location != "Middle Event" {
		t.Errorf("Expected second dispatched event to be 'Middle Event', got %q", ev2.Location)
	}
	if ev3.Location != "Newest Event" {
		t.Errorf("Expected third dispatched event to be 'Newest Event', got %q", ev3.Location)
	}
}

func TestFunvisisEmptyResponse(t *testing.T) {
	// Test empty response body
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("")); err != nil {
			t.Errorf("write empty Funvisis response: %v", err)
		}
	}))
	defer server.Close()

	scraper := NewFunvisisScraper(nil, nil)
	scraper.url = server.URL

	_, err := scraper.Scrape(context.Background())
	if err == nil {
		t.Fatal("Expected error for empty response, got nil")
	}
	if !strings.Contains(err.Error(), "empty response body") {
		t.Errorf("Expected 'empty response body' error, got: %v", err)
	}
}

func TestFunvisisTruncatedJSON(t *testing.T) {
	// Test truncated JSON response
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"type": "FeatureCollection", "features": [`)); err != nil {
			t.Errorf("write truncated Funvisis response: %v", err)
		}
	}))
	defer server.Close()

	scraper := NewFunvisisScraper(nil, nil)
	scraper.url = server.URL

	_, err := scraper.Scrape(context.Background())
	if err == nil {
		t.Fatal("Expected error for truncated JSON, got nil")
	}
	if !strings.Contains(err.Error(), "truncated") && !strings.Contains(err.Error(), "incomplete") {
		t.Errorf("Expected truncated/incomplete error, got: %v", err)
	}
}

func TestFunvisisShortResponse(t *testing.T) {
	// Test response that is too short to be valid
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{`)); err != nil {
			t.Errorf("write short Funvisis response: %v", err)
		}
	}))
	defer server.Close()

	scraper := NewFunvisisScraper(nil, nil)
	scraper.url = server.URL

	_, err := scraper.Scrape(context.Background())
	if err == nil {
		t.Fatal("Expected error for short response, got nil")
	}
	if !strings.Contains(err.Error(), "too short") {
		t.Errorf("Expected 'too short' error, got: %v", err)
	}
}

func TestNormalizeFunvisisLocation(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single digit trailing dot",
			in:   "9. km al sur      de La Victoria",
			want: "9 km al sur      de La Victoria",
		},
		{
			name: "single digit trailing dot without space before km",
			in:   "8.km al sureste  de Valera",
			want: "8 km al sureste  de Valera",
		},
		{
			name: "decimal distance preserved",
			in:   "9.5 km al sur de La Victoria",
			want: "9.5 km al sur de La Victoria",
		},
		{
			name: "integer distance without dot unchanged",
			in:   "16 km al oeste    de Barquisimeto",
			want: "16 km al oeste    de Barquisimeto",
		},
		{
			name: "double digit trailing dot",
			in:   "12. km al norte de Caracas",
			want: "12 km al norte de Caracas",
		},
		{
			name: "empty string",
			in:   "",
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := normalizeFunvisisLocation(tc.in)
			if got != tc.want {
				t.Errorf("normalizeFunvisisLocation(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFunvisisJSONParser_NormalizesTrailingDotDistance(t *testing.T) {
	scraper := NewFunvisisScraper(nil, nil)

	mockJSON := `{
		"type": "FeatureCollection",
		"features": [
			{
				"type": "Feature",
				"geometry": {"type": "Point", "coordinates": [-67.31, 10.15]},
				"properties": {
					"phone": "3.7",
					"address": "9. km al sur      de La Victoria",
					"city": "17:43",
					"postalCode": "22-12-2026",
					"state": "10.6 km",
					"lat": "10.15",
					"long": "-67.31"
				}
			}
		]
	}`

	events, err := scraper.ParseJSON(mockJSON)
	if err != nil {
		t.Fatalf("ParseJSON failed: %v", err)
	}
	if len(events) != 1 {
		t.Fatalf("Expected 1 event, got %d", len(events))
	}
	want := "9 km al sur      de La Victoria"
	if events[0].Location != want {
		t.Errorf("Location = %q, want %q", events[0].Location, want)
	}
}

func TestFunvisisDispatchesRevision(t *testing.T) {
	v1 := `{"type":"FeatureCollection","features":[{"type":"Feature","geometry":{"type":"Point","coordinates":[-67.31,10.15]},"properties":{"phone":"3.7","address":"9 km al sur de La Victoria","city":"17:43","postalCode":"22-12-2026","state":"10.6 km","lat":"10.15","long":"-67.31"}}]}`
	v2 := `{"type":"FeatureCollection","features":[{"type":"Feature","geometry":{"type":"Point","coordinates":[-67.31,10.15]},"properties":{"phone":"3.9","address":"9 km al sur de La Victoria","city":"17:43","postalCode":"22-12-2026","state":"10.6 km","lat":"10.15","long":"-67.31"}}]}`
	var revised atomic.Bool

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		payload := v1
		if revised.Load() {
			payload = v2
		}
		if _, err := w.Write([]byte(payload)); err != nil {
			t.Errorf("write Funvisis response: %v", err)
		}
	}))
	defer ts.Close()

	scraper := NewFunvisisScraper(nil, nil)
	scraper.url = ts.URL
	out := make(chan alert.Sismo, 10)

	if err := scraper.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("first scrapeAndDispatch failed: %v", err)
	}
	<-out

	if err := scraper.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("repeat scrapeAndDispatch failed: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("Expected 0 events on unchanged repeat, got %d", len(out))
	}

	revised.Store(true)
	if err := scraper.scrapeAndDispatch(context.Background(), out); err != nil {
		t.Fatalf("revised scrapeAndDispatch failed: %v", err)
	}
	if len(out) != 1 {
		t.Fatalf("Expected 1 event for revised magnitude, got %d", len(out))
	}
	if got := <-out; got.Magnitude != 3.9 {
		t.Errorf("Expected revised magnitude 3.9, got %.1f", got.Magnitude)
	}
}
