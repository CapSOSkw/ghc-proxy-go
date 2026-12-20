package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
)

const deviceReply = `{"device_code":"private-code","user_code":"ABCD","verification_uri":"https://verify.invalid"}`

func TestLoginCLI(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		polls := 0
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			if r.Method == "GET" && r.Header.Get("Authorization") == "token access-secret" {
				return response(200, `{"token":"session-secret"}`), nil
			}
			d, ok := r.Context().Deadline()
			if !ok || time.Until(d) != 30*time.Second || r.Method != "POST" || r.Host != "oauth.invalid" ||
				r.Header.Get("Accept") != "application/json" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" ||
				r.PostFormValue("client_id") != "01ab8ac9400c4e429b23" {
				t.Fatal("wrong OAuth request")
			}
			if r.URL.Path == "/login/device/code" && r.PostFormValue("scope") == "read:user copilot" {
				return response(200, deviceReply), nil
			}
			if r.URL.Path != "/login/oauth/access_token" || r.PostFormValue("device_code") != "private-code" ||
				r.PostFormValue("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
				t.Fatal("wrong poll")
			}
			polls++
			want := []int{5, 10, 15, 20, 25, 35, 45}
			if polls > len(want) || time.Since(start) != seconds(want[polls-1]) {
				t.Fatalf("poll %d at %v", polls, time.Since(start))
			}
			switch polls {
			case 1:
				return nil, errors.New("network private-code")
			case 2:
				return response(500, `{"error":"access_denied"}`), nil
			case 3:
				return response(200, `{"access_token":"early"}junk`), nil
			case 4:
				return response(200, `{"error":"authorization_pending"}`), nil
			case 5:
				return response(200, `{"error":"slow_down"}`), nil
			case 6:
				return response(200, `{}`), nil
			default:
				return response(200, `{"access_token":"access-secret"}`), nil
			}
		})
		var out strings.Builder
		if err := m.LoginCLI(t.Context(), &out); err != nil {
			t.Fatal(err)
		}
		if polls != 7 || !strings.Contains(out.String(), "ABCD") || !strings.Contains(out.String(), "https://verify.invalid") ||
			strings.Contains(out.String(), "private-code") || strings.Contains(out.String(), "secret") {
			t.Fatal("wrong CLI output or poll count")
		}
		if b, err := os.ReadFile(m.cfg.Path(config.GitHubTokenFileName)); err != nil || string(b) != "access-secret" {
			t.Fatal("wrong stored login", err)
		}
	})
}

func TestDeviceState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, finish := make(chan struct{}), make(chan struct{})
		var starts, polls, exchanges int
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/login/device/code":
				starts++
				<-start
				return response(200, deviceReply), nil
			case "/login/oauth/access_token":
				polls++
				if polls == 1 {
					return response(200, `{"error":"slow_down"}`), nil
				}
				return response(200, `{"access_token":"access-secret"}`), nil
			default:
				exchanges++
				<-finish
				return response(200, `{"token":"session-secret"}`), nil
			}
		})
		check := func(want string) DeviceFlowStatus {
			t.Helper()
			synctest.Wait()
			s := m.Status()
			b, err := json.Marshal(s)
			if err != nil || s.DeviceFlow.Status != want || strings.Contains(string(b), "private-code") ||
				strings.Contains(string(b), "device_code") || strings.Contains(string(b), "secret") {
				t.Fatalf("expected %s, got %s", want, b)
			}
			return s.DeviceFlow
		}
		repeat := func(want string) {
			for range 20 {
				go func() {
					if s, err := m.StartDeviceFlow(t.Context()); err != nil || s.Status != want {
						t.Errorf("duplicate start: %v %v", s, err)
					}
				}()
			}
			check(want)
		}
		check("idle")
		ctx, cancel := context.WithCancel(t.Context())
		s, err := m.StartDeviceFlow(ctx)
		cancel()
		if err != nil || s.Status != "starting" {
			t.Fatal(s, err)
		}
		repeat("starting")
		close(start)
		pending := check("pending")
		if pending.UserCode != "ABCD" || pending.Interval != 5 || pending.ExpiresIn != 900 || pending.ExpiresAt.Sub(*pending.StartedAt) != 900*time.Second {
			t.Fatal(pending)
		}
		repeat("pending")
		time.Sleep(5 * time.Second)
		if check("pending").Interval != 10 {
			t.Fatal("slow_down not visible")
		}
		time.Sleep(10 * time.Second)
		check("completing")
		repeat("completing")
		close(finish)
		if check("success").CompletedAt == nil || starts != 1 || polls != 2 || exchanges != 1 {
			t.Fatalf("start/poll/exchange: %d/%d/%d", starts, polls, exchanges)
		}
	})
}

