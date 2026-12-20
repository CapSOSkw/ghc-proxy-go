package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestMediaSettings(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(dir)
	want := MediaSettings{Enabled: true, TargetMiB: 28, PreviewEdge: 1280, JPEGQuality: 82}
	if err != nil || cfg.MediaOptimization != want {
		t.Fatalf("defaults: %+v, %v", cfg, err)
	}
	write := func(fields string) {
		t.Helper()
		if err := os.WriteFile(cfg.Path(ConfigFileName), []byte(`{"media_optimization":{`+fields+`}}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`"enabled":false,"preview_edge":0`)
	want.Enabled, want.PreviewEdge = false, 0
	if got, err := Load(dir); err != nil || got.MediaOptimization != want {
		t.Fatalf("partial override: %+v, %v", got, err)
	}
	for _, s := range []MediaSettings{{true, 1, 320, 40}, {false, 128, 2048, 95}} {
		if err := s.Validate(); err != nil {
			t.Errorf("boundary %+v rejected: %v", s, err)
		}
	}
	for _, bad := range []string{
		`"target_mib":0`, `"target_mib":129`, `"target_mib":1.5`,
		`"preview_edge":-1`, `"preview_edge":319`, `"preview_edge":2049`,
		`"jpeg_quality":39`, `"jpeg_quality":96`, `"enabled":"false"`,
	} {
		write(bad)
		if _, err := Load(dir); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestMediaStoreConcurrentProxyChanges(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ConfigFileName)
	if err := os.WriteFile(path, []byte(`{"port":9000,"custom":1234567890123456789,"media_optimization":{"future":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	store := NewMediaStore(cfg)
	initial := store.Current()
	const proxyURL = "http://127.0.0.1:10808"
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			if err := SaveUpstreamProxy(dir, true, proxyURL); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			next := initial
			next.TargetMiB, next.JPEGQuality = 10+i, 50+i
			if err := store.Update(next); err != nil {
				t.Error(err)
			}
			if got := store.Current(); got.JPEGQuality != got.TargetMiB+40 {
				t.Errorf("inconsistent snapshot: %+v", got)
			}
		})
	}
	wg.Wait()
	saved, err := Load(dir)
	if err != nil || saved.Port != 9000 || !saved.UpstreamProxyOn() || saved.UpstreamProxy != proxyURL ||
		saved.MediaOptimization != store.Current() || saved.MediaOptimization == initial || cfg.MediaOptimization != initial {
		t.Fatalf("saved: %+v, %v, current: %+v", saved, err, store.Current())
	}
	if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), `"custom": 1234567890123456789`) || !strings.Contains(string(b), `"future": true`) {
		t.Fatalf("unrelated fields lost: %s, %v", b, err)
	}
}
