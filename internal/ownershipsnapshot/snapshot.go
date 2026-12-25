// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package ownershipsnapshot loads a user's holdings from a bibliographic export
// — a file, or the stdout of a configured command — and answers ownership
// lookups from it (ADR-0008, tiers 1 and 1.1).
//
// Everything here exists to make one failure impossible: a source that papio
// cannot read must never be mistaken for a source that holds nothing. A bad
// read, a partial write, or a truncated export therefore retains the previous
// index and reports the source as incomplete, so callers keep the right to
// re-acquire rather than silently skipping work the user asked for.
package ownershipsnapshot

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"papio/internal/bibparse"
	"papio/internal/config"
	"papio/internal/ownership"
)

// refreshWaitBound caps one filesystem refresh. The refresh runs under a
// deadline of this length, owned by the provider rather than by any waiter,
// and every Lookup that waits on it leaves no later than the stall latch that
// follows it. Tests override it; production keeps it generous enough for a
// cold 32 MiB parse on slow storage.
var refreshWaitBound = 10 * time.Second

// refreshStallGrace is how long past its deadline a refresh may take to
// notice cancellation before the provider latches it as stalled. A read stuck
// in a syscall never notices; a cooperative one returns well inside the grace.
var refreshStallGrace = 250 * time.Millisecond

// defaultMaxBytes caps one snapshot read. A bibliographic export of a large
// personal library is a few megabytes; anything past this is more likely a
// mistargeted path than a library, and reading it would stall every lookup.
const defaultMaxBytes = 32 << 20

// freshnessWindow bounds how long an older in-memory index remains useful as
// annotation after the source becomes uncertain. Its claims are stale on every
// failed refresh and therefore cannot suppress acquisition.
const freshnessWindow = 15 * time.Minute

// collapseFloor is the smallest previous entry count at which a sudden collapse
// is treated as corruption rather than an ordinary edit. Below it, a large
// proportional drop is unremarkable: deleting two of three entries is plausible.
const collapseFloor = 20

// NewProvider builds the holdings provider for one configured source: kind =
// "file" or "command". A PDF-folder scanner is planned (ADR-0008); unknown
// kinds are rejected here rather than silently ignored.
func NewProvider(source config.LibrarySource, now func() time.Time) (ownership.Provider, error) {
	return newFileBackedProvider(source, now, "")
}

// NewProviderWithDataDir builds the holdings provider for one configured
// source and persists its last good entry count in the data directory, so the
// count-collapse guard survives a daemon restart. The first refresh after a
// restart then rejects a truncated export instead of publishing it as the
// whole library. A missing or damaged baseline file only weakens that first
// guard; lookups still answer from the freshly read export.
func NewProviderWithDataDir(source config.LibrarySource, now func() time.Time, dataDir string) (ownership.Provider, error) {
	return newFileBackedProvider(source, now, dataDir)
}

func newFileBackedProvider(source config.LibrarySource, now func() time.Time, dataDir string) (ownership.Provider, error) {
	if now == nil {
		now = time.Now
	}
	name := strings.TrimSpace(source.Name)
	if name == "" {
		return nil, fmt.Errorf("library source name is required")
	}
	artifact, err := artifactStateForClaim(source.Claim)
	if err != nil {
		return nil, fmt.Errorf("library source %q: %w", name, err)
	}
	switch source.Kind {
	case config.LibraryKindFile:
	case config.LibraryKindCommand:
		provider, err := newCommandProvider(name, source, artifact, now, dataDir)
		if err != nil {
			return nil, err
		}
		return provider, nil
	default:
		return nil, fmt.Errorf("library source %q: kind %q is not supported (only %q or %q)", name, source.Kind, config.LibraryKindFile, config.LibraryKindCommand)
	}
	path := expandHome(strings.TrimSpace(source.Path))
	if path == "" {
		return nil, fmt.Errorf("library source %q: path is required", name)
	}
	empty := &snapshot{index: ownership.BuildIndex(nil)}
	owner, cancel := context.WithCancel(context.Background())
	provider := &fileProvider{
		name:     name,
		path:     path,
		format:   bibparse.Format(source.Format),
		artifact: artifact,
		maxBytes: defaultMaxBytes,
		now:      now,
		current:  empty,
		read:     readBounded,
		identity: fileIdentity,
		owner:    owner,
		cancel:   cancel,
	}
	provider.persistDir = dataDir
	provider.baselineCount, provider.hasBaseline, provider.collapse = loadHoldingsBaseline(dataDir, name)
	return provider, nil
}