func TestDeviceCancellation(t *testing.T) {
	for _, stage := range []string{"starting", "pending", "completing"} {
		for _, action := range []string{"cancel", "logout"} {
			t.Run(stage+"/"+action, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					release := make(chan struct{})
					var old context.Context
					m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
						which, body := "completing", `{"token":"stale"}`
						switch r.URL.Path {
						case "/login/device/code":
							which, body = "starting", deviceReply
						case "/login/oauth/access_token":
							which, body = "pending", `{"access_token":"stale"}`
						}
						if which == stage && old == nil {
							old = r.Context()
							<-release // late response even after cancellation
						}
						return response(200, body), nil
					})
					if _, err := m.StartDeviceFlow(t.Context()); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					if stage != "starting" {
						time.Sleep(5 * time.Second)
						synctest.Wait()
					}
					id := m.flowID
					if old == nil || m.Status().DeviceFlow.Status != stage {
						t.Fatal("wrong stage")
					}
					if action == "logout" {
						if err := m.Logout(); err != nil {
							t.Fatal(err)
						}
					} else {
						m.CancelDeviceFlow()
					}
					if m.flowID <= id || m.Status().DeviceFlow.Status != "idle" || old.Err() == nil {
						t.Fatal("not canceled")
					}
					if _, err := m.StartDeviceFlow(t.Context()); err != nil {
						t.Fatal(err)
					}
					synctest.Wait()
					close(release)
					synctest.Wait()
					if s := m.Status(); s.DeviceFlow.Status != "pending" || s.SignedIn != (action == "cancel") {
						t.Fatal(s)
					}
					if _, err := os.Stat(m.cfg.Path(config.GitHubTokenFileName)); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("stale login persisted")
					}
					m.CancelDeviceFlow()
					synctest.Wait()
				})
			})
		}
	}
}

func TestDeviceErrors(t *testing.T) {
	for _, tc := range []struct{ code, reply, want string }{
		{`{"user_code":"u","verification_uri":"v"}`, "", "invalid"},
		{`{"device_code":"private-code","verification_uri":"v"}`, "", "invalid"},
		{`{"device_code":"private-code","user_code":"u"}`, "", "invalid"},
		{deviceReply, `{"error":"access_denied","error_description":"user declined"}`, "user declined"},
		{deviceReply, `{"error":"expired_token"}`, "expired_token"},
		{deviceReply, `{"error":"custom_error"}`, "custom_error"},
		{deviceReply, `{"error":"access_denied","error_description":"echo private-code"}`, "failed"},
		{deviceReply, `{"error":"authorization_pending"}`, "deadline"},
	} {
		synctest.Test(t, func(t *testing.T) {
			m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/login/device/code" {
					return response(200, tc.code), nil
				}
				return response(200, tc.reply), nil
			})
			start := time.Now()
			err := m.LoginCLI(t.Context(), &strings.Builder{})
			s := m.Status().DeviceFlow
			if err == nil || s.Status != "error" || !strings.Contains(s.Error, tc.want) || strings.Contains(err.Error(), "private-code") {
				t.Fatal(err, s)
			}
			if tc.want == "deadline" && time.Since(start) != 900*time.Second {
				t.Fatal("wrong expiry")
			}
			if tc.want != "deadline" && time.Since(start) > 5*time.Second {
				t.Fatal("terminal error retried")
			}
		})
	}
}

func TestExpiredPendingRestarts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		polls := 0
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/login/device/code" {
				return response(200, `{"device_code":"secret","user_code":"short","verification_uri":"https://verify.invalid","expires_in":2,"interval":1}`), nil
			}
			polls++
			<-release
			return response(200, `{"access_token":"stale"}`), nil
		})
		if _, err := m.StartDeviceFlow(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		synctest.Wait()
		s := m.Status().DeviceFlow
		if polls != 1 || s.Status != "pending" || s.Interval != 1 || s.ExpiresIn != 2 {
			t.Fatal(s, polls)
		}
		if next, err := m.StartDeviceFlow(t.Context()); err != nil || next.Status != "starting" {
			t.Fatal(next, err)
		}
		close(release)
		synctest.Wait()
		if got := m.Status().DeviceFlow; got.Status != "pending" || !got.StartedAt.After(*s.StartedAt) {
			t.Fatal(got)
		}
		m.CancelDeviceFlow()
		synctest.Wait()
	})
}
