package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestStableReleases(t *testing.T) {
	for _, tc := range []struct {
		current, latest string
		ok, bad         bool
	}{
		{"dev", "v0.1.0", true, false}, {"v0.9.9", "v0.10.0", true, false}, {"v1.0.0", "v1.0.0", false, false},
		{"v1.1.0", "v0.99.1", false, false}, {"dev", "v1.0.1-rc", false, true}, {"v0.1.0", "../v1.0.0", false, true},
	} {
		got, err := (release{Tag: tc.latest}).newer(tc.current)
		if got != tc.ok || (err != nil) != tc.bad {
			t.Errorf("%v: %v %v", tc, got, err)
		}
	}
	for _, r := range []release{{Tag: "v1.0.0", Draft: true}, {Tag: "v1.0.0", Prerelease: true}} {
		if _, err := r.newer("dev"); err == nil {
			t.Fatal("accepted non-stable release")
		}
	}
}

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestAnonymousRelease(t *testing.T) {
	t.Setenv("GHC_PROXY_GO_UPDATE_TOKEN", "ignored")
	t.Setenv("GHC_PROXY_GO_GITHUB_TOKEN", "ignored")
	t.Setenv("GH_TOKEN", "ignored")
	t.Setenv("GITHUB_TOKEN", "ignored")
	jar, _ := cookiejar.New(nil)
	apiURL, _ := url.Parse(api)
	jar.SetCookies(apiURL, []*http.Cookie{{Name: "session", Value: "fixture", Path: "/"}})

	data := "archive"
	suffix := ".tar.gz"
	if runtime.GOOS == "windows" {
		suffix = ".zip"
	}
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
	redirect := "https://release-assets.githubusercontent.com/example"
	hc := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		h := http.Header{}
		status := 200
		body := data
		if r.Header.Values("Authorization") != nil || r.Header.Values("Cookie") != nil || r.URL.User != nil {
			t.Fatal("release requests must be anonymous")
		}
		switch r.URL.String() {
		case api + "latest":
			body = fmt.Sprintf(`{"tag_name":"v1.0.0","assets":[{"name":"ghc-proxy-go_v1.0.0_%s_%s%s","size":7,"id":44,"digest":"sha256:%s"}]}`, runtime.GOOS, runtime.GOARCH, suffix, digest)
		case api + "assets/44":
			if r.Header.Get("Accept") != "application/octet-stream" {
				t.Fatal("wrong media type")
			}
			h.Set("Location", redirect)
			status = 302
		case "https://release-assets.githubusercontent.com/example":
		default:
			t.Fatal("unexpected request", r.URL.Host)
		}
		return &http.Response{Request: r, StatusCode: status, Header: h, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	hc.Jar = jar
	// The public entry point must also ignore configured credentials.
	if tag, restart, err := Install(t.Context(), hc, "v1.0.0"); err != nil || tag != "v1.0.0" || restart != nil {
		t.Fatal("unexpected current-version result", tag, err)
	}
	if hc.Jar != jar {
		t.Fatal("changed shared HTTP client")
	}
	tag, b, err := fetch(t.Context(), hc, "dev")
	if err != nil || tag != "v1.0.0" || string(b) != data {
		t.Fatal(tag, err)
	}
	data = "changed"
	if _, _, err := fetch(t.Context(), hc, "dev"); err == nil {
		t.Fatal("accepted wrong hash")
	}
	if _, b, err := fetch(t.Context(), hc, tag); err != nil || b != nil {
		t.Fatal("downloaded same release")
	}
	redirect = "https://other.example/asset"
	if _, _, err := fetch(t.Context(), hc, "dev"); err == nil {
		t.Fatal("followed unexpected redirect")
	}
}

func TestAnonymousRateLimit(t *testing.T) {
	for _, status := range []int{403, 429} {
		hc := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
			h := http.Header{}
			h.Set("X-RateLimit-Remaining", "0")
			return &http.Response{StatusCode: status, Header: h, Body: http.NoBody}, nil
		})}
		if _, restart, err := Install(t.Context(), hc, "dev"); err == nil || !strings.Contains(err.Error(), "rate limited") || restart != nil {
			t.Fatal("unexpected rate-limit result", status, err)
		}
	}
}

func archive(t *testing.T, windows bool, name, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	if windows {
		z := zip.NewWriter(&buf)
		w, err := z.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
		if err = z.Close(); err != nil {
			t.Fatal(err)
		}
	} else {
		gz := gzip.NewWriter(&buf)
		w := tar.NewWriter(gz)
		if err := w.WriteHeader(&tar.Header{Name: name, Size: int64(len(content)), Mode: 0755}); err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, content); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return buf.Bytes()
}

func TestUnpack(t *testing.T) {
	for _, win := range []bool{false, true} {
		name := "ghc-proxy-go"
		if win {
			name += ".exe"
		}
		var b bytes.Buffer
		if err := unpack(archive(t, win, name, "fixture"), win, &b); err != nil || b.String() != "fixture" {
			t.Fatal(err)
		}
		if err := unpack(archive(t, win, "../"+name, "fixture"), win, io.Discard); err == nil {
			t.Fatal("accepted unexpected filename")
		}
	}
}

func TestReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the staged executable")
	}
	exe := filepath.Join(t.TempDir(), "proxy")
	if err := os.WriteFile(exe, []byte("old"), 0755); err != nil {
		t.Fatal(err)
	}
	data := archive(t, false, "ghc-proxy-go", "#!/bin/sh\necho 'ghc-proxy-go v0.1.0 (test)'\n")
	if err := install(t.Context(), exe, "v0.2.0", data); err == nil {
		t.Fatal("installed wrong version")
	}
	if err := install(t.Context(), exe, "v0.1.0", data); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(exe + ".previous"); err != nil || string(b) != "old" {
		t.Fatal("backup", err)
	}
	if b, err := os.ReadFile(exe); err != nil || !bytes.Contains(b, []byte("v0.1.0")) {
		t.Fatal("replacement", err)
	}
}
