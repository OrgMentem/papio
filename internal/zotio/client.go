// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package zotio owns papio's narrow, credential-free subprocess boundary to
// Zotio. Zotio remains authoritative for Zotero reads, writes, deduplication,
// and attachment upload semantics.
package zotio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"papio/internal/config"
	"papio/internal/hook"
)

const (
	MinimumVersion = "0.10.0"
	// MinimumChangeSyncVersion is the first zotio whose sync from Zotero 7
	// to 9 lists the changes Zotero has not uploaded yet. An older one can
	// miss a new item or its new PDF, so a library-change run needs it.
	MinimumChangeSyncVersion = "0.36.0"
	maxStdoutBytes           = 8 << 20
	maxStderrBytes           = 64 << 10
)

var (
	versionRE = regexp.MustCompile(`^zotio ([0-9]+\.[0-9]+\.[0-9]+)(?:[-+][^ ]+)?$`)
	keyRE     = regexp.MustCompile(`^[A-Z0-9]{8}$`)
)

// decodeRows reads a zotio list result that may arrive either as a bare JSON
// array or inside zotio's {"meta":…,"results":[…]} read envelope, and is the one
// place in papio that knows a list can wear two shapes.
//
// zotio is migrating every record read onto the envelope; the rollout is
// incremental, so which shape a given command answers is a property of the
// installed binary rather than of the command. Measured on this machine
// 2026-08-22: zotio 0.19.0-1-g17b8776 answers "items missing-pdf" with a bare
// array, while its own HEAD answers the envelope for the identical invocation.
// The rows are byte-identical in both; only the wrapper differs.
//
// So papio must not pin either shape. Pinning the array is what silently blinded
// every ownership lookup once already (see decodeFoundItems), and pinning the
// envelope would break papio for anyone still on a released zotio. A tolerant
// read costs one byte comparison and removes the whole class.
func decodeRows[T any](raw []byte) ([]T, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var rows []T
		if err := json.Unmarshal(trimmed, &rows); err != nil {
			return nil, err
		}
		return rows, nil
	}
	var envelope struct {
		Results []T `json:"results"`
	}
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil, err
	}
	if envelope.Results == nil {
		// An absent queue is not an empty queue: empty means every queried
		// parent already has a PDF.
		return nil, errors.New("Zotio response has no results array")
	}
	return envelope.Results, nil
}

// RequiredCapabilities is the exact public Zotio surface Phase 4 consumes.
// Preflight fails before acquisition or mutation when an installed Zotio is old
// or missing one of these commands.
var RequiredCapabilities = map[string]string{
	"items missing-pdf":       "read",
	"items get":               "read",
	"attachments add":         "write",
	"import scan":             "read",
	"import resolve":          "read",
	"import apply":            "write",
	"items add-to-collection": "write",
	"sync":                    "sync",
}

// attachmentWriteTargets are the routes papio has reasoned about for
// "attachments add": the Zotero Web API, and the desktop connector papio asks
// for with "--via connector" when the item already exists and a Web API upload
// would bill the bytes to Zotero's own storage plan rather than the operator's
// file store.
//
// zotio 0.20.0 reports "web_api" here even though both routes work, and that is
// deliberate on its side: the field names the DEFAULT route, and a route that
// depends on a flag would need a conditional vocabulary the registry does not
// have. So "connector" is accepted here for tolerance, not because any shipped
// zotio emits it. The value of listing it is that papio no longer refuses a
// whole installation over an additive change to a field it only reads.
var attachmentWriteTargets = []string{"web_api", "connector"}

// ExecFunc is injected by tests. Production uses an argv-only os/exec call;
// papio never constructs a shell command.
type ExecFunc func(context.Context, ...string) ([]byte, error)

// Client invokes one configured Zotio executable with bounded output and time.
type Client struct {
	Executable string
	Timeout    time.Duration
	Exec       ExecFunc
	// waitDelay overrides runWaitDelay; tests shorten it.
	waitDelay time.Duration
	// desktopPresence caches whether this zotio advertises
	// DesktopPresenceCapabilities (see desktop.go).
	desktopPresence atomic.Int32
}

