package alert

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// defaultGapWriteDebounce coalesces bursts of GapAnalyzer updates before
// performing an atomic disk write.
const defaultGapWriteDebounce = 5 * time.Second

// GapAnalyzer manages seismic gap analysis for Venezuelan grid cells.
type GapAnalyzer struct {
	mu            sync.RWMutex
	saveMu        sync.Mutex
	sismos        []Sismo
	sismosMap     map[string]int     // Quick O(1) deduplication
	cellSismosMap map[string][]Sismo // Group sismos by grid cell (sorted by Time)
	dbPath        string
	saveChan      chan struct{}
	writeDebounce time.Duration
	writerRunning bool // true if StartWriter background worker is running
}

// NewGapAnalyzer creates a new GapAnalyzer.
func NewGapAnalyzer(dbPath string) *GapAnalyzer {
	return &GapAnalyzer{
		dbPath:        dbPath,
		saveChan:      make(chan struct{}, 1),
		writeDebounce: defaultGapWriteDebounce,
		sismosMap:     make(map[string]int),
		cellSismosMap: make(map[string][]Sismo),
	}
}

// SetWriteDebounce configures the background writer coalescing delay.
// Intended for tests and tuning; call before StartWriter.
func (g *GapAnalyzer) SetWriteDebounce(d time.Duration) {
	if d <= 0 {
		return
	}
	g.mu.Lock()
	g.writeDebounce = d
	g.mu.Unlock()
}

// Load loads historical sismos from the JSON database.
func (g *GapAnalyzer) Load() error {
	g.mu.Lock()
	defer g.mu.Unlock()

	if _, err := os.Stat(g.dbPath); os.IsNotExist(err) {
		g.sismos = []Sismo{}
		g.rebuildIndexesLocked()
		return nil
	}

	data, err := os.ReadFile(g.dbPath)
	if err != nil {
		return fmt.Errorf("read db file failed: %w", err)
	}

	var sismos []Sismo
	if err := json.Unmarshal(data, &sismos); err != nil {
		return fmt.Errorf("unmarshal db failed: %w", err)
	}

	g.sismos = sismos
	g.rebuildIndexesLocked()
	return nil
}

// Save persists the in-memory sismos atomically to the JSON database without
// holding g.mu during JSON marshaling or disk I/O.
func (g *GapAnalyzer) Save() error {
	g.mu.RLock()
	realSismos := g.snapshotRealSismosLocked()
	g.mu.RUnlock()
	return g.writeSismosAtomic(realSismos)
}

// snapshotRealSismosLocked copies non-simulation events (caller holds g.mu read or write lock).
func (g *GapAnalyzer) snapshotRealSismosLocked() []Sismo {
	realSismos := make([]Sismo, 0, len(g.sismos))
	for _, s := range g.sismos {
		if s.Source != "Simulation" {
			realSismos = append(realSismos, s)
		}
	}
	return realSismos
}

// writeSismosAtomic writes the given events to a temp file, fsyncs, closes, and
// atomically renames it into place.
func (g *GapAnalyzer) writeSismosAtomic(realSismos []Sismo) error {
	g.saveMu.Lock()
	defer g.saveMu.Unlock()

	dir := filepath.Dir(g.dbPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create dir failed: %w", err)
	}

	data, err := json.MarshalIndent(realSismos, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal db failed: %w", err)
	}

	tmpPath := g.dbPath + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return fmt.Errorf("open tmp db file failed: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		closeErr := f.Close()
		removeErr := os.Remove(tmpPath)
		if closeErr != nil {
			return fmt.Errorf("write tmp db file failed: %w (close tmp db file: %v; remove tmp db file: %v)", err, closeErr, removeErr)
		}
		if removeErr != nil {
			return fmt.Errorf("write tmp db file failed: %w (remove tmp db file: %v)", err, removeErr)
		}
		return fmt.Errorf("write tmp db file failed: %w", err)
	}
	if err := f.Sync(); err != nil {
		closeErr := f.Close()
		removeErr := os.Remove(tmpPath)
		if closeErr != nil {
			return fmt.Errorf("sync tmp db file failed: %w (close tmp db file: %v; remove tmp db file: %v)", err, closeErr, removeErr)
		}
		if removeErr != nil {
			return fmt.Errorf("sync tmp db file failed: %w (remove tmp db file: %v)", err, removeErr)
		}
		return fmt.Errorf("sync tmp db file failed: %w", err)
	}
	if err := f.Close(); err != nil {
		if removeErr := os.Remove(tmpPath); removeErr != nil {
			return fmt.Errorf("close tmp db file failed: %w (remove tmp db file: %v)", err, removeErr)
		}
		return fmt.Errorf("close tmp db file failed: %w", err)
	}
	if err := os.Rename(tmpPath, g.dbPath); err != nil {
		if removeErr := os.Remove(tmpPath); removeErr != nil {
			return fmt.Errorf("rename tmp db file failed: %w (remove tmp db file: %v)", err, removeErr)
		}
		return fmt.Errorf("rename tmp db file failed: %w", err)
	}
	return nil
}

