package ingest

import (
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"sismo-monitor/internal/alert"
	"sismo-monitor/internal/geo"
)

// sgcFeedCollection models the GeoJSON FeatureCollection served by SGC's
// archive summary feed (https://archive.sgc.gov.co/feed/v1.0.1/summary/).
type sgcFeedCollection struct {
	Type     string           `json:"type"`
	Features []sgcFeedFeature `json:"features"`
}

type sgcFeedFeature struct {
	Type       string            `json:"type"`
	ID         string            `json:"id"`
	Geometry   sgcFeedGeometry   `json:"geometry"`
	Properties sgcFeedProperties `json:"properties"`
}

type sgcFeedGeometry struct {
	Type string `json:"type"`
	// Coordinates in SGC's feed are ordered [latitude, longitude, depth_km].
	Coordinates []float64 `json:"coordinates"`
}

type sgcFeedProperties struct {
	Mag         float64 `json:"mag"`
	Place       string  `json:"place"`
	CloserTowns string  `json:"closerTowns"`
	UTCTime     string  `json:"utcTime"`
	LocalTime   string  `json:"localTime"`
}

var (
	sgcUTCTimeLayouts = []string{
		"2006-01-02 15:04:05",
		"2006-01-02 15:04",
		time.RFC3339,
	}
	sgcCOTZone         = time.FixedZone("COT", -5*60*60) // Colombia time (UTC-5)
	sgcDistancePattern = regexp.MustCompile(`(?i)\ba\s+([0-9]+(?:[.,][0-9]+)?)\s*(?:km|kil(?:ó|o)?metros?)\b`)
)

// parseSGCFeedJSON decodes SGC's GeoJSON summary feed, keeping only valid
// events inside the Venezuelan bounding box.
func parseSGCFeedJSON(data []byte, logFn func(string, ...interface{})) ([]alert.Sismo, error) {
	var feed sgcFeedCollection
	if err := json.Unmarshal(data, &feed); err != nil {
		return nil, fmt.Errorf("json unmarshal failed: %w", err)
	}
	if feed.Type != "FeatureCollection" {
		return nil, fmt.Errorf("unexpected GeoJSON type %q (want FeatureCollection)", feed.Type)
	}

	events := make([]alert.Sismo, 0, len(feed.Features))
	for _, f := range feed.Features {
		if len(f.Geometry.Coordinates) < 2 {
			continue
		}

		// SGC's feed orders coordinates as [lat, lon, depth_km].
		latVal := f.Geometry.Coordinates[0]
		lonVal := f.Geometry.Coordinates[1]
		depthVal := 0.0
		if len(f.Geometry.Coordinates) >= 3 && f.Geometry.Coordinates[2] > 0 {
			depthVal = f.Geometry.Coordinates[2]
		}

		gridCell := geo.GetGridCell(latVal, lonVal)
		if gridCell == "OUT_OF_BOUNDS" {
			continue
		}

		if f.Properties.Mag <= 0 {
			continue
		}

		eventTime := parseSGCFeedTime(f.Properties.UTCTime, f.Properties.LocalTime, logFn)

		rawID := strings.TrimSpace(f.ID)
		var eventID string
		if rawID != "" {
			eventID = "sgc-" + rawID
		} else {
			hashInput := fmt.Sprintf("sgc-%s-%s-%.4f-%.4f", f.Properties.UTCTime, f.Properties.Place, latVal, lonVal)
			sum := md5.Sum([]byte(hashInput))
			eventID = "sgc-" + hex.EncodeToString(sum[:])[:12]
		}

		locStr := strings.TrimSpace(f.Properties.Place)
		if strings.TrimSpace(f.Properties.CloserTowns) != "" {
			locStr = parseSpecificLocation(locStr, f.Properties.CloserTowns)
		}
		if locStr == "" {
			locStr = "Colombia/Venezuela Region"
		}

		events = append(events, alert.Sismo{
			ID:        eventID,
			Source:    "SGC",
			Magnitude: f.Properties.Mag,
			Depth:     depthVal,
			Latitude:  latVal,
			Longitude: lonVal,
			Location:  locStr,
			Time:      eventTime,
			Distance:  geo.DistanceToLaGuaira(latVal, lonVal),
			GridCell:  gridCell,
		})
	}

	return events, nil
}

