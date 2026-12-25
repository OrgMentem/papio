// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package browser

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"maps"
	"strings"
	"sync"
	"time"

	"papio/internal/protocol"
	"papio/internal/store"
	"papio/internal/watch"
)

// browserWatchRuns tracks watch runs that a browser started. Sync holds b.mu
// for a whole poll, and a run waits on discovery networks, so a run must not
// happen inside Sync: it would stall every session. The request answers
// "started" and the watch list reports the run until it ends.
type browserWatchRuns struct {
	mu     sync.Mutex
	active map[int64]bool
	closed bool
	cancel context.CancelFunc
	ctx    context.Context
	done   sync.WaitGroup
}

// start runs fn for one watch in the background. It reports false when a run
// of that watch is in progress already or the daemon is closing.
func (r *browserWatchRuns) start(id int64, fn func(context.Context)) (started, closed bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return false, true
	}
	if r.active[id] {
		return false, false
	}
	if r.active == nil {
		r.active = map[int64]bool{}
		r.ctx, r.cancel = context.WithCancel(context.Background())
	}
	r.active[id] = true
	r.done.Add(1)
	ctx := r.ctx
	go func() {
		defer r.done.Done()
		defer func() {
			r.mu.Lock()
			delete(r.active, id)
			r.mu.Unlock()
		}()
		fn(ctx)
	}()
	return true, false
}

func (r *browserWatchRuns) running(id int64) bool {
	return r.snapshot()[id]
}

// snapshot copies the set of running watches.
func (r *browserWatchRuns) snapshot() map[int64]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.active)
}

// CloseWatchRuns refuses new runs, cancels current ones, and waits a bounded
// time for them, so that they do not write to a closed store.
func (b *Bridge) CloseWatchRuns(wait time.Duration) {
	r := &b.watchRuns
	r.mu.Lock()
	r.closed = true
	if r.cancel != nil {
		r.cancel()
	}
	r.mu.Unlock()
	done := make(chan struct{})
	go func() {
		r.done.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(wait):
		log.Printf("papio: a watch run did not stop within %s of shutdown", wait)
	}
}

func (b *Bridge) watchStore() *watch.Store {
	if b.watchRunner == nil {
		return nil
	}
	return b.watchRunner.Store
}

