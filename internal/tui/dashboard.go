package tui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"sismo-monitor/internal/alert"
)

func tickGemmaSpinner() tea.Cmd {
	return tea.Tick(100*time.Millisecond, func(t time.Time) tea.Msg {
		return MsgGemmaSpinnerTick{}
	})
}

// ModelOption configures optional behavior when creating a TUI Model.
type ModelOption func(*Model)

// WithHistoricalSource shares an external historical event store with the TUI
// so the model avoids duplicating historical events in memory.
func WithHistoricalSource(src HistoricalSource) ModelOption {
	return func(m *Model) {
		m.histSource = src
	}
}

// NewModel initializes the Bubbletea model.
func NewModel(updateChan <-chan tea.Msg, port string, opts ...ModelOption) Model {
	m := Model{
		updateChan:       updateChan,
		Sismos:           make([]alert.Sismo, 0),
		Logs:             make([]string, 0),
		Port:             port,
		statusMsg:        "Ready",
		logScroll:        0,
		sismoScroll:      0,
		predictiveScroll: 0,
		termHeight:       24,
		termWidth:        97,
		currentView:      ViewDashboard,
		startTime:        time.Now(),
		gemmaEngine:      "gemini",
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&m)
		}
	}

	if m.histSource != nil {
		// Projections are computed lazily when entering ViewPredictive.
		m.projectionsDirty = true
		return m
	}

	histSismos, _ := alert.LoadHistoricalSismos("data/sismos_historicos.json")
	if histSismos == nil {
		histSismos = make([]alert.Sismo, 0)
	} else {
		histSismos = pruneHistoricalSismos(histSismos, time.Now())
	}
	m.HistoricalSismos = histSismos
	if len(histSismos) > 0 {
		m.Projections = alert.ComputeProjections(histSismos, time.Now())
	}
	return m
}

func (m *Model) refreshProjections(now time.Time) {
	if m.histSource != nil {
		snapshot := m.histSource.GetSismosSnapshot()
		m.Projections = alert.ComputeProjections(snapshot, now)
	} else {
		m.Projections = alert.ComputeProjections(m.HistoricalSismos, now)
	}
	m.projectionsDirty = false
}

func (m Model) historicalCount() int {
	if m.histSource != nil {
		return m.histSource.Count()
	}
	return len(m.HistoricalSismos)
}

func pruneHistoricalSismos(sismos []alert.Sismo, now time.Time) []alert.Sismo {
	if len(sismos) == 0 {
		return sismos
	}
	cutoff := now.AddDate(-2, 0, 0)
	n := 0
	for _, s := range sismos {
		// Keep zero-time entries used by synthetic unit test fixtures.
		if s.Time.IsZero() || s.Time.After(cutoff) {
			sismos[n] = s
			n++
		}
	}
	return sismos[:n]
}

func (m Model) openPredictiveView() (Model, tea.Cmd) {
	m.currentView = ViewPredictive
	m.predictiveScroll = 0
	if m.projectionsDirty {
		m.refreshProjections(time.Now())
	}
	m.statusMsg = "Switched to Projections & Crustal Stress Monitor"
	return m, nil
}

// Init starts listening to the updates channel.
func (m Model) Init() tea.Cmd {
	return SubscribeToUpdates(m.updateChan)
}

// SubscribeToUpdates wraps the receive on the updates channel in a tea.Cmd.
func SubscribeToUpdates(ch <-chan tea.Msg) tea.Cmd {
	return func() tea.Msg {
		msg, ok := <-ch
		if !ok {
			return nil
		}
		return msg
	}
}