// SetSismos replaces the internal sismos list (primarily for testing or seed).
func (g *GapAnalyzer) SetSismos(sismos []Sismo) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.sismos = sismos
	g.rebuildIndexesLocked()
}

// PurgeSimulationEvents removes all simulation events from the in-memory
// sismos list and rebuilds indexes. This prevents accumulation of synthetic
// test events that cause false-positive instability triggers on repeated runs.
func (g *GapAnalyzer) PurgeSimulationEvents() {
	g.mu.Lock()
	defer g.mu.Unlock()

	var filtered []Sismo
	for _, s := range g.sismos {
		if s.Source != "Simulation" {
			filtered = append(filtered, s)
		}
	}
	g.sismos = filtered
	g.rebuildIndexesLocked()
}

// Add adds a new sismo to the database and evaluates if it triggers a LevelInstability alert.
func (g *GapAnalyzer) Add(s Sismo) (bool, error) {
	g.mu.Lock()

	finish := func(trigger bool, shouldPersist bool) (bool, error) {
		var syncSnapshot []Sismo
		needsSyncSave := false
		if shouldPersist {
			if g.writerRunning {
				if g.saveChan != nil {
					select {
					case g.saveChan <- struct{}{}:
					default:
					}
				}
			} else {
				syncSnapshot = g.snapshotRealSismosLocked()
				needsSyncSave = true
			}
		}
		g.mu.Unlock()
		if needsSyncSave {
			if err := g.writeSismosAtomic(syncSnapshot); err != nil {
				return trigger, fmt.Errorf("persist gap state after add: %w", err)
			}
		}
		return trigger, nil
	}

	// 0. Deduplicate: update in place when timestamp and cell are unchanged.
	if s.ID != "" {
		if idx, found := g.sismosMap[s.ID]; found {
			old := g.sismos[idx]
			g.sismos[idx] = s
			if old.Time.Equal(s.Time) && old.GridCell == s.GridCell {
				if s.GridCell != "" && s.GridCell != "OUT_OF_BOUNDS" {
					cellList := g.cellSismosMap[s.GridCell]
					for i := range cellList {
						if cellList[i].ID == s.ID {
							cellList[i] = s
							break
						}
					}
				}
			} else {
				g.rebuildIndexesLocked()
			}
			return finish(false, old.Source != "Simulation" || s.Source != "Simulation")
		}
	}

	trigger := false
	if s.GridCell != "" && s.GridCell != "OUT_OF_BOUNDS" {
		// 1. Gather all shallow/crustal sismos (Depth <= 35.0 km) with Mag >= 2.0 in the 12-hour window ending at s.Time
		cutoff := s.Time.Add(-12 * time.Hour)
		var swarm []Sismo

		if cellSismos, found := g.cellSismosMap[s.GridCell]; found {
			for _, prev := range cellSismos {
				if prev.Magnitude >= 2.0 && (prev.Depth <= 35.0 || prev.Depth == 0.0) &&
					(prev.Time.After(cutoff) || prev.Time.Equal(cutoff)) &&
					(prev.Time.Before(s.Time) || prev.Time.Equal(s.Time)) {
					swarm = append(swarm, prev)
				}
			}
		}

		if s.Magnitude >= 2.0 && (s.Depth <= 35.0 || s.Depth == 0.0) {
			swarm = append(swarm, s)
		}

		if len(swarm) >= 3 {
			// Find the earliest sismo in the 12-hour swarm window
			earliest := s.Time
			for _, sw := range swarm {
				if sw.Time.Before(earliest) {
					earliest = sw.Time
				}
			}

			// Check if the cell was locked BEFORE the earliest swarm event
			if g.isLockedAt(s.GridCell, earliest) {
				trigger = true
			}
		}
	}

	now := time.Now()
	twoYearsAgo := now.AddDate(-2, 0, 0)
	inOrder := len(g.sismos) == 0 || !s.Time.Before(g.sismos[len(g.sismos)-1].Time)
	withinRetention := s.Time.After(twoYearsAgo)

	g.sismos = append(g.sismos, s)
	pruned := g.cleanupOldSismosLocked(now)
	if !pruned && inOrder && withinRetention {
		newIdx := len(g.sismos) - 1
		if s.ID != "" {
			g.sismosMap[s.ID] = newIdx
		}
		if s.GridCell != "" && s.GridCell != "OUT_OF_BOUNDS" {
			g.cellSismosMap[s.GridCell] = append(g.cellSismosMap[s.GridCell], s)
		}
	} else {
		g.rebuildIndexesLocked()
	}

	return finish(trigger, s.Source != "Simulation")
}

