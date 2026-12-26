// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package watch

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"papio/internal/zotio"
)

// ZoteroDesktop reports and awaits Zotero desktop. The zotio client is the
// production implementation.
type ZoteroDesktop interface {
	DesktopStatus(context.Context) (zotio.DesktopStatus, error)
	WaitForDesktop(context.Context) (zotio.DesktopStatus, error)
	// CheckChangeSync returns zotio.ErrChangeSyncUnsupported for a zotio
	// whose sync can miss a change.
	CheckChangeSync(context.Context) error
}

// ChangeListener states, as `papio watch list` shows them.
const (
	ListenerIdle        = "idle"
	ListenerListening   = "listening"
	ListenerWaiting     = "waiting_for_zotero"
	ListenerUnsupported = "zotio_unsupported"
	ListenerFailed      = "failed"
)

const (
	// changePoll is how often the listener compares the size and time of
	// Zotero's database files: two stat calls, no process and no read.
	changePoll = 10 * time.Second
	// changeSettle is how long the database must be quiet before a run. It
	// lets the Zotero Connector finish its own PDF download, so papio does
	// not fetch a paper that is about to get its attachment.
	changeSettle = time.Minute
	// changeMaxWait bounds the wait when Zotero never goes quiet, as during
	// a large sync. The run still takes only items older than changeSettle.
	changeMaxWait = 10 * time.Minute
	// changeMinGap spaces two runs. Each run syncs zotio's mirror, which
	// reads the whole library from Zotero desktop.
	changeMinGap = 5 * time.Minute
	// changePresenceRecheck spaces the checks that notice Zotero restarted
	// with another data directory: the old database never changes again.
	changePresenceRecheck = 10 * time.Minute
	// changeStuckRewait spaces checks of a Zotero that is open but stuck,
	// because zotio answers such a wait at once.
	changeStuckRewait = 3 * time.Minute
	// changeUnsupportedRecheck lets an upgraded zotio be noticed.
	changeUnsupportedRecheck = time.Hour
	changeRunTimeout         = 10 * time.Minute
)

var changeRetryDelays = []time.Duration{time.Minute, 5 * time.Minute, 30 * time.Minute}

// ChangeListener runs the on-change backfill watches soon after the Zotero
// library changes. zotio has no change feed for Zotero desktop, so the
// listener watches the modification time of the database files in the data
// directory zotio reports. It never opens them. With no on-change watch it
// starts no process.
type ChangeListener struct {
	Runner  *Runner
	Desktop ZoteroDesktop
	Paused  func(context.Context) bool
	// Now and fingerprint are replaced by tests.
	Now         func() time.Time
	fingerprint func(dataDir string) (string, error)

	mu    sync.Mutex
	state string

	// The fields below belong to the Run goroutine.
	dataDir      string // empty until Zotero is ready
	last         string
	pendingSince time.Time // zero when no change waits for a run
	changedAt    time.Time
	checkedAt    time.Time // of the last desktop status
	notBefore    time.Time
	failures     int
}

