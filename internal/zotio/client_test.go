// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
package zotio

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
)

func TestPreflightRequiresVersionAndTypedCapabilities(t *testing.T) {
	client := &Client{Executable: "zotio"}
	client.Exec = func(_ context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "version --agent":
			return []byte("zotio 1.2.3\n"), nil
		case "capabilities":
			capabilities := make([]Capability, 0, len(RequiredCapabilities))
			for path, operation := range RequiredCapabilities {
				capability := Capability{Path: path, Operation: operation}
				if path == "attachments add" {
					capability.WriteTarget = "web_api"
				}
				capabilities = append(capabilities, capability)
			}
			return json.Marshal(capabilities)
		default:
			t.Fatalf("unexpected argv %q", args)
			return nil, nil
		}
	}

	result, err := client.Preflight(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result.Version != "1.2.3" || len(result.Capabilities) != len(RequiredCapabilities) {
		t.Fatalf("preflight = %+v", result)
	}
}

// zotio 0.17.0 wrapped machine output in {meta, results}; papio's supported
// range still includes builds that emit a bare array, so preflight must read
// both. Getting this wrong failed preflight against a healthy peer.
func TestPreflightAcceptsEnvelopedCapabilities(t *testing.T) {
	client := &Client{Executable: "zotio"}
	client.Exec = func(_ context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "version --agent":
			return []byte("zotio 0.17.0\n"), nil
		case "capabilities":
			capabilities := make([]Capability, 0, len(RequiredCapabilities))
			for path, operation := range RequiredCapabilities {
				capability := Capability{Path: path, Operation: operation}
				if path == "attachments add" {
					capability.WriteTarget = "web_api"
				}
				capabilities = append(capabilities, capability)
			}
			capabilities = append(capabilities, Capability{Path: "import reconcile", Operation: "read"})
			return json.Marshal(map[string]any{
				"meta":    map[string]string{"resource_type": "capabilities", "source": "local"},
				"results": capabilities,
			})
		default:
			t.Fatalf("unexpected argv %q", args)
			return nil, nil
		}
	}

	result, err := client.Preflight(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !supportsReceipts(result) {
		t.Fatalf("enveloped preflight = %+v", result)
	}
}

func TestPreflightRejectsOldOrIncompleteZotio(t *testing.T) {
	old := &Client{Executable: "zotio", Exec: func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte("zotio 0.9.0\n"), nil
	}}
	if _, err := old.Preflight(context.Background()); err == nil || !strings.Contains(err.Error(), "older") || !strings.Contains(err.Error(), old.Executable) {
		t.Fatalf("old preflight err = %v", err)
	}

	incomplete := &Client{Executable: "zotio"}
	incomplete.Exec = func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "version" {
			return []byte("zotio 1.0.0\n"), nil
		}
		return []byte(`[{"path":"items missing-pdf","operation":"read"}]`), nil
	}
	if _, err := incomplete.Preflight(context.Background()); err == nil || !strings.Contains(err.Error(), "missing capability") {
		t.Fatalf("incomplete preflight err = %v", err)
	}
}

func TestMissingPDFUsesExactCollectionAndValidatesRows(t *testing.T) {
	var got []string
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return []byte(`[{"key":"AB12CD34","title":"Paper","doi":"10.1000/test"}]`), nil
	}}
	items, err := client.MissingPDF(context.Background(), "ZX98YU76", 25)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Key != "AB12CD34" {
		t.Fatalf("items = %+v", items)
	}
	want := "--agent items missing-pdf --limit 25 --collection ZX98YU76"
	if strings.Join(got, " ") != want {
		t.Fatalf("argv = %q, want %q", got, want)
	}

	for _, key := range []string{"../../bad", "ab12CD34", "AB12CD3", "AB12CD345"} {
		t.Run(key, func(t *testing.T) {
			client.Exec = func(_ context.Context, _ ...string) ([]byte, error) {
				return []byte(fmt.Sprintf(`[{"key":%q,"title":"Paper"}]`, key)), nil
			}
			if _, err := client.MissingPDF(context.Background(), "", 1); err == nil || !strings.Contains(err.Error(), "Zotio queue row 0 has invalid item key") {
				t.Fatalf("invalid Zotero queue key error = %v", err)
			}
		})
	}
}

