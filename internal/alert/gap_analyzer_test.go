package alert

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestGapAnalyzerLockedAndTrigger(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sismos_historicos.json")

	analyzer := NewGapAnalyzer(dbPath)

	// We define 'now' as our reference time.
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

	// Seed historical data:
	// We want to average >= 1 sismo/month.
	// Let's create 24 sismos in grid cell "G_0_0", one every 15 days, starting 2 years ago, and ending 100 days ago.
	var historical []Sismo
	startDate := now.AddDate(-2, 0, 0)
	endDate := now.Add(-100 * 24 * time.Hour)

	for date := startDate; date.Before(endDate); date = date.Add(15 * 24 * time.Hour) {
		historical = append(historical, Sismo{
			ID:        "hist",
			Source:    "USGS",
			Magnitude: 2.5,
			Depth:     10.0,
			Latitude:  10.0,
			Longitude: -67.0,
			Location:  "Venezuela Test Location",
			Time:      date,
			Distance:  100.0,
			GridCell:  "G_0_0",
		})
	}

	analyzer.SetSismos(historical)

	// Verify grid cell "G_0_0" is locked at time 'now'.
	// Since the last historical event was 100 days ago, it has 0 events in the last 90 days.
	lockedCells := analyzer.GetActiveLockSegments(now)
	found := false
	for _, c := range lockedCells {
		if c == "G_0_0" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("Expected grid cell 'G_0_0' to be locked, but it wasn't. Active gaps: %v", lockedCells)
	}

	// Now inject events in 'now' window and check for instability trigger.
	// Swarm requirement: >= 3 events with Mag >= 2.0 in 12h window inside a locked segment.
	e1 := Sismo{
		ID:        "event-1",
		Source:    "Simulation",
		Magnitude: 2.1,
		Depth:     10.0,
		Latitude:  10.0,
		Longitude: -67.0,
		Location:  "Venezuela Test Location",
		Time:      now.Add(1 * time.Hour),
		Distance:  100.0,
		GridCell:  "G_0_0",
	}

	e2 := Sismo{
		ID:        "event-2",
		Source:    "Simulation",
		Magnitude: 2.2,
		Depth:     10.0,
		Latitude:  10.0,
		Longitude: -67.0,
		Location:  "Venezuela Test Location",
		Time:      now.Add(2 * time.Hour),
		Distance:  100.0,
		GridCell:  "G_0_0",
	}

	e3 := Sismo{
		ID:        "event-3",
		Source:    "Simulation",
		Magnitude: 2.3,
		Depth:     10.0,
		Latitude:  10.0,
		Longitude: -67.0,
		Location:  "Venezuela Test Location",
		Time:      now.Add(3 * time.Hour),
		Distance:  100.0,
		GridCell:  "G_0_0",
	}

	// Add event 1. Should not trigger instability.
	trigger1, err := analyzer.Add(e1)
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if trigger1 {
		t.Errorf("Event 1 should not have triggered instability")
	}

	// Add event 2. Should not trigger instability.
	trigger2, err := analyzer.Add(e2)
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if trigger2 {
		t.Errorf("Event 2 should not have triggered instability")
	}

	// Add event 3. Should trigger instability!
	trigger3, err := analyzer.Add(e3)
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if !trigger3 {
		t.Errorf("Event 3 should have triggered instability")
	}
}