// Update handles incoming user key presses and background channel messages.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.termHeight = msg.Height
		m.termWidth = msg.Width
		return m, nil

	case tea.KeyMsg:
		if m.currentView == ViewGemma {
			switch msg.String() {
			case "q", "ctrl+c":
				return m, tea.Quit
			case "d":
				m.currentView = ViewDashboard
				m.statusMsg = "Switched to Main Dashboard"
				return m, nil
			case "p":
				return m.openPredictiveView()
			case "g", "1":
				return m.startAnalysis("gemini")
			case "m", "2":
				return m.startAnalysis("gemma")
			case "left", "h", "[":
				if len(m.GemmaReports) > 0 {
					m.gemmaSelectedReport--
					if m.gemmaSelectedReport < 0 {
						m.gemmaSelectedReport = 0
					}
					m.gemmaBodyScroll = 0
				}
				return m, nil
			case "right", "l", "]":
				if len(m.GemmaReports) > 0 {
					m.gemmaSelectedReport++
					if m.gemmaSelectedReport >= len(m.GemmaReports) {
						m.gemmaSelectedReport = len(m.GemmaReports) - 1
					}
					m.gemmaBodyScroll = 0
				}
				return m, nil
			case "tab":
				if len(m.GemmaReports) > 0 {
					m.gemmaSelectedReport = (m.gemmaSelectedReport + 1) % len(m.GemmaReports)
					m.gemmaBodyScroll = 0
				}
				return m, nil
			case "up", "k":
				if m.gemmaBodyScroll > 0 {
					m.gemmaBodyScroll--
				}
				return m, nil
			case "down", "j":
				m.gemmaBodyScroll++
				return m, nil
			case "pgup", "b":
				m.gemmaBodyScroll -= 8
				if m.gemmaBodyScroll < 0 {
					m.gemmaBodyScroll = 0
				}
				return m, nil
			case "pgdown", "f", "space":
				m.gemmaBodyScroll += 8
				return m, nil
			case "home":
				m.gemmaBodyScroll = 0
				return m, nil
			}
			return m, nil
		}

		if m.currentView == ViewPredictive {
			switch msg.String() {
			case "q", "ctrl+c":
				return m, tea.Quit
			case "p":
				m.currentView = ViewDashboard
				m.predictiveScroll = 0
				m.statusMsg = "Switched to Main Dashboard"
				return m, nil
			case "up":
				m.predictiveScroll--
				if m.predictiveScroll < 0 {
					m.predictiveScroll = 0
				}
				return m, nil
			case "down":
				m.predictiveScroll++
				return m, nil
			case "pgup":
				m.predictiveScroll -= 10
				if m.predictiveScroll < 0 {
					m.predictiveScroll = 0
				}
				return m, nil
			case "pgdown":
				m.predictiveScroll += 10
				return m, nil
			case "home":
				m.predictiveScroll = 0
				return m, nil
		case "g":
			return m.openAnalysisView("gemini")
		case "m":
			return m.openAnalysisView("gemma")
		case "end":
				content := m.renderPredictiveView()
				totalLines := strings.Count(content, "\n") + 1
				maxScroll := totalLines - m.termHeight
				if maxScroll < 0 {
					maxScroll = 0
				}
				m.predictiveScroll = maxScroll
				return m, nil
			}
			return m, nil
		}

		switch msg.String() {
		case "q", "ctrl+c":
			return m, tea.Quit
		case "t":
			if time.Since(m.startTime) < simCooldown {
				m.statusMsg = "Startup cooldown active — simulation triggers disabled for 2s"
				return m, nil
			}
			m.statusMsg = "Triggering critical test alert..."
			return m, triggerSimulation(m.Port, 6.5, 10.60, -66.93, "La Guaira Port (Simulation)")
		case "s":
			if time.Since(m.startTime) < simCooldown {
				m.statusMsg = "Startup cooldown active — simulation triggers disabled for 2s"
				return m, nil
			}
			m.statusMsg = "Triggering swarm test alerts (5 events)..."
			return m, tea.Batch(
				triggerSimulation(m.Port, 3.2, 10.58, -66.95, "Swarmland (Sim A)"),
				triggerSimulation(m.Port, 3.4, 10.59, -66.92, "Swarmland (Sim B)"),
				triggerSimulation(m.Port, 3.1, 10.61, -66.91, "Swarmland (Sim C)"),
				triggerSimulation(m.Port, 3.3, 10.60, -66.90, "Swarmland (Sim D)"),
				triggerSimulation(m.Port, 3.0, 10.57, -66.94, "Swarmland (Sim E)"),
			)
		case "i":
			if time.Since(m.startTime) < simCooldown {
				m.statusMsg = "Startup cooldown active — simulation triggers disabled for 2s"
				return m, nil
			}
			m.statusMsg = "Triggering instability test alerts (5 hist, 3 swarm)..."
			return m, triggerInstabilitySimulation(m.Port)
		case "g":
			return m.openAnalysisView("gemini")
		case "m":
			return m.openAnalysisView("gemma")
		case "p":
			return m.openPredictiveView()
		case "up":
			if len(m.Logs) > 10 {
				m.logScroll++
				if m.logScroll > len(m.Logs)-10 {
					m.logScroll = len(m.Logs) - 10
				}
				m.statusMsg = fmt.Sprintf("Scrolled up logs (%d/%d)", m.logScroll, len(m.Logs)-10)
			}
			return m, nil
		case "down":
			m.logScroll--
			if m.logScroll < 0 {
				m.logScroll = 0
			}
			if m.logScroll == 0 {
				m.statusMsg = "Ready (Live logs)"
			} else {
				m.statusMsg = fmt.Sprintf("Scrolled down logs (%d/%d)", m.logScroll, len(m.Logs)-10)
			}
			return m, nil
		case "left":
			if len(m.Sismos) > 10 {
				m.sismoScroll++
				if m.sismoScroll > len(m.Sismos)-10 {
					m.sismoScroll = len(m.Sismos) - 10
				}
				m.statusMsg = fmt.Sprintf("Scrolled up sismos (%d/%d)", m.sismoScroll, len(m.Sismos)-10)
			}
			return m, nil
		case "right":
			m.sismoScroll--
			if m.sismoScroll < 0 {
				m.sismoScroll = 0
			}
			if m.sismoScroll == 0 {
				m.statusMsg = "Ready (Live sismos)"
			} else {
				m.statusMsg = fmt.Sprintf("Scrolled down sismos (%d/%d)", m.sismoScroll, len(m.Sismos)-10)
			}
			return m, nil
		}

	case MsgGemmaSpinnerTick:
		if m.gemmaGenerating {
			m.gemmaSpinnerFrame = (m.gemmaSpinnerFrame + 1) % len(gemmaSpinnerFrames)
			return m, tickGemmaSpinner()
		}
		return m, nil

	case MsgGemmaReport:
		m.GemmaReports = append(m.GemmaReports, msg.Report)
		if len(m.GemmaReports) > 20 {
			m.GemmaReports = m.GemmaReports[len(m.GemmaReports)-20:]
		}
		m.gemmaSelectedReport = len(m.GemmaReports) - 1
		m.gemmaBodyScroll = 0
		m.gemmaGenerating = false
		m.gemmaError = ""
		m.statusMsg = fmt.Sprintf("✅ Reporte IA ([%s]) recibido", msg.Report.ReportType)
		return m, SubscribeToUpdates(m.updateChan)

	case MsgGemmaStatus:
		m.gemmaGenerating = msg.Generating
		if msg.Message != "" {
			m.statusMsg = msg.Message
			if strings.Contains(msg.Message, "❌") || strings.Contains(msg.Message, "Error") {
				m.gemmaError = msg.Message
				m.gemmaGenerating = false
			}
		}
		if m.gemmaGenerating {
			return m, tea.Batch(SubscribeToUpdates(m.updateChan), tickGemmaSpinner())
		}
		return m, SubscribeToUpdates(m.updateChan)

	case MsgSismo:
		incoming := alert.Sismo(msg)
		found := false
		for i, existing := range m.Sismos {
			if existing.ID == incoming.ID {
				m.Sismos[i] = incoming
				found = true
				break
			}
		}
		needsSort := found
		if !found {
			if n := len(m.Sismos); n > 0 && incoming.Time.Before(m.Sismos[n-1].Time) {
				needsSort = true
			}
			m.Sismos = append(m.Sismos, incoming)
		}
		if needsSort {
			sort.Slice(m.Sismos, func(i, j int) bool {
				return m.Sismos[i].Time.Before(m.Sismos[j].Time)
			})
		}
		if len(m.Sismos) > 50 {
			m.Sismos = m.Sismos[len(m.Sismos)-50:]
		}
		if m.sismoScroll > 0 {
			m.sismoScroll++
			if m.sismoScroll > len(m.Sismos)-10 {
				m.sismoScroll = len(m.Sismos) - 10
			}
			if m.sismoScroll < 0 {
				m.sismoScroll = 0
			}
		}

		// Update fallback HistoricalSismos only when no shared store is configured.
		if m.histSource == nil {
			foundHist := false
			for i, existing := range m.HistoricalSismos {
				if existing.ID == incoming.ID {
					m.HistoricalSismos[i] = incoming
					foundHist = true
					break
				}
			}
			histNeedsSort := foundHist
			if !foundHist {
				if n := len(m.HistoricalSismos); n > 0 && incoming.Time.Before(m.HistoricalSismos[n-1].Time) {
					histNeedsSort = true
				}
				m.HistoricalSismos = append(m.HistoricalSismos, incoming)
			}
			if histNeedsSort {
				sort.Slice(m.HistoricalSismos, func(i, j int) bool {
					return m.HistoricalSismos[i].Time.Before(m.HistoricalSismos[j].Time)
				})
			}
			m.HistoricalSismos = pruneHistoricalSismos(m.HistoricalSismos, time.Now())
		}

		if m.currentView == ViewPredictive {
			m.refreshProjections(time.Now())
		} else {
			m.projectionsDirty = true
		}

		return m, SubscribeToUpdates(m.updateChan)

	case MsgLog:
		// Format log with timestamp
		logLine := fmt.Sprintf("[%s] %s", time.Now().Format("15:04:05"), string(msg))
		m.Logs = append(m.Logs, logLine)
		if len(m.Logs) > 100 {
			m.Logs = m.Logs[1:]
		}
		if m.logScroll > 0 {
			m.logScroll++
			if m.logScroll > len(m.Logs)-10 {
				m.logScroll = len(m.Logs) - 10
			}
		}
		return m, SubscribeToUpdates(m.updateChan)

	case MsgStats:
		m.Stats = msg
		m.statusMsg = "Stats updated"
		return m, SubscribeToUpdates(m.updateChan)

	case MsgGapState:
		phases := msg.Phases
		if phases == nil {
			phases = []alert.CellPhase{}
		}
		m.GapState = phases
		return m, SubscribeToUpdates(m.updateChan)
	}

	return m, nil
}