func TestMissingPDFUsesNoLimitForCompleteScan(t *testing.T) {
	var got []string
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return []byte(`[]`), nil
	}}
	if _, err := client.MissingPDF(context.Background(), "", 0); err != nil {
		t.Fatal(err)
	}
	want := "--agent items missing-pdf --limit 0"
	if strings.Join(got, " ") != want {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	if _, err := client.MissingPDF(context.Background(), "", -1); err == nil || !strings.Contains(err.Error(), "limit must be 0 or in 1..500") {
		t.Fatalf("negative limit error = %v", err)
	}
}

func TestMissingPDFKeysUsesExactParentKeys(t *testing.T) {
	var got []string
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return []byte(`[{"key":"AB12CD34","title":"Paper"}]`), nil
	}}
	items, err := client.MissingPDFKeys(context.Background(), []string{"AB12CD34", "EF56GH78"})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Key != "AB12CD34" {
		t.Fatalf("items = %+v", items)
	}
	if actual, want := strings.Join(got, " "), "--agent items missing-pdf --keys AB12CD34,EF56GH78"; actual != want {
		t.Fatalf("argv = %q, want %q", actual, want)
	}
}

func TestGetItemBuildsTitleAuthorYearFallback(t *testing.T) {
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, args ...string) ([]byte, error) {
		if strings.Join(args, " ") != "--agent items get AB12CD34" {
			t.Fatalf("argv = %q", args)
		}
		return []byte(`{
			"results": {
				"data": {
					"key": "AB12CD34",
					"title": "A paper without a DOI",
					"date": "Spring 2024",
					"collections": ["ZX98YU76"],
					"creators": [
						{"creatorType":"editor","firstName":"Ed","lastName":"Itor"},
						{"creatorType":"author","firstName":"Ada","lastName":"Lovelace"}
					]
				},
				"meta": {"parsedDate":"2024"}
			}
		}`), nil
	}}
	item, err := client.GetItem(context.Background(), "AB12CD34")
	if err != nil {
		t.Fatal(err)
	}
	if item.Title != "A paper without a DOI" || item.Year != 2024 || len(item.Authors) != 1 || item.Authors[0] != "Ada Lovelace" {
		t.Fatalf("item = %+v", item)
	}
}

// A Zotero book row reaches papio with no DOI, so its ISBN is the only thing
// that lets the institutional OpenURL describe it as a book rather than query
// the catalogue for an article with that title. Publishers routinely put
// several editions in the one field, which work.NormalizeISBN rejects whole.
func TestGetItemCarriesISBNAndItemType(t *testing.T) {
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(`{"results":{"data":{
			"key":"AB12CD34","title":"Evaluating training programs","itemType":"book",
			"ISBN":"978-1-57675-348-4 9781576753491","date":"2012"}}}`), nil
	}}
	item, err := client.GetItem(context.Background(), "AB12CD34")
	if err != nil {
		t.Fatal(err)
	}
	if item.ItemType != "book" {
		t.Fatalf("item type = %q", item.ItemType)
	}
	if got := normalizedISBN(item.ISBN); got != "9781576753484" {
		t.Fatalf("normalized isbn = %q, want the first parseable entry", got)
	}
}

