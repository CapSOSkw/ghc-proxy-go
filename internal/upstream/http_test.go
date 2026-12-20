package upstream

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CapSOSkw/ghc-proxy-go/internal/config"
	"github.com/CapSOSkw/ghc-proxy-go/internal/core"
)

func TestSharedHTTPClient(t *testing.T) {
	// Initialize DefaultTransport's HTTP/2 support first, as earlier requests in
	// the process would. Its h2 ALPN entry must not leak into the clone.
	_ = http.DefaultTransport.(*http.Transport).Clone()
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect reached another host")
	}))
	defer target.Close()
	var proto int
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto = r.ProtoMajor
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	for _, h2 := range []bool{false, true} {
		cfg := config.Default()
		cfg.UpstreamHTTP2 = h2
		client := NewHTTPClient(cfg, nil)
		tr := client.Transport.(*idleTransport)
		probe := httptest.NewRequest("GET", "https://api.githubcopilot.com/models", nil)
		got, _ := tr.Proxy(probe)
		want, _ := http.ProxyFromEnvironment(probe)
		if client.Timeout != 0 || tr.ResponseHeaderTimeout != 1800*time.Second || !reflect.DeepEqual(got, want) {
			t.Fatal("unexpected timeout/proxy policy")
		}
		if tr.MaxIdleConnsPerHost != maxIdleConnsPerHost {
			t.Errorf("MaxIdleConnsPerHost = %d", tr.MaxIdleConnsPerHost)
		}
		// Keep the transport's own ALPN list: only trust the test certificate.
		if tr.TLSClientConfig == nil {
			tr.TLSClientConfig = &tls.Config{}
		}
		tr.TLSClientConfig.RootCAs = x509.NewCertPool()
		tr.TLSClientConfig.RootCAs.AddCert(server.Certificate())
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatalf("upstream_http2=%v: %v", h2, err)
		}
		resp.Body.Close()
		if resp.StatusCode != 302 {
			t.Fatalf("redirect status = %d", resp.StatusCode)
		}
		if want := map[bool]int{false: 1, true: 2}[h2]; proto != want {
			t.Errorf("upstream_http2=%v: protocol HTTP/%d, want HTTP/%d", h2, proto, want)
		}
	}
}

func TestUpstreamProxy(t *testing.T) {
	var proxied string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied = r.URL.String() // A forward proxy receives the absolute URL.
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("http_proxy", "")
	cfg := config.Default()
	cfg.UpstreamProxy = proxy.URL
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	resp, err := NewHTTPClient(cfg, nil).Get("http://copilot.invalid/models")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent || proxied != "http://copilot.invalid/models" {
		t.Fatalf("status=%d proxied=%q", resp.StatusCode, proxied)
	}
}

func TestProxySwitchesAtRuntime(t *testing.T) {
	var proxied, direct int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { direct++ }))
	defer target.Close()
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxied++ }))
	defer proxy.Close()
	cfg := config.Default()
	px := NewProxy(cfg)
	client := NewHTTPClient(cfg, px)
	get := func() {
		t.Helper()
		resp, err := client.Get(target.URL) // Loopback targets bypass HTTP_PROXY.
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}
	var saved []ProxySetting
	save := func(s ProxySetting) error { saved = append(saved, s); return nil }
	get()
	if _, err := px.Update(ProxySetting{Enabled: true, URL: " " + proxy.URL + " "}, save); err != nil {
		t.Fatal(err)
	}
	get()
	if _, err := px.Update(ProxySetting{Enabled: false, URL: proxy.URL}, save); err != nil {
		t.Fatal(err)
	}
	get()
	if direct != 2 || proxied != 1 || len(saved) != 2 || saved[0].URL != proxy.URL || px.Setting() != (ProxySetting{URL: proxy.URL}) {
		t.Fatalf("direct=%d proxied=%d saved=%v setting=%v", direct, proxied, saved, px.Setting())
	}
	for _, bad := range []ProxySetting{{Enabled: true}, {URL: "ftp://x"}, {Enabled: true, URL: "127.0.0.1:10808"}} {
		var invalid *InvalidProxyError
		if _, err := px.Update(bad, save); !errors.As(err, &invalid) {
			t.Errorf("%v: err=%v", bad, err)
		}
	}
	if _, err := px.Update(ProxySetting{Enabled: true, URL: proxy.URL}, func(ProxySetting) error { return errors.New("disk full") }); err == nil || px.Setting().Enabled {
		t.Fatal("unsaved setting applied")
	}
	if len(saved) != 2 {
		t.Fatalf("invalid settings saved: %v", saved)
	}
}

func TestStreamIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := config.Default()
		cfg.UpstreamReadTimeout = config.Duration(5 * time.Second)
		client := NewHTTPClient(cfg, nil)
		tr := client.Transport.(*idleTransport)
		tr.Proxy = nil
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		tr.DialContext = func(context.Context, string, string) (net.Conn, error) { return a, nil }
		go func() {
			if _, err := http.ReadRequest(bufio.NewReader(b)); err != nil {
				t.Error(err)
				return
			}
			_, _ = io.WriteString(b, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\n\r\n")
			for range 3 {
				time.Sleep(3 * time.Second)
				if _, err := io.WriteString(b, "x"); err != nil {
					return
				}
			}
		}()
		start := time.Now()
		resp, err := client.Get("http://example.invalid/")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if !errors.Is(err, context.DeadlineExceeded) || string(data) != "xxx" || time.Since(start) != 14*time.Second {
			t.Fatalf("data=%q, err=%v after %v", data, err, time.Since(start))
		}
	})
}

func TestHTTP2StreamIdleTimeout(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "hi")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			t.Error("stream was not canceled")
		}
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	cfg := config.Default()
	cfg.UpstreamReadTimeout = config.Duration(250 * time.Millisecond)
	cfg.UpstreamHTTP2 = true
	client := NewHTTPClient(cfg, nil)
	client.Transport.(*idleTransport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	for _, callerCancel := range []bool{false, true} {
		ctx, cancel := context.WithCancel(t.Context())
		req, _ := http.NewRequestWithContext(ctx, "GET", server.URL, nil)
		resp, err := client.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		data := make([]byte, 2)
		if _, err := io.ReadFull(resp.Body, data); err != nil || string(data) != "hi" || resp.ProtoMajor != 2 {
			cancel()
			resp.Body.Close()
			t.Fatalf("initial data=%q, protocol=%s, err=%v", data, resp.Proto, err)
		}
		want := context.DeadlineExceeded
		if callerCancel {
			cancel()
			want = context.Canceled
		}
		_, err = resp.Body.Read(data)
		resp.Body.Close()
		cancel()
		if !errors.Is(err, want) {
			t.Errorf("HTTP/2 callerCancel=%t: got %v, want %v", callerCancel, err, want)
		}
	}
}

func TestRedirectPolicy(t *testing.T) {
	client := NewHTTPClient(config.Default(), nil)
	first, _ := http.NewRequest("GET", "https://example.invalid/start", nil)
	for _, tc := range []struct {
		url  string
		hops int
		want error
	}{
		{"http://example.invalid/next", 1, http.ErrUseLastResponse},
		{"https://other.invalid/next", 1, http.ErrUseLastResponse},
		{"https://example.invalid/next", 9, nil},
		{"https://example.invalid/next", 10, http.ErrUseLastResponse},
	} {
		next, _ := http.NewRequest("GET", tc.url, nil)
		via := make([]*http.Request, tc.hops)
		via[0] = first
		if err := client.CheckRedirect(next, via); err != tc.want {
			t.Errorf("redirect to %s after %d requests: %v", tc.url, tc.hops, err)
		}
	}
}

func TestConnectRetry(t *testing.T) {
	for _, tc := range []struct {
		name, op                  string
		budget, attempts          int
		readBody, cancel, succeed bool
		elapsed                   time.Duration
	}{
		{name: "default", op: "dial", attempts: 1},
		{name: "backoff capped", op: "dial", budget: 5, attempts: 6, elapsed: 23 * time.Second},
		{name: "success", op: "dial", budget: 3, attempts: 2, succeed: true, elapsed: time.Second},
		{name: "body started", op: "dial", budget: 2, attempts: 1, readBody: true},
		{name: "read error", op: "read", budget: 2, attempts: 1},
		{name: "canceled", op: "dial", budget: 2, attempts: 1, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				start := time.Now()
				var calls int
				rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
					defer r.Body.Close()
					want := []time.Duration{0, 1, 3, 7, 15, 23}
					if calls >= len(want) || time.Since(start) != want[calls]*time.Second {
						t.Fatalf("attempt %d after %v", calls, time.Since(start))
					}
					calls++
					if tc.succeed && calls == 2 {
						data, _ := io.ReadAll(r.Body)
						if string(data) != "request" {
							t.Error("lost retry payload")
						}
						return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
					}
					if tc.readBody {
						_, _ = r.Body.Read(make([]byte, 1))
					}
					if tc.cancel {
						cancel()
					}
					return nil, &net.OpError{Op: tc.op, Err: errors.New("synthetic error")}
				})
				c := New(config.Default(), &fakeTokens{}, &http.Client{Transport: rt}, nil)
				if tc.budget > 0 {
					c.maxConnRetries = tc.budget
				}
				resp, err := c.Do(ctx, core.UpstreamRequest{Method: "POST", Path: "/v1/responses", Body: []byte("request")})
				if resp != nil {
					resp.Body.Close()
				}
				if (err == nil) != tc.succeed || (tc.cancel && !errors.Is(err, context.Canceled)) || calls != tc.attempts || time.Since(start) != tc.elapsed {
					t.Fatalf("calls=%d, err=%v, elapsed=%v", calls, err, time.Since(start))
				}
			})
		})
	}
}
