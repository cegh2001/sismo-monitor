package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"sismo-monitor/internal/alert"
	"sismo-monitor/internal/geo"
	"sismo-monitor/internal/log"
	"sismo-monitor/internal/models"
)

// USGSClient polls the USGS real-time feed, parsing and dispatching Venezuelan events.
type USGSClient struct {
	url          string
	pollInterval time.Duration
	client       *http.Client
	logger       func(string, ...interface{})
	errNotifier  func(error)
	seenEvents       map[string]time.Time
	seenFingerprints map[string]string
	mu               sync.Mutex
	statsCount   int
	etag         string
	lastModified string
}

// NewUSGSClient creates a new USGSClient.
func NewUSGSClient(url string, logger func(string, ...interface{}), errNotifier func(error)) *USGSClient {
	return &USGSClient{
		url:          url,
		pollInterval: 30 * time.Second,
		client:       &http.Client{Timeout: 15 * time.Second},
		logger:       logger,
		errNotifier:  errNotifier,
		seenEvents:       make(map[string]time.Time),
		seenFingerprints: make(map[string]string),
	}
}

// Start runs the polling loop with exponential backoff on fetch failures.
func (c *USGSClient) Start(ctx context.Context, out chan<- alert.Sismo) {
	c.log("USGS client starting. URL: %s, Interval: %v", c.url, c.pollInterval)

	backoff := c.pollInterval
	const maxBackoff = 5 * time.Minute

	for {
		select {
		case <-ctx.Done():
			c.log("USGS client exiting.")
			return
		default:
		}

		err := c.fetchAndDispatch(ctx, out)
		if err != nil {
			c.log("USGS fetch failed: %v. Backing off %v...", err, backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = time.Duration(math.Min(float64(backoff*2), float64(maxBackoff)))
		} else {
			backoff = c.pollInterval // reset on success
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
		}
	}
}

// GetStatsCount returns the request count.
func (c *USGSClient) GetStatsCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.statsCount
}

func (c *USGSClient) incrementStats() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.statsCount++
}

func (c *USGSClient) fetchAndDispatch(ctx context.Context, out chan<- alert.Sismo) error {
	c.incrementStats()
	events, err := c.Fetch(ctx)
	if err != nil {
		if c.errNotifier != nil {
			c.errNotifier(err)
		}
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.seenEvents == nil {
		c.seenEvents = make(map[string]time.Time)
	}
	if c.seenFingerprints == nil {
		c.seenFingerprints = make(map[string]string)
	}

	now := time.Now()
	pruneSeen(c.seenEvents, c.seenFingerprints, now.Add(-24*time.Hour))

	var newEvents []alert.Sismo
	for _, e := range events {
		if shouldDispatchEvent(c.seenEvents, c.seenFingerprints, e, now) {
			newEvents = append(newEvents, e)
		}
	}

	sort.Slice(newEvents, func(i, j int) bool {
		return newEvents[i].Time.Before(newEvents[j].Time)
	})

	if len(newEvents) > 0 {
		c.log("USGS client found %d Venezuelan events (%d new).", len(events), len(newEvents))
	}
	for _, e := range newEvents {
		select {
		case out <- e:
		default:
		}
	}
	return nil
}

// Fetch requests the USGS GeoJSON and filters/maps it.
func (c *USGSClient) Fetch(ctx context.Context) ([]alert.Sismo, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", c.url, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}

	c.mu.Lock()
	etag := c.etag
	lastMod := c.lastModified
	c.mu.Unlock()

	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastMod != "" {
		req.Header.Set("If-Modified-Since", lastMod)
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("GET %s failed: %w", c.url, err)
	}
	defer func() {
		if err := resp.Body.Close(); err != nil {
			fmt.Fprintf(os.Stderr, "close USGS response: %v\n", err)
		}
	}()

	if resp.StatusCode == http.StatusNotModified {
		if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
			return nil, fmt.Errorf("drain USGS response: %w", err)
		}
		return nil, nil
	}

	if resp.StatusCode != http.StatusOK {
		if _, err := io.Copy(io.Discard, io.LimitReader(resp.Body, 4096)); err != nil {
			return nil, fmt.Errorf("drain USGS HTTP %d response: %w", resp.StatusCode, err)
		}
		return nil, fmt.Errorf("HTTP response code: %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading body failed: %w", err)
	}

	var geoJSON models.USGSFeatureCollection
	if err := json.Unmarshal(body, &geoJSON); err != nil {
		return nil, fmt.Errorf("unmarshal USGS GeoJSON failed: %w", err)
	}

	respETag := resp.Header.Get("ETag")
	respLastMod := resp.Header.Get("Last-Modified")
	c.mu.Lock()
	c.etag = respETag
	c.lastModified = respLastMod
	c.mu.Unlock()

	var events []alert.Sismo
	for _, f := range geoJSON.Features {
		if len(f.Geometry.Coordinates) < 3 {
			continue
		}
		lon := f.Geometry.Coordinates[0]
		lat := f.Geometry.Coordinates[1]
		depth := f.Geometry.Coordinates[2]

		gridCell := geo.GetGridCell(lat, lon)
		if gridCell == "OUT_OF_BOUNDS" {
			continue
		}

		t := time.UnixMilli(f.Properties.Time)

		events = append(events, alert.Sismo{
			ID:        "usgs-" + f.ID,
			Source:    "USGS",
			Magnitude: f.Properties.Mag,
			Depth:     depth,
			Latitude:  lat,
			Longitude: lon,
			Location:  f.Properties.Place,
			Time:      t,
			Distance:  geo.DistanceToLaGuaira(lat, lon),
			GridCell:  gridCell,
		})
	}

	return events, nil
}

func (c *USGSClient) log(format string, args ...interface{}) {
	log.Log(c.logger, format, args...)
}