func TestNormalizedISBNRejectsJunkWithoutSwallowingRealEntries(t *testing.T) {
	for raw, want := range map[string]string{
		"9781576753484":                    "9781576753484",
		"0-471-27288-4":                    "0471272884",
		"978 1 57675 348 4":                "9781576753484",
		"n/a; 9781576753484":               "9781576753484",
		"978 1 57675 348 4; 0 471 27288 4": "9781576753484",
		"":                                 "",
		"no isbn recorded":                 "",
		"12345":                            "",
	} {
		if got := normalizedISBN(raw); got != want {
			t.Fatalf("normalizedISBN(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestRunJSONPreservesStructuredOutputFromNonzeroCommand(t *testing.T) {
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(`{"ok":false,"mode":"apply","result":{"summary":{"failed":1}}}`), errors.New("exit status 1")
	}}
	out, err := client.RunJSON(context.Background(), "--agent", "--yes", "attachments", "add")
	if err == nil || !strings.Contains(string(out), `"failed":1`) {
		t.Fatalf("out=%s err=%v", out, err)
	}
}

func TestSyncRequiresSuccessfulTerminalSummary(t *testing.T) {
	var got []string
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, args ...string) ([]byte, error) {
		got = append([]string(nil), args...)
		return []byte("{\"event\":\"sync_start\",\"resource\":\"items\"}\n{\"event\":\"sync_summary\",\"success\":1,\"errored\":0}\n"), nil
	}}
	if err := client.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, " ") != "--agent sync" {
		t.Fatalf("argv = %q", got)
	}

	client.Exec = func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte("{\"event\":\"sync_summary\",\"success\":0,\"errored\":1}\n"), nil
	}
	if err := client.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "1 errored") {
		t.Fatalf("errored sync = %v", err)
	}

	client.Exec = func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte("{\"event\":\"sync_complete\",\"resource\":\"items\"}\n"), nil
	}
	if err := client.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "did not report a summary") {
		t.Fatalf("summary-less sync = %v", err)
	}
}

func TestBoundedBufferReportsOverflowWithoutShortWrite(t *testing.T) {
	buffer := boundedBuffer{max: 4}
	input := []byte("abcdef")
	n, err := buffer.Write(input)
	if err != nil || n != len(input) || !buffer.overflow || buffer.String() != "abcd" {
		t.Fatalf("write = (%d, %v), buffer=%q overflow=%v", n, err, buffer.String(), buffer.overflow)
	}
}

func TestRunCanceledContextClassifiesAsCancelNotTimeout(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// A real exec path is required: when c.Exec is set run() returns before the
	// ctx.Err() branch, so this drives the production LookPath/CommandContext
	// code that must distinguish cancellation from a genuine timeout.
	client := &Client{Executable: self}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, runErr := client.RunJSON(ctx, "--agent", "noop")
	if runErr == nil {
		t.Fatal("canceled context returned no error")
	}
	if !strings.Contains(runErr.Error(), "zotio command canceled") || strings.Contains(runErr.Error(), "timed out") {
		t.Fatalf("run error = %v, want cancel wording not timeout", runErr)
	}
	if !errors.Is(runErr, context.Canceled) {
		t.Fatalf("run error does not wrap context.Canceled: %v", runErr)
	}
	if info := ErrorInfoFrom(runErr); info.Class != ErrorClassZotioCanceled {
		t.Fatalf("class = %q, want %q", info.Class, ErrorClassZotioCanceled)
	}
}

func TestRunJSONPreservesEnvelopeOnCancelError(t *testing.T) {
	envelope := `{"ok":false,"mode":"apply","result":{"summary":{"applied":1}}}`
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(envelope), fmt.Errorf("zotio command canceled: %w", context.Canceled)
	}}
	out, err := client.RunJSON(context.Background(), "--agent", "--yes", "import", "apply")
	if err == nil {
		t.Fatal("expected non-nil run error alongside preserved envelope")
	}
	if !strings.Contains(string(out), `"applied":1`) {
		t.Fatalf("envelope not preserved on cancel: out=%s", out)
	}
	if info := ErrorInfoFrom(err); info.Class != ErrorClassZotioCanceled {
		t.Fatalf("class = %q, want %q", info.Class, ErrorClassZotioCanceled)
	}
}