// State reports what the listener does now.
func (l *ChangeListener) State() string {
	if l == nil {
		return ListenerIdle
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == "" {
		return ListenerIdle
	}
	return l.state
}

func (l *ChangeListener) setState(state string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.state = state
}

func (l *ChangeListener) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// Run blocks until ctx ends. It satisfies daemon.BackgroundRunner.
func (l *ChangeListener) Run(ctx context.Context) {
	if l == nil || l.Runner == nil || l.Desktop == nil {
		return
	}
	for ctx.Err() == nil {
		timer := time.NewTimer(l.step(ctx))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// step does one pass and returns the delay before the next.
func (l *ChangeListener) step(ctx context.Context) time.Duration {
	if l.Paused != nil && l.Paused(ctx) {
		return changePoll
	}
	watches, err := l.Runner.Store.changeWatches(ctx)
	if err != nil {
		return l.fail(ctx, err)
	}
	if len(watches) == 0 {
		l.dataDir, l.pendingSince, l.failures = "", time.Time{}, 0
		l.setState(ListenerIdle)
		return changePoll
	}
	if l.dataDir == "" {
		return l.connect(ctx)
	}
	now := l.now()
	if now.Sub(l.checkedAt) >= changePresenceRecheck {
		status, err := l.Desktop.DesktopStatus(ctx)
		if err != nil {
			return l.fail(ctx, err)
		}
		l.checkedAt = now
		l.follow(status)
	}
	current, err := l.stat(l.dataDir)
	if err != nil {
		l.dataDir = ""
		return l.fail(ctx, err)
	}
	if current != l.last {
		l.last, l.changedAt = current, now
		if l.pendingSince.IsZero() {
			l.pendingSince = now
		}
	}
	if l.pendingSince.IsZero() || now.Before(l.notBefore) ||
		(now.Sub(l.changedAt) < changeSettle && now.Sub(l.pendingSince) < changeMaxWait) {
		return changePoll
	}
	// A sync needs a running Zotero, and closing Zotero also writes its
	// database. Wait for it to open instead of recording a failed run.
	status, err := l.Desktop.DesktopStatus(ctx)
	if err != nil {
		return l.fail(ctx, err)
	}
	if !status.Ready() {
		l.dataDir = ""
		return 0
	}
	l.checkedAt = now
	if l.follow(status) {
		return changePoll
	}
	runCtx, cancel := context.WithTimeout(ctx, changeRunTimeout)
	defer cancel()
	through := now.Add(-changeSettle)
	more, err := l.Runner.RunChanges(runCtx, through)
	if err != nil {
		return l.fail(ctx, err)
	}
	l.failures = 0
	l.pendingSince = time.Time{}
	// Another run takes the items over the cap, and those written after the
	// cutoff while Zotero never went quiet.
	if more || l.changedAt.After(through) {
		l.pendingSince = now
	}
	l.notBefore = now.Add(changeMinGap)
	l.setState(ListenerListening)
	return changePoll
}

// follow moves to the data directory a ready Zotero reports, when it is not
// the one watched. The next poll then counts as a change.
func (l *ChangeListener) follow(status zotio.DesktopStatus) bool {
	if !status.Ready() || status.DataDir == "" || status.DataDir == l.dataDir {
		return false
	}
	l.dataDir, l.last = status.DataDir, ""
	return true
}

// connect waits until Zotero is ready and starts listening. The first look
// counts as a change, so items saved while papio was stopped are found.
func (l *ChangeListener) connect(ctx context.Context) time.Duration {
	if err := l.Desktop.CheckChangeSync(ctx); err != nil {
		return l.fail(ctx, err)
	}
	status, err := l.Desktop.DesktopStatus(ctx)
	if err == nil && !status.Ready() {
		l.setState(ListenerWaiting)
		status, err = l.Desktop.WaitForDesktop(ctx)
	}
	if err != nil {
		return l.fail(ctx, err)
	}
	if status.Stuck() {
		return changeStuckRewait
	}
	if !status.Ready() {
		return changePoll
	}
	if status.DataDir == "" {
		return l.fail(ctx, zotio.ErrDesktopPresenceUnsupported)
	}
	last, err := l.stat(status.DataDir)
	if err != nil {
		return l.fail(ctx, err)
	}
	now := l.now()
	l.dataDir, l.last, l.changedAt, l.pendingSince = status.DataDir, last, now, now
	l.checkedAt = now
	l.setState(ListenerListening)
	return changePoll
}

// fail spaces the next attempt. A pending change stays pending.
func (l *ChangeListener) fail(ctx context.Context, err error) time.Duration {
	if ctx.Err() != nil {
		return 0
	}
	if errors.Is(err, zotio.ErrDesktopPresenceUnsupported) || errors.Is(err, zotio.ErrChangeSyncUnsupported) {
		l.setState(ListenerUnsupported)
		return changeUnsupportedRecheck
	}
	l.setState(ListenerFailed)
	log.Printf("papio: listening for Zotero changes: %v", err)
	delay := changeRetryDelays[min(l.failures, len(changeRetryDelays)-1)]
	l.failures++
	return delay
}

func (l *ChangeListener) stat(dataDir string) (string, error) {
	if l.fingerprint != nil {
		return l.fingerprint(dataDir)
	}
	return zoteroDatabaseFingerprint(dataDir)
}

// zoteroDatabaseFingerprint identifies the state of Zotero's database by file
// size and modification time. The write-ahead log is absent in most setups.
func zoteroDatabaseFingerprint(dataDir string) (string, error) {
	database := filepath.Join(dataDir, "zotero.sqlite")
	info, err := os.Stat(database)
	if err != nil {
		return "", fmt.Errorf("checking the Zotero database: %w", err)
	}
	fingerprint := fmt.Sprintf("%d:%d", info.Size(), info.ModTime().UnixNano())
	if wal, err := os.Stat(database + "-wal"); err == nil {
		fingerprint += fmt.Sprintf(":%d:%d", wal.Size(), wal.ModTime().UnixNano())
	}
	return fingerprint, nil
}
