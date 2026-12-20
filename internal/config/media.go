package config

import (
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
)

// MediaSettings applies to one outgoing Responses request and any retry.
type MediaSettings struct {
	Enabled     bool `json:"enabled"`
	TargetMiB   int  `json:"target_mib"`
	PreviewEdge int  `json:"preview_edge"` // Longest side in pixels, or 0 to skip previews.
	JPEGQuality int  `json:"jpeg_quality"`
}

func (m MediaSettings) Validate() error {
	switch {
	case m.TargetMiB < 1 || m.TargetMiB > 128:
		return errors.New("media_optimization.target_mib must be between 1 and 128")
	case m.PreviewEdge != 0 && (m.PreviewEdge < 320 || m.PreviewEdge > 2048):
		return errors.New("media_optimization.preview_edge must be 0 or between 320 and 2048")
	case m.JPEGQuality < 40 || m.JPEGQuality > 95:
		return errors.New("media_optimization.jpeg_quality must be between 40 and 95")
	}
	return nil
}

// MediaStore publishes immutable snapshots without blocking model requests on file I/O.
type MediaStore struct {
	dir     string
	mu      sync.Mutex
	current atomic.Pointer[MediaSettings]
}

func NewMediaStore(cfg *Config) *MediaStore {
	s := &MediaStore{dir: cfg.Dir}
	initial := cfg.MediaOptimization
	s.current.Store(&initial)
	return s
}

func (s *MediaStore) Current() MediaSettings { return *s.current.Load() }

// Update keeps the previous settings in effect if persistence fails.
func (s *MediaStore) Update(next MediaSettings) error {
	if err := next.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := updateConfig(s.dir, func(doc map[string]json.RawMessage) error {
		const key = "media_optimization"
		// Merge into the existing object to keep unrecognized options.
		var fields map[string]json.RawMessage
		if raw, ok := doc[key]; ok {
			if err := json.Unmarshal(raw, &fields); err != nil {
				return err
			}
		}
		data, err := json.Marshal(next)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &fields); err != nil {
			return err
		}
		doc[key], err = json.Marshal(fields)
		return err
	})
	if err != nil {
		return err
	}
	s.current.Store(&next)
	return nil
}