func triggerSimulation(port string, mag, lat, lon float64, loc string) tea.Cmd {
	return func() tea.Msg {
		url := fmt.Sprintf("http://localhost:%s/test-alert", port)
		payload := map[string]interface{}{
			"magnitude": mag,
			"latitude":  lat,
			"longitude": lon,
			"depth":     10.0,
			"location":  loc,
		}
		body, _ := json.Marshal(payload)
		resp, err := http.Post(url, "application/json", bytes.NewBuffer(body))
		if err != nil {
			return MsgLog(fmt.Sprintf("TUI: Simulation trigger failed: %v", err))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return MsgLog(fmt.Sprintf("TUI: Simulation trigger status: %d", resp.StatusCode))
		}
		return MsgLog(fmt.Sprintf("TUI: Sim event dispatched: Mag %.1f Mw, Loc: %s", mag, loc))
	}
}

func triggerSimulationWithCell(port string, mag, lat, lon float64, loc string, gridCell string) tea.Cmd {
	return func() tea.Msg {
		url := fmt.Sprintf("http://localhost:%s/test-alert", port)
		payload := map[string]interface{}{
			"magnitude": mag,
			"latitude":  lat,
			"longitude": lon,
			"depth":     10.0,
			"location":  loc,
			"grid_cell": gridCell,
		}
		body, _ := json.Marshal(payload)
		resp, err := http.Post(url, "application/json", bytes.NewBuffer(body))
		if err != nil {
			return MsgLog(fmt.Sprintf("TUI: Simulation trigger failed: %v", err))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return MsgLog(fmt.Sprintf("TUI: Simulation trigger status: %d", resp.StatusCode))
		}
		return MsgLog(fmt.Sprintf("TUI: Sim event with cell %s dispatched: Mag %.1f Mw", gridCell, mag))
	}
}

