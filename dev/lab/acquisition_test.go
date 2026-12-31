// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

//go:build darwin

package lab

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"papio/internal/app"
	"papio/internal/artifact"
	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/pdf"
	"papio/internal/routes"
	"papio/internal/store"
	"papio/internal/store/storetest"
	"papio/internal/work"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func writeJSON(t *testing.T, path string, v any) {
	b, err := json.Marshal(v)
	must(t, err)
	must(t, os.MkdirAll(filepath.Dir(path), 0700))
	must(t, os.WriteFile(path, b, 0600))
}

// Unpacked Chromium IDs use the first 128 bits of the canonical path digest.
func bundle(t *testing.T, root string) (string, string) {
	// Resolve the script's /tmp alias, but never follow a build directory
	// or manifest link out to a developer's unpacked extension.
	tmp, err := filepath.EvalSymlinks("/tmp")
	must(t, err)
	path, err := filepath.EvalSymlinks(root + "/extension")
	must(t, err)
	if ok, _ := filepath.Match(tmp+"/papio-lab.????????/extension", path); !ok {
		t.Fatalf("not a private lab build: %s", path)
	}
	info, err := os.Lstat(path + "/manifest.json")
	must(t, err)
	if !info.Mode().IsRegular() {
		t.Fatal("expected a private manifest file")
	}
	digest := sha256.Sum256([]byte(path))
	id := []byte(fmt.Sprintf("%x", digest[:16]))
	for i, c := range id {
		id[i] = 'a' + byte(strings.IndexByte("0123456789abcdef", c))
	}
	var manifest map[string]any
	b, err := os.ReadFile(path + "/manifest.json")
	must(t, err)
	must(t, json.Unmarshal(b, &manifest))
	manifest["host_permissions"] = []string{"https://resolver.test/*", "https://publisher.test/*", "https://idp.test/*", "https://*.proxy.test/*"}
	manifest["optional_host_permissions"] = []string{"https://ungranted.test/*"}
	writeJSON(t, path+"/manifest.json", manifest)
	return path, string(id)
}

// watch reports the worker's own queue state, which the daemon never sees.
// The database says only that a paper was queued, not why it waits. It must
// not use a timer: that would keep the worker awake. away replaces the
// browser's idle API, and does poll, so the test can bring the operator back.
func watch(t *testing.T, ext string, away bool) {
	t.Helper()
	var manifest map[string]any
	b, err := os.ReadFile(ext + "/manifest.json")
	must(t, err)
	must(t, json.Unmarshal(b, &manifest))
	manifest["background"] = map[string]any{"service_worker": "dist/lab.js", "type": "module"}
	writeJSON(t, ext+"/manifest.json", manifest)
	idle := ""
	if away {
		idle = `
let operator = "idle";
const listeners = [];
chrome.idle.queryState = async () => operator;
chrome.idle.onStateChanged.addListener = (listener) => listeners.push(listener);
const poll = setInterval(async () => {
  const now = await fetch("https://resolver.test/lab-operator").then(r => r.text()).catch(() => operator);
  if (now === operator) return;
  clearInterval(poll);
  operator = now;
  for (const listener of listeners) listener(now);
}, 2000);`
	}
	must(t, os.WriteFile(ext+"/dist/lab-watch.js", []byte(idle+`
let last = "";
chrome.storage.session.onChanged.addListener(async ({ papio_state_v1: change }) => {
  if (!change?.newValue) return;
  const { activeJobs = [], authEvidenceByOrigin = {}, signInWallsByOrigin = {} } = change.newValue;
  const body = JSON.stringify({
    evidence: Object.keys(authEvidenceByOrigin).length, wall: Object.keys(signInWallsByOrigin).length,
    presence: await chrome.idle.queryState(60),
    jobs: activeJobs.map(j => [j.job_id, j.status, j.engagement_required ? "engage" : "", j.tab_id >= 0 ? "tab" : ""]),
  });
  if (body === last) return;
  last = body;
  fetch("https://resolver.test/lab-state", { method: "POST", body }).catch(() => {});
});
`), 0600))
	must(t, os.WriteFile(ext+"/dist/lab.js", []byte("import \"./lab-watch.js\";\nimport \"./background.js\";\n"), 0600))
}