func (g *GapAnalyzer) cleanupOldSismosLocked(now time.Time) bool {
	if len(g.sismos) == 0 {
		return false
	}
	twoYearsAgo := now.AddDate(-2, 0, 0)
	// g.sismos is sorted chronologically, so an O(1) prefix check avoids copying when nothing expires.
	if g.sismos[0].Time.After(twoYearsAgo) {
		return false
	}
	idx := sort.Search(len(g.sismos), func(i int) bool {
		return g.sismos[i].Time.After(twoYearsAgo)
	})
	keep := make([]Sismo, len(g.sismos)-idx)
	copy(keep, g.sismos[idx:])
	g.sismos = keep
	return true
}

// IsLocked checks if a grid cell is currently locked at time 'now'.
func (g *GapAnalyzer) IsLocked(gridCell string, now time.Time) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.isLockedAt(gridCell, now)
}

// GetActiveLockSegments returns locked grid cells at time 'now'.
func (g *GapAnalyzer) GetActiveLockSegments(now time.Time) []string {
	g.mu.RLock()
	defer g.mu.RUnlock()

	var locked []string
	for cell := range g.cellSismosMap {
		if g.isLockedAt(cell, now) {
			locked = append(locked, cell)
		}
	}
	return locked
}

// GetAllCells returns the names of every grid cell with at least one stored
// evento. The result is sorted alphabetically for deterministic iteration.
// Used by the coordinator to snapshot phase state for the union of locked
// cells and recently-active cells (the latter may not be "locked" yet still
// be in ORANGE/RED state from a recent mainshock).
func (g *GapAnalyzer) GetAllCells() []string {
	g.mu.RLock()
	defer g.mu.RUnlock()

	cells := make([]string, 0, len(g.cellSismosMap))
	for cell := range g.cellSismosMap {
		cells = append(cells, cell)
	}
	sort.Strings(cells)
	return cells
}

// GetCellEvents returns sismos in the given grid cell with Time >= since,
// in chronological order (oldest first). The result is a fresh slice —
// callers may freely modify it. If the cell is unknown or the cutoff is in
// the future, returns an empty (non-nil) slice.
//
// O(log n) per call via binary search on the time-sorted cell slice.
func (g *GapAnalyzer) GetCellEvents(gridCell string, since time.Time) []Sismo {
	g.mu.RLock()
	defer g.mu.RUnlock()

	cellSismos, found := g.cellSismosMap[gridCell]
	if !found {
		return []Sismo{}
	}

	// Binary search for the first event with Time >= since.
	idx := sort.Search(len(cellSismos), func(i int) bool {
		return !cellSismos[i].Time.Before(since)
	})

	if idx >= len(cellSismos) {
		return []Sismo{}
	}

	// Return a copy to keep the internal index isolated from the caller.
	out := make([]Sismo, len(cellSismos)-idx)
	copy(out, cellSismos[idx:])
	return out
}