func TestGapAnalyzerDuplicateUpdate(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sismos_historicos.json")

	analyzer := NewGapAnalyzer(dbPath)

	now := time.Now()
	s := Sismo{
		ID:        "test-dup-1",
		Source:    "EMSC",
		Magnitude: 4.0,
		Latitude:  10.0,
		Longitude: -67.0,
		Time:      now,
		GridCell:  "G_0_0",
	}

	_, err := analyzer.Add(s)
	if err != nil {
		t.Fatalf("Failed to add sismo: %v", err)
	}

	s.Magnitude = 4.5
	s.Source = "EMSC+Funvisis"
	_, err = analyzer.Add(s)
	if err != nil {
		t.Fatalf("Failed to add duplicate sismo: %v", err)
	}

	analyzer2 := NewGapAnalyzer(dbPath)
	err = analyzer2.Load()
	if err != nil {
		t.Fatalf("Failed to load analyzer: %v", err)
	}

	sismos := analyzer2.sismos
	if len(sismos) != 1 {
		t.Fatalf("Expected 1 sismo in database, got %d", len(sismos))
	}

	if sismos[0].Magnitude != 4.5 {
		t.Errorf("Expected updated magnitude 4.5, got %.1f", sismos[0].Magnitude)
	}

	if sismos[0].Source != "EMSC+Funvisis" {
		t.Errorf("Expected updated source 'EMSC+Funvisis', got %q", sismos[0].Source)
	}
}

func TestGapAnalyzerBackgroundWriter(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sismos_historicos_bg.json")

	analyzer := NewGapAnalyzer(dbPath)
	analyzer.SetWriteDebounce(50 * time.Millisecond)
	go analyzer.StartWriter(ctx)

	// Since we are writing asynchronously, Add should write to saveChan.
	s := Sismo{
		ID:        "test-bg-1",
		Source:    "EMSC",
		Magnitude: 3.5,
		Latitude:  10.0,
		Longitude: -67.0,
		Time:      time.Now(),
		GridCell:  "G_0_0",
	}

	_, err := analyzer.Add(s)
	if err != nil {
		t.Fatalf("Failed to add sismo: %v", err)
	}

	// Wait up to 200ms for background writer to run (since it coalesces updates).
	time.Sleep(150 * time.Millisecond)

	analyzer2 := NewGapAnalyzer(dbPath)
	err = analyzer2.Load()
	if err != nil {
		t.Fatalf("Failed to load: %v", err)
	}

	if len(analyzer2.sismos) != 1 {
		t.Errorf("Expected 1 sismo, got %d", len(analyzer2.sismos))
	}
}

