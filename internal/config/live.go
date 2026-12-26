// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package config

import "sync/atomic"

// Live is the configuration a running process acts on: the one it started
// with, plus the live fields adopted since. Readers take one Config value and
// never see half of a change.
type Live struct{ current atomic.Pointer[Config] }

// NewLive starts from the configuration the process was built with.
func NewLive(cfg Config) *Live {
	l := &Live{}
	l.Set(cfg)
	return l
}

// Config returns the current configuration. Its maps and slices are shared
// with other readers and must not be modified.
func (l *Live) Config() Config { return *l.current.Load() }

// Set replaces the current configuration.
func (l *Live) Set(cfg Config) {
	cfg = cfg.clone()
	l.current.Store(&cfg)
}