// GetSismosSnapshot returns an isolated copy of all stored seismic events.
func (g *GapAnalyzer) GetSismosSnapshot() []Sismo {
	g.mu.RLock()
	defer g.mu.RUnlock()

	out := make([]Sismo, len(g.sismos))
	copy(out, g.sismos)
	return out
}

// Count returns the total number of seismic events currently tracked.
func (g *GapAnalyzer) Count() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return len(g.sismos)
}

// isLockedAt evaluates lock state at time 't' without acquiring locks.
func (g *GapAnalyzer) isLockedAt(gridCell string, t time.Time) bool {
	cellSismos, found := g.cellSismosMap[gridCell]
	if !found {
		return false
	}

	// Filter using binary search for time < t
	idx := sort.Search(len(cellSismos), func(i int) bool {
		return !cellSismos[i].Time.Before(t)
	})

	if idx == 0 {
		return false
	}

	filteredCount := idx
	earliest := cellSismos[0].Time

	span := t.Sub(earliest)
	months := span.Hours() / (24.0 * 30.0)
	if months < 1.0 {
		months = 1.0
	}

	avg := float64(filteredCount) / months
	if avg < 1.0 {
		return false
	}

	// 90 days of silence before t
	silenceCutoff := t.Add(-90 * 24 * time.Hour)
	latestSismoBeforeT := cellSismos[idx-1]
	if latestSismoBeforeT.Time.After(silenceCutoff) || latestSismoBeforeT.Time.Equal(silenceCutoff) {
		return false
	}

	return true
}

// rebuildIndexesLocked maintains index consistency (caller must hold lock).
func (g *GapAnalyzer) rebuildIndexesLocked() {
	// First, sort g.sismos by Time to make binary search on slices possible
	sort.Slice(g.sismos, func(i, j int) bool {
		return g.sismos[i].Time.Before(g.sismos[j].Time)
	})

	g.sismosMap = make(map[string]int, len(g.sismos))
	g.cellSismosMap = make(map[string][]Sismo)

	for i, s := range g.sismos {
		if s.ID != "" {
			g.sismosMap[s.ID] = i
		}
		if s.GridCell != "" && s.GridCell != "OUT_OF_BOUNDS" {
			g.cellSismosMap[s.GridCell] = append(g.cellSismosMap[s.GridCell], s)
		}
	}
}

// StartWriter runs in the background and coalesces atomic writes to disk.
func (g *GapAnalyzer) StartWriter(ctx context.Context) {
	g.mu.Lock()
	g.writerRunning = true
	debounce := g.writeDebounce
	g.mu.Unlock()

	if debounce <= 0 {
		debounce = defaultGapWriteDebounce
	}

	flush := func() {
		g.mu.RLock()
		snapshot := g.snapshotRealSismosLocked()
		g.mu.RUnlock()
		if err := g.writeSismosAtomic(snapshot); err != nil {
			fmt.Fprintf(os.Stderr, "persist gap state: %v\n", err)
		}
	}

	var (
		pending   bool
		timer     *time.Timer
		timerChan <-chan time.Time
	)

	stopTimer := func() {
		if timer == nil {
			return
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}

	for {
		select {
		case <-ctx.Done():
			stopTimer()
			// Drain a save signal that raced with context cancellation.
			select {
			case <-g.saveChan:
				pending = true
			default:
			}
			if pending {
				flush()
			}
			return

		case <-g.saveChan:
			if !pending {
				pending = true
				if timer == nil {
					timer = time.NewTimer(debounce)
				} else {
					timer.Reset(debounce)
				}
				timerChan = timer.C
			}

		case <-timerChan:
			if pending {
				pending = false
				timerChan = nil
				flush()
			}
		}
	}
}
