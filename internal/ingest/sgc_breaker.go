package ingest

import (
	"fmt"
	"time"
)

// Circuit breaker states.
const (
	cbClosed   = "closed"
	cbOpen     = "open"
	cbHalfOpen = "half_open"
)

// recordFailureLocked increments consecutive failures and opens the circuit
// breaker when maxFails is reached. Caller must hold s.mu.
func (s *SGCScraper) recordFailureLocked() {
	s.consecutiveFails++
	s.log("SGC circuit breaker: %d/%d consecutive failures", s.consecutiveFails, s.maxFails)
	if s.consecutiveFails >= s.maxFails {
		s.cbState = cbOpen
		s.cbOpenedAt = time.Now()
		s.log("SGC circuit breaker: OPEN — pausing requests for %v.", s.cooldownPeriod)
	}
}

// resetCircuitBreakerLocked resets breaker state to closed. Caller must hold s.mu.
func (s *SGCScraper) resetCircuitBreakerLocked() {
	if s.cbState == cbHalfOpen {
		s.log("SGC circuit breaker: CLOSED — test request succeeded")
	} else if s.consecutiveFails > 0 {
		s.log("SGC circuit breaker: reset after %d failures", s.consecutiveFails)
	}
	s.consecutiveFails = 0
	s.cbState = cbClosed
}

// checkCircuitBreakerLocked gates outgoing requests when the breaker is open.
// Caller must hold s.mu.
func (s *SGCScraper) checkCircuitBreakerLocked() error {
	switch s.cbState {
	case cbOpen:
		elapsed := time.Since(s.cbOpenedAt)
		if elapsed < s.cooldownPeriod {
			remaining := (s.cooldownPeriod - elapsed).Round(time.Second)
			return fmt.Errorf("circuit breaker OPEN: cooling down (%v remaining)", remaining)
		}
		s.cbState = cbHalfOpen
		s.log("SGC circuit breaker: HALF_OPEN — attempting test request")
	case cbHalfOpen:
		// Test attempt in progress.
	}
	return nil
}
