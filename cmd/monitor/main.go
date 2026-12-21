package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"sismo-monitor/internal/alert"
	"sismo-monitor/internal/api"
	"sismo-monitor/internal/config"
	"sismo-monitor/internal/ingest"
	"sismo-monitor/internal/llm"
	"sismo-monitor/internal/tui"
)

func main() {
	headlessFlag := flag.Bool("headless", false, "Run as a headless background daemon without TUI")
	daemonFlag := flag.Bool("daemon", false, "Alias for --headless")
	flag.Parse()

	// Load configuration
	cfg := config.Load()
	headless := *headlessFlag || *daemonFlag || cfg.Headless

	// Parent signal-aware context for all background goroutines
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancel := context.WithCancel(sigCtx)
	defer cancel()

	var wg sync.WaitGroup
	spawn := func(fn func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			fn()
		}()
	}

	var tuiChan chan tea.Msg
	if !headless {
		// Channel to send updates (sismos, logs, stats) to the TUI
		tuiChan = make(chan tea.Msg, 1000)
	}

	// Thread-safe logging function mapping to stdout/stderr in headless mode or TUI logs
	tuiLog := func(format string, args ...interface{}) {
		if headless {
			log.Printf(format, args...)
			return
		}
		msg := fmt.Sprintf(format, args...)
		select {
		case tuiChan <- tui.MsgLog(msg):
		default:
		}
	}

	tuiLog("System initializing (mode: %s)...", map[bool]string{true: "headless", false: "tui"}[headless])

	// Internal sismo channel for workers to push to the coordinator
	eventChan := make(chan alert.Sismo, 200)

	// Fast-path channel: EMSC events are also dispatched here so the FastPath
	// goroutine can emit an [EARLY WARNING] Pushover alert within ~2s of
	// WebSocket receipt — well before the 30-90s coordinator pipeline
	// (dedup → classify → notify) completes. Sized to absorb short bursts
	// without dropping; drops log a [FASTPATH] warning and are safe.
	fastOut := make(chan alert.Sismo, 10)

	// Initialize Alert Engine
	swarmQueue := alert.NewSwarmQueue()
	var notifier interface {
		alert.Notifier
		SendNow(alert.Alert) error
	}

	if cfg.AlertProvider == "gotify" {
		if err := alert.EnsureGotifyServerRunning(ctx, cfg.GotifyURL, tuiLog); err != nil {
			tuiLog("Gotify Auto-Runner Warning: %v", err)
		}
		notifier = alert.NewGotifyNotifier(cfg.GotifyURL, cfg.GotifyAppToken, tuiLog)
		tuiLog("Notification Provider: Gotify (%s)", cfg.GotifyURL)
	} else {
		notifier = alert.NewPushoverNotifier(cfg.PushoverAppToken, cfg.PushoverUserKey, tuiLog)
		tuiLog("Notification Provider: Pushover")
	}

	// Initialize Deduplicator
	deduplicator := alert.NewDeduplicator(120*time.Second, 50.0)
	spawn(func() { deduplicator.StartCleanup(ctx) })

	// Start rate-limited notification loop
	spawn(func() { notifier.Start(ctx) })

	// Initialize Gap Analyzer
	gapAnalyzer := alert.NewGapAnalyzer("data/sismos_historicos.json")
	spawn(func() { gapAnalyzer.StartWriter(ctx) })
	if err := gapAnalyzer.Load(); err != nil {
		tuiLog("Failed to load historical gaps database: %v", err)
	}

	// Initialize persistent coordinator state store (survives restarts).
	// This stores prevState, cooldown, and notification keys to prevent
	// re-firing notifications and re-triggering LLM synthesis after restarts.
	coordStateStore := NewCoordinatorStateStore("data/coordinator_state.json")
	if err := coordStateStore.Load(); err != nil {
		tuiLog("Failed to load coordinator state: %v", err)
	}
	spawn(func() {
		// Prune old notification keys every hour (keep 30 days)
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := coordStateStore.PruneNotified(30 * 24 * time.Hour); err != nil {
					tuiLog("Failed to prune coordinator state: %v", err)
				}
			}
		}
	})

	// Seed historical database if empty
	histWorker := ingest.NewUSGSHistoricalWorker(cfg.USGSHistoricalURL, tuiLog)
	dbFile := "data/sismos_historicos.json"
	needsSeed := false
	if fi, err := os.Stat(dbFile); os.IsNotExist(err) || fi.Size() <= 4 {
		needsSeed = true
	}
	if needsSeed {
		tuiLog("Historical database empty, seeding from USGS...")
		twoYearsAgo := time.Now().AddDate(-2, 0, 0)
		histSismos, err := histWorker.Fetch(ctx, twoYearsAgo)
		if err != nil {
			tuiLog("Error fetching historical data: %v", err)
		} else {
			gapAnalyzer.SetSismos(histSismos)
			if err := gapAnalyzer.Save(); err != nil {
				tuiLog("Failed to save historical data: %v", err)
			} else {
				tuiLog("Successfully seeded %d historical events.", len(histSismos))
			}
		}
	}

	// Start EMSC WebSocket consumer client (dual-channel: feeds both the
	// main coordinator pipeline and the fast-path early-warning channel).
	emscClient := ingest.NewEMSCClient(tuiLog)
	if cfg.EMSCFastPathEnabled {
		// Build a FastPath with parsed family locations and an independent
		// cooldown — its own rate limiter must NOT share the main notifier's.
		familyLocs := ingest.ParseFamilyLocations(strings.Join(cfg.EMSCFastPathFamilyLocations, ";"))
		fp := ingest.NewFastPath(
			true,
			cfg.EMSCFastPathMagThreshold,
			time.Duration(cfg.EMSCFastPathRateLimitSec)*time.Second,
			familyLocs,
			notifier,
			tuiLog,
		)
		spawn(func() { fp.Start(ctx, fastOut) })
		tuiLog("Fast-path early warning ENABLED (mag>=%.1f, cooldown=%ds, family-locs=%d)",
			cfg.EMSCFastPathMagThreshold, cfg.EMSCFastPathRateLimitSec, len(familyLocs))
		spawn(func() { emscClient.Start(ctx, eventChan, fastOut) })
	} else {
		tuiLog("Fast-path early warning DISABLED (EMSC_FASTPATH_ENABLED=false)")
		spawn(func() { emscClient.Start(ctx, eventChan, nil) })
	}

	// Start Funvisis HTML scraper polling loop
	funvisisErrHandler := func(err error) {
		tuiLog("Funvisis scraper warning: %v", err)
	}
	funvisisScraper := ingest.NewFunvisisScraper(tuiLog, funvisisErrHandler)
	spawn(func() { funvisisScraper.Start(ctx, eventChan) })

	// Start SGC Colombia GeoJSON feed client
	sgcScraper := ingest.NewSGCScraper(tuiLog)
	spawn(func() { sgcScraper.Start(ctx, eventChan) })

	// Start USGS real-time client
	usgsClient := ingest.NewUSGSClient(cfg.USGSRealtimeURL, tuiLog, func(err error) {
		tuiLog("USGS client warning: %v", err)
	})
	spawn(func() { usgsClient.Start(ctx, eventChan) })

	// Start Brasil (RSBR) FDSN client
	rsbrClient := ingest.NewFDSNClient("Brasil (RSBR)", "http://www.moho.iag.usp.br/fdsnws/event/1/query", 180*time.Second, tuiLog, func(err error) {
		tuiLog("RSBR client warning: %v", err)
	})
	spawn(func() { rsbrClient.Start(ctx, eventChan) })

	// Start GEOFON (GFZ Potsdam) FDSN client — global, near-real-time
	geofonClient := ingest.NewFDSNClient("GEOFON (GFZ)", "https://geofon.gfz-potsdam.de/fdsnws/event/1/query", 120*time.Second, tuiLog, func(err error) {
		tuiLog("GEOFON client warning: %v", err)
	})
	spawn(func() { geofonClient.Start(ctx, eventChan) })

	// Start USGS FDSN regional client (replaces decommissioned SGC + IRIS endpoints)
	usgsFDSNClient := ingest.NewFDSNClient("USGS FDSN", "https://earthquake.usgs.gov/fdsnws/event/1/query", 180*time.Second, tuiLog, func(err error) {
		tuiLog("USGS FDSN client warning: %v", err)
	})
	spawn(func() { usgsFDSNClient.Start(ctx, eventChan) })

	// Start HTTP API Simulation server
	simServer := api.NewSimulationServer(cfg.Port, eventChan, gapAnalyzer, tuiLog)
	spawn(func() {
		if err := simServer.Start(ctx); err != nil {
			tuiLog("Simulation HTTP server failed: %v", err)
		}
	})

	// Statistics state
	stats := tui.MsgStats{}

	// Gap-phase coordinator: builds per-cell phase snapshots and emits
	// MsgGapState to the TUI each event cycle.
	gapCoord := NewCoordinator(gapAnalyzer, notifier, tuiChan, tuiLog)
	gapCoord.SetStateStore(coordStateStore)

	// Initialize LLM Synthesizer with Gemini cascade and Gemma 4 reserve
	if cfg.GeminiAPIKey != "" {
		gemma := llm.NewGemmaSynthesizer(cfg.GeminiAPIKey, tuiLog)
		gapCoord.SetGemmaSynthesizer(gemma)
		tuiLog("LLM Synthesizer ENABLED (Gemini: 2.5-flash[G] → 3.5-flash → 3-flash → 3.5/3.1-lite | Gemma 4: 31b[G] → 26b[G])")
	} else {
		tuiLog("LLM Synthesizer DISABLED (GEMINI_API_KEY not configured)")
	}

	simServer.SetGemmaAnalyzeHandler(func(engine string) {
		gapCoord.TriggerManualAnalysisWithEngine(ctx, engine)
	})

	// Coordinator processing loop
	spawn(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case s := <-eventChan:
				// Deduplicate and fuse events
				fused, isUpdate := deduplicator.Add(s)

				// 1. Classify threat level
				level := alert.ClassifyDanger(fused)

				var isSwarm bool
				if !isUpdate {
					// 2. Check swarm condition
					isSwarm = swarmQueue.AddAndCheck(fused)
				}

				// 2.b Check seismic gap/instability condition
				isInstability, err := gapAnalyzer.Add(fused)
				if err != nil {
					tuiLog("Error adding to gap analyzer: %v", err)
				}

				// 3. Update stats counter
				if !isUpdate {
					stats.TotalEvents++
					if fused.Distance <= 300.0 {
						stats.LocalEvents++
					}
					switch s.Source {
					case "EMSC":
						stats.EmscEvents++
					case "Funvisis":
						stats.FunvisisCount++
					case "USGS":
						stats.USGSEvents++
					case "USGS FDSN":
						stats.SgcEvents++ // Regional FDSN (replaces decommissioned IRIS)
					case "SGC":
						stats.IrisEvents++ // SGC Colombia headless scraper
					case "Simulation":
						stats.SimEvents++
					}
					switch level {
					case alert.LevelInfo:
						stats.InfoCount++
					case alert.LevelPreAlert:
						stats.PreAlertCount++
					case alert.LevelCritical:
						stats.CriticalCount++
					}
					if isInstability {
						stats.InstabilityCount++
						level = alert.LevelInstability
					}
				}

				stats.SwarmQueueLen = len(swarmQueue.GetEvents())
				stats.USGSPolls = usgsClient.GetStatsCount()
				stats.ActiveGaps = len(gapAnalyzer.GetActiveLockSegments(time.Now()))

				// Build and emit per-cell phase snapshot to the TUI. The
				// coordinator also dispatches Pushover alerts on phase
				// transitions (with a 30-minute per-cell cooldown).
				gapCoord.EmitGapSnapshot(ctx, time.Now())

				// 4. Update TUI events list
				if tuiChan != nil {
					select {
					case tuiChan <- tui.MsgSismo(fused):
					default:
					}
				}

				if !isUpdate {
					// 5. Trigger notifications for Critical, Pre-Alert, and Instability events
					if level == alert.LevelCritical || level == alert.LevelPreAlert || level == alert.LevelInstability {
						eventKey := alert.NotificationKey(fused.ID)
						if !coordStateStore.AlreadyNotified(eventKey) {
							tuiLog("%s detected: Dispatching notification for %s...", level, fused.Location)
							if err := notifier.Notify(ctx, alert.Alert{Sismo: fused, Level: level}); err != nil {
								tuiLog("Failed to dispatch notification for %s: %v", fused.Location, err)
							}
							if err := coordStateStore.MarkNotified(eventKey); err != nil {
								tuiLog("Failed to persist notification key: %v", err)
							}
						}
					}

					// 6. Trigger swarm notification if condition is met
					if isSwarm {
						swarmKey := alert.SwarmNotificationKey(fused.ID)
						if !coordStateStore.AlreadyNotified(swarmKey) {
							stats.SwarmCount++
							tuiLog("SWARM DETECTED: >= 5 events with M >= 3.0 under 300km in last 6 hours!")
							if err := notifier.Notify(ctx, alert.Alert{Sismo: fused, Level: alert.LevelSwarm}); err != nil {
								tuiLog("Failed to dispatch swarm notification for %s: %v", fused.Location, err)
							}
							if err := coordStateStore.MarkNotified(swarmKey); err != nil {
								tuiLog("Failed to persist swarm notification key: %v", err)
							}
						}
					}
				}

				// 7. Update TUI stats panel
				if tuiChan != nil {
					select {
					case tuiChan <- stats:
					default:
					}
				}
			}
		}
	})

	if headless {
		tuiLog("Headless daemon mode active (API: 127.0.0.1:%s). Waiting for termination signal...", cfg.Port)
		<-ctx.Done()
	} else {
		tuiLog("System running. Press 't' to inject critical alert, 's' to inject swarm.")
		p := tea.NewProgram(tui.NewModel(tuiChan, cfg.Port, tui.WithHistoricalSource(gapAnalyzer)), tea.WithAltScreen())
		tuiDone := make(chan struct{})
		go func() {
			select {
			case <-ctx.Done():
				p.Quit()
			case <-tuiDone:
			}
		}()
		if _, err := p.Run(); err != nil {
			close(tuiDone)
			cancel()
			log.Fatalf("Error running TUI dashboard: %v", err)
		}
		close(tuiDone)
	}

	// Shutdown other goroutines and wait up to 10s for clean flush/exit.
	log.Println("System shutting down...")
	cancel()

	waitDone := make(chan struct{})
	go func() {
		wg.Wait()
		close(waitDone)
	}()

	select {
	case <-waitDone:
		log.Println("Graceful shutdown complete.")
	case <-time.After(10 * time.Second):
		log.Println("Graceful shutdown timed out after 10s; forcing exit.")
	}
}