// expandHome mirrors config's normalization so callers that construct a
// LibrarySource directly receive the same file-source behavior as Config.Load.
func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// artifactStateForClaim translates the source's declaration into what its
// entries assert. papio never infers this from per-manager attachment fields:
// that is convention knowledge the abstraction must not carry, and a wrong guess
// suppresses an acquisition the source never vouched for.
func artifactStateForClaim(claim string) (string, error) {
	switch claim {
	case config.LibraryClaimPDFPresent:
		return ownership.ArtifactPresent, nil
	case config.LibraryClaimRecordPresent:
		return ownership.ArtifactUnknown, nil
	default:
		return "", fmt.Errorf("claim must be %q or %q", config.LibraryClaimPDFPresent, config.LibraryClaimRecordPresent)
	}
}

// revision fingerprints the opened file well enough to detect replacement and
// in-place edits. Filesystems without identity/change metadata deliberately do
// not reuse a revision; rereading is safer than retaining a false positive.
type revision struct {
	size    int64
	modTime time.Time
	fileID  fileID
}

func (r revision) equal(other revision) bool {
	return r.size == other.size &&
		r.modTime.Equal(other.modTime) &&
		r.fileID.known &&
		other.fileID.known &&
		r.fileID.equal(other.fileID)
}

type fileID struct {
	device  uint64
	inode   uint64
	changeA uint64
	changeB uint64
	known   bool
}

func (id fileID) equal(other fileID) bool {
	return id.device == other.device &&
		id.inode == other.inode &&
		id.changeA == other.changeA &&
		id.changeB == other.changeB
}

// stableSince is stricter when the platform exposes file change metadata. The
// fallback can only establish size and mtime, so it allows this refresh but
// revision.equal will force a bounded reread on every later lookup.
func (r revision) stableSince(other revision) bool {
	if r.size != other.size || !r.modTime.Equal(other.modTime) {
		return false
	}
	if r.fileID.known != other.fileID.known {
		return false
	}
	return !r.fileID.known || r.fileID.equal(other.fileID)
}

// snapshot is one successfully loaded index. It is immutable once published, so
// concurrent readers can never observe a half-built index.
type snapshot struct {
	index      *ownership.Index
	revision   revision
	loadedAt   time.Time
	entryCount int
}

type fileProvider struct {
	name     string
	path     string
	format   bibparse.Format
	artifact string
	maxBytes int64
	now      func() time.Time

	// pending is the single in-flight filesystem refresh. Every Lookup that
	// arrives while it runs waits on the same worker instead of starting
	// another reader, so a stalled file can never spawn unbounded replacements.
	// The mutex only protects the published immutable snapshot, the pending
	// worker, and diagnostics; no caller holds it while doing filesystem I/O
	// or parsing.
	mu      sync.RWMutex
	current *snapshot
	pending *pendingRefresh
	reads   int
	read    func(context.Context, io.Reader) ([]byte, error)
	// identity is per-provider so tests can exercise the metadata-less fallback
	// on every platform without changing global filesystem behavior.
	identity func(*os.File, os.FileInfo) fileID

	// owner bounds every refresh; Close cancels it. closed stops new refreshes.
	owner  context.Context
	cancel context.CancelFunc
	closed bool

	// persistDir is the daemon data directory holding the last good entry
	// count. It seeds the collapse guard on the first refresh after a
	// restart, when the in-memory previous index is still the empty starter.
	persistDir    string
	baselineCount int
	hasBaseline   bool
	collapse      CollapseObservation
}

// pendingRefresh is one filesystem refresh shared by every Lookup that
// arrives while it runs. The refresh has a deadline of refreshWaitBound that
// no waiter owns. A refresh still running a grace period past it is stalled:
// stalled closes, every waiter leaves, and later lookups answer at once from
// the previous index instead of waiting on the same blocked read. The slot
// stays occupied until the read returns, so a stuck file never spawns a second
// reader; the worker publishes whatever it finally returns.
type pendingRefresh struct {
	done     chan struct{}
	stalled  chan struct{}
	snap     *snapshot
	complete bool
	failure  string
}

func (p *fileProvider) Name() string { return p.name }

