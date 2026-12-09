package rules

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"
)

// Store holds the active RuleSet and reloads it from a file.
//
// The file is expected to be a ConfigMap mounted as a volume. The kubelet
// updates such files via an atomic symlink swap, so polling the content is
// more reliable than inotify-style watching.
type Store struct {
	path    string
	current atomic.Pointer[RuleSet]
	last    []byte
	log     *slog.Logger
}

// NewStore loads path and returns a Store. It fails if the initial load
// fails, so a misconfigured deployment never starts serving.
func NewStore(path string, log *slog.Logger) (*Store, error) {
	s := &Store{path: filepath.Clean(path), log: log}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return nil, fmt.Errorf("reading rules: %w", err)
	}
	rs, err := Parse(data)
	if err != nil {
		return nil, fmt.Errorf("loading rules from %s: %w", path, err)
	}
	s.current.Store(rs)
	s.last = data
	return s, nil
}

// Get returns the active RuleSet.
func (s *Store) Get() *RuleSet { return s.current.Load() }

// Reload re-reads the file. On any error the previous RuleSet is kept.
// It reports whether the active rules changed.
func (s *Store) Reload() (bool, error) {
	data, err := os.ReadFile(s.path)
	if err != nil {
		return false, fmt.Errorf("reading rules: %w", err)
	}
	if bytes.Equal(data, s.last) {
		return false, nil
	}
	rs, err := Parse(data)
	if err != nil {
		return false, err
	}
	s.current.Store(rs)
	s.last = data
	return true, nil
}

// Watch polls the file every interval until ctx is cancelled.
// It must not be called concurrently with Reload.
func (s *Store) Watch(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			changed, err := s.Reload()
			switch {
			case err != nil:
				s.log.Error("rules reload failed; keeping previous rules", "path", s.path, "err", err)
			case changed:
				s.log.Info("rules reloaded", "path", s.path, "rules", s.Get().Len())
			}
		}
	}
}
