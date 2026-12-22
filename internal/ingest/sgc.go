package ingest

import (
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"sismo-monitor/internal/alert"
	"sismo-monitor/internal/log"
)

const (
	defaultSGCFeedURL = "https://archive.sgc.gov.co/feed/v1.0.1/summary/five_days_2.json"
	// SGC's CloudFront/S3 distribution rejects bare non-browser User-Agents with 403 AccessDenied.
	sgcUserAgent = "Mozilla/5.0 (compatible; sismo-monitor/1.0)"
	// Keep seen IDs longer than SGC's 5-day summary feed window to prevent re-dispatch.
	sgcSeenRetention = 7 * 24 * time.Hour
)

// SGCScraper polls the SGC Colombia GeoJSON summary feed over HTTP with
// conditional GET (ETag / If-Modified-Since) and extracts seismic events
// inside the Venezuelan bounding box.
type SGCScraper struct {
	url          string
	pollInterval time.Duration
	client       *http.Client
	logger       func(string, ...interface{})
	seenEvents       map[string]time.Time
	seenFingerprints map[string]string
	mu               sync.Mutex

	// HTTP conditional request validators
	etag         string
	lastModified string

	// Circuit breaker
	cbState          string
	consecutiveFails int
	cbOpenedAt       time.Time
	cooldownPeriod   time.Duration
	maxFails         int
}

// NewSGCScraper creates a new SGCScraper backed by SGC's public GeoJSON feed.
func NewSGCScraper(logger func(string, ...interface{})) *SGCScraper {
	return &SGCScraper{
		url:            defaultSGCFeedURL,
		pollInterval:   120 * time.Second,
		client:         &http.Client{Timeout: 20 * time.Second},
		logger:         logger,
		seenEvents:       make(map[string]time.Time),
		seenFingerprints: make(map[string]string),
		cbState:          cbClosed,
		cooldownPeriod: 5 * time.Minute,
		maxFails:       5,
	}
}

// Start runs the polling loop with post-execution waits and exponential backoff
// on failures so slow requests never overlap.
func (s *SGCScraper) Start(ctx context.Context, out chan<- alert.Sismo) {
	s.log("SGC client starting. URL: %s, Interval: %v", s.url, s.pollInterval)

	backoff := s.pollInterval
	const maxBackoff = 10 * time.Minute

	for {
		select {
		case <-ctx.Done():
			s.log("SGC client exiting.")
			return
		default:
		}

		err := s.scrapeAndDispatch(ctx, out)
		if err != nil {
			s.log("SGC fetch failed: %v. Backing off %v...", err, backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = time.Duration(math.Min(float64(backoff*2), float64(maxBackoff)))
		} else {
			backoff = s.pollInterval
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}
	}
}

func (s *SGCScraper) scrapeAndDispatch(ctx context.Context, out chan<- alert.Sismo) error {
	events, err := s.Scrape(ctx)
	if err != nil {
		s.log("SGC scrape failed: %v", err)
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.seenEvents == nil {
		s.seenEvents = make(map[string]time.Time)
	}
	if s.seenFingerprints == nil {
		s.seenFingerprints = make(map[string]string)
	}

	now := time.Now()
	pruneSeen(s.seenEvents, s.seenFingerprints, now.Add(-sgcSeenRetention))

	var newEvents []alert.Sismo
	for _, e := range events {
		if shouldDispatchEvent(s.seenEvents, s.seenFingerprints, e, now) {
			newEvents = append(newEvents, e)
		}
	}

	sort.Slice(newEvents, func(i, j int) bool {
		return newEvents[i].Time.Before(newEvents[j].Time)
	})

	if len(newEvents) > 0 {
		s.log("SGC client found %d Venezuelan events (%d new).", len(events), len(newEvents))
	}
	for _, e := range newEvents {
		select {
		case out <- e:
		default:
		}
	}
	return nil
}

// Scrape fetches and parses SGC's GeoJSON summary feed using conditional GET.
func (s *SGCScraper) Scrape(ctx context.Context) ([]alert.Sismo, error) {
	s.mu.Lock()
	if err := s.checkCircuitBreakerLocked(); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	feedURL := s.url
	if feedURL == "" {
		feedURL = defaultSGCFeedURL
	}
	etag := s.etag
	lastMod := s.lastModified
	client := s.client
	s.mu.Unlock()

	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, feedURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating SGC request: %w", err)
	}
	req.Header.Set("User-Agent", sgcUserAgent)
	req.Header.Set("Accept", "application/json")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastMod != "" {
		req.Header.Set("If-Modified-Since", lastMod)
	}

	resp, err := client.Do(req)
	if err != nil {
		s.mu.Lock()
		s.recordFailureLocked()
		s.mu.Unlock()
		return nil, fmt.Errorf("GET %s failed: %w", feedURL, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close SGC response: %v\n", err)
		}
	}()

	if resp.StatusCode == http.StatusNotModified {
		if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
			return nil, fmt.Errorf("drain SGC response: %w", err)
		}
		s.mu.Lock()
		s.resetCircuitBreakerLocked()
		s.mu.Unlock()
		return nil, nil
	}

	if resp.StatusCode != http.StatusOK {
		if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
			return nil, fmt.Errorf("drain SGC HTTP %d response: %w", resp.StatusCode, err)
		}
		s.mu.Lock()
		s.recordFailureLocked()
		s.mu.Unlock()
		return nil, fmt.Errorf("HTTP response code: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		s.mu.Lock()
		s.recordFailureLocked()
		s.mu.Unlock()
		return nil, fmt.Errorf("reading SGC feed body failed: %w", err)
	}

	events, parseErr := parseSGCFeedJSON(body, s.log)
	if parseErr != nil {
		s.mu.Lock()
		s.recordFailureLocked()
		s.mu.Unlock()
		return nil, fmt.Errorf("SGC feed parse failed: %w", parseErr)
	}

	if err := validateEvents(events); err != nil {
		s.mu.Lock()
		s.recordFailureLocked()
		s.mu.Unlock()
		return nil, fmt.Errorf("event validation failed: %w", err)
	}

	respETag := resp.Header.Get("ETag")
	respLastMod := resp.Header.Get("Last-Modified")
	s.mu.Lock()
	s.etag = respETag
	s.lastModified = respLastMod
	s.resetCircuitBreakerLocked()
	s.mu.Unlock()

	return events, nil
}

func (s *SGCScraper) log(format string, args ...interface{}) {
	log.Log(s.logger, format, args...)
}