// Capability is the subset of Zotio's machine registry needed for preflight.
type Capability struct {
	Path        string   `json:"path"`
	Operation   string   `json:"operation"`
	WriteTarget string   `json:"write_target,omitempty"`
	Requires    []string `json:"requires,omitempty"`
}

// PreflightResult records the executable and registry contract actually checked.
type PreflightResult struct {
	Executable   string       `json:"executable"`
	Version      string       `json:"version"`
	Capabilities []Capability `json:"capabilities"`
}

// MissingPDFItem is one row from Zotio's synced missing-PDF queue.
type MissingPDFItem struct {
	Key       string `json:"key"`
	Title     string `json:"title"`
	DOI       string `json:"doi,omitempty"`
	ItemType  string `json:"item_type,omitempty"`
	DateAdded string `json:"date_added,omitempty"`
}

// Item is the bibliographic subset used when a queue row has no identifier.
type Item struct {
	Key   string
	Title string
	DOI   string
	// ISBN travels so an institutional OpenURL for a monograph can be built as
	// a book rather than as an article with a bare title. No resolver consumes
	// it — see work.HasFetchableIdentifier.
	ISBN        string
	ItemType    string
	Authors     []string
	Year        int
	Collections []string
}

type itemEnvelope struct {
	Results struct {
		Key  string `json:"key"`
		Data struct {
			Key         string    `json:"key"`
			Title       string    `json:"title"`
			DOI         string    `json:"DOI"`
			ISBN        string    `json:"ISBN"`
			ItemType    string    `json:"itemType"`
			Date        string    `json:"date"`
			Creators    []creator `json:"creators"`
			Collections []string  `json:"collections"`
		} `json:"data"`
		Meta struct {
			ParsedDate string `json:"parsedDate"`
		} `json:"meta"`
	} `json:"results"`
}

type creator struct {
	Type      string `json:"creatorType"`
	FirstName string `json:"firstName"`
	LastName  string `json:"lastName"`
	Name      string `json:"name"`
}

// New creates a client from validated papio configuration.
func New(cfg config.Zotio) *Client {
	return &Client{
		Executable: cfg.Executable,
		Timeout:    time.Duration(cfg.TimeoutSeconds) * time.Second,
	}
}

// Preflight verifies the semantic version and typed capability registry.
func (c *Client) Preflight(ctx context.Context) (*PreflightResult, error) {
	versionOut, err := c.run(ctx, "version", "--agent")
	if err != nil {
		return nil, fmt.Errorf("zotio version preflight: %w", err)
	}
	version, err := parseVersion(string(versionOut), c.Executable)
	if err != nil {
		return nil, err
	}
	if compareVersion(version, MinimumVersion) < 0 {
		return nil, fmt.Errorf("zotio %s at %s is older than papio requires (>= %s) — update your zotio installation, then retry", version, c.Executable, MinimumVersion)
	}

	capabilityOut, err := c.run(ctx, "capabilities")
	if err != nil {
		return nil, fmt.Errorf("zotio capability preflight: %w", err)
	}
	// zotio 0.17.0 moved machine output into an envelope ({meta, results});
	// older builds emit a bare array. papio's floor spans both, so accept
	// either rather than failing preflight on a peer that upgraded.
	capabilities, err := decodeCapabilities(capabilityOut)
	if err != nil {
		return nil, fmt.Errorf("decoding zotio capabilities: %w", err)
	}
	seen := make(map[string]Capability, len(capabilities))
	for _, capability := range capabilities {
		seen[capability.Path] = capability
	}
	c.recordDesktopPresence(seen)
	for path, operation := range RequiredCapabilities {
		capability, ok := seen[path]
		if !ok {
			return nil, fmt.Errorf("zotio %s at %s is missing capability %q required by papio — update zotio at %s, then retry", version, c.Executable, path, c.Executable)
		}
		if capability.Operation != operation {
			return nil, fmt.Errorf("zotio %s at %s reports operation %q for capability %q, but papio requires %q — update zotio at %s, then retry", version, c.Executable, capability.Operation, path, operation, c.Executable)
		}
	}
	// "attachments add" has two write targets now: the Web API, and the desktop
	// connector that papio asks for with "--via connector" when the Zotero item
	// already exists. Pinning the single value "web_api" made papio refuse the
	// whole installation the moment zotio advertised the second route, so the
	// check names the routes papio understands instead. An unknown target still
	// fails: it means the bytes travel somewhere papio has not reasoned about.
	if capability := seen["attachments add"]; !slices.Contains(attachmentWriteTargets, capability.WriteTarget) {
		return nil, fmt.Errorf("zotio %s at %s reports write target %q for capability %q, but papio understands only %s — update papio, then retry", version, c.Executable, capability.WriteTarget, capability.Path, strings.Join(attachmentWriteTargets, " or "))
	}

	return &PreflightResult{
		Executable:   c.Executable,
		Version:      version,
		Capabilities: importCapabilities(seen),
	}, nil
}

