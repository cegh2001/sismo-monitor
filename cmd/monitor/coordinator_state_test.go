package main

import (
	"path/filepath"
	"sismo-monitor/internal/alert"
	"testing"
	"time"
)

func TestCoordinatorStateStore_Empty(t *testing.T) {
	dir := t.TempDir()
	store := NewCoordinatorStateStore(filepath.Join(dir, "state.json"))

	if err := store.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Should return zero value for unknown cell
	if got := store.GetPrevState("G_22_12"); got != alert.PhaseEstable {
		t.Errorf("GetPrevState = %v, want PhaseEstable", got)
	}

	// Should return false for unknown cooldown
	if _, ok := store.GetCooldown("G_22_12"); ok {
		t.Error("GetCooldown should return false for unknown cell")
	}

	// Should return false for unknown notification
	if store.AlreadyNotified("event:test") {
		t.Error("AlreadyNotified should return false for unknown key")
	}
}

func TestCoordinatorStateStore_SetAndGet(t *testing.T) {
	dir := t.TempDir()
	store := NewCoordinatorStateStore(filepath.Join(dir, "state.json"))

	// Set prevState
	if err := store.SetPrevState("G_22_12", alert.PhasePrecursor); err != nil {
		t.Fatalf("SetPrevState: %v", err)
	}
	if got := store.GetPrevState("G_22_12"); got != alert.PhasePrecursor {
		t.Errorf("GetPrevState = %v, want PhasePrecursor", got)
	}

	// Set cooldown
	now := time.Now()
	if err := store.SetCooldown("G_22_12", now); err != nil {
		t.Fatalf("SetCooldown: %v", err)
	}
	if got, ok := store.GetCooldown("G_22_12"); !ok || !got.Equal(now) {
		t.Errorf("GetCooldown = %v, %v, want %v, true", got, ok, now)
	}

	// Mark notified
	if err := store.MarkNotified("event:test"); err != nil {
		t.Fatalf("MarkNotified: %v", err)
	}
	if !store.AlreadyNotified("event:test") {
		t.Error("AlreadyNotified should return true after marking")
	}
}

func TestCoordinatorStateStore_PersistAndReload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")

	// Create store and set some state
	store1 := NewCoordinatorStateStore(path)
	if err := store1.SetPrevState("G_22_12", alert.PhaseReplicas); err != nil {
		t.Fatalf("SetPrevState: %v", err)
	}
	if err := store1.SetCooldown("G_22_12", time.Now()); err != nil {
		t.Fatalf("SetCooldown: %v", err)
	}
	if err := store1.MarkNotified("event:abc"); err != nil {
		t.Fatalf("MarkNotified: %v", err)
	}

	// Create new store and load
	store2 := NewCoordinatorStateStore(path)
	if err := store2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Verify state survived
	if got := store2.GetPrevState("G_22_12"); got != alert.PhaseReplicas {
		t.Errorf("GetPrevState after reload = %v, want PhaseReplicas", got)
	}
	if _, ok := store2.GetCooldown("G_22_12"); !ok {
		t.Error("GetCooldown after reload should return true")
	}
	if !store2.AlreadyNotified("event:abc") {
		t.Error("AlreadyNotified after reload should return true")
	}
}

func TestCoordinatorStateStore_PruneNotified(t *testing.T) {
	dir := t.TempDir()
	store := NewCoordinatorStateStore(filepath.Join(dir, "state.json"))

	// Mark some notifications
	if err := store.MarkNotified("event:old"); err != nil {
		t.Fatalf("MarkNotified old: %v", err)
	}
	if err := store.MarkNotified("event:new"); err != nil {
		t.Fatalf("MarkNotified new: %v", err)
	}

	// Manually set old timestamp (simulate old entry)
	state := store.GetAllState()
	state.Notified["event:old"] = time.Now().Add(-48 * time.Hour)
	// Save directly to bypass the lock
	store.mu.Lock()
	store.state = state
	store.mu.Unlock()
	if err := store.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}

	// Prune with 24h maxAge
	if err := store.PruneNotified(24 * time.Hour); err != nil {
		t.Fatalf("PruneNotified: %v", err)
	}

	// Old entry should be gone
	if store.AlreadyNotified("event:old") {
		t.Error("Old entry should have been pruned")
	}
	// New entry should survive
	if !store.AlreadyNotified("event:new") {
		t.Error("New entry should survive pruning")
	}
}

