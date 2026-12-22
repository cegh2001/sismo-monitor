package ingest

import (
	"fmt"
	"time"

	"sismo-monitor/internal/alert"
)

func sismoRevisionFingerprint(e alert.Sismo) string {
	return fmt.Sprintf("%.2f|%.2f|%.4f|%.4f|%s|%d",
		e.Magnitude,
		e.Depth,
		e.Latitude,
		e.Longitude,
		e.Location,
		e.Time.UTC().Unix(),
	)
}

func pruneSeen(seenEvents map[string]time.Time, seenFingerprints map[string]string, cutoff time.Time) {
	for id, addedAt := range seenEvents {
		if addedAt.Before(cutoff) {
			delete(seenEvents, id)
			delete(seenFingerprints, id)
		}
	}
}

// shouldDispatchEvent returns true when an event is new or when its fields
// changed relative to the last dispatched fingerprint for the same ID.
// If seenEvents already contains the ID without a recorded fingerprint
// (e.g., seeded directly in tests), it is treated as unchanged.
func shouldDispatchEvent(seenEvents map[string]time.Time, seenFingerprints map[string]string, e alert.Sismo, now time.Time) bool {
	fp := sismoRevisionFingerprint(e)
	if _, seen := seenEvents[e.ID]; seen {
		prevFP, hasFP := seenFingerprints[e.ID]
		if !hasFP || prevFP == fp {
			return false
		}
		seenEvents[e.ID] = now
		seenFingerprints[e.ID] = fp
		return true
	}
	seenEvents[e.ID] = now
	seenFingerprints[e.ID] = fp
	return true
}
