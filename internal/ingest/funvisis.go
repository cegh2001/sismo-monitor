package ingest

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"sismo-monitor/internal/alert"
	"sismo-monitor/internal/geo"
	"sismo-monitor/internal/log"
)

var (
	reFunvisisTR         = regexp.MustCompile(`(?si)<tr>(.*?)</tr>`)
	reFunvisisTD         = regexp.MustCompile(`(?si)<td[^>]*>(.*?)</td>`)
	reFunvisisTag        = regexp.MustCompile(`<[^>]*>`)
	reFunvisisNonNumeric  = regexp.MustCompile(`[^0-9.-]`)
	reFunvisisFloat       = regexp.MustCompile(`\d+(\.\d+)?`)
	reFunvisisTrailingDot = regexp.MustCompile(`(?i)(\d+)\.\s*(km\b)`)
)

// FunvisisScraper polls the Funvisis website, scraping and parsing recent seismic events.
type FunvisisScraper struct {
	url          string
	pollInterval time.Duration
	client       *http.Client
	logger       func(string, ...interface{})
	errNotifier  func(error)
	seenEvents       map[string]time.Time
	seenFingerprints map[string]string
}

// NewFunvisisScraper creates a new FunvisisScraper.
func NewFunvisisScraper(logger func(string, ...interface{}), errNotifier func(error)) *FunvisisScraper {
	return &FunvisisScraper{
		url:          "http://www.funvisis.gob.ve/maravilla.json",
		pollInterval: 120 * time.Second, // Poll every 2 minutes
		client:       &http.Client{Timeout: 15 * time.Second},
		logger:       logger,
		errNotifier:  errNotifier,
		seenEvents:       make(map[string]time.Time),
		seenFingerprints: make(map[string]string),
	}
}

// Start runs the polling loop with exponential backoff on scrape failures.
func (s *FunvisisScraper) Start(ctx context.Context, out chan<- alert.Sismo) {
	s.log("Funvisis scraper starting. Interval: %v", s.pollInterval)

	backoff := s.pollInterval
	const maxBackoff = 10 * time.Minute

	for {
		select {
		case <-ctx.Done():
			s.log("Funvisis scraper exiting.")
			return
		default:
		}

		err := s.scrapeAndDispatch(ctx, out)
		if err != nil {
			s.log("Funvisis scrape failed: %v. Backing off %v...", err, backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = time.Duration(math.Min(float64(backoff*2), float64(maxBackoff)))
		} else {
			backoff = s.pollInterval // reset on success
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}
	}
}

func (s *FunvisisScraper) scrapeAndDispatch(ctx context.Context, out chan<- alert.Sismo) error {
	events, err := s.Scrape(ctx)
	if err != nil {
		if s.errNotifier != nil {
			s.errNotifier(err)
		}
		return err
	}

	if s.seenEvents == nil {
		s.seenEvents = make(map[string]time.Time)
	}
	if s.seenFingerprints == nil {
		s.seenFingerprints = make(map[string]string)
	}

	// Clean up events older than 24 hours to prevent memory leaks
	now := time.Now()
	pruneSeen(s.seenEvents, s.seenFingerprints, now.Add(-24*time.Hour))

	var newEvents []alert.Sismo
	for _, e := range events {
		if shouldDispatchEvent(s.seenEvents, s.seenFingerprints, e, now) {
			newEvents = append(newEvents, e)
		}
	}

	// Sort new events chronologically (oldest first) so they are processed/appended
	// in chronological order, putting the newest event at the end of the TUI slice.
	sort.Slice(newEvents, func(i, j int) bool {
		return newEvents[i].Time.Before(newEvents[j].Time)
	})

	if len(newEvents) > 0 {
		s.log("Funvisis scraper found %d events (%d new).", len(events), len(newEvents))
	}
	for _, e := range newEvents {
		select {
		case out <- e:
		default:
		}
	}
	return nil
}

// Scrape performs the HTTP request and parses the HTML or JSON body.
func (s *FunvisisScraper) Scrape(ctx context.Context) ([]alert.Sismo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", s.url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s failed: %w", s.url, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close Funvisis response: %v\n", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
			return nil, fmt.Errorf("drain Funvisis response: %w", err)
		}
		return nil, fmt.Errorf("HTTP response code: %d", resp.StatusCode)
	}

	// Check Content-Type to detect unexpected responses (e.g., HTML error pages)
	contentType := resp.Header.Get("Content-Type")
	if contentType != "" && !strings.Contains(contentType, "json") && !strings.Contains(contentType, "text/plain") {
		// Might be an HTML error page or other unexpected format
		s.log("Funvisis returned unexpected Content-Type: %s", contentType)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading body failed: %w", err)
	}

	content := string(body)
	trimmed := strings.TrimSpace(content)

	// Validate that we got actual content
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty response body from server")
	}

	// Log first 100 chars for debugging if it looks malformed
	if len(trimmed) < 10 {
		return nil, fmt.Errorf("response too short (%d bytes): %q", len(trimmed), trimmed)
	}

	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		return s.ParseJSON(trimmed)
	}

	events, err := s.ParseHTML(content)
	if err != nil {
		return nil, fmt.Errorf("HTML parsing failed: %w", err)
	}
	if len(events) == 0 {
		return nil, fmt.Errorf("no events parsed from HTML table")
	}

	return events, nil
}

