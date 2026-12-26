// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package syspause holds the daemon-wide acquisition pause behind
// `papio pause` and `papio resume`.
//
// The pause stops what papio starts by itself: claiming jobs, resolver and
// file requests, delivery submissions and polls, browser offers, the paced
// drive, watches and Zotero writes. It refuses nothing a person asks for: a
// submission stays queued until resume, and an explicit open still opens. A
// step that is already running finishes, because abandoning a request halfway
// (a document-delivery order, a Zotero write) leaves an outcome nobody knows.
//
// The state is the newest of two system events, like the paced drive's own
// pause, so it survives a restart without a schema change.
package syspause

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"time"
	"unicode"

	"papio/internal/job"
)

// The newest of these two system events is the pause state.
const (
	PausedEvent  = "system.paused"
	ResumedEvent = "system.resumed"
)

// MaxReasonRunes bounds the operator's note, which status views and the
// extension popup repeat.
const MaxReasonRunes = 200

// refreshAfter bounds how long a pause or resume written by another process
// (papio mcp opens the store itself) goes unseen. This gate's own writes take
// effect at once.
const refreshAfter = time.Second

// ErrPaused stops a job between two steps. It is not a failure: the scheduler
// releases the lease and the job keeps its state until resume.
var ErrPaused = errors.New("acquisition is paused")

// ErrReasonTooLong refuses a reason longer than MaxReasonRunes.
var ErrReasonTooLong = errors.New("pause reason is longer than 200 characters")

// State is the pause state and the result of the system.* methods.
type State struct {
	Paused   bool   `json:"paused"`
	Reason   string `json:"reason,omitempty"`
	PausedAt string `json:"paused_at,omitempty"`
}

// Gate reads and changes the pause. A nil Gate is never paused.
type Gate struct {
	Jobs *job.Store
	Now  func() time.Time

	mu       sync.Mutex
	known    bool
	state    State
	loadedAt time.Time
}

// New returns a gate over the job store.
func New(jobs *job.Store) *Gate { return &Gate{Jobs: jobs} }

func (g *Gate) now() time.Time {
	if g.Now != nil {
		return g.Now()
	}
	return time.Now()
}

// Status reads the durable state.
func (g *Gate) Status(ctx context.Context) (State, error) {
	if g == nil {
		return State{}, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.load(ctx)
}

// Paused reports whether papio may not start work now. When the store cannot
// be read it keeps the last answer. With no earlier answer it reports paused,
// so a restart cannot run past a pause it failed to read.
func (g *Gate) Paused(ctx context.Context) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if age := g.now().Sub(g.loadedAt); g.known && age >= 0 && age < refreshAfter {
		return g.state.Paused
	}
	if _, err := g.load(ctx); err != nil {
		if ctx.Err() == nil {
			log.Printf("papio: reading the acquisition pause: %v", err)
		}
		return !g.known || g.state.Paused
	}
	return g.state.Paused
}

// Check returns ErrPaused while acquisition is paused.
func (g *Gate) Check(ctx context.Context) error {
	if g.Paused(ctx) {
		return ErrPaused
	}
	return nil
}

// Pause stops new work until Resume. Pausing again keeps the first pause time
// and replaces the reason when a new one is given.
func (g *Gate) Pause(ctx context.Context, reason string) (State, error) {
	reason = cleanReason(reason)
	if len([]rune(reason)) > MaxReasonRunes {
		return State{}, ErrReasonTooLong
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	current, err := g.load(ctx)
	if err != nil {
		return State{}, err
	}
	if current.Paused && (reason == "" || reason == current.Reason) {
		return current, nil
	}
	next := State{Paused: true, Reason: reason, PausedAt: current.PausedAt}
	if next.PausedAt == "" {
		next.PausedAt = g.now().UTC().Format(time.RFC3339)
	}
	detail := map[string]any{"paused_at": next.PausedAt}
	if reason != "" {
		detail["reason"] = reason
	}
	if err := g.Jobs.S.RecordSystemEvent(ctx, PausedEvent, detail); err != nil {
		return State{}, err
	}
	g.remember(next)
	return next, nil
}

// Resume lifts the pause. Resuming when nothing is paused changes nothing.
func (g *Gate) Resume(ctx context.Context) (State, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	current, err := g.load(ctx)
	if err != nil || !current.Paused {
		return current, err
	}
	if err := g.Jobs.S.RecordSystemEvent(ctx, ResumedEvent, map[string]any{"paused_at": current.PausedAt}); err != nil {
		return State{}, err
	}
	g.remember(State{})
	return State{}, nil
}

func (g *Gate) load(ctx context.Context) (State, error) {
	latest, found, err := g.Jobs.LatestSystemEvent(ctx, PausedEvent, ResumedEvent)
	if err != nil {
		return State{}, err
	}
	var state State
	if found && latest.Kind == PausedEvent {
		state.Paused = true
		state.Reason, _ = latest.Detail["reason"].(string)
		if state.PausedAt, _ = latest.Detail["paused_at"].(string); state.PausedAt == "" {
			state.PausedAt = latest.At.UTC().Format(time.RFC3339)
		}
	}
	g.remember(state)
	return state, nil
}

func (g *Gate) remember(state State) {
	g.known, g.state, g.loadedAt = true, state, g.now()
}

// cleanReason makes the note one line of printable text.
func cleanReason(reason string) string {
	return strings.Join(strings.FieldsFunc(reason, func(r rune) bool {
		return unicode.IsSpace(r) || !unicode.IsPrint(r)
	}), " ")
}