func (b *Bridge) watchList(ctx context.Context, request *protocol.WatchListRequestPayload) ([]json.RawMessage, error) {
	const code, message, surface = "watches_unavailable", "watches are temporarily unavailable", "watch list"
	watches := b.watchStore()
	if watches == nil {
		return b.unavailable(request.RequestID, code, message, surface, errors.New("no watch store configured"))
	}
	// Read the running set before the rows. A run that ends in between then
	// still shows as running, and the page asks again; the other order would
	// show it as ended with the rows from before its result.
	running := b.watchRuns.snapshot()
	rows, err := watches.List(ctx)
	if err != nil {
		return b.unavailable(request.RequestID, code, message, surface, err)
	}
	pending, err := watches.PendingDigestCounts(ctx)
	if err != nil {
		return b.unavailable(request.RequestID, code, message, surface, err)
	}
	now := b.now().UTC()
	payload := protocol.WatchListResponsePayload{
		RequestID: request.RequestID, GeneratedAt: now.Format(time.RFC3339),
		Total: int64(len(rows)), Watches: []protocol.WatchListItem{},
	}
	for _, row := range rows {
		if row.ID <= request.AfterID {
			continue
		}
		if len(payload.Watches) == protocol.MaxWatchListItems {
			payload.HasMore = true
			break
		}
		payload.Watches = append(payload.Watches, watchListItem(row, now, pending[row.ID], running[row.ID]))
	}
	frame, err := b.frame(protocol.MsgWatchListResponse, "", payload)
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

func watchListItem(row watch.Watch, now time.Time, pending int64, running bool) protocol.WatchListItem {
	item := protocol.WatchListItem{
		ID: row.ID, Kind: row.Kind, Mode: row.Mode,
		Label:      watchText(row.Label, protocol.MaxWatchLabelRunes),
		Query:      watchText(row.Query, protocol.MaxWatchQueryRunes),
		Cites:      watchText(row.Filters.Cites, protocol.MaxWatchSeedRunes),
		CitedBy:    watchText(row.Filters.CitedBy, protocol.MaxWatchSeedRunes),
		Collection: watchText(row.Collection, protocol.MaxWatchLabelRunes),
		LastError:  watchText(row.LastError, protocol.MaxWatchErrorRunes),
		YearFrom:   int64(row.Filters.YearFrom), YearTo: int64(row.Filters.YearTo), OAOnly: row.Filters.OAOnly,
		CadenceHours: int64(row.CadenceHours), PerRunCap: int64(row.PerRunCap),
		Enabled: row.Enabled, Recovered: row.Recovered(), Running: running,
		ConsecutiveFailures: int64(row.ConsecutiveFailures), PendingHits: pending,
	}
	if last, err := time.Parse(time.RFC3339Nano, row.LastRunAt); err == nil {
		item.LastRunAt = last.UTC().Format(time.RFC3339)
	}
	if next, ok := row.NextRun(now); ok {
		item.NextRunAt = next.UTC().Format(time.RFC3339)
	}
	return item
}

// watchText bounds display text. Labels, queries and backend errors can carry
// third-party text, so terminal controls go too.
func watchText(value string, limit int) string {
	value = strings.ToValidUTF8(store.StripTerminalControls(value), "\uFFFD")
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return string(runes[:limit-1]) + "…"
}

func (b *Bridge) watchManage(ctx context.Context, request *protocol.WatchManageRequestPayload) ([]json.RawMessage, error) {
	outcome, detail := b.applyWatchOperation(ctx, request)
	frame, err := b.frame(protocol.MsgWatchManageResult, "", protocol.WatchManageResultPayload{
		RequestID: request.RequestID, Outcome: outcome, Detail: watchText(detail, 1000),
	})
	if err != nil {
		return nil, err
	}
	return []json.RawMessage{frame}, nil
}

// applyWatchOperation delegates to the watch services that the CLI uses, so
// both surfaces keep the same validation, recovery and deletion guards.
func (b *Bridge) applyWatchOperation(ctx context.Context, request *protocol.WatchManageRequestPayload) (outcome, detail string) {
	watches := b.watchStore()
	if watches == nil {
		return protocol.WatchOutcomeError, "Watches are not configured."
	}
	var err error
	switch request.Op {
	case protocol.WatchOpCreate:
		_, err = watches.Create(ctx, watchCreateInput(request.Create))
	case protocol.WatchOpEdit:
		_, err = watches.Edit(ctx, watchEditInput(request.WatchID, request.Edit))
	case protocol.WatchOpResume:
		_, err = watches.Resume(ctx, request.WatchID)
	case protocol.WatchOpRemove:
		if b.watchRuns.running(request.WatchID) {
			return protocol.WatchOutcomeBusy, "This watch is running. Remove it when the run ends."
		}
		err = watches.TryRemoveIfNoPendingDigest(ctx, request.WatchID, request.DiscardPending)
	case protocol.WatchOpRun:
		return b.startWatchRun(ctx, watches, request.WatchID)
	default:
		return protocol.WatchOutcomeInvalid, "Unknown watch operation."
	}
	return watchOutcome(request.Op, err)
}

func (b *Bridge) startWatchRun(ctx context.Context, watches *watch.Store, id int64) (outcome, detail string) {
	if _, err := watches.Get(ctx, id); err != nil {
		return watchOutcome(protocol.WatchOpRun, err)
	}
	runner := b.watchRunner
	started, closed := b.watchRuns.start(id, func(runCtx context.Context) {
		// The run records its own result on the watch: last run, failure
		// count and last error. The list is how the browser reads it.
		if _, err := runner.Run(runCtx, id); err != nil {
			log.Printf("papio: watch %d run started from the browser: %v", id, err)
		}
	})
	switch {
	case closed:
		return protocol.WatchOutcomeError, "The papio daemon is shutting down."
	case !started:
		return protocol.WatchOutcomeAlreadyRunning, ""
	default:
		return protocol.WatchOutcomeStarted, ""
	}
}

// watchFlagWords names the form field instead of the CLI flag in a refusal.
var watchFlagWords = strings.NewReplacer(
	"--cadence", "The time between runs",
	"--limit-per-run", "The most papers per run",
	"--year-from", "the first year",
	"--year-to", "the last year",
)

func watchOutcome(op string, err error) (outcome, detail string) {
	switch {
	case err == nil:
		return protocol.WatchOutcomeApplied, ""
	case errors.Is(err, sql.ErrNoRows):
		return protocol.WatchOutcomeNotFound, "This watch no longer exists."
	case errors.Is(err, watch.ErrWatchDigestPending):
		return protocol.WatchOutcomeDigestPending, "This watch still has hits that you have not reviewed."
	case errors.Is(err, watch.ErrWatchRecoveryRunRequired):
		return protocol.WatchOutcomeRecoveryRequired, "Run this watch successfully before you resume it."
	case errors.Is(err, watch.ErrWatchNotDisabled):
		return protocol.WatchOutcomeNotDisabled, "This watch is already on schedule."
	case errors.Is(err, watch.ErrWatchBusy):
		return protocol.WatchOutcomeBusy, "A watch run is submitting papers. Try again in a moment."
	case errors.Is(err, watch.ErrInvalidInput):
		return protocol.WatchOutcomeInvalid, watchFlagWords.Replace(err.Error())
	default:
		// A store failure can carry database detail; it stays in the log.
		log.Printf("papio: browser watch %s: %v", op, err)
		return protocol.WatchOutcomeError, "The daemon could not change this watch. See the daemon log."
	}
}

func watchCreateInput(fields *protocol.WatchCreateFields) watch.CreateInput {
	return watch.CreateInput{
		Label: fields.Label, Kind: watch.KindDiscovery, Mode: fields.Mode, Query: fields.Query,
		Collection: fields.Collection,
		Filters: watch.Filters{
			YearFrom: int(fields.YearFrom), YearTo: int(fields.YearTo), OAOnly: fields.OAOnly,
			Cites: fields.Cites, CitedBy: fields.CitedBy,
		},
		CadenceHours: int(fields.CadenceHours), PerRunCap: int(fields.PerRunCap),
	}
}

func watchEditInput(id int64, fields *protocol.WatchEditFields) watch.EditInput {
	toInt := func(value *int64) *int {
		if value == nil {
			return nil
		}
		converted := int(*value)
		return &converted
	}
	return watch.EditInput{
		ID: id, Label: fields.Label, Collection: fields.Collection, OAOnly: fields.OAOnly,
		CadenceHours: toInt(fields.CadenceHours), PerRunCap: toInt(fields.PerRunCap),
		YearFrom: toInt(fields.YearFrom), YearTo: toInt(fields.YearTo),
	}
}