// ParseHTML uses regex to extract table rows and cells from HTML.
func (s *FunvisisScraper) ParseHTML(html string) ([]alert.Sismo, error) {
	var events []alert.Sismo

	rows := reFunvisisTR.FindAllStringSubmatch(html, -1)
	if len(rows) == 0 {
		return nil, fmt.Errorf("could not find tr elements in HTML")
	}

	for _, r := range rows {
		cellContent := r[1]
		cells := reFunvisisTD.FindAllStringSubmatch(cellContent, -1)

		if len(cells) < 6 {
			continue
		}

		var cols []string
		for _, c := range cells {
			txt := reFunvisisTag.ReplaceAllString(c[1], "")
			txt = strings.TrimSpace(txt)
			txt = strings.ReplaceAll(txt, "&nbsp;", " ")
			cols = append(cols, txt)
		}

		// Skip header rows
		if len(cols) > 0 {
			lowerCol := strings.ToLower(cols[0])
			if strings.Contains(lowerCol, "fecha") || strings.Contains(lowerCol, "sismo") || strings.Contains(lowerCol, "date") {
				continue
			}
		}

		// Columns: 0: Date (DD-MM-YYYY), 1: Time (HH:MM:SS), 2: Lat, 3: Lon, 4: Depth, 5: Mag, [6: Location]
		dateStr := cols[0]
		timeStr := cols[1]
		latStr := cols[2]
		lonStr := cols[3]
		depthStr := cols[4]
		magStr := cols[5]
		locStr := ""
		if len(cols) > 6 {
			locStr = cols[6]
		}

		sismo, err := s.parseRowData(dateStr, timeStr, latStr, lonStr, depthStr, magStr, locStr)
		if err != nil {
			continue // Skip row and keep going
		}
		events = append(events, sismo)
	}

	return events, nil
}

// ParseHTMLFallback is disabled to ensure failures are propagated.
func (s *FunvisisScraper) ParseHTMLFallback(html string) ([]alert.Sismo, error) {
	return nil, fmt.Errorf("fallback mock data generation is disabled to avoid silencing failures")
}

func (s *FunvisisScraper) parseRowData(dateStr, timeStr, latStr, lonStr, depthStr, magStr, locStr string) (alert.Sismo, error) {
	clean := func(val string) string {
		val = strings.ReplaceAll(val, ",", ".")
		val = reFunvisisNonNumeric.ReplaceAllString(val, "")
		return val
	}

	latVal, err := strconv.ParseFloat(clean(latStr), 64)
	if err != nil {
		return alert.Sismo{}, fmt.Errorf("latitude parsing: %w", err)
	}

	lonVal, err := strconv.ParseFloat(clean(lonStr), 64)
	if err != nil {
		return alert.Sismo{}, fmt.Errorf("longitude parsing: %w", err)
	}

	depthVal := 0.0
	if value := clean(depthStr); value != "" {
		parsedDepth, err := strconv.ParseFloat(value, 64)
		if err != nil {
			return alert.Sismo{}, fmt.Errorf("depth parsing: %w", err)
		}
		depthVal = parsedDepth
	}

	magClean := clean(magStr)
	if magClean == "" {
		m := reFunvisisFloat.FindString(magStr)
		if m != "" {
			magClean = m
		}
	}
	magVal, err := strconv.ParseFloat(magClean, 64)
	if err != nil {
		return alert.Sismo{}, fmt.Errorf("magnitude parsing: %w", err)
	}

	dateTimeStr := fmt.Sprintf("%s %s", strings.TrimSpace(dateStr), strings.TrimSpace(timeStr))
	var eventTime time.Time

	layouts := []string{
		"02-01-2006 15:04:05",
		"02/01/2006 15:04:05",
		"2006-01-02 15:04:05",
		"02-01-2006 15:04",
		"02/01/2006 15:04",
	}

	locHLV := time.FixedZone("HLV", -4*60*60)
	parsed := false
	for _, l := range layouts {
		if t, err := time.ParseInLocation(l, dateTimeStr, locHLV); err == nil {
			eventTime = t
			parsed = true
			break
		}
	}
	if !parsed {
		eventTime = time.Now().In(locHLV)
	}

	hashInput := fmt.Sprintf("%s-%s-%f-%f", dateStr, timeStr, latVal, lonVal)
	hasher := md5.New()
	hasher.Write([]byte(hashInput))
	eventID := "fun-" + hex.EncodeToString(hasher.Sum(nil))[:12]

	dist := geo.DistanceToLaGuaira(latVal, lonVal)
	locStr = normalizeFunvisisLocation(locStr)
	if locStr == "" {
		locStr = "Venezuelan Region"
	}

	gridCell := geo.GetGridCell(latVal, lonVal)

	return alert.Sismo{
		ID:        eventID,
		Source:    "Funvisis",
		Magnitude: magVal,
		Depth:     depthVal,
		Latitude:  latVal,
		Longitude: lonVal,
		Location:  locStr,
		Time:      eventTime,
		Distance:  dist,
		GridCell:  gridCell,
	}, nil
}

