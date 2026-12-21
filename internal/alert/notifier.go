package alert

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Notifier defines the interface for dispatching alerts.
type Notifier interface {
	Notify(ctx context.Context, alert Alert) error
	Start(ctx context.Context)
}

// PushoverNotifier implements Notifier with rate-limiting and Pushover API integration.
type PushoverNotifier struct {
	appToken          string
	userKey           string
	apiURL            string
	client            *http.Client
	queue             chan Alert
	logger            func(string, ...interface{})
	rateLimitInterval time.Duration
}

// NewPushoverNotifier initializes a PushoverNotifier. If token or user key is empty,
// it attempts to read from PUSHOVER_APP_TOKEN and PUSHOVER_USER_KEY.
func NewPushoverNotifier(appToken, userKey string, logger func(string, ...interface{})) *PushoverNotifier {
	if appToken == "" {
		appToken = os.Getenv("PUSHOVER_APP_TOKEN")
	}
	if userKey == "" {
		userKey = os.Getenv("PUSHOVER_USER_KEY")
	}

	return &PushoverNotifier{
		appToken:          appToken,
		userKey:           userKey,
		apiURL:            "https://api.pushover.net/1/messages.json",
		client:            &http.Client{Timeout: 10 * time.Second},
		queue:             make(chan Alert, 100),
		logger:            logger,
		rateLimitInterval: 10 * time.Second,
	}
}

// Notify queues an alert for rate-limited delivery.
func (n *PushoverNotifier) Notify(ctx context.Context, alert Alert) error {
	select {
	case n.queue <- alert:
		if n.logger != nil {
			n.logger("Alert queued for Pushover: %s (Level: %s, Mag: %.1f)", alert.Sismo.Location, alert.Level, alert.Sismo.Magnitude)
		}
		return nil
	default:
		return fmt.Errorf("pushover queue full, dropping alert")
	}
}

// SendNow dispatches an alert immediately, bypassing the queue and the
// notifier's rate limit. The caller is responsible for any rate limiting
// (e.g., the FastPath component enforces its own cooldown).
func (n *PushoverNotifier) SendNow(alert Alert) error {
	return n.send(alert)
}

func synthesisEngineTag(modelUsed string) string {
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(modelUsed)), "gemma") {
		return "Gemma 4"
	}
	return "Gemini"
}