func TestCoordinatorStateStore_EmptyKeyIsNoop(t *testing.T) {
	dir := t.TempDir()
	store := NewCoordinatorStateStore(filepath.Join(dir, "state.json"))

	if store.AlreadyNotified("") {
		t.Error("Empty key should never be notified")
	}
	if err := store.MarkNotified(""); err != nil {
		t.Errorf("MarkNotified empty key should be no-op: %v", err)
	}
}

func TestCoordinatorStateStore_SkipsNoOpWrites(t *testing.T) {
	dir := t.TempDir()
	store := NewCoordinatorStateStore(filepath.Join(dir, "state.json"))
	now := time.Now().UTC().Truncate(time.Second)

	if err := store.SetPrevState("G_1_1", alert.PhaseAtencion); err != nil {
		t.Fatalf("initial SetPrevState: %v", err)
	}
	if err := store.SetCooldown("G_1_1", now); err != nil {
		t.Fatalf("initial SetCooldown: %v", err)
	}
	if err := store.MarkNotified("event:fresh"); err != nil {
		t.Fatalf("initial MarkNotified: %v", err)
	}
	savesBefore := store.saveCount

	if err := store.SetPrevState("G_1_1", alert.PhaseAtencion); err != nil {
		t.Fatalf("repeat SetPrevState: %v", err)
	}
	if err := store.SetCooldown("G_1_1", now); err != nil {
		t.Fatalf("repeat SetCooldown: %v", err)
	}
	if err := store.PruneNotified(24 * time.Hour); err != nil {
		t.Fatalf("no-op PruneNotified: %v", err)
	}

	if store.saveCount != savesBefore {
		t.Errorf("Expected no extra saves on no-op mutations: before=%d, after=%d", savesBefore, store.saveCount)
	}
}

func TestCoordinatorStateStore_DeferredBatchFlush(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	store := NewCoordinatorStateStore(path)
	now := time.Now().UTC().Truncate(time.Second)

	if !store.SetPrevStateDeferred("G_1_1", alert.PhaseAtencion) {
		t.Error("Expected first SetPrevStateDeferred to report change")
	}
	if store.SetPrevStateDeferred("G_1_1", alert.PhaseAtencion) {
		t.Error("Expected duplicate SetPrevStateDeferred to report no change")
	}
	if !store.SetPrevStateDeferred("G_2_2", alert.PhaseEstable) {
		t.Error("Expected first SetPrevStateDeferred for new zero-phase cell to report change")
	}
	if !store.SetCooldownDeferred("G_1_1", now) {
		t.Error("Expected SetCooldownDeferred to report change")
	}
	if !store.MarkNotifiedDeferred("event:batch-1") {
		t.Error("Expected MarkNotifiedDeferred to report change")
	}
	if store.MarkNotifiedDeferred("") {
		t.Error("Expected empty MarkNotifiedDeferred to return false")
	}

	if store.saveCount != 0 {
		t.Fatalf("Expected 0 disk writes before Flush, got %d", store.saveCount)
	}

	if err := store.Flush(); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	if store.saveCount != 1 {
		t.Fatalf("Expected exactly 1 disk write after Flush, got %d", store.saveCount)
	}

	// Second Flush with no mutations must be a no-op.
	if err := store.Flush(); err != nil {
		t.Fatalf("second Flush failed: %v", err)
	}
	if store.saveCount != 1 {
		t.Fatalf("Expected saveCount to stay 1 after clean Flush, got %d", store.saveCount)
	}

	reloaded := NewCoordinatorStateStore(path)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("Load reloaded state: %v", err)
	}
	if got := reloaded.GetPrevState("G_1_1"); got != alert.PhaseAtencion {
		t.Errorf("Expected reloaded G_1_1 PhaseAtencion, got %v", got)
	}
	if !reloaded.AlreadyNotified("event:batch-1") {
		t.Error("Expected reloaded state to contain event:batch-1")
	}
}
