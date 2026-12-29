// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package lab

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"papio/internal/config"
	"papio/internal/job"
	"papio/internal/pdf"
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
	path, err := filepath.EvalSymlinks(root + "/extension")
	must(t, err)
	digest := sha256.Sum256([]byte(path))
	id := []byte(fmt.Sprintf("%x", digest[:16]))
	for i, c := range id {
		id[i] = 'a' + byte(strings.IndexByte("0123456789abcdef", c))
	}
	var manifest map[string]any
	b, err := os.ReadFile(path + "/manifest.json")
	must(t, err)
	must(t, json.Unmarshal(b, &manifest))
	manifest["host_permissions"] = []string{"https://resolver.test/*", "https://publisher.test/*"}
	delete(manifest, "optional_host_permissions")
	writeJSON(t, path+"/manifest.json", manifest)
	return path, string(id)
}

const policy = `(version 1)(allow default)(deny network-outbound)(allow network-outbound (remote ip "localhost:*") (remote unix-socket))`

func launch(t *testing.T, home, bin string, args ...string) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "PAPIO_CONFIG_DIR=" + home, "TMPDIR=" + home, "GOMAXPROCS=2"}
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	must(t, cmd.Start())
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	t.Cleanup(func() {
		if cmd.Process.Signal(syscall.SIGTERM) != nil {
			t.Errorf("%s stopped: %v", bin, <-done)
			return
		}
		select {
		case <-done:
		case <-time.After(12 * time.Second):
			cmd.Process.Kill()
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

func TestAcquisition(t *testing.T) {
	root := os.Getenv("LAB_ROOT")
	if root == "" {
		t.Skip("run scripts/lab.sh")
	}
	ext, id := bundle(t, root)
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
			home := root + "/" + name
			must(t, os.Mkdir(home, 0700))
			profile := home + "/profile"
			downloads := home + "/Downloads"
			must(t, os.MkdirAll(downloads+"/papio", 0700))
			writeJSON(t, profile+"/Default/Preferences", map[string]any{"download": map[string]any{"default_directory": downloads, "prompt_for_download": false}})
			const host = "com.orgmentem.papio"
			wrapper := fmt.Sprintf("#!/bin/sh\nexec /usr/bin/sandbox-exec -p '%s' '%s/papio-native-host' \"$@\"\n", policy, root)
			must(t, os.WriteFile(home+"/host", []byte(wrapper), 0700))
			writeJSON(t, profile+"/NativeMessagingHosts/"+host+".json", map[string]any{"name": host, "type": "stdio", "description": "lab", "path": home + "/host", "allowed_origins": []string{"chrome-extension://" + id + "/"}})
			data := storetest.DataDir(t)
			cfg := fmt.Sprintf("access_mode = 'delegated'\ndata_dir = '%s'\n[browser]\nextension_id = '%s'\nopenurl_base_url = '%s'\ndownload_adoption_root = '%s/papio'\n", data, id, resolver, downloads)
			must(t, os.WriteFile(home+"/config.toml", []byte(cfg), 0600))
			ctx := t.Context()
			db, err := store.Open(ctx, data)
			must(t, err)
			t.Cleanup(func() { must(t, db.Close()) })
			jobs := &job.Store{S: db}
			papers := collection{}
			pending := map[string]*fixture{}
			for i := range count {
				scenario := name
				if name == "batch" {
					scenario = scenarios[i%len(scenarios)]
				}
				key := fmt.Sprintf("%s%02d", scenario, i)
				doi := "10.9999/lab." + key
				f := &fixture{name: scenario, doi: doi, pdf: paper(doi, 48), hits: map[string]int{}}
				if len(f.pdf) < pdf.MinimumPayloadBytes {
					t.Fatalf("short fixture: %d bytes", len(f.pdf))
				}
				papers[doi] = f
				// Start at the real handoff boundary. Never queue online discovery.
				jid, err := jobs.CreateRequest(ctx, "wr_"+key, work.Work{DOI: doi, Title: title}, "", "", job.Policy{AccessMode: config.ModeDelegated, DesiredVersion: "any", FetchMaxBytes: 1 << 20}, nil, job.PrincipalUnknown)
				must(t, err)
				states := []string{job.StateQueued, job.StateResolving, job.StateFetching, job.StateAwaitingHuman}
				for i, s := range states[1:] {
					must(t, jobs.Transition(ctx, jid, states[i], s, map[string]any{"reason": "institutional_handoff"}))
				}
				_, err = jobs.OpenHumanAction(ctx, jid, "openurl_handoff", "handoff available", job.Access(false, ""))
				must(t, err)
				pending[jid] = f
			}
			server := httptest.NewTLSServer(papers)
			t.Cleanup(func() {
				server.Close()
				for _, f := range papers {
					f.check(t)
				}
			})
			pin := sha256.Sum256(server.Certificate().RawSubjectPublicKeyInfo)
			launch(t, home, "/usr/bin/sandbox-exec", "-p", policy, root+"/papio", "daemon")
			// Chrome cannot nest its own sandbox inside sandbox-exec on macOS.
			// Reject non-fixture requests locally, including CONNECT and literal IPs.
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect || (r.Host != "resolver.test:443" && r.Host != "publisher.test:443") {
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
				client, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer client.Close()
				t.Logf("fixture CONNECT %s", r.Host)
				fmt.Fprint(client, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go func() { io.Copy(up, rw.Reader); up.Close() }()
				io.Copy(client, up)
			}))
			t.Cleanup(sink.Close)
			launch(t, home, os.Getenv("LAB_CHROME"), "--headless=new", "--user-data-dir="+profile,
				"--load-extension="+ext, "--disable-extensions-except="+ext, "--no-first-run",
				"--no-default-browser-check", "--disable-background-networking", "--disable-component-update",
				"--disable-sync", "--disable-quic", "--proxy-server="+sink.URL,
				"--proxy-bypass-list=<-loopback>", "--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1",
				"--use-mock-keychain", "--password-store=basic",
				// Keep headless renderers runnable when the Mac display sleeps.
				"--disable-renderer-backgrounding", "--disable-background-timer-throttling",
				"--disable-backgrounding-occluded-windows", "--disable-gpu",
				"--ignore-certificate-errors-spki-list="+base64.StdEncoding.EncodeToString(pin[:]), "about:blank")
			nextReport := time.Now().Add(25 * time.Second)
			for deadline := time.Now().Add(75*time.Second + time.Duration(count)*15*time.Second); len(pending) > 0; time.Sleep(500 * time.Millisecond) {
				if time.Now().After(nextReport) {
					reportPermits(t, db)
					nextReport = time.Now().Add(time.Minute)
				}
				for jid, f := range pending {
					row, err := jobs.Get(ctx, jid)
					must(t, err)
					if row.State == job.StateReady {
						want := fmt.Sprintf("%x", sha256.Sum256(f.pdf))
						if row.ArtifactSHA256 != want {
							t.Fatalf("wrong artifact %s", row.ArtifactSHA256)
						}
						a, err := jobs.GetArtifact(ctx, want)
						must(t, err)
						if a.IdentityResult != "pass" {
							t.Fatalf("identity %s", a.IdentityResult)
						}
						delete(pending, jid)
						nextReport = time.Now().Add(25 * time.Second)
						t.Logf("%s ready sha256=%s remaining=%d", f.doi, want, len(pending))
						continue
					}
					if time.Now().After(deadline) || row.TerminalReason != "" || row.State == job.StateNeedsReview {
						events, err := jobs.Events(ctx, jid)
						must(t, err)
						t.Errorf("%s state=%s events=%v", f.doi, row.State, events)
						delete(pending, jid)
					}
				}
			}
			// Ready can precede the final receipt. Observe settlement without
			// changing the lease or inferring a producer from the PDF.
			if !t.Failed() {
				for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(200 * time.Millisecond) {
					var total, live int
					must(t, db.DB().QueryRowContext(ctx, `SELECT count(*), count(*) FILTER (WHERE status != 'settled') FROM effect_permits`).Scan(&total, &live))
					if live == 0 {
						t.Logf("effect_permits settled=%d outstanding=0", total)
						break
					}
					if time.Now().After(deadline) {
						reportPermits(t, db)
						t.Fatalf("%d live effect permits after all jobs reached ready", live)
					}
				}
			}
		})
	}
}