// Close cancels the in-flight refresh and stops new ones. A refresh stuck in a
// syscall cannot be interrupted, so Close waits only for one that is not
// stalled, and never starts a replacement reader.
func (p *fileProvider) Close() error {
	p.mu.Lock()
	p.closed = true
	pend := p.pending
	p.mu.Unlock()
	p.cancel()
	if pend == nil {
		return nil
	}
	select {
	case <-pend.done:
	case <-pend.stalled:
	}
	return nil
}

// Lookup refreshes the index when the file has changed, then answers from it.
// A failed refresh preserves the last immutable index as annotation, but marks
// its claims stale so uncertainty never suppresses an acquisition. A refresh
// stuck on a stalled file never holds the caller past its context or the stall
// latch: the waiter keeps the previous index as incomplete, and until the
// blocked read returns every later lookup does the same without waiting.
func (p *fileProvider) Lookup(ctx context.Context, queries []ownership.Query) ([][]ownership.Claim, ownership.SourceHealth) {
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return p.answer(p.currentSnapshot(), false, ownership.FailureTimeout, queries)
	}
	pend := p.startRefresh()
	if pend == nil {
		return p.answer(p.currentSnapshot(), false, ownership.FailureTimeout, queries)
	}
	select {
	case <-pend.done:
		return p.answer(pend.snap, pend.complete, pend.failure, queries)
	default:
	}
	select {
	case <-pend.done:
		return p.answer(pend.snap, pend.complete, pend.failure, queries)
	case <-ctx.Done():
		return p.answer(p.currentSnapshot(), false, ownership.FailureTimeout, queries)
	case <-pend.stalled:
		return p.answer(p.currentSnapshot(), false, ownership.FailureTimeout, queries)
	}
}

// startRefresh attaches to the in-flight refresh or starts its single worker,
// and returns nil once the provider is closed. The worker runs under the
// provider's context, not any waiter's, so an abandoned wait cannot cancel the
// attempt a later lookup is already sharing.
func (p *fileProvider) startRefresh() *pendingRefresh {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	if p.pending != nil {
		return p.pending
	}
	pend := &pendingRefresh{done: make(chan struct{}), stalled: make(chan struct{})}
	p.pending = pend
	runCtx, cancel := context.WithTimeout(p.owner, refreshWaitBound)
	latch := time.AfterFunc(refreshWaitBound+refreshStallGrace, func() { close(pend.stalled) })
	go func() {
		snap, complete, failure := p.refreshSnapshot(runCtx)
		cancel()
		latch.Stop()
		p.mu.Lock()
		pend.snap, pend.complete, pend.failure = snap, complete, failure
		p.pending = nil
		p.mu.Unlock()
		close(pend.done)
	}()
	return pend
}

func (p *fileProvider) answer(snap *snapshot, complete bool, failure string, queries []ownership.Query) ([][]ownership.Claim, ownership.SourceHealth) {
	return answerFrom(p.name, snap, complete, failure, queries)
}

// answerFrom is the one place a snapshot becomes claims and health, shared by
// every loader so file and command sources cannot disagree about what an
// incomplete read may still assert.
func answerFrom(name string, snap *snapshot, complete bool, failure string, queries []ownership.Query) ([][]ownership.Claim, ownership.SourceHealth) {
	if snap == nil {
		snap = &snapshot{index: ownership.BuildIndex(nil)}
	}

	// A failed read is not current positive evidence. Preserve it for display,
	// but never let it decide that requested work can be skipped.
	stale := !complete
	health := ownership.SourceHealth{
		Name:        name,
		Complete:    complete,
		Stale:       stale,
		EntryCount:  snap.entryCount,
		LastSuccess: snap.loadedAt,
		FailureCode: failure,
	}

	claims := make([][]ownership.Claim, len(queries))
	for i, query := range queries {
		claims[i] = snap.index.Claims(name, query)
		if stale {
			for j := range claims[i] {
				claims[i][j].Stale = true
			}
		}
	}
	return claims, health
}

func (p *fileProvider) currentSnapshot() *snapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.current
}

