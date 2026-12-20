package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/ghcli"
)

func TestIdleRenewalAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			switch calls.Add(1) {
			case 1:
				return response(200, fmt.Sprintf(`{"token":"a","refresh_in":86400,"expires_at":%d}`, time.Now().Unix()+180)), nil
			case 2:
				resp := response(403, "")
				resp.Header.Set("Retry-After", "22")
				return resp, nil
			default:
				return response(200, `{"token":"b","refresh_in":30}`), nil
			}
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go m.RunAutoRefresh(ctx)
		synctest.Wait()
		if calls.Load() != 1 || time.Until(*m.Status().TokenExpiresAt) != 180*time.Second {
			t.Fatal("did not honor the earlier absolute expiry")
		}
		time.Sleep(120 * time.Second)
		synctest.Wait()
		if calls.Load() != 2 || m.Status().NeedsSignIn || m.Status().LastError == "" {
			t.Fatal("idle refresh did not run", calls.Load(), m.Status())
		}
		time.Sleep(21 * time.Second)
		if tok, err := m.Token(ctx); err != nil || tok.Value != "a" || calls.Load() != 2 {
			t.Fatal("valid cached token not available during backoff", err)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if calls.Load() != 3 || m.Status().LastError != "" {
			t.Fatal("automatic retry failed", calls.Load(), m.Status())
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if calls.Load() != 4 {
			t.Fatal("short TTL must not spin or expire", calls.Load())
		}
		if err := m.Logout(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Hour)
		synctest.Wait()
		if calls.Load() != 4 {
			t.Fatal("tried to renew after logout")
		}
		if err := m.SubmitToken(ctx, "new"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if calls.Load() != 6 {
			t.Fatal("scheduler did not resume after login", calls.Load())
		}
		cancel()
		synctest.Wait()
		time.Sleep(time.Hour)
		if calls.Load() != 6 {
			t.Fatal("scheduler did not exit")
		}
	})
}

func TestDeviceRotationSurvivesFailedExchangeAndRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := testConfig(t)
		rotations, exchanges := 0, 0
		client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/login/device/code":
				return response(200, deviceReply), nil
			case "/login/oauth/access_token":
				if r.PostFormValue("device_code") != "" {
					return response(200, `{"access_token":"secret-A","expires_in":180,"refresh_token":"secret-R","refresh_token_expires_in":3600}`), nil
				}
				rotations++
				if r.PostFormValue("grant_type") != "refresh_token" || r.PostFormValue("refresh_token") != "secret-R" ||
					r.PostFormValue("client_id") != clientID || r.PostFormValue("client_secret") != "" {
					t.Error("invalid refresh parameters")
				}
				return response(200, `{"access_token":"secret-B","expires_in":180,"refresh_token":"secret-S","refresh_token_expires_in":3600}`), nil
			default:
				exchanges++
				want := "token secret-B"
				if exchanges == 1 {
					want = "token secret-A"
				}
				if r.Header.Get("Authorization") != want {
					t.Error("wrong credential")
				}
				if exchanges == 2 {
					return response(503, "secret"), nil
				}
				return response(200, `{"token":"secret-session","refresh_in":3600}`), nil
			}
		})}
		m := NewManager(cfg, client, nil)
		if err := m.LoginCLI(t.Context(), io.Discard); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		go m.RunAutoRefresh(ctx)
		time.Sleep(120 * time.Second)
		synctest.Wait()
		cancel()
		synctest.Wait()
		status, _ := json.Marshal(m.Status())
		if rotations != 1 || exchanges != 2 || m.Status().LastError == "" || strings.Contains(string(status), "secret") {
			t.Fatal("unexpected rotation or status leaked a credential")
		}
		m = NewManager(cfg, client, nil)
		if _, err := m.Token(t.Context()); err != nil || rotations != 1 || exchanges != 3 || m.credential.Refresh != "secret-S" {
			t.Fatal("lost rotated pair after restart", err)
		}
	})
}

func Test401RotationCannotRestoreLoggedOutUser(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return response(401, ""), nil
		}
		close(started)
		<-release
		return response(200, `{"access_token":"new","refresh_token":"new-refresh"}`), nil
	})
	m.credential.Refresh = "old-refresh"
	results := make(chan error, 1)
	go func() {
		_, err := m.Token(t.Context())
		results <- err
	}()
	<-started
	if err := m.Logout(); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-results; !errors.Is(err, errChanged) || m.Status().SignedIn {
		t.Fatal("late rotation replaced logout", err)
	}
	if _, err := os.Stat(m.cfg.Path(config.GitHubTokenFileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("late rotation persisted to disk")
	}
}

func TestGHRotationPinsOriginalAccount(t *testing.T) {
	cfg := testConfig(t)
	client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		auth := r.Header.Get("Authorization")
		if r.URL.Path == "/user" {
			if auth == "Bearer other-user" {
				return response(200, `{"login":"original","id":2}`), nil
			}
			return response(200, `{"login":"original","id":1}`), nil
		}
		switch auth {
		case "token old":
			if os.Getenv("AUTH_TEST_GH") != "old" {
				return response(401, ""), nil
			}
		case "token new":
		default:
			t.Error("attempted Copilot exchange for unrelated account")
		}
		return response(200, `{"token":"session"}`), nil
	})}
	m := NewManager(cfg, client, nil)
	command := func(ctx context.Context, name string, args ...string) *exec.Cmd {
		want := "auth token --hostname github.com"
		if os.Getenv("AUTH_TEST_GH") != "old" {
			want += " --user original"
		}
		if name != ghcli.Path() || strings.Join(args, " ") != want {
			t.Fatal("wrong gh account selection")
		}
		return exec.CommandContext(ctx, os.Args[0], "-test.run=^TestGHHelper$")
	}
	m.command = command
	t.Setenv("AUTH_TEST_GH", "old")
	if err := m.ImportFromGH(t.Context()); err != nil {
		t.Fatal(err)
	}
	m = NewManager(cfg, client, nil)
	m.command = command
	t.Setenv("AUTH_TEST_GH", "other-user")
	if _, err := m.Token(t.Context()); err == nil || !m.Status().NeedsSignIn || m.credential.Access != "old" {
		t.Fatal("silently switched accounts")
	}
	t.Setenv("AUTH_TEST_GH", "new")
	if _, err := m.Token(t.Context()); err != nil || !m.Status().SignedIn || m.credential.Access != "new" {
		t.Fatal("failed to recover from a refreshed gh login", err)
	}
}

func TestRejectionDuringIdleRenewal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		m := fakeManager(t, func(r *http.Request) (*http.Response, error) {
			switch calls.Add(1) {
			case 2:
				<-release
			case 3:
				return response(200, `{"token":"new"}`), nil
			}
			return response(200, `{"token":"old","refresh_in":120}`), nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		rejected, err := m.Token(ctx)
		if err != nil {
			t.Fatal(err)
		}
		go m.RunAutoRefresh(ctx)
		time.Sleep(time.Minute)
		synctest.Wait()
		done := make(chan error, 1)
		go func() {
			_, err := m.RefreshAfterRejection(ctx, rejected)
			done <- err
		}()
		synctest.Wait()
		close(release)
		if err := <-done; err == nil {
			t.Fatal("renewal reused rejected token")
		}
		if got, err := m.Token(ctx); err != nil || got.Value != "new" || calls.Load() != 3 {
			t.Fatal("cache retained the rejected token", err)
		}
	})
}
