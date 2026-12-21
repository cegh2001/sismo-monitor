package api

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"sismo-monitor/internal/alert"
	"sismo-monitor/internal/geo"
	"sismo-monitor/internal/log"
)

// SimulationServer exposes an HTTP endpoint to inject mock seismic events.
type SimulationServer struct {
	port           string
	out            chan<- alert.Sismo
	logger         func(string, ...interface{})
	gapAnalyzer    *alert.GapAnalyzer
	onGemmaAnalyze func(engine string)
}

// NewSimulationServer initializes a SimulationServer.
func NewSimulationServer(port string, out chan<- alert.Sismo, gapAnalyzer *alert.GapAnalyzer, logger func(string, ...interface{})) *SimulationServer {
	return &SimulationServer{
		port:        port,
		out:         out,
		logger:      logger,
		gapAnalyzer: gapAnalyzer,
	}
}

// SetGemmaAnalyzeHandler registers a callback invoked when POST /api/gemma/analyze is called.
func (s *SimulationServer) SetGemmaAnalyzeHandler(h func(engine string)) {
	s.onGemmaAnalyze = h
}

// TestAlertPayload defines the fields accepted by POST /test-alert.
type TestAlertPayload struct {
	Magnitude       float64 `json:"magnitude"`
	Latitude        float64 `json:"latitude"`
	Longitude       float64 `json:"longitude"`
	Depth           float64 `json:"depth"`
	Location        string  `json:"location"`
	GridCell        string  `json:"grid_cell"`
	InstabilityTest bool    `json:"instability_test"`
}