// refreshSnapshot returns the snapshot to answer from, whether this lookup
// counted as a successful read, and a bounded failure code. It never returns
// nil.
func (p *fileProvider) refreshSnapshot(ctx context.Context) (*snapshot, bool, string) {
	previous := p.currentSnapshot()
	keepObservation := false
	defer func() {
		if !keepObservation && p.collapse.Since != "" {
			p.collapse = CollapseObservation{}
			saveHoldingsBaseline(p.persistDir, p.name, p.baselineCount, p.collapse)
		}
	}()
	if err := ctx.Err(); err != nil {
		return previous, false, ownership.FailureTimeout
	}

	file, err := openSource(p.path)
	if err != nil {
		return previous, false, ownership.FailureUnreadable
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return previous, false, ownership.FailureUnreadable
	}
	before := p.revisionFor(file, info)
	if previous != nil && before.equal(previous.revision) {
		currentPath, err := p.pathRevision()
		if err != nil {
			return previous, false, ownership.FailureUnreadable
		}
		// A cache hit is fresh only when the current pathname exposes the same
		// complete identity. A transient metadata failure must not suppress work.
		if !currentPath.fileID.known || !before.fileID.equal(currentPath.fileID) {
			return previous, false, ownership.FailureUnreadable
		}
		return previous, true, ""
	}
	if before.size > p.maxBytes {
		// Refusing is the honest answer: a partial read would index a fraction of
		// the library and look like a successful, much smaller one.
		return previous, false, ownership.FailureTruncated
	}
	if err := ctx.Err(); err != nil {
		return previous, false, ownership.FailureTimeout
	}

	p.mu.Lock()
	p.reads++
	p.mu.Unlock()
	data, err := p.read(ctx, io.LimitReader(file, p.maxBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return previous, false, ownership.FailureTimeout
		}
		return previous, false, ownership.FailureUnreadable
	}

	// Re-stat this same descriptor, not the path. A writer changing the opened
	// file during the read yields bytes belonging to neither version.
	info, err = file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return previous, false, ownership.FailureUnreadable
	}
	after := p.revisionFor(file, info)
	if int64(len(data)) > p.maxBytes || after.size > p.maxBytes {
		return previous, false, ownership.FailureTruncated
	}
	if int64(len(data)) != after.size {
		return previous, false, ownership.FailureUnreadable
	}
	if !after.stableSince(before) {
		return previous, false, ownership.FailureUnreadable
	}

	if err := ctx.Err(); err != nil {
		return previous, false, ownership.FailureTimeout
	}

	records, failure := parseHoldings(p.format, p.path, data)
	if failure != "" {
		return previous, false, failure
	}
	index := ownership.BuildIndex(entriesFromRecords(records, p.artifact))

	// The in-memory previous index is the empty starter until the first
	// successful refresh, so after a restart only the persisted baseline can
	// still recognise a truncated export. It seeds the comparison, never the
	// claims: a collapsed read keeps answering from the starter index.
	collapseBase := previous
	if collapseBase == nil || collapseBase.entryCount < collapseFloor {
		p.mu.RLock()
		baselineCount, hasBaseline := p.baselineCount, p.hasBaseline
		p.mu.RUnlock()
		if hasBaseline && baselineCount >= collapseFloor {
			collapseBase = &snapshot{entryCount: baselineCount}
		}
	}

	// Parsing is deliberately finished before the last pathname check: a
	// replacement while parsing must not make the old, now-unlinked bytes a
	// fresh snapshot either.
	if failure := p.pathStillMatches(ctx, after, data); failure != "" {
		return previous, false, failure
	}
	if collapsed(collapseBase, len(records)) && !p.collapse.Accept(len(records), p.now()) {
		keepObservation = true
		saveHoldingsBaseline(p.persistDir, p.name, collapseBase.entryCount, p.collapse)
		return previous, false, ownership.FailureCountCollapse
	}
	p.collapse = CollapseObservation{}

	next := &snapshot{
		index:      index,
		revision:   after,
		loadedAt:   p.now(),
		entryCount: len(records),
	}
	saveHoldingsBaseline(p.persistDir, p.name, len(records), p.collapse)
	p.mu.Lock()
	p.current = next
	p.baselineCount, p.hasBaseline = len(records), true
	p.mu.Unlock()
	return next, true, ""
}