func TestGapAnalyzerBackgroundWriterCoalesce(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sismos_historicos_coalesce.json")

	analyzer := NewGapAnalyzer(dbPath)
	analyzer.SetWriteDebounce(50 * time.Millisecond)
	go analyzer.StartWriter(ctx)

	// Add 5 sismos in rapid succession.
	for i := 0; i < 5; i++ {
		s := Sismo{
			ID:        fmt.Sprintf("coalesce-%d", i),
			Source:    "EMSC",
			Magnitude: 3.0 + float64(i)*0.1,
			Latitude:  10.0,
			Longitude: -67.0,
			Time:      time.Now().Add(time.Duration(i) * time.Second),
			GridCell:  "G_0_0",
		}
		_, err := analyzer.Add(s)
		if err != nil {
			t.Fatalf("Failed to add sismo: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Wait 150ms for coalescing to complete and the background writer to save to disk.
	time.Sleep(150 * time.Millisecond)

	analyzer2 := NewGapAnalyzer(dbPath)
	err := analyzer2.Load()
	if err != nil {
		t.Fatalf("Failed to load: %v", err)
	}

	if len(analyzer2.sismos) != 5 {
		t.Errorf("Expected 5 sismos to be saved, got %d", len(analyzer2.sismos))
	}
}

func TestGapAnalyzerPurgeSimulationEvents(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sismos_historicos.json")

	analyzer := NewGapAnalyzer(dbPath)

	now := time.Now()

	// Seed with a mix of real and simulation events
	realSismos := []Sismo{
		{ID: "real-1", Source: "USGS", Magnitude: 3.0, Latitude: 10.0, Longitude: -67.0, Time: now.AddDate(0, -6, 0), GridCell: "G_0_0"},
		{ID: "real-2", Source: "EMSC", Magnitude: 3.5, Latitude: 10.0, Longitude: -67.0, Time: now.AddDate(0, -5, 0), GridCell: "G_0_0"},
		{ID: "real-3", Source: "Funvisis", Magnitude: 2.8, Latitude: 10.0, Longitude: -67.0, Time: now.AddDate(0, -4, 0), GridCell: "G_0_0"},
		{ID: "real-4", Source: "USGS", Magnitude: 4.0, Latitude: 10.5, Longitude: -66.0, Time: now.AddDate(0, -3, 0), GridCell: "G_1_1"},
	}
	simSismos := []Sismo{
		{ID: "sim-1", Source: "Simulation", Magnitude: 2.5, Latitude: 10.0, Longitude: -67.0, Time: now.Add(-1 * time.Hour), GridCell: "G_0_0"},
		{ID: "sim-2", Source: "Simulation", Magnitude: 3.0, Latitude: 10.0, Longitude: -67.0, Time: now.Add(-30 * time.Minute), GridCell: "G_0_0"},
		{ID: "sim-3", Source: "Simulation", Magnitude: 2.0, Latitude: 10.5, Longitude: -66.0, Time: now.Add(-15 * time.Minute), GridCell: "G_1_1"},
	}

	all := append(append([]Sismo{}, realSismos...), simSismos...)
	analyzer.SetSismos(all)

	// Verify preconditions: all 7 events are present
	if len(analyzer.sismos) != 7 {
		t.Fatalf("Expected 7 sismos before purge, got %d", len(analyzer.sismos))
	}

	// Verify G_0_0 cell exists with all events (3 real + 2 sim = 5)
	cellSismos := analyzer.cellSismosMap["G_0_0"]
	if len(cellSismos) != 5 {
		t.Fatalf("Expected 5 sismos in G_0_0 before purge, got %d", len(cellSismos))
	}

	// Purge
	analyzer.PurgeSimulationEvents()

	// Verify only real sismos remain (4 total)
	if len(analyzer.sismos) != 4 {
		t.Errorf("Expected 4 sismos after purge, got %d", len(analyzer.sismos))
	}

	// Verify all remaining sismos are non-simulation
	for _, s := range analyzer.sismos {
		if s.Source == "Simulation" {
			t.Errorf("Found simulation event %q still present after purge", s.ID)
		}
	}

	// Verify G_0_0 cell now has only 3 events (the 3 real ones)
	cellSismos = analyzer.cellSismosMap["G_0_0"]
	if len(cellSismos) != 3 {
		t.Errorf("Expected 3 sismos in G_0_0 after purge, got %d", len(cellSismos))
	}

	// Verify G_1_1 cell now has only 1 event
	cellSismos = analyzer.cellSismosMap["G_1_1"]
	if len(cellSismos) != 1 {
		t.Errorf("Expected 1 sismo in G_1_1 after purge, got %d", len(cellSismos))
	}

	// Verify sismosMap is rebuilt: real IDs must exist, sim IDs must not
	if _, found := analyzer.sismosMap["real-1"]; !found {
		t.Error("Expected real-1 to exist in sismosMap after purge")
	}
	if _, found := analyzer.sismosMap["sim-1"]; found {
		t.Error("Expected sim-1 to be removed from sismosMap after purge")
	}
}

func TestGapAnalyzerGetCellEvents(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sismos_cell_events.json")

	analyzer := NewGapAnalyzer(dbPath)
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)

	// Seed 5 sismos in G_alpha over a 40-day span.
	// Index:  0     1     2     3     4
	// Age:   40d   20d   10d   5d    1d
	seed := []Sismo{
		{ID: "a0", GridCell: "G_alpha", Magnitude: 2.0, Time: now.Add(-40 * 24 * time.Hour)},
		{ID: "a1", GridCell: "G_alpha", Magnitude: 2.1, Time: now.Add(-20 * 24 * time.Hour)},
		{ID: "a2", GridCell: "G_alpha", Magnitude: 4.5, Time: now.Add(-10 * 24 * time.Hour)},
		{ID: "a3", GridCell: "G_alpha", Magnitude: 2.3, Time: now.Add(-5 * 24 * time.Hour)},
		{ID: "a4", GridCell: "G_alpha", Magnitude: 2.4, Time: now.Add(-1 * 24 * time.Hour)},
		// Decoy in another cell — must NOT appear in G_alpha results.
		{ID: "b0", GridCell: "G_beta", Magnitude: 3.0, Time: now.Add(-2 * 24 * time.Hour)},
	}
	analyzer.SetSismos(seed)

	t.Run("returns all events in cell with no cutoff", func(t *testing.T) {
		got := analyzer.GetCellEvents("G_alpha", time.Time{})
		if len(got) != 5 {
			t.Errorf("Expected 5 events in G_alpha, got %d", len(got))
		}
		// Must be sorted chronologically (oldest first)
		for i := 1; i < len(got); i++ {
			if got[i].Time.Before(got[i-1].Time) {
				t.Errorf("Events not sorted at index %d", i)
			}
		}
	})

	t.Run("returns only events on/after cutoff (7d boundary)", func(t *testing.T) {
		got := analyzer.GetCellEvents("G_alpha", now.Add(-7*24*time.Hour))
		// Expected: a3 (5d) and a4 (1d) only — 2 events
		if len(got) != 2 {
			t.Errorf("Expected 2 events since 7d cutoff, got %d", len(got))
		}
		if got[0].ID != "a3" {
			t.Errorf("Expected first event a3, got %s", got[0].ID)
		}
		if got[1].ID != "a4" {
			t.Errorf("Expected second event a4, got %s", got[1].ID)
		}
	})

	t.Run("returns only events on/after cutoff (14d boundary)", func(t *testing.T) {
		got := analyzer.GetCellEvents("G_alpha", now.Add(-14*24*time.Hour))
		// Expected: a2 (10d), a3 (5d), a4 (1d) — 3 events
		if len(got) != 3 {
			t.Errorf("Expected 3 events since 14d cutoff, got %d", len(got))
		}
		if got[0].ID != "a2" {
			t.Errorf("Expected first event a2, got %s", got[0].ID)
		}
	})

	t.Run("returns only events on/after cutoff (30d boundary)", func(t *testing.T) {
		got := analyzer.GetCellEvents("G_alpha", now.Add(-30*24*time.Hour))
		// Expected: a1 (20d), a2 (10d), a3 (5d), a4 (1d) — 4 events
		if len(got) != 4 {
			t.Errorf("Expected 4 events since 30d cutoff, got %d", len(got))
		}
		if got[0].ID != "a1" {
			t.Errorf("Expected first event a1, got %s", got[0].ID)
		}
	})

	t.Run("returns empty slice for unknown cell", func(t *testing.T) {
		got := analyzer.GetCellEvents("G_omega", now.Add(-7*24*time.Hour))
		if len(got) != 0 {
			t.Errorf("Expected 0 events for unknown cell, got %d", len(got))
		}
	})

	t.Run("returns empty slice when cutoff is in the future", func(t *testing.T) {
		got := analyzer.GetCellEvents("G_alpha", now.Add(24*time.Hour))
		if len(got) != 0 {
			t.Errorf("Expected 0 events for future cutoff, got %d", len(got))
		}
	})

	t.Run("does not leak events from other cells", func(t *testing.T) {
		got := analyzer.GetCellEvents("G_alpha", now.Add(-30*24*time.Hour))
		for _, ev := range got {
			if ev.GridCell != "G_alpha" {
				t.Errorf("Found event from cell %q in G_alpha result", ev.GridCell)
			}
		}
	})
}

func TestGapAnalyzerDepthFiltering(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "sismos_depth_test.json")

	analyzer := NewGapAnalyzer(dbPath)
	now := time.Now()

	// Seed 2 deep events (depth = 120km) in G_deep
	deepEvents := []Sismo{
		{ID: "d1", GridCell: "G_deep", Magnitude: 3.5, Depth: 120.0, Time: now.Add(-10 * time.Hour)},
		{ID: "d2", GridCell: "G_deep", Magnitude: 3.8, Depth: 150.0, Time: now.Add(-5 * time.Hour)},
	}
	analyzer.SetSismos(deepEvents)

	// Add a 3rd deep event — should NOT trigger instability because depth > 35km
	s3 := Sismo{ID: "d3", GridCell: "G_deep", Magnitude: 4.0, Depth: 180.0, Time: now}
	triggered, err := analyzer.Add(s3)
	if err != nil {
		t.Fatalf("Add failed: %v", err)
	}
	if triggered {
		t.Errorf("Expected deep swarm (z > 35km) to NOT trigger instability alarm, but got trigger=true")
	}
}

func TestGapAnalyzerSnapshotAndCount(t *testing.T) {
	tmpDir := t.TempDir()
	analyzer := NewGapAnalyzer(filepath.Join(tmpDir, "snapshot_test.json"))
	now := time.Now()

	analyzer.SetSismos([]Sismo{
		{ID: "s1", Magnitude: 3.1, Time: now.Add(-2 * time.Hour), GridCell: "G_1_1"},
		{ID: "s2", Magnitude: 3.4, Time: now.Add(-1 * time.Hour), GridCell: "G_1_1"},
	})

	if got := analyzer.Count(); got != 2 {
		t.Fatalf("Expected Count() = 2, got %d", got)
	}

	snap := analyzer.GetSismosSnapshot()
	if len(snap) != 2 {
		t.Fatalf("Expected snapshot len 2, got %d", len(snap))
	}

	// Mutating snapshot must not affect analyzer internals.
	snap[0].ID = "mutated"
	snap2 := analyzer.GetSismosSnapshot()
	if snap2[0].ID != "s1" {
		t.Errorf("Expected internal ID 's1' preserved, got %q", snap2[0].ID)
	}
}

func TestGapAnalyzerDefaultDebounceAndFlushOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "flush_on_cancel.json")

	analyzer := NewGapAnalyzer(dbPath)
	if analyzer.writeDebounce != 5*time.Second {
		t.Fatalf("Expected default writeDebounce 5s, got %v", analyzer.writeDebounce)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		analyzer.StartWriter(ctx)
	}()

	// Wait briefly until StartWriter marks writerRunning=true.
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		analyzer.mu.RLock()
		running := analyzer.writerRunning
		analyzer.mu.RUnlock()
		if running {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	if _, err := analyzer.Add(Sismo{
		ID:        "flush-1",
		Source:    "USGS",
		Magnitude: 3.7,
		Time:      time.Now(),
		GridCell:  "G_2_2",
	}); err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	// Cancel immediately (well before 5s debounce) and verify final flush happens.
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("StartWriter did not exit after cancel")
	}

	reloaded := NewGapAnalyzer(dbPath)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if reloaded.Count() != 1 || reloaded.GetSismosSnapshot()[0].ID != "flush-1" {
		t.Fatalf("Expected flushed event 'flush-1', got %+v", reloaded.GetSismosSnapshot())
	}
}

