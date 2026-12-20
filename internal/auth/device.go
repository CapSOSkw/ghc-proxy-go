package auth

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const clientID = "01ab8ac9400c4e429b23"

// StartDeviceFlow outlives the initiating HTTP request.
func (m *Manager) StartDeviceFlow(ctx context.Context) (DeviceFlowStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy() {
		return m.status.DeviceFlow, nil
	}
	run, id := m.startLocked(context.WithoutCancel(ctx))
	go m.runDevice(run, id, nil)
	return m.status.DeviceFlow, nil
}

// LoginCLI runs a blocking device flow and writes the user code and URL to out.
func (m *Manager) LoginCLI(ctx context.Context, out io.Writer) error {
	m.mu.Lock()
	if m.busy() {
		m.mu.Unlock()
		return errors.New("device login already running")
	}
	run, id := m.startLocked(ctx)
	m.mu.Unlock()
	return m.runDevice(run, id, out)
}

func (m *Manager) busy() bool {
	s := m.status.DeviceFlow
	return s.Status == "starting" || s.Status == "completing" ||
		(s.Status == "pending" && time.Now().Before(*s.ExpiresAt))
}

func (m *Manager) startLocked(ctx context.Context) (context.Context, uint64) {
	m.cancelLocked()
	ctx, m.cancelFlow = context.WithCancel(ctx)
	m.status.DeviceFlow.Status = "starting"
	return ctx, m.flowID
}

// CancelDeviceFlow stops a running device flow and returns the new state.
func (m *Manager) CancelDeviceFlow() DeviceFlowStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cancelLocked()
	return m.status.DeviceFlow
}

func (m *Manager) cancelLocked() {
	m.flowID++
	if m.cancelFlow != nil {
		m.cancelFlow()
		m.cancelFlow = nil
	}
	m.status.DeviceFlow = DeviceFlowStatus{Status: "idle"}
}

func (m *Manager) finishLocked(status, message string) {
	m.cancelFlow()
	m.cancelFlow = nil
	now := time.Now()
	m.status.DeviceFlow = DeviceFlowStatus{Status: status, CompletedAt: &now, Error: message}
}

func (m *Manager) runDevice(ctx context.Context, id uint64, out io.Writer) (err error) {
	defer func() {
		if err != nil {
			m.mu.Lock()
			defer m.mu.Unlock()
			if id == m.flowID {
				m.finishLocked("error", err.Error())
			}
		}
	}()
	key := m.snapshot()
	var code struct {
		Device   string `json:"device_code"`
		User     string `json:"user_code"`
		URI      string `json:"verification_uri"`
		Expires  int    `json:"expires_in"`
		Interval int    `json:"interval"`
	}
	form := url.Values{"client_id": {clientID}, "scope": {"read:user copilot"}}
	if err := m.post(ctx, "/login/device/code", form, &code); err != nil {
		return err
	}
	if strings.TrimSpace(code.Device) == "" || strings.TrimSpace(code.User) == "" ||
		strings.TrimSpace(code.URI) == "" || strings.Contains(code.User, code.Device) || strings.Contains(code.URI, code.Device) {
		return errors.New("invalid GitHub device code response")
	}
	if seconds(code.Expires) == 0 {
		code.Expires = 900
	}
	if seconds(code.Interval) == 0 {
		code.Interval = 5
	}
	now := time.Now()
	expiry := now.Add(seconds(code.Expires))
	m.mu.Lock()
	if id != m.flowID {
		m.mu.Unlock()
		return context.Canceled
	}
	m.status.DeviceFlow = DeviceFlowStatus{Status: "pending", UserCode: code.User, VerificationURI: code.URI,
		ExpiresIn: code.Expires, Interval: code.Interval, StartedAt: &now, ExpiresAt: &expiry}
	m.mu.Unlock()
	if out != nil {
		if _, err := fmt.Fprintf(out, "Open %s and enter code %s\n", code.URI, code.User); err != nil {
			return errors.New("cannot print device login instructions")
		}
	}
	token, err := m.poll(ctx, id, code.Device, code.Interval, expiry)
	if err != nil {
		return err
	}
	m.mu.Lock()
	if id != m.flowID {
		m.mu.Unlock()
		return context.Canceled
	}
	m.status.DeviceFlow.Status = "completing"
	m.mu.Unlock()
	return m.login(ctx, key, token, id)
}

func (m *Manager) poll(ctx context.Context, id uint64, device string, interval int, expiry time.Time) (credential, error) {
	ctx, cancel := context.WithDeadline(ctx, expiry)
	defer cancel()
	form := url.Values{"client_id": {clientID}, "device_code": {device},
		"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}}
	for {
		select {
		case <-ctx.Done():
			return credential{}, ctx.Err()
		case <-time.After(seconds(interval)):
		}
		if !time.Now().Before(expiry) {
			return credential{}, context.DeadlineExceeded
		}
		var reply oauthReply
		if err := m.post(ctx, "/login/oauth/access_token", form, &reply); err != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return credential{}, err
		}
		switch reply.Error {
		case "authorization_pending":
		case "slow_down":
			if seconds(interval+5) != 0 {
				interval += 5
			}
			m.mu.Lock()
			if id == m.flowID {
				m.status.DeviceFlow.Interval = interval
			}
			m.mu.Unlock()
		case "":
			if reply.Token != "" {
				return reply.credential()
			}
		default:
			message := reply.Description
			if message == "" {
				message = reply.Error
			}
			if strings.Contains(message, device) || (reply.Token != "" && strings.Contains(message, reply.Token)) ||
				(reply.Refresh != "" && strings.Contains(message, reply.Refresh)) {
				message = "GitHub device authorization failed"
			}
			return credential{}, errors.New(message)
		}
	}
}

func (m *Manager) post(ctx context.Context, path string, form url.Values, dst any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.cfg.GitHubBaseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return errors.New("invalid GitHub URL")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := m.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("GitHub device login request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("GitHub device login returned HTTP %d", resp.StatusCode)
	}
	return readJSON(resp.Body, dst)
}