// Neither papio process needs IP access, even to local services.
const policy = `(version 1)(allow default)(deny network-outbound)(allow network-outbound (remote unix-socket))`

func launch(t *testing.T, cancel context.CancelCauseFunc, home, bin string, args ...string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = home
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "PAPIO_CONFIG_DIR=" + home, "TMPDIR=" + home, "GOMAXPROCS=2"}
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	must(t, cmd.Start())
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		cancel(fmt.Errorf("%s stopped: %v", bin, err))
		done <- err
	}()
	t.Cleanup(func() {
		// Reap descendants even if the group leader already exited.
		defer syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if cmd.Process.Signal(syscall.SIGTERM) != nil {
			t.Errorf("%s stopped: %v", bin, <-done)
			return
		}
		select {
		case <-done:
		case <-time.After(12 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-done
			t.Errorf("%s failed to stop", bin)
		}
	})
}

// A stalled handoff can be waiting for another job's durable effect permit.
func reportPermits(t *testing.T, db *store.Store) {
	rows, err := db.DB().QueryContext(t.Context(), `SELECT status,effect_kind,count(*),
		coalesce(group_concat(CASE WHEN status != 'settled' THEN job_id END),'')
		FROM effect_permits GROUP BY status,effect_kind`)
	must(t, err)
	defer rows.Close()
	for rows.Next() {
		var status, kind, owners string
		var count int
		must(t, rows.Scan(&status, &kind, &count, &owners))
		t.Logf("effect_permits status=%s kind=%s count=%d outstanding=%s", status, kind, count, owners)
	}
	must(t, rows.Err())
}

// A stray LAB_ROOT in the environment must never opt a normal go test into
// rewriting a manifest or launching a browser.
var labRoot = flag.String("lab-root", "", "private build directory from scripts/lab.sh")

func setup(t *testing.T) (run context.Context, root, ext, id string) {
	root = *labRoot
	if root == "" {
		t.Skip("run scripts/lab.sh")
	}
	run, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	t.Cleanup(stop)
	ext, id = bundle(t, root)
	return run, root, ext, id
}

// A lab owns one daemon and one browser, both private to this test.
type lab struct {
	ctx     context.Context
	db      *store.Store
	jobs    *job.Store
	files   *artifact.Store
	pending map[string]*fixture
	mu      sync.Mutex // the server reads pending while a test submits
	began   time.Time
	present atomic.Bool // the synthetic operator, for watch(away)
	sawIdle atomic.Bool // worker observed both idle and an outstanding sign-in wall

	// worker is the last report from watch, by job. The server writes it under mu.
	worker map[string][4]string
}

// state logs one report from watch.
func (l *lab) state(t *testing.T, r *http.Request) error {
	var s struct {
		Evidence, Wall int
		Presence       string
		Jobs           [][4]string
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&s); err != nil {
		return err
	}
	if s.Presence == "idle" && s.Wall > 0 {
		l.sawIdle.Store(true)
	}
	var b strings.Builder
	l.mu.Lock()
	defer l.mu.Unlock()
	l.worker = make(map[string][4]string, len(s.Jobs))
	for _, j := range s.Jobs {
		l.worker[j[0]] = j
		if f := l.pending[j[0]]; f != nil {
			fmt.Fprintf(&b, " %s=%s", strings.TrimPrefix(f.doi, doiPrefix), strings.TrimRight(strings.Join(j[1:], ","), ","))
		}
	}
	t.Logf("%6.1fs worker evidence=%d wall=%d operator=%s%s", time.Since(l.began).Seconds(), s.Evidence, s.Wall, s.Presence, b.String())
	return nil
}

// labConfig is what one lab adds to the shared daemon setup.
type labConfig struct {
	root         string          // keys before the first table
	browser      string          // [browser] keys, then whole tables
	policy       string          // the daemon's sandbox; empty means the shared one
	accountReady <-chan struct{} // when the library finishes loading its account menu
}

// start queues every paper before the browser connects. Order is offer order.
func start(t *testing.T, run context.Context, root, ext, id, name, extra string, queue []*fixture) *lab {
	t.Helper()
	return startWith(t, run, root, ext, id, name, labConfig{browser: extra}, queue)
}