func TestWithoutEnvRemovesAmbientGroupScope(t *testing.T) {
	got := withoutEnv([]string{"PATH=/bin", "ZOTERO_GROUP=123", "zotero_group=456", "Zotero_Group=789", "ZOTERO_GROUPS=keep", "OTHER=ok"}, "ZOTERO_GROUP")
	if strings.Join(got, ",") != "PATH=/bin,ZOTERO_GROUPS=keep,OTHER=ok" {
		t.Fatalf("filtered env = %v", got)
	}
}
func TestCommandName(t *testing.T) {
	cases := []struct {
		name string
		args []string
		want string
	}{
		{name: "plain", args: []string{"capabilities"}, want: "capabilities"},
		{name: "plain-version", args: []string{"version", "--agent"}, want: "version"},
		{name: "flag-prefixed", args: []string{"--agent", "sync"}, want: "sync"},
		{name: "flag-prefixed-items", args: []string{"--agent", "items", "get", "AB12CD34"}, want: "items"},
		{name: "subcommand-import", args: []string{"import", "apply"}, want: "import"},
		{name: "empty-nil", args: nil, want: "command"},
		{name: "empty-slice", args: []string{}, want: "command"},
		{name: "degenerate-flags-only", args: []string{"--agent", "--yes"}, want: "command"},
		{name: "degenerate-single-dash", args: []string{"-v"}, want: "command"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := commandName(tc.args); got != tc.want {
				t.Fatalf("commandName(%q) = %q, want %q", tc.args, got, tc.want)
			}
		})
	}
}

// The operator-facing `zotio <command>: <detail>` label that run() builds on
// its error path (client.go:405) is unreachable through the Exec seam, which
// short-circuits at client.go:355 before that wrap. A table driving Exec can
// only assert the formatting its own fake performed, so it would pass even if
// run() stopped embedding commandName. TestCommandName pins commandName
// directly; this pins the property that does survive the seam: a higher-level
// wrapper must preserve the inner label verbatim rather than replacing it.
func TestCommandLabelSurvivesPreflightWrapper(t *testing.T) {
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, args ...string) ([]byte, error) {
		return nil, fmt.Errorf("zotio %s: %s", commandName(args), "boom")
	}}
	_, err := client.Preflight(context.Background())
	if err == nil {
		t.Fatal("Preflight expected error, got nil")
	}
	// Preflight runs "version --agent" first, so the label must name "version".
	const want = "zotio version: boom"
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("Preflight err=%q, want to contain %q", err.Error(), want)
	}
}

// zotio is migrating every record read onto its {"meta":…,"results":[…]}
// envelope, one command at a time, so the shape "items missing-pdf" answers is a
// property of the installed binary. Measured 2026-08-22: the installed
// 0.19.0-1-g17b8776 answers a bare array and zotio's own HEAD answers the
// envelope for the identical invocation, with byte-identical rows.
//
// Both papio call sites decoded only the bare array, so an ordinary zotio
// upgrade would have broken the Zotero-sourced acquisition queue and the
// owned-key ownership check. The envelope below is captured verbatim from that
// HEAD binary, meta keys and JSON null included, because every pre-existing
// fixture in this file is a bare array and that is exactly why the first
// instance of this bug reached the operator.
func TestMissingPDFReadsRowsFromEitherShape(t *testing.T) {
	const envelope = `{"meta":{"reason":"local_only","resource_type":"items","source":"local","synced_at":"2026-08-22T09:29:53Z"},` +
		`"results":[{"key":"DQELN7CQ","title":"x","doi":null,"item_type":"book","date_added":"2026-08-18T01:58:36Z"}]}`
	const bare = `[{"key":"DQELN7CQ","title":"x","doi":null,"item_type":"book","date_added":"2026-08-18T01:58:36Z"}]`

	for name, payload := range map[string]string{"envelope": envelope, "bare_array": bare} {
		t.Run(name, func(t *testing.T) {
			client := &Client{Executable: "zotio", Exec: func(_ context.Context, _ ...string) ([]byte, error) {
				return []byte(payload), nil
			}}
			items, err := client.MissingPDF(context.Background(), "", 0)
			if err != nil {
				t.Fatalf("MissingPDF = %v", err)
			}
			if len(items) != 1 || items[0].Key != "DQELN7CQ" {
				t.Fatalf("MissingPDF items = %+v, want one row keyed DQELN7CQ", items)
			}
			keyed, err := client.MissingPDFKeys(context.Background(), []string{"DQELN7CQ"})
			if err != nil {
				t.Fatalf("MissingPDFKeys = %v", err)
			}
			if len(keyed) != 1 || keyed[0].Key != "DQELN7CQ" {
				t.Fatalf("MissingPDFKeys items = %+v, want one row keyed DQELN7CQ", keyed)
			}
		})
	}
}

