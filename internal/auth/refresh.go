package auth

import (
	"context"
	"errors"
	"time"
)

// RunAutoRefresh keeps an idle proxy signed in. Foreground requests always
// check expiry as well, including when a laptop wakes after the deadline.
func (m *Manager) RunAutoRefresh(ctx context.Context) {
	for ctx.Err() == nil {
		m.mu.Lock()
		active := m.credential.Access != "" && !m.status.NeedsSignIn
		at := m.refreshAt
		if m.retryAt.After(at) {
			at = m.retryAt
		}
		m.mu.Unlock()
		var timer <-chan time.Time
		if active {
			// Some OS timers stop during sleep. Re-check wall time after
			// waking instead of waiting out the original TTL.
			timer = time.After(min(time.Until(at), time.Minute))
		}
		select {
		case <-ctx.Done():
			return
		case <-m.wake:
			continue
		case <-timer:
			if !time.Now().Before(at) {
				_, _ = m.Token(ctx)
			}
		}
	}
}

func (m *Manager) notifyLocked() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Back off transient failures and respect longer server-supplied delays.
func (m *Manager) retryLocked(err error) {
	m.backoff = min(5*time.Minute, max(10*time.Second, 2*m.backoff))
	delay := m.backoff
	var status *exchangeError
	if errors.As(err, &status) {
		delay = max(delay, status.retryAfter)
	}
	m.retryAt = time.Now().Round(0).Add(delay)
	m.notifyLocked()
}