// decodeCapabilities reads zotio's capability registry in either shape it has
// shipped: a bare array (through 0.16.x) or the {meta, results} envelope
// adopted in 0.17.0. papio's supported zotio range spans that change, so a
// preflight that understood only one shape would fail against a perfectly
// healthy peer — which is exactly what happened when zotio 0.17.0 landed.
func decodeCapabilities(raw []byte) ([]Capability, error) {
	var envelope struct {
		Results []Capability `json:"results"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && envelope.Results != nil {
		return envelope.Results, nil
	}
	var bare []Capability
	if err := json.Unmarshal(raw, &bare); err != nil {
		return nil, err
	}
	return bare, nil
}

// MissingPDF returns Zotio's synced missing-PDF queue, optionally filtered to an exact collection key.
// A limit of zero explicitly requests Zotio's complete queue.
func (c *Client) MissingPDF(ctx context.Context, collection string, limit int) ([]MissingPDFItem, error) {
	if collection != "" && !keyRE.MatchString(collection) {
		return nil, fmt.Errorf("invalid Zotero collection key %q", collection)
	}
	if limit < 0 || limit > 500 {
		return nil, fmt.Errorf("limit must be 0 or in 1..500")
	}
	args := []string{"--agent", "items", "missing-pdf", "--limit", strconv.Itoa(limit)}
	if collection != "" {
		args = append(args, "--collection", collection)
	}
	out, err := c.run(ctx, args...)
	if err != nil {
		return nil, fmt.Errorf("reading Zotio missing-PDF queue: %w", err)
	}
	items, err := decodeRows[MissingPDFItem](out)
	if err != nil {
		return nil, fmt.Errorf("decoding Zotio missing-PDF queue: %w", err)
	}
	for i := range items {
		items[i].Key = strings.TrimSpace(items[i].Key)
		items[i].Title = strings.TrimSpace(items[i].Title)
		items[i].DOI = strings.TrimSpace(items[i].DOI)
		if !keyRE.MatchString(items[i].Key) {
			return nil, fmt.Errorf("Zotio queue row %d has invalid item key %q", i, items[i].Key)
		}
	}
	return items, nil
}

// MissingPDFKeys reads missing-PDF state for exact parent keys. It avoids
// inferring ownership from an arbitrary page of a large library-wide queue.
func (c *Client) MissingPDFKeys(ctx context.Context, keys []string) ([]MissingPDFItem, error) {
	if len(keys) == 0 || len(keys) > 50 {
		return nil, fmt.Errorf("missing-PDF key lookup requires 1..50 item keys")
	}
	clean := make([]string, 0, len(keys))
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if !keyRE.MatchString(key) {
			return nil, fmt.Errorf("invalid Zotero item key %q", key)
		}
		clean = append(clean, key)
	}
	out, err := c.run(ctx, "--agent", "items", "missing-pdf", "--keys", strings.Join(clean, ","))
	if err != nil {
		return nil, fmt.Errorf("reading Zotio missing-PDF queue: %w", err)
	}
	items, err := decodeRows[MissingPDFItem](out)
	if err != nil {
		return nil, fmt.Errorf("decoding Zotio missing-PDF queue: %w", err)
	}
	for i := range items {
		items[i].Key = strings.TrimSpace(items[i].Key)
		if !keyRE.MatchString(items[i].Key) {
			return nil, fmt.Errorf("Zotio queue row %d has invalid item key %q", i, items[i].Key)
		}
	}
	return items, nil
}

// GetItem returns enough metadata to identify a queue row without a DOI.
func (c *Client) GetItem(ctx context.Context, key string) (*Item, error) {
	if !keyRE.MatchString(key) {
		return nil, fmt.Errorf("invalid Zotero item key %q", key)
	}
	out, err := c.run(ctx, "--agent", "items", "get", key)
	if err != nil {
		return nil, fmt.Errorf("reading Zotio item %s: %w", key, err)
	}
	var envelope itemEnvelope
	if err := json.Unmarshal(out, &envelope); err != nil {
		return nil, fmt.Errorf("decoding Zotio item %s: %w", key, err)
	}
	data := envelope.Results.Data
	item := &Item{
		Key:         strings.TrimSpace(data.Key),
		Title:       strings.TrimSpace(data.Title),
		DOI:         strings.TrimSpace(data.DOI),
		ISBN:        strings.TrimSpace(data.ISBN),
		ItemType:    strings.TrimSpace(data.ItemType),
		Collections: append([]string(nil), data.Collections...),
	}
	if item.Key == "" {
		item.Key = strings.TrimSpace(envelope.Results.Key)
	}
	if item.Key != key {
		return nil, fmt.Errorf("Zotio returned item key %q for %q", item.Key, key)
	}
	item.Authors = creatorNames(data.Creators)
	item.Year = firstYear(data.Date)
	if item.Year == 0 {
		item.Year = firstYear(envelope.Results.Meta.ParsedDate)
	}
	return item, nil
}

// Sync refreshes Zotio's local mirror before DOI-based import classification.
// The command emits NDJSON progress events; success requires one terminal
// summary with no errored resources.
func (c *Client) Sync(ctx context.Context) error {
	return c.sync(ctx)
}

// SyncItems refreshes only what the missing-PDF queue reads: items, and the
// collections a collection filter is checked against.
func (c *Client) SyncItems(ctx context.Context) error {
	return c.sync(ctx, "--resources", "items,collections")
}

// ErrChangeSyncUnsupported means the installed zotio is older than
// MinimumChangeSyncVersion.
var ErrChangeSyncUnsupported = errors.New("zotio is too old to see unsynced Zotero changes")

// CheckChangeSync returns ErrChangeSyncUnsupported for a zotio that cannot
// serve a library-change run. Other papio work keeps the MinimumVersion floor.
func (c *Client) CheckChangeSync(ctx context.Context) error {
	out, err := c.run(ctx, "version", "--agent")
	if err != nil {
		return fmt.Errorf("zotio version: %w", err)
	}
	version, err := parseVersion(string(out), c.Executable)
	if err != nil {
		return err
	}
	if compareVersion(version, MinimumChangeSyncVersion) < 0 {
		return ErrChangeSyncUnsupported
	}
	return nil
}

func (c *Client) sync(ctx context.Context, args ...string) error {
	out, err := c.run(ctx, append([]string{"--agent", "sync"}, args...)...)
	if err != nil {
		return fmt.Errorf("syncing Zotio library: %w", err)
	}
	var summary struct {
		Event   string `json:"event"`
		Errored int    `json:"errored"`
	}
	found := false
	for _, line := range bytes.Split(out, []byte{'\n'}) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		var event struct {
			Event   string `json:"event"`
			Errored int    `json:"errored"`
		}
		if err := json.Unmarshal(line, &event); err != nil {
			return fmt.Errorf("decoding Zotio sync event: %w", err)
		}
		if event.Event == "sync_summary" {
			summary = event
			found = true
		}
	}
	if !found {
		return errors.New("Zotio sync did not report a summary")
	}
	if summary.Errored != 0 {
		return fmt.Errorf("Zotio sync reported %d errored resources", summary.Errored)
	}
	return nil
}

// RunJSON invokes a Zotio machine command and requires one JSON document.
// Zotio deliberately exits non-zero for a valid mutation envelope whose
// result is incomplete. Preserve that envelope alongside the process error so
// callers can record the known outcome rather than leave an ambiguous retry
// reservation.
func (c *Client) RunJSON(ctx context.Context, args ...string) (json.RawMessage, error) {
	out, runErr := c.run(ctx, args...)
	var value any
	if err := json.Unmarshal(out, &value); err != nil {
		if runErr != nil {
			return nil, runErr
		}
		return nil, fmt.Errorf("decoding Zotio JSON output: %w", err)
	}
	return json.RawMessage(bytes.TrimSpace(out)), runErr
}

// runWaitDelay bounds how long run waits on zotio's output pipes after the
// command ends or the deadline kills it. A descendant that inherited stdout or
// stderr holds those pipes open past its parent; without a bound the deadline
// and parent cancellation never return.
const runWaitDelay = 5 * time.Second

// definiteFailure marks a failure that proves zotio never reached a point
// where it could have changed Zotero: it was not configured or could not
// start, or it ran to its own non-zero exit. Any other failure of a mutating
// run (a signal, an output cap, unreadable output) leaves the outcome unknown,
// and Apply must treat it as ambiguous instead of a refusal.
type definiteFailure struct{ err error }

func (e *definiteFailure) Error() string { return e.err.Error() }
func (e *definiteFailure) Unwrap() error { return e.err }

func isDefiniteFailure(err error) bool {
	var definite *definiteFailure
	return errors.As(err, &definite)
}

func (c *Client) run(ctx context.Context, args ...string) ([]byte, error) {
	if c.Exec != nil {
		return c.Exec(ctx, args...)
	}
	if strings.TrimSpace(c.Executable) == "" {
		return nil, &definiteFailure{errors.New("zotio executable is not configured")}
	}
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	path, err := exec.LookPath(c.Executable)
	if err != nil {
		return nil, &definiteFailure{fmt.Errorf("locating %q: %w", c.Executable, err)}
	}
	cmd := exec.CommandContext(ctx, path, args...)
	// papio's Zotio boundary is intentionally personal-library scoped. Group
	// IDs are library-local and cannot safely round-trip through a bare item
	// key; never let an ambient shell setting redirect reads or writes.
	cmd.Env = withoutEnv(os.Environ(), "ZOTERO_GROUP")
	var stdout, stderr boundedBuffer
	stdout.max = maxStdoutBytes
	stderr.max = maxStderrBytes
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = c.pipeWaitDelay()
	// The deadline and parent cancellation kill the whole process tree, and
	// the tree is reaped once zotio is waited for, so a launcher's descendant
	// cannot keep the pipes open or outlive the command.
	err = hook.RunConfinedAndReap(cmd)
	// context.Canceled (parent/daemon shutdown) and context.DeadlineExceeded
	// (real timeout) both surface through ctx.Err(); they must not collapse into
	// one retryable "timed out" outcome. Preserve stdout on either path so
	// RunJSON can still recover a mutation envelope the CLI already wrote before
	// being killed, avoiding an ambiguous in-flight reservation.
	if cause := ctx.Err(); cause != nil {
		if errors.Is(cause, context.Canceled) {
			return stdout.Bytes(), fmt.Errorf("zotio command canceled: %w", cause)
		}
		return stdout.Bytes(), fmt.Errorf("zotio command timed out after %s: %w", timeout, cause)
	}
	if stdout.overflow {
		return nil, fmt.Errorf("zotio stdout exceeds %d bytes", maxStdoutBytes)
	}
	// A descendant held stderr past zotio's own successful exit. zotio's
	// result is stdout, which its own exit already closed; the stalled
	// descendant was reaped above.
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	// Stderr is only diagnostics, and boundedBuffer already keeps its first
	// maxStderrBytes: a chatty command must not discard the stdout result of a
	// mutation that succeeded.
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		failure := fmt.Errorf("zotio %s: %s", commandName(args), detail)
		var exit *exec.ExitError
		if cmd.Process == nil || (errors.As(err, &exit) && exit.ExitCode() >= 0) {
			failure = &definiteFailure{failure}
		}
		return stdout.Bytes(), failure
	}
	return stdout.Bytes(), nil
}

// pipeWaitDelay is how long run waits on output pipes after zotio ends.
func (c *Client) pipeWaitDelay() time.Duration {
	if c.waitDelay > 0 {
		return c.waitDelay
	}
	return runWaitDelay
}

// withoutEnv drops every entry whose name is name in any letter case. Windows
// environment names are case-insensitive, so an ambient zotero_group=… still
// reaches a child that reads ZOTERO_GROUP; on POSIX a differently cased name is
// another variable the child does not read, so dropping it loses nothing.
func withoutEnv(environ []string, name string) []string {
	filtered := make([]string, 0, len(environ))
	for _, entry := range environ {
		if len(entry) > len(name) && entry[len(name)] == '=' && strings.EqualFold(entry[:len(name)], name) {
			continue
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

type boundedBuffer struct {
	bytes.Buffer
	max      int
	overflow bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	original := len(p)
	remaining := b.max - b.Len()
	if remaining <= 0 {
		b.overflow = true
		return original, nil
	}
	if len(p) > remaining {
		b.overflow = true
		p = p[:remaining]
	}
	_, _ = b.Buffer.Write(p)
	return original, nil
}

func parseVersion(out, executable string) (string, error) {
	match := versionRE.FindStringSubmatch(strings.TrimSpace(out))
	if match == nil {
		return "", fmt.Errorf("unexpected zotio version output %q from configured executable %q; it may not be zotio — configure zotio at %s, then retry", strings.TrimSpace(out), executable, executable)
	}
	return match[1], nil
}

func compareVersion(left, right string) int {
	parse := func(value string) [3]int {
		var parts [3]int
		for i, raw := range strings.SplitN(value, ".", 3) {
			parts[i], _ = strconv.Atoi(raw)
		}
		return parts
	}
	a, b := parse(left), parse(right)
	for i := range a {
		if a[i] < b[i] {
			return -1
		}
		if a[i] > b[i] {
			return 1
		}
	}
	return 0
}

func importCapabilities(seen map[string]Capability) []Capability {
	paths := []string{"items missing-pdf", "items get", "attachments add", "items add-to-collection", "import scan", "import resolve", "import apply", "sync"}
	out := make([]Capability, 0, len(paths))
	for _, path := range paths {
		out = append(out, seen[path])
	}
	if capability, ok := seen["import reconcile"]; ok && capability.Operation == "read" {
		out = append(out, capability)
	}
	return out
}

func creatorNames(creators []creator) []string {
	collect := func(authorsOnly bool) []string {
		out := make([]string, 0, len(creators))
		for _, creator := range creators {
			if authorsOnly && creator.Type != "author" {
				continue
			}
			name := strings.TrimSpace(creator.Name)
			if name == "" {
				name = strings.TrimSpace(strings.TrimSpace(creator.FirstName) + " " + strings.TrimSpace(creator.LastName))
			}
			if name != "" {
				out = append(out, name)
			}
		}
		return out
	}
	if authors := collect(true); len(authors) != 0 {
		return authors
	}
	return collect(false)
}

func firstYear(value string) int {
	for i := 0; i+4 <= len(value); i++ {
		year, err := strconv.Atoi(value[i : i+4])
		if err == nil && year >= 1000 && year <= 2100 {
			return year
		}
	}
	return 0
}

func commandName(args []string) string {
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			return arg
		}
	}
	return "command"
}