// Start starts the HTTP server. It listens for requests and shuts down gracefully when the context is cancelled.
func (s *SimulationServer) Start(ctx context.Context) error {
	mux := http.NewServeMux()
	mux.HandleFunc("/test-alert", s.handleTestAlert)
	mux.HandleFunc("/api/gemma/analyze", s.handleGemmaAnalyze)
	mux.HandleFunc("/health", s.handleHealth)
	mux.HandleFunc("/ready", s.handleReady)

	server := &http.Server{
		Addr:    "127.0.0.1:" + s.port,
		Handler: mux,
	}

	listenDone := make(chan struct{})
	shutdownDone := make(chan struct{})

	go func() {
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
			s.log("Simulation HTTP server shutting down...")
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdownCtx); err != nil {
				s.log("Simulation HTTP server shutdown failed: %v", err)
			}
		case <-listenDone:
		}
	}()

	s.log("Simulation HTTP server started on port %s", s.port)
	err := server.ListenAndServe()
	close(listenDone)
	<-shutdownDone

	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (s *SimulationServer) handleTestAlert(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed. Use POST.", http.StatusMethodNotAllowed)
		return
	}

	var p TestAlertPayload
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
		http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
		return
	}

	if p.InstabilityTest {
		// 0. Purge prior simulation events from the gap analyzer to prevent
		//    false-positive cascades on repeated instability test runs.
		if s.gapAnalyzer != nil {
			s.gapAnalyzer.PurgeSimulationEvents()
		}

		// 1. Inject 5 historical events 100 days ago to lock the cell G_0_0
		pastTime := time.Now().AddDate(0, 0, -100)
		for i := 0; i < 5; i++ {
			sismoHist := alert.Sismo{
				ID:        fmt.Sprintf("sim-hist-%d-%d", pastTime.Unix(), i),
				Source:    "Simulation",
				Magnitude: 3.0,
				Depth:     10.0,
				Latitude:  10.60,
				Longitude: -66.93,
				Location:  "La Guaira Port (Hist)",
				Time:      pastTime.Add(time.Duration(i) * time.Minute),
				Distance:  1.1,
				GridCell:  "G_0_0",
			}
			s.out <- sismoHist
		}

		// Brief sleep to yield and ensure TUI/GapAnalyzer processes them
		time.Sleep(50 * time.Millisecond)

		// 2. Inject 3 recent events in G_0_0 to trigger the Instability Swarm
		now := time.Now()
		var lastSismo alert.Sismo
		for i := 0; i < 3; i++ {
			lastSismo = alert.Sismo{
				ID:        fmt.Sprintf("sim-inst-%d-%d", now.Unix(), i),
				Source:    "Simulation",
				Magnitude: 2.5 + float64(i)*0.1,
				Depth:     10.0,
				Latitude:  10.60,
				Longitude: -66.93,
				Location:  fmt.Sprintf("La Guaira Port (Instability %c)", 'A'+i),
				Time:      now.Add(time.Duration(i) * time.Second),
				Distance:  1.1,
				GridCell:  "G_0_0",
			}
			s.out <- lastSismo
		}

		s.log("Instability simulation triggered (5 hist, 3 swarm events injected).")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if err := json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "success",
			"sismo":  lastSismo,
		}); err != nil {
			s.log("Encode instability simulation response: %v", err)
		}
		return
	}

	if p.Magnitude <= 0 {
		http.Error(w, "Magnitude must be greater than 0", http.StatusBadRequest)
		return
	}

	now := time.Now()
	hashInput := fmt.Sprintf("sim-%d-%f-%f", now.UnixNano(), p.Latitude, p.Longitude)
	hasher := md5.New()
	hasher.Write([]byte(hashInput))
	eventID := "sim-" + hex.EncodeToString(hasher.Sum(nil))[:8]

	dist := geo.DistanceToLaGuaira(p.Latitude, p.Longitude)
	loc := p.Location
	if loc == "" {
		loc = "Simulation Center (Test)"
	}

	gridCell := p.GridCell
	if gridCell == "" {
		gridCell = geo.GetGridCell(p.Latitude, p.Longitude)
	}

	sismo := alert.Sismo{
		ID:        eventID,
		Source:    "Simulation",
		Magnitude: p.Magnitude,
		Depth:     p.Depth,
		Latitude:  p.Latitude,
		Longitude: p.Longitude,
		Location:  loc,
		Time:      now,
		Distance:  dist,
		GridCell:  gridCell,
	}

	select {
	case s.out <- sismo:
		s.log("Simulated event injected: Mag %.1f Mw, Dist %.1f km, Loc: %s", sismo.Magnitude, sismo.Distance, sismo.Location)
	default:
		s.log("Failed to inject simulation: event queue is full.")
		http.Error(w, "Event queue full", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "success",
		"sismo":  sismo,
	}); err != nil {
		s.log("Encode simulation response: %v", err)
	}
}

func (s *SimulationServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(`{"status":"ok"}`)); err != nil {
		s.log("Write health response: %v", err)
	}
}

func (s *SimulationServer) handleReady(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write([]byte(`{"status":"ready"}`)); err != nil {
		s.log("Write ready response: %v", err)
	}
}

func (s *SimulationServer) log(format string, args ...interface{}) {
	log.Log(s.logger, format, args...)
}

func (s *SimulationServer) handleGemmaAnalyze(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed. Use POST.", http.StatusMethodNotAllowed)
		return
	}

	var reqBody struct {
		Engine string `json:"engine"`
	}
	if r.Body != nil {
		if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil && !errors.Is(err, io.EOF) {
			http.Error(w, "Invalid JSON payload", http.StatusBadRequest)
			return
		}
	}

	engine := "gemini"
	if strings.EqualFold(strings.TrimSpace(reqBody.Engine), "gemma") {
		engine = "gemma"
	}

	if s.onGemmaAnalyze != nil {
		s.log("POST /api/gemma/analyze received: triggering manual %s synthesis", engine)
		go s.onGemmaAnalyze(engine)
	} else {
		s.log("POST /api/gemma/analyze received (engine=%s) but no handler configured", engine)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(map[string]string{
		"status":  "triggered",
		"engine":  engine,
		"message": fmt.Sprintf("Manual %s analysis requested", engine),
	}); err != nil {
		s.log("Encode Gemma analysis response: %v", err)
	}
}