// Row validation is the reason this decode exists at all, so it must still reject
// a bad key when the rows arrive wrapped rather than bare.
func TestMissingPDFValidatesRowsInsideEnvelope(t *testing.T) {
	client := &Client{Executable: "zotio", Exec: func(_ context.Context, _ ...string) ([]byte, error) {
		return []byte(`{"meta":{"source":"local"},"results":[{"key":"../../bad","title":"Paper"}]}`), nil
	}}
	if _, err := client.MissingPDF(context.Background(), "", 1); err == nil ||
		!strings.Contains(err.Error(), "Zotio queue row 0 has invalid item key") {
		t.Fatalf("enveloped invalid key error = %v, want row validation to still apply", err)
	}
}

// "attachments add" has two routes now: the Web API, and the desktop connector
// papio asks for when the Zotero item already exists. zotio 0.20.0 still reports
// "web_api" here on purpose — the field names the default route — so no shipped
// release breaks the old single-value check. This pins tolerance rather than a
// fix: preflight refuses an entire installation over this field, which is too
// much weight for a value papio only reads, and the registry may yet name the
// routes it offers. An unrecognised target must still fail, because it means the
// bytes travel somewhere papio has not reasoned about.
func TestPreflightAcceptsEveryWriteTargetPapioUnderstands(t *testing.T) {
	for _, tc := range []struct {
		target  string
		wantErr bool
	}{
		{target: "web_api"},
		{target: "connector"},
		{target: "local_sqlite", wantErr: true},
		{target: "", wantErr: true},
	} {
		t.Run("target="+tc.target, func(t *testing.T) {
			client := &Client{Executable: "zotio"}
			client.Exec = func(_ context.Context, args ...string) ([]byte, error) {
				switch strings.Join(args, " ") {
				case "version --agent":
					return []byte("zotio 0.20.0\n"), nil
				case "capabilities":
					capabilities := make([]Capability, 0, len(RequiredCapabilities))
					for path, operation := range RequiredCapabilities {
						capability := Capability{Path: path, Operation: operation}
						if path == "attachments add" {
							capability.WriteTarget = tc.target
						}
						capabilities = append(capabilities, capability)
					}
					return json.Marshal(capabilities)
				default:
					t.Fatalf("unexpected argv %q", args)
					return nil, nil
				}
			}
			_, err := client.Preflight(context.Background())
			if tc.wantErr && err == nil {
				t.Fatalf("write target %q must be refused", tc.target)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("write target %q must be accepted: %v", tc.target, err)
			}
		})
	}
}

// A zotio below 0.36.0 can report a successful sync that omits an unsynced
// item, so a library-change run must not trust it. It stays usable otherwise.
func TestCheckChangeSyncNeedsTheFixedSync(t *testing.T) {
	for version, want := range map[string]error{"0.35.0": ErrChangeSyncUnsupported, "0.36.0": nil} {
		client := &Client{Executable: "zotio", Exec: func(context.Context, ...string) ([]byte, error) {
			return []byte("zotio " + version + "\n"), nil
		}}
		if err := client.CheckChangeSync(context.Background()); !errors.Is(err, want) {
			t.Fatalf("zotio %s: error = %v, want %v", version, err, want)
		}
	}
}