// parseHoldings decodes one export with the tolerant holdings rules shared by
// every loader. An empty format is detected from pathHint (empty for command
// output) and content, without the batch JSONL default: holdings can never be
// JSONL, so blank input is an empty library and undetectable content is a
// parse failure rather than a misleading jsonl error. A structural parse
// error is FailureParse; a library with no entries is a real, successfully
// read state — someone who has just started — and must stay distinguishable
// from a source papio could not read. Acquisition treats the same input as an
// error; holdings does not.
func parseHoldings(format bibparse.Format, pathHint string, data []byte) ([]bibparse.Record, string) {
	if strings.TrimSpace(string(format)) == "" {
		if isBlankExport(data) {
			return nil, ""
		}
		detected := bibparse.Detect(pathHint, stripLeadingBibTeXComments(data))
		if detected == bibparse.FormatJSONL {
			return nil, ownership.FailureParse
		}
		format = detected
	}
	records, err := bibparse.ParseRecords(format, data)
	if err != nil && !errors.Is(err, bibparse.ErrNoEntries) {
		return nil, ownership.FailureParse
	}
	return records, ""
}

// isBlankExport reports input with no content to classify. Only callers with
// no configured format reach for it: an explicitly formatted blank export
// already parses to zero records through its own parser.
func isBlankExport(data []byte) bool {
	return len(bytes.Trim(data, " \t\r\n\ufeff")) == 0
}

// stripLeadingBibTeXComments drops leading `%`-to-end-of-line comments so a
// BibTeX export with an encoding header still sniffs as BibTeX. Only leading
// lines are comments: a `%` later in the file belongs to the entries.
func stripLeadingBibTeXComments(data []byte) []byte {
	rest := bytes.TrimLeft(data, " \t\r\n\ufeff")
	for len(rest) > 0 && rest[0] == '%' {
		i := bytes.IndexByte(rest, '\n')
		if i < 0 {
			return nil
		}
		rest = bytes.TrimLeft(rest[i+1:], " \t\r\n\ufeff")
	}
	return rest
}

// holdingsBaselineVersion versions the per-source last-good count files in the
// data directory.
const holdingsBaselineVersion = 1

// holdingsBaseline persists one source's last good entry count across daemon
// restarts. Only the count is needed: it seeds the collapse comparison, never
// the claims, so a stale or foreign file cannot suppress an acquisition.
type holdingsBaseline struct {
	Version    int                 `json:"version"`
	Source     string              `json:"source"`
	EntryCount int                 `json:"entry_count"`
	Collapse   CollapseObservation `json:"collapse"`
}

func holdingsBaselinePath(dataDir, name string) string {
	sum := sha256.Sum256([]byte(name))
	return filepath.Join(dataDir, fmt.Sprintf("library-holdings-%x.json", sum))
}

func loadHoldingsBaseline(dataDir, name string) (int, bool, CollapseObservation) {
	if strings.TrimSpace(dataDir) == "" {
		return 0, false, CollapseObservation{}
	}
	data, err := os.ReadFile(holdingsBaselinePath(dataDir, name))
	if err != nil {
		return 0, false, CollapseObservation{}
	}
	var baseline holdingsBaseline
	if err := json.Unmarshal(data, &baseline); err != nil {
		return 0, false, CollapseObservation{}
	}
	if baseline.Version != holdingsBaselineVersion || baseline.Source != name || baseline.EntryCount < 0 {
		return 0, false, CollapseObservation{}
	}
	return baseline.EntryCount, true, baseline.Collapse
}

func saveHoldingsBaseline(dataDir, name string, count int, observation CollapseObservation) {
	if strings.TrimSpace(dataDir) == "" || count < 0 {
		return
	}
	data, err := json.Marshal(holdingsBaseline{Version: holdingsBaselineVersion, Source: name, EntryCount: count, Collapse: observation})
	if err != nil {
		return
	}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return
	}
	if err := os.Chmod(dataDir, 0o700); err != nil {
		return
	}
	tmp, err := os.CreateTemp(dataDir, ".library-holdings-*")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return
	}
	// Flush before rename and sync the directory after, so power loss cannot
	// leave an empty or missing baseline that disarms the collapse guard.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return
	}
	if err := tmp.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, holdingsBaselinePath(dataDir, name)); err != nil {
		return
	}
	_ = config.SyncDir(dataDir)
}