func triggerInstabilitySimulation(port string) tea.Cmd {
	return func() tea.Msg {
		url := fmt.Sprintf("http://localhost:%s/test-alert", port)
		payload := map[string]interface{}{
			"instability_test": true,
		}
		body, _ := json.Marshal(payload)
		resp, err := http.Post(url, "application/json", bytes.NewBuffer(body))
		if err != nil {
			return MsgLog(fmt.Sprintf("TUI: Instability trigger failed: %v", err))
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return MsgLog(fmt.Sprintf("TUI: Instability trigger status: %d", resp.StatusCode))
		}
		return MsgLog("TUI: Instability simulation batch successfully dispatched")
	}
}

func (m Model) openAnalysisView(engine string) (Model, tea.Cmd) {
	m.currentView = ViewGemma
	m.gemmaScroll = 0
	m.gemmaError = ""
	if engine == "gemma" {
		m.gemmaEngine = "gemma"
		m.statusMsg = "Vista IA abierta (Modo Gemma 4). Presione [m] para Gemma 4 o [g] para Gemini."
	} else {
		m.gemmaEngine = "gemini"
		m.statusMsg = "Vista IA abierta (Modo Gemini). Presione [g] para Gemini o [m] para Gemma 4."
	}
	return m, nil
}

func (m Model) startAnalysis(engine string) (Model, tea.Cmd) {
	if engine == "gemma" {
		m.gemmaEngine = "gemma"
	} else {
		m.gemmaEngine = "gemini"
	}
	if time.Since(m.startTime) < simCooldown {
		m.gemmaError = "Cooldown activo — espere 2s después del inicio"
		return m, nil
	}
	if m.gemmaGenerating {
		m.statusMsg = "⚠️ Generación en curso. Por favor espere..."
		return m, nil
	}
	m.gemmaError = ""
	m.gemmaGenerating = true
	m.gemmaSpinnerFrame = 0
	if m.gemmaEngine == "gemma" {
		m.statusMsg = "Solicitando análisis sismológico con cascada Gemma 4..."
	} else {
		m.statusMsg = "Solicitando análisis sismológico con cascada Gemini..."
	}
	return m, tea.Batch(triggerGemmaAnalysis(m.Port, m.gemmaEngine), tickGemmaSpinner())
}

func triggerGemmaAnalysis(port string, engine string) tea.Cmd {
	if engine != "gemma" {
		engine = "gemini"
	}
	return func() tea.Msg {
		url := fmt.Sprintf("http://localhost:%s/api/gemma/analyze", port)
		payload, _ := json.Marshal(map[string]string{"engine": engine})
		resp, err := http.Post(url, "application/json", bytes.NewBuffer(payload))
		if err != nil {
			return MsgGemmaStatus{
				Generating: false,
				Message:    fmt.Sprintf("❌ Error al conectar con API IA (%s): %v", engine, err),
			}
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return MsgGemmaStatus{
				Generating: false,
				Message:    fmt.Sprintf("❌ Solicitud a IA (%s) rechazada (HTTP %d)", engine, resp.StatusCode),
			}
		}
		engineLabel := "Gemini"
		if engine == "gemma" {
			engineLabel = "Gemma 4"
		}
		return MsgGemmaStatus{
			Generating: true,
			Message:    fmt.Sprintf("🤖 Generando análisis sismológico con cascada %s... Por favor espere.", engineLabel),
		}
	}
}