func startWith(t *testing.T, run context.Context, root, ext, id, name string, lc labConfig, queue []*fixture) *lab {
	t.Helper()
	if lc.policy == "" {
		lc.policy = policy
	}
	ctx, cancel := context.WithCancelCause(run)
	t.Cleanup(func() { cancel(nil) })
	must(t, context.Cause(ctx))
	home, err := os.MkdirTemp(root, name+"-")
	must(t, err)
	t.Cleanup(func() { must(t, os.RemoveAll(home)) })
	profile := home + "/profile"
	downloads := home + "/Downloads"
	must(t, os.MkdirAll(downloads+"/papio", 0700))
	writeJSON(t, profile+"/Default/Preferences", map[string]any{"download": map[string]any{"default_directory": downloads, "prompt_for_download": false}})
	const host = "com.orgmentem.papio"
	wrapper := fmt.Sprintf("#!/bin/sh\nexec /usr/bin/sandbox-exec -p '%s' '%s/papio-native-host' \"$@\"\n", policy, root)
	must(t, os.WriteFile(home+"/host", []byte(wrapper), 0700))
	writeJSON(t, profile+"/NativeMessagingHosts/"+host+".json", map[string]any{"name": host, "type": "stdio", "description": "lab", "path": home + "/host", "allowed_origins": []string{"chrome-extension://" + id + "/"}})
	data := home + "/data"
	must(t, os.Mkdir(data, 0700))
	must(t, storetest.Seed(data))
	cfg := fmt.Sprintf("%saccess_mode = 'delegated'\ndata_dir = '%s'\n[notify]\nenabled = false\n[browser]\nextension_id = '%s'\nopenurl_base_url = '%s'\ndownload_adoption_root = '%s/papio'\n%s", lc.root, data, id, resolver, downloads, lc.browser)
	must(t, os.WriteFile(home+"/config.toml", []byte(cfg), 0600))
	db, err := store.Open(ctx, data)
	must(t, err)
	t.Cleanup(func() { must(t, db.Close()) })
	files, err := artifact.New(data)
	must(t, err)
	jobs := &job.Store{S: db}
	papers := collection{}
	l := &lab{ctx: ctx, db: db, jobs: jobs, files: files, pending: map[string]*fixture{}, began: time.Now()}
	for _, f := range queue {
		if len(f.pdf) < pdf.MinimumPayloadBytes {
			t.Fatalf("short fixture: %d bytes", len(f.pdf))
		}
		papers[f.doi] = f
		if !f.late {
			l.submit(t, f)
		}
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "resolver.test" && r.URL.Path == "/lab-state" {
			if err := l.state(t, r); err != nil {
				t.Error(err)
			}
			return
		}
		if r.Host == "resolver.test" && r.URL.Path == "/lab-operator" {
			state := "idle"
			if l.present.Load() {
				state = "active"
			}
			io.WriteString(w, state)
			return
		}
		// Only the extension's normal resolver probe can read the result
		// when the library reloads its cookie-backed account menu.
		if lc.accountReady != nil && r.Host == "resolver.test" {
			switch r.RequestURI {
			case "/":
				select {
				case <-lc.accountReady:
				default:
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					io.WriteString(w, `<!doctype html><title>Library</title><script>fetch("/account").then(() => location.reload())</script>`)
					return
				}
			case "/account":
				select {
				case <-lc.accountReady:
				case <-r.Context().Done():
				case <-t.Context().Done():
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		if err := papers.serve(w, r); err != nil {
			t.Error(err)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		server.Close()
		for _, f := range papers {
			f.check(t)
		}
	})
	pin := sha256.Sum256(server.Certificate().RawSubjectPublicKeyInfo)
	launch(t, cancel, home, "/usr/bin/sandbox-exec", "-p", lc.policy, root+"/papio", "daemon")
	// The host must connect to this daemon, never race it to start one.
	for deadline := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		must(t, context.Cause(ctx))
		conn, err := net.DialTimeout("unix", data+"/papio.sock", time.Second)
		if err == nil {
			must(t, conn.Close())
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lab daemon not ready: %v", err)
		}
	}
	// Chrome cannot nest its own sandbox inside sandbox-exec on macOS.
	// Reject non-fixture requests locally, including CONNECT and literal IPs.
	var tunnels sync.WaitGroup
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect || !fixtureHosts[r.Host] {
			t.Logf("blocked %s %s", r.Method, r.Host)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		up, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Error(err)
			return
		}
		defer up.Close()
		// Server.Close stops tracking a connection at Hijack.
		tunnels.Add(1)
		defer tunnels.Done()
		client, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		closeTunnel := func() { client.Close(); up.Close() }
		defer context.AfterFunc(t.Context(), closeTunnel)()
		t.Logf("fixture CONNECT %s", r.Host)
		fmt.Fprint(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
		copied := make(chan struct{})
		go func() { io.Copy(up, rw.Reader); up.Close(); close(copied) }()
		io.Copy(client, up)
		closeTunnel()
		<-copied
	}))
	t.Cleanup(func() {
		sink.Close()
		tunnels.Wait()
	})
	initial := "about:blank"
	if lc.accountReady != nil {
		initial = "https://resolver.test/"
	}
	launch(t, cancel, home, os.Getenv("LAB_CHROME"), "--headless=new", "--user-data-dir="+profile,
		"--load-extension="+ext, "--disable-extensions-except="+ext, "--no-first-run",
		"--no-default-browser-check", "--disable-background-networking", "--disable-component-update",
		"--disable-sync", "--disable-quic", "--proxy-server="+sink.URL,
		"--proxy-bypass-list=<-loopback>", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
		"--use-mock-keychain", "--password-store=basic",
		// Keep headless renderers runnable when the Mac display sleeps.
		"--disable-renderer-backgrounding", "--disable-background-timer-throttling",
		"--disable-backgrounding-occluded-windows", "--disable-gpu",
		"--ignore-certificate-errors-spki-list="+base64.StdEncoding.EncodeToString(pin[:]), initial)
	return l
}