func normalizeFunvisisLocation(loc string) string {
	return reFunvisisTrailingDot.ReplaceAllString(loc, "${1} ${2}")
}

func (s *FunvisisScraper) log(format string, args ...interface{}) {
	log.Log(s.logger, format, args...)
}

type FunvisisGeoJSON struct {
	Type     string            `json:"type"`
	Features []FunvisisFeature `json:"features"`
}

type FunvisisFeature struct {
	Type       string             `json:"type"`
	Geometry   FunvisisGeometry   `json:"geometry"`
	Properties FunvisisProperties `json:"properties"`
}

type FunvisisGeometry struct {
	Type        string    `json:"type"`
	Coordinates []float64 `json:"coordinates"`
}

type FunvisisProperties struct {
	PhoneFormatted string `json:"phoneFormatted"`
	Phone          string `json:"phone"` // Magnitude
	Address        string `json:"address"`
	City           string `json:"city"`       // Time HH:MM
	PostalCode     string `json:"postalCode"` // Date DD-MM-YYYY
	State          string `json:"state"`      // Depth
	Lat            string `json:"lat"`
	Long           string `json:"long"`
}

// ParseJSON parses the GeoJSON payload returned by Funvisis.
func (s *FunvisisScraper) ParseJSON(jsonStr string) ([]alert.Sismo, error) {
	var geoJSON FunvisisGeoJSON
	if err := json.Unmarshal([]byte(jsonStr), &geoJSON); err != nil {
		// Provide more context for common JSON errors
		if strings.Contains(err.Error(), "unexpected end of JSON input") {
			return nil, fmt.Errorf("JSON response truncated or incomplete (%d bytes received)", len(jsonStr))
		}
		if strings.Contains(err.Error(), "invalid character") {
			// Show first 100 chars to help debug
			preview := jsonStr
			if len(preview) > 100 {
				preview = preview[:100] + "..."
			}
			return nil, fmt.Errorf("invalid JSON response: %w (preview: %q)", err, preview)
		}
		return nil, fmt.Errorf("unmarshal GeoJSON failed: %w", err)
	}

	if len(geoJSON.Features) == 0 {
		return nil, fmt.Errorf("no features found in GeoJSON")
	}

	var events []alert.Sismo
	for _, f := range geoJSON.Features {
		props := f.Properties

		dateStr := props.PostalCode
		timeStr := props.City
		latStr := props.Lat
		lonStr := props.Long
		depthStr := props.State
		magStr := props.Phone
		locStr := props.Address

		// Fallback to geometry coordinates if properties are empty
		if latStr == "" || lonStr == "" {
			if len(f.Geometry.Coordinates) >= 2 {
				lonStr = fmt.Sprintf("%f", f.Geometry.Coordinates[0])
				latStr = fmt.Sprintf("%f", f.Geometry.Coordinates[1])
			}
		}

		sismo, err := s.parseRowData(dateStr, timeStr, latStr, lonStr, depthStr, magStr, locStr)
		if err != nil {
			continue // Skip single bad event
		}
		events = append(events, sismo)
	}

	if len(events) == 0 {
		return nil, fmt.Errorf("no events could be parsed from GeoJSON features")
	}

	return events, nil
}