// entriesFromRecords indexes each record's DOI, arXiv, PMID, and PMCID identifiers
// with the artifact state the source declared. Titles are never indexed.
func entriesFromRecords(records []bibparse.Record, artifact string) []ownership.Entry {
	entries := make([]ownership.Entry, 0, len(records))
	for _, record := range records {
		identifiers := make([]ownership.Identifier, 0, 4)
		for kind, value := range map[string]string{
			ownership.KindDOI:   record.DOI,
			ownership.KindArXiv: record.ArXiv,
			ownership.KindPMID:  record.PMID,
			ownership.KindPMCID: record.PMCID,
		} {
			if strings.TrimSpace(value) != "" {
				identifiers = append(identifiers, ownership.Identifier{Kind: kind, Value: value})
			}
		}
		if len(identifiers) == 0 {
			// Counted as a source record, not an error: a real library holds
			// books, reports, and hand-typed notes with no matchable identifier.
			continue
		}
		entries = append(entries, ownership.Entry{
			Identifiers: identifiers,
			Artifact:    artifact,
			// A bibliographic export says nothing about which manifestation its
			// full text is, which is exactly why such a source can never satisfy
			// an explicit --desired-version published request (ownership.Decide).
			ArtifactVersion: ownership.VersionUnknown,
			EntityKind:      ownership.EntityUnknown,
		})
	}
	return entries
}

// collapsed reports a catastrophic drop against the last good source record
// count: not an ordinary edit, but the shape of a truncated write.
func collapsed(previous *snapshot, count int) bool {
	if previous == nil || previous.entryCount < collapseFloor {
		return false
	}
	return count*10 < previous.entryCount
}

func (p *fileProvider) revisionFor(file *os.File, info os.FileInfo) revision {
	id := fileID{}
	if p.identity != nil {
		id = p.identity(file, info)
	}
	return revision{
		size:    info.Size(),
		modTime: info.ModTime(),
		fileID:  id,
	}
}

func (p *fileProvider) pathRevision() (revision, error) {
	file, err := openSource(p.path)
	if err != nil {
		return revision{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return revision{}, err
	}
	if !info.Mode().IsRegular() {
		return revision{}, fmt.Errorf("source is not a regular file")
	}
	return p.revisionFor(file, info), nil
}

// pathStillMatches proves that the pathname describes the bytes read from the
// original descriptor. Files with no usable identity/change metadata require a
// bounded byte comparison rather than treating two unknown identities as equal.
func (p *fileProvider) pathStillMatches(ctx context.Context, expected revision, data []byte) string {
	if err := ctx.Err(); err != nil {
		return ownership.FailureTimeout
	}
	file, err := openSource(p.path)
	if err != nil {
		return ownership.FailureUnreadable
	}
	defer file.Close()

	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return ownership.FailureUnreadable
	}
	current := p.revisionFor(file, info)
	if current.size > p.maxBytes {
		return ownership.FailureTruncated
	}
	if expected.fileID.known && current.fileID.known {
		if expected.fileID.equal(current.fileID) {
			return ""
		}
		return ownership.FailureUnreadable
	}
	if current.size != int64(len(data)) {
		return ownership.FailureUnreadable
	}

	matches, err := fileBytesMatch(ctx, file, data)
	if err != nil {
		if ctx.Err() != nil {
			return ownership.FailureTimeout
		}
		return ownership.FailureUnreadable
	}
	if !matches {
		return ownership.FailureUnreadable
	}
	return ""
}

// fileBytesMatch streams one already bounded file against expected without
// materializing a second copy. It also checks for a concurrent growth after the
// stat that admitted the comparison.
func fileBytesMatch(ctx context.Context, file *os.File, expected []byte) (bool, error) {
	bufferSize := len(expected)
	if bufferSize > 32<<10 {
		bufferSize = 32 << 10
	}
	buf := make([]byte, bufferSize)
	for offset := 0; offset < len(expected); {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		remaining := len(expected) - offset
		chunk := buf
		if remaining < len(chunk) {
			chunk = chunk[:remaining]
		}
		n, err := file.Read(chunk)
		if n > 0 {
			for i := range n {
				if chunk[i] != expected[offset+i] {
					return false, nil
				}
			}
			offset += n
		}
		if err == io.EOF {
			return offset == len(expected), nil
		}
		if err != nil {
			return false, err
		}
	}

	if err := ctx.Err(); err != nil {
		return false, err
	}
	var extra [1]byte
	n, err := file.Read(extra[:])
	if n > 0 {
		return false, nil
	}
	if err == io.EOF {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, io.ErrNoProgress
}

func readBounded(ctx context.Context, reader io.Reader) ([]byte, error) {
	buf := make([]byte, 32<<10)
	var data []byte
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n, err := reader.Read(buf)
		if n > 0 {
			data = append(data, buf[:n]...)
		}
		if err == io.EOF {
			return data, nil
		}
		if err != nil {
			return nil, err
		}
	}
}