func TestGapAnalyzerAtomicSaveLeavesNoTempFile(t *testing.T) {
	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "atomic.json")

	analyzer := NewGapAnalyzer(dbPath)
	analyzer.SetSismos([]Sismo{
		{ID: "atom-1", Source: "EMSC", Magnitude: 4.1, Time: time.Now(), GridCell: "G_3_3"},
		{ID: "sim-skip", Source: "Simulation", Magnitude: 6.0, Time: time.Now(), GridCell: "G_3_3"},
	})

	if err := analyzer.Save(); err != nil {
		t.Fatalf("Save failed: %v", err)
	}

	if _, err := os.Stat(dbPath + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("Expected no leftover .tmp file after Save, stat err=%v", err)
	}

	reloaded := NewGapAnalyzer(dbPath)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if reloaded.Count() != 1 || reloaded.GetSismosSnapshot()[0].ID != "atom-1" {
		t.Errorf("Expected only 'atom-1' persisted, got %+v", reloaded.GetSismosSnapshot())
	}
}

func TestGapAnalyzerIncrementalAddAndUpdates(t *testing.T) {
	tmpDir := t.TempDir()
	analyzer := NewGapAnalyzer(filepath.Join(tmpDir, "inc.json"))
	now := time.Now().UTC().Truncate(time.Second)

	t1 := now.Add(-3 * time.Hour)
	t2 := now.Add(-2 * time.Hour)
	t3 := now.Add(-1 * time.Hour)
	tOutOfOrder := now.Add(-150 * time.Minute)

	// Chronological inserts (incremental fast path).
	if _, err := analyzer.Add(Sismo{ID: "e1", Source: "USGS", Magnitude: 2.5, Time: t1, GridCell: "G_1_1"}); err != nil {
		t.Fatalf("Add e1: %v", err)
	}
	if _, err := analyzer.Add(Sismo{ID: "e2", Source: "USGS", Magnitude: 3.0, Time: t2, GridCell: "G_1_1"}); err != nil {
		t.Fatalf("Add e2: %v", err)
	}
	if _, err := analyzer.Add(Sismo{ID: "e3", Source: "USGS", Magnitude: 3.2, Time: t3, GridCell: "G_1_1"}); err != nil {
		t.Fatalf("Add e3: %v", err)
	}

	// Same-time, same-cell update (in-place fast path).
	if _, err := analyzer.Add(Sismo{ID: "e2", Source: "USGS+Funvisis", Magnitude: 3.6, Time: t2, GridCell: "G_1_1"}); err != nil {
		t.Fatalf("Update e2 in-place: %v", err)
	}
	cellEvents := analyzer.GetCellEvents("G_1_1", t1)
	if len(cellEvents) != 3 {
		t.Fatalf("Expected 3 cell events after in-place update, got %d", len(cellEvents))
	}
	if cellEvents[1].Magnitude != 3.6 || cellEvents[1].Source != "USGS+Funvisis" {
		t.Errorf("Expected updated e2 in cell index, got %+v", cellEvents[1])
	}

	// Out-of-order insert (falls back to rebuildIndexesLocked).
	if _, err := analyzer.Add(Sismo{ID: "e1b", Source: "EMSC", Magnitude: 2.9, Time: tOutOfOrder, GridCell: "G_1_1"}); err != nil {
		t.Fatalf("Add out-of-order e1b: %v", err)
	}

	// Shifted time & cell update (falls back to rebuildIndexesLocked).
	t2Moved := now.Add(-30 * time.Minute)
	if _, err := analyzer.Add(Sismo{ID: "e2", Source: "USGS+Funvisis", Magnitude: 3.8, Time: t2Moved, GridCell: "G_2_2"}); err != nil {
		t.Fatalf("Update e2 shifted cell/time: %v", err)
	}

	if analyzer.Count() != 4 {
		t.Fatalf("Expected Count()=4, got %d", analyzer.Count())
	}

	g1 := analyzer.GetCellEvents("G_1_1", t1)
	if len(g1) != 3 {
		t.Fatalf("Expected 3 events remaining in G_1_1, got %d", len(g1))
	}
	if g1[0].ID != "e1" || g1[1].ID != "e1b" || g1[2].ID != "e3" {
		t.Errorf("Expected chronological order [e1, e1b, e3] in G_1_1, got [%s, %s, %s]", g1[0].ID, g1[1].ID, g1[2].ID)
	}

	g2 := analyzer.GetCellEvents("G_2_2", t1)
	if len(g2) != 1 || g2[0].ID != "e2" || g2[0].Magnitude != 3.8 {
		t.Errorf("Expected moved e2 (M3.8) in G_2_2, got %+v", g2)
	}

	snap := analyzer.GetSismosSnapshot()
	for i := 1; i < len(snap); i++ {
		if snap[i].Time.Before(snap[i-1].Time) {
			t.Errorf("Snapshot not sorted at index %d", i)
		}
	}
}