// submit starts at the real handoff boundary. Never queue online discovery:
// only a fixture with a loopback listing may stay queued.
func (l *lab) submit(t *testing.T, f *fixture) string {
	t.Helper()
	_, label, _ := strings.Cut(f.doi, "lab.")
	target := work.Work{DOI: f.doi, Title: title, Authors: f.authors, Year: f.year}
	jid, err := l.jobs.CreateRequest(l.ctx, "wr_"+label, target, "", "", job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
	must(t, err)
	if f.handoff != listedHandoff {
		l.park(t, jid, f)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending[jid] = f
	return jid
}

// park opens the fixture's first browser route, as an exhausted pass does.
func (l *lab) park(t *testing.T, jid string, f *fixture) {
	t.Helper()
	if f.handoff == libraryHandoff {
		must(t, l.parkLibrary(jid, f.auth))
		return
	}
	states := []string{job.StateQueued, job.StateResolving, job.StateFetching}
	for i, s := range states[1:] {
		must(t, l.jobs.Transition(l.ctx, jid, states[i], s, map[string]any{"reason": "institutional_handoff"}))
	}
	if f.handoff == openHandoff {
		must(t, l.jobs.ParkOpenAccessHandoff(l.ctx, jid, job.StateFetching, app.OABrowserHandoffActionDetail(f.landing()),
			map[string]any{"reason": "open_access_browser_handoff"}))
		return
	}
	must(t, l.jobs.Transition(l.ctx, jid, job.StateFetching, job.StateAwaitingHuman, map[string]any{"reason": "institutional_handoff"}))
	recorded, err := l.jobs.RecordPublisherFirstOffer(l.ctx, jid, routes.GenericPublisherFirstAdapter, job.RouteMemoryKey{})
	must(t, err)
	if !recorded {
		t.Fatal("the publisher-first offer was already spent")
	}
	_, err = l.jobs.OpenHumanAction(l.ctx, jid, "openurl_handoff", job.PublisherFirstHandoffDetail, job.Access(true, "paywall"))
	must(t, err)
}

// Late library papers share the database with the running daemon. TransitionTx
// starts with an UPDATE, reserving the writer before any action reads. Keep
// that reservation until the daemon can see both the parked job and its action.
func (l *lab) parkLibrary(jid string, auth bool) error {
	tx, err := l.db.DB().BeginTx(l.ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	now := store.Now()
	states := [...]string{job.StateQueued, job.StateResolving, job.StateFetching, job.StateAwaitingHuman}
	for i, to := range states[1:] {
		detail := fmt.Sprintf(`{"from":%q,"to":%q,"reason":"institutional_handoff"}`, states[i], to)
		if err := l.jobs.TransitionTx(l.ctx, tx, jid, states[i], to, detail, job.TransitionTxConfig{}, now); err != nil {
			return err
		}
	}
	if _, err := l.jobs.OpenHumanActionTx(l.ctx, tx, jid, "openurl_handoff", "handoff available", now, job.Access(auth, "")); err != nil {
		return err
	}
	return tx.Commit()
}

// verify checks a ready job against the exact bytes its fixture served.
func (l *lab) verify(t *testing.T, row *job.Row, f *fixture) string {
	t.Helper()
	want := fmt.Sprintf("%x", sha256.Sum256(f.pdf))
	if row.ArtifactSHA256 != want {
		t.Fatalf("wrong artifact %s", row.ArtifactSHA256)
	}
	a, err := l.jobs.GetArtifact(l.ctx, want)
	must(t, err)
	if a == nil {
		t.Fatalf("%s missing artifact %s", f.doi, want)
	}
	must(t, l.files.Verify(want))
	if a.IdentityResult != "pass" {
		t.Fatalf("identity %s", a.IdentityResult)
	}
	return want
}

// settled waits for final receipts. Ready can precede them.
func (l *lab) settled(t *testing.T, jobs int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		var total, live, covered int
		must(t, l.db.DB().QueryRowContext(l.ctx, `SELECT count(*), count(*) FILTER (WHERE status != 'settled'),
			count(DISTINCT job_id) FROM effect_permits`).Scan(&total, &live, &covered))
		if live == 0 {
			if covered < jobs {
				t.Fatalf("effect permits cover %d of %d jobs", covered, jobs)
			}
			t.Logf("effect_permits settled=%d outstanding=0", total)
			break
		}
		if time.Now().After(deadline) {
			reportPermits(t, l.db)
			t.Fatalf("%d live effect permits after the runnable jobs finished", live)
		}
	}
}

func TestAcquisition(t *testing.T) {
	run, root, ext, id := setup(t)
	scenarios := []string{"direct", "redirect", "viewer"}
	runs := scenarios
	count := 1
	if value := os.Getenv("LAB_BATCH"); value != "" {
		var err error
		count, err = strconv.Atoi(value)
		if err != nil || count < 1 || count > 30 {
			t.Fatal("LAB_BATCH must be 1 to 30")
		}
		runs = []string{"batch"}
	}
	for _, name := range runs {
		t.Run(name, func(t *testing.T) {
			var queue []*fixture
			for i := range count {
				scenario := name
				if name == "batch" {
					scenario = scenarios[i%len(scenarios)]
				}
				queue = append(queue, newFixture(scenario, i))
			}
			l := start(t, run, root, ext, id, name, "", queue)
			nextReport := time.Now().Add(25 * time.Second)
			for deadline := time.Now().Add(75*time.Second + time.Duration(count)*15*time.Second); len(l.pending) > 0; time.Sleep(500 * time.Millisecond) {
				must(t, context.Cause(l.ctx))
				if time.Now().After(nextReport) {
					reportPermits(t, l.db)
					nextReport = time.Now().Add(time.Minute)
				}
				for jid, f := range l.pending {
					row, err := l.jobs.Get(l.ctx, jid)
					must(t, err)
					if row.State == job.StateReady {
						want := l.verify(t, row, f)
						delete(l.pending, jid)
						nextReport = time.Now().Add(25 * time.Second)
						t.Logf("%s ready sha256=%s remaining=%d", f.doi, want, len(l.pending))
						continue
					}
					if time.Now().After(deadline) || row.TerminalReason != "" || row.State == job.StateNeedsReview {
						events, err := l.jobs.Events(l.ctx, jid)
						must(t, err)
						t.Errorf("%s state=%s events=%v", f.doi, row.State, events)
						delete(l.pending, jid)
					}
				}
			}
			// Ready can precede the final receipt. Observe settlement without
			// changing the lease or inferring a producer from the PDF.
			if !t.Failed() {
				l.settled(t, count)
				must(t, os.WriteFile(root+"/completed", nil, 0600))
			}
		})
	}
}