// SendSynthesisReport dispatches an LLM narrative report via Pushover using HTML formatting.
func (n *PushoverNotifier) SendSynthesisReport(report SynthesisResponse) error {
	if n.appToken == "" || n.userKey == "" {
		return fmt.Errorf("pushover app token or user key missing")
	}

	tag := synthesisEngineTag(report.ModelUsed)
	title := fmt.Sprintf("[%s] %s", tag, report.ReportType)
	if report.Summary != "" {
		title = fmt.Sprintf("[%s] %s — %s", tag, report.ReportType, report.Summary)
		if len(title) > 250 {
			title = title[:247] + "..."
		}
	}

	var msgBuilder strings.Builder
	msgBuilder.WriteString(report.Body)

	if len(report.Citations) > 0 {
		msgBuilder.WriteString("\n\n<b>Fuentes verificadas:</b>\n")
		for _, c := range report.Citations {
			fmt.Fprintf(&msgBuilder, "<a href=\"%s\">%s</a>\n", c.URL, c.Title)
		}
	}

	fullMsg := msgBuilder.String()
	// Respetar límite de 1024 caracteres de Pushover
	if len(fullMsg) > 1000 {
		fullMsg = fullMsg[:970] + "\n… [ver TUI para reporte completo]"
	}

	data := url.Values{}
	data.Set("token", n.appToken)
	data.Set("user", n.userKey)
	data.Set("title", title)
	data.Set("message", fullMsg)
	data.Set("html", "1")

	priority := "0"
	if report.ReportType == ReportConfirmacion {
		priority = "1"
	}
	data.Set("priority", priority)

	apiURL := n.apiURL
	if apiURL == "" {
		apiURL = "https://api.pushover.net/1/messages.json"
	}

	req, err := http.NewRequest("POST", apiURL, bytes.NewBufferString(data.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil && n.logger != nil {
			n.logger("Close Pushover response: %v", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		var errData map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&errData); err != nil {
			return fmt.Errorf("pushover API returned status %d (decode error response: %w)", resp.StatusCode, err)
		}
		return fmt.Errorf("pushover API returned status %d: %v", resp.StatusCode, errData)
	}

	if n.logger != nil {
		n.logger("Pushover %s report sent: %s (%s)", tag, report.ReportType, report.ModelUsed)
	}
	return nil
}

// SetAPIURL overrides the API endpoint. Intended for tests using httptest.
func (n *PushoverNotifier) SetAPIURL(u string) {
	n.apiURL = u
}

// Start runs the notifier consumption loop. It processes alerts from the queue,
// enforcing a rate limit of at least 10 seconds between API dispatches (configurable via rateLimitInterval).
func (n *PushoverNotifier) Start(ctx context.Context) {
	if n.logger != nil {
		n.logger("Pushover client started. AppToken configured: %t, UserKey configured: %t", n.appToken != "", n.userKey != "")
	}

	var lastSent time.Time

	for {
		select {
		case <-ctx.Done():
			return
		case alert := <-n.queue:
			elapsed := time.Since(lastSent)
			if elapsed < n.rateLimitInterval {
				remaining := n.rateLimitInterval - elapsed
				select {
				case <-ctx.Done():
					return
				case <-time.After(remaining):
				}
			}

			err := n.send(alert)
			if err != nil && n.logger != nil {
				n.logger("Error sending Pushover notification: %v", err)
			}
			lastSent = time.Now()
		}
	}
}

func (n *PushoverNotifier) send(alert Alert) error {
	var etaText string
	if alert.Sismo.Distance > 0 {
		now := time.Now()
		pArrival := alert.Sismo.PWaveArrivalTime()
		sArrival := alert.Sismo.SWaveArrivalTime()

		pStr := "ya llegó"
		if pArrival.After(now) {
			pStr = fmt.Sprintf("en %ds", int(pArrival.Sub(now).Seconds()))
		}
		sStr := "ya llegó"
		if sArrival.After(now) {
			sStr = fmt.Sprintf("en %ds", int(sArrival.Sub(now).Seconds()))
		}
		etaText = fmt.Sprintf("\n[EEW] ETA Onda P: %s | ETA Onda S: %s", pStr, sStr)
	}

	if n.appToken == "" || n.userKey == "" {
		isSimulated := strings.Contains(alert.Sismo.Source, "Simulation") ||
			alert.Sismo.Source == "TUI-Manual" ||
			strings.HasPrefix(alert.Sismo.ID, "sim-")
		if n.logger != nil && isSimulated {
			var etas string
			if alert.Sismo.Distance > 0 {
				etas = etaText
			}
			n.logger("[MOCK PUSHOVER ALERT] Level: %s | Mag: %.1f | Location: %s | Dist: %.1fkm%s (Credentials missing, notification skipped)",
				alert.Level, alert.Sismo.Magnitude, alert.Sismo.Location, alert.Sismo.Distance, strings.ReplaceAll(etas, "\n", " | "))
		}
		return nil
	}

	apiURL := n.apiURL
	var title string
	var message string

	if alert.EarlyWarning {
		title = fmt.Sprintf("[EARLY WARNING] M%.1f - %s", alert.Sismo.Magnitude, alert.Sismo.Location)
		if alert.Body != "" {
			message = alert.Body
		} else {
			message = fmt.Sprintf("Magnitude: %.1f Mw\nLocation: %s\n— pending classification",
				alert.Sismo.Magnitude, alert.Sismo.Location)
		}
	} else if alert.Level == LevelInstability {
		title = "Alerta Especial: Inestabilidad Cortical"
		faultName := GetFaultName(alert.Sismo.Latitude, alert.Sismo.Longitude)
		message = fmt.Sprintf("Alerta Especial: Actividad sísmica detectada en segmento previamente bloqueado. Posible deslizamiento acelerado en desarrollo (%s, cuadrante %s).\n\nMagnitude: %.1f Mw\nDepth: %.1f km\nDistance: %.1f km\nLocation: %s\nTime: %s%s",
			faultName,
			alert.Sismo.GridCell,
			alert.Sismo.Magnitude,
			alert.Sismo.Depth,
			alert.Sismo.Distance,
			alert.Sismo.Location,
			alert.Sismo.Time.Format("2006-01-02 15:04:05"),
			etaText,
		)
	} else {
		title = fmt.Sprintf("Seismic Alert Venezuelan Region: %s", alert.Level)
		message = fmt.Sprintf("Level: %s\nMagnitude: %.1f Mw\nDepth: %.1f km\nDistance: %.1f km\nLocation: %s\nTime: %s%s",
			alert.Level,
			alert.Sismo.Magnitude,
			alert.Sismo.Depth,
			alert.Sismo.Distance,
			alert.Sismo.Location,
			alert.Sismo.Time.Format("2006-01-02 15:04:05"),
			etaText,
		)
	}

	data := url.Values{}
	data.Set("token", n.appToken)
	data.Set("user", n.userKey)
	data.Set("title", title)
	data.Set("message", message)

	priority := "-1"
	switch alert.Level {
	case LevelInstability:
		priority = "2"
		data.Set("retry", "30")
		data.Set("expire", "3600")
	case LevelCritical:
		priority = "1"
	case LevelPreAlert, LevelSwarm:
		priority = "0"
	}
	data.Set("priority", priority)

	req, err := http.NewRequest("POST", apiURL, bytes.NewBufferString(data.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := n.client.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		if err := resp.Body.Close(); err != nil && n.logger != nil {
			n.logger("Close Pushover response: %v", err)
		}
	}()

	if resp.StatusCode != http.StatusOK {
		var errData map[string]interface{}
		if err := json.NewDecoder(resp.Body).Decode(&errData); err != nil {
			return fmt.Errorf("pushover API returned status %d (decode error response: %w)", resp.StatusCode, err)
		}
		return fmt.Errorf("pushover API returned status %d: %v", resp.StatusCode, errData)
	}

	if n.logger != nil {
		n.logger("Pushover alert sent successfully: %s (Mag: %.1f)", alert.Sismo.Location, alert.Sismo.Magnitude)
	}
	return nil
}