func parseSGCFeedTime(utcRaw, localRaw string, logFn func(string, ...interface{})) time.Time {
	if s := strings.TrimSpace(utcRaw); s != "" {
		for _, layout := range sgcUTCTimeLayouts {
			if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
				return t
			}
		}
	}
	if s := strings.TrimSpace(localRaw); s != "" {
		for _, layout := range sgcUTCTimeLayouts {
			if t, err := time.ParseInLocation(layout, s, sgcCOTZone); err == nil {
				return t.UTC()
			}
		}
	}
	if logFn != nil {
		logFn("SGC: failed to parse timestamps (utc=%q, local=%q), using now", utcRaw, localRaw)
	}
	return time.Now().UTC()
}

func (s *SGCScraper) validateEvents(events []alert.Sismo) error {
	return validateEvents(events)
}

func validateEvents(events []alert.Sismo) error {
	for i, e := range events {
		if e.Magnitude <= 0 || e.Magnitude > 10 {
			return fmt.Errorf("event %d: implausible magnitude %.1f", i, e.Magnitude)
		}
		if e.Latitude < -90 || e.Latitude > 90 {
			return fmt.Errorf("event %d: implausible latitude %.3f", i, e.Latitude)
		}
		if e.Longitude < -180 || e.Longitude > 180 {
			return fmt.Errorf("event %d: implausible longitude %.3f", i, e.Longitude)
		}
	}
	return nil
}

func parseSpecificLocation(place string, nearby string) string {
	place = strings.TrimSpace(place)
	nearby = strings.TrimSpace(nearby)
	if nearby == "" {
		return place
	}

	nearby = regexp.MustCompile(`(?i)^Municipios cercanos:\s*`).ReplaceAllString(nearby, "")

	type locationCandidate struct {
		name     string
		distance float64
	}

	candidates := make([]locationCandidate, 0)
	for _, part := range strings.Split(nearby, ",") {
		part = strings.TrimSpace(part)
		match := sgcDistancePattern.FindStringSubmatchIndex(part)
		if match == nil {
			continue
		}

		distanceText := part[match[2]:match[3]]
		distanceText = strings.ReplaceAll(distanceText, ",", ".")
		distance, err := strconv.ParseFloat(distanceText, 64)
		if err != nil {
			continue
		}

		name := strings.TrimSpace(part[:match[0]])
		name = strings.TrimSpace(strings.Trim(name, "-"))
		name = strings.Join(strings.Fields(name), " ")
		if name == "" {
			continue
		}

		candidates = append(candidates, locationCandidate{name: name, distance: distance})
	}

	if len(candidates) == 0 {
		return place
	}

	nearest := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.distance < nearest.distance {
			nearest = candidate
		}
	}

	locationName := nearest.name
	department := ""
	if open := strings.LastIndex(locationName, "("); open >= 0 && strings.HasSuffix(locationName, ")") {
		department = strings.TrimSpace(locationName[open+1 : len(locationName)-1])
		locationName = strings.TrimSpace(locationName[:open])
	}

	lowerPlace := strings.ToLower(place)
	if department != "" {
		if strings.EqualFold(department, "venezuela") || strings.EqualFold(department, "colombia") {
			department = cases.Title(language.Spanish).String(strings.ToLower(department))
		}
		locationName = strings.Join(strings.Fields(locationName), " ")
		locationName += ", " + department
		if !strings.EqualFold(department, "venezuela") &&
			!strings.EqualFold(department, "colombia") &&
			strings.Contains(lowerPlace, "colombia") &&
			!strings.Contains(lowerPlace, "venezuela") {
			locationName += ", Colombia"
		}
	} else if strings.Contains(lowerPlace, "venezuela") &&
		!strings.Contains(lowerPlace, "colombia") {
		locationName += ", Venezuela"
	} else if strings.Contains(lowerPlace, "colombia") &&
		!strings.Contains(lowerPlace, "venezuela") {
		locationName += ", Colombia"
	}

	distanceText := formatSGCDistance(nearest.distance)
	return fmt.Sprintf("%s (%s km)", strings.TrimSpace(locationName), distanceText)
}

func formatSGCDistance(distance float64) string {
	if distance == float64(int64(distance)) {
		return strconv.FormatInt(int64(distance), 10)
	}
	return strconv.FormatFloat(distance, 'f', 1, 64)
}
