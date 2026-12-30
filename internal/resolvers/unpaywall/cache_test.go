// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package unpaywall

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"papio/internal/resolver"
	"papio/internal/work"
)

const copies = `{"doi":"10.1000/example","is_oa":true,"journal_name":"Journal of Tests","best_oa_location":{"host_type":"publisher","url_for_pdf":"https://pub.example/main.pdf"},"oa_locations":[{"url_for_pdf":"https://pub.example/2.pdf"},{"url_for_pdf":"https://pub.example/3.pdf"},{"host_type":"repository","url_for_pdf":"https://repo.example/file.pdf","version":"acceptedVersion","license":"cc-by"}]}`

func cachedResolver(client clientFunc) *Resolver {
	return NewWithOptions(Options{Client: client, ContactEmail: "contact@example.org", BaseURL: "https://api.test/v2"})
}

func TestConcurrentLookupsAndRevalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		r := cachedResolver(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-release
				return responseFor(200, copies, map[string]string{"ETag": `"one"`}), nil
			}
			if got := req.Header.Get("If-None-Match"); got != `"one"` {
				t.Errorf("validator = %q", got)
			}
			return responseFor(304, "", nil), nil
		})
		check := func() {
			var venue work.Venue
			got, err := r.Resolve(resolver.WithVenueSink(t.Context(), &venue), work.Work{DOI: "10.1000/EXAMPLE"})
			if err != nil || len(got) != 3 || venue.Container != "Journal of Tests" || got[0].URL != "https://pub.example/main.pdf" || got[1].URL != "https://repo.example/file.pdf" || got[1].Version != resolver.VersionAccepted || got[1].ReuseLicense != "cc-by" || got[2].URL != "https://pub.example/2.pdf" {
				t.Errorf("candidates %v, venue %v, error %v", got, venue, err)
				return
			}
			got[1].Evidence[0] = "caller-owned"
		}
		for range 12 {
			go check()
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
		check()
		if calls.Load() != 2 {
			t.Fatalf("12 overlapping calls and one revalidation made %d requests", calls.Load())
		}
	})
}

func TestWaiterCancellationAndOwnerReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		r := cachedResolver(func(req *http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			return responseFor(200, copies, nil), nil
		})
		w := work.Work{DOI: "10.1000/example"}
		owner, cancel := context.WithCancel(t.Context())
		go func() { _, _ = r.Resolve(owner, w) }()
		synctest.Wait()
		waiter, leave := context.WithCancel(t.Context())
		go func() {
			if _, err := r.Resolve(waiter, w); !errors.Is(err, context.Canceled) {
				t.Errorf("waiter: %v", err)
			}
		}()
		go func() {
			if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 3 {
				t.Errorf("survivor: %v %v", got, err)
			}
		}()
		synctest.Wait()
		leave()
		synctest.Wait()
		cancel()
		synctest.Wait()
		if calls.Load() != 2 {
			t.Fatalf("got %d requests", calls.Load())
		}
	})
}

func TestNoStoreDoesNotServeAnOverlappingCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		r := cachedResolver(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-release
				return responseFor(404, "", map[string]string{"Cache-Control": "no-store"}), nil
			}
			return responseFor(200, copies, nil), nil
		})
		w := work.Work{DOI: "10.1000/example"}
		go func() {
			if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 0 {
				t.Errorf("owner: %v, %v", got, err)
			}
		}()
		synctest.Wait()
		go func() {
			if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 3 {
				t.Errorf("waiter reused the private miss: %v, %v", got, err)
			}
		}()
		synctest.Wait()
		close(release)
		synctest.Wait()
	})
}

func TestPrivateMalformedResponseDoesNotFailWaiter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		r := cachedResolver(func(*http.Request) (*http.Response, error) {
			if calls.Add(1) == 1 {
				<-release
				return responseFor(200, "{", map[string]string{"Cache-Control": "no-store"}), nil
			}
			return responseFor(200, copies, nil), nil
		})
		w := work.Work{DOI: "10.1000/example"}
		go func() {
			if _, err := r.Resolve(t.Context(), w); err == nil {
				t.Error("accepted malformed response")
			}
		}()
		synctest.Wait()
		go func() {
			if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 3 {
				t.Errorf("waiter inherited private failure: %v, %v", got, err)
			}
		}()
		synctest.Wait()
		close(release)
		synctest.Wait()
	})
}

func TestRevalidationRejectsAnotherRepresentation(t *testing.T) {
	for _, variant := range []string{"redirect", "different-tag"} {
		t.Run(variant, func(t *testing.T) {
			calls := 0
			r := cachedResolver(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					resp := responseFor(200, copies, map[string]string{"ETag": `"a"`})
					if variant == "redirect" {
						resp.Request, _ = http.NewRequest("GET", "https://cdn.example/data", nil)
					}
					return resp, nil
				}
				if got := req.Header.Get("If-None-Match"); got != "" {
					if variant == "redirect" || calls != 2 || got != `"a"` {
						t.Errorf("sent a validator for another resource: %s", got)
					}
					return responseFor(304, "", map[string]string{"ETag": `"b"`}), nil
				}
				return responseFor(404, "", nil), nil
			})
			w := work.Work{DOI: "10.1000/example"}
			if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 3 {
				t.Fatalf("initial lookup: %v, %v", got, err)
			}
			if got, err := r.Resolve(t.Context(), w); len(got) != 0 || (err != nil) != (variant == "different-tag") {
				t.Fatalf("stale result: %v, %v", got, err)
			}
			if got, err := r.Resolve(t.Context(), w); len(got) != 0 || err != nil {
				t.Fatalf("next lookup: %v, %v", got, err)
			}
		})
	}
}

func TestRepositoryPreferenceSkipsDuplicatePublisherURL(t *testing.T) {
	body := strings.Replace(copies, `"oa_locations":[`, `"oa_locations":[{"host_type":"repository","url_for_pdf":"https://pub.example/main.pdf#page=2"},`, 1)
	r := cachedResolver(func(*http.Request) (*http.Response, error) { return responseFor(200, body, nil), nil })
	got, err := r.Resolve(t.Context(), work.Work{DOI: "10.1000/example"})
	if err != nil || len(got) != 3 || got[1].URL != "https://repo.example/file.pdf" {
		t.Fatalf("lost distinct repository copy: %v, %v", got, err)
	}
}

func TestBoundedMissCache(t *testing.T) {
	calls := 0
	r := cachedResolver(func(*http.Request) (*http.Response, error) {
		calls++
		return responseFor(404, "", nil), nil
	})
	for pass := range 2 {
		for i := range maxRecords + 1 {
			if pass == 1 {
				i = maxRecords - i
			}
			if _, err := r.Resolve(t.Context(), work.Work{DOI: fmt.Sprintf("10.1000/%d", i)}); err != nil {
				t.Fatal(err)
			}
		}
		if pass == 0 && calls != maxRecords+1 {
			t.Fatalf("distinct DOIs made %d requests", calls)
		}
	}
	if calls <= maxRecords+1 || calls >= 2*(maxRecords+1) {
		t.Fatalf("expected eviction and retained hits, got %d calls", calls)
	}
}

func TestMissExpiryAndIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		client := func(*http.Request) (*http.Response, error) {
			calls++
			if calls <= 2 {
				return responseFor(404, "", nil), nil
			}
			return responseFor(200, copies, nil), nil
		}
		r := cachedResolver(client)
		w := work.Work{DOI: "10.1000/example"}
		for _, source := range []*Resolver{r, r, cachedResolver(client)} {
			if got, err := source.Resolve(t.Context(), w); err != nil || len(got) != 0 {
				t.Fatalf("unexpected %v %v", got, err)
			}
		}
		time.Sleep(missTTL)
		if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 3 || calls != 3 {
			t.Fatalf("after expiry: %v %v, calls %d", got, err, calls)
		}
	})
}

func TestNoReuseAfterRefusalMismatchOrNoStore(t *testing.T) {
	for _, status := range []int{200, 304, 404, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			calls := 0
			r := cachedResolver(func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					h := map[string]string{"ETag": `"bad"`}
					if status == 404 {
						h["Cache-Control"] = "no-store"
					}
					return responseFor(status, `{"doi":"10.1000/other"}`, h), nil
				}
				if req.Header.Get("If-None-Match") != "" {
					t.Error("reused invalid validator")
				}
				return responseFor(200, copies, nil), nil
			})
			w := work.Work{DOI: "10.1000/example"}
			if got, err := r.Resolve(t.Context(), w); len(got) != 0 || (err != nil) != (status != 200 && status != 404) {
				t.Fatalf("first lookup: %v %v", got, err)
			}
			if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 3 || calls != 2 {
				t.Fatalf("retry: %v %v, calls %d", got, err, calls)
			}
		})
	}
}

const landingRecord = `{"doi":"10.1000/example","is_oa":true,"journal_name":"Journal of Tests","best_oa_location":{"url_for_landing_page":"https://pub.example/article"}}`

func diskOptions(dir string, client clientFunc) Options {
	return Options{Client: client, ContactEmail: "contact@example.org", BaseURL: "https://api.test/v2", CacheDir: dir}
}

func TestDiskFreshMetadataAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		opts := diskOptions(t.TempDir(), func(req *http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return responseFor(200, landingRecord, map[string]string{
					"Cache-Control": "public, max-age=60", "Age": "50", "ETag": `"landing"`,
				}), nil
			}
			if req.Header.Get("If-None-Match") != `"landing"` {
				t.Error("lost the expired record's validator")
			}
			return responseFor(200, copies, nil), nil
		})
		w := work.Work{DOI: "10.1000/EXAMPLE"}
		first, second := NewWithOptions(opts), NewWithOptions(opts)
		for _, r := range []*Resolver{first, second, second} {
			var venue work.Venue
			got, err := r.Resolve(resolver.WithVenueSink(t.Context(), &venue), w)
			if err != nil || calls != 1 || venue.Container != "Journal of Tests" || len(got) != 1 ||
				got[0].URL != "https://pub.example/article" || got[0].Authority != resolver.AuthorityExactEcho {
				t.Fatalf("fresh lookup: %v, venue %v, err %v, calls %d", got, venue, err, calls)
			}
			got[0].URL = "caller-owned"
		}
		time.Sleep(10 * time.Second)
		got, err := NewWithOptions(opts).Resolve(t.Context(), w)
		if err != nil || calls != 2 || len(got) != 3 || !got[0].Direct {
			t.Fatalf("expired lookup: %v, err %v, calls %d", got, err, calls)
		}
	})
}

func TestDiskRevalidationKeepsAbsoluteExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		opts := diskOptions(t.TempDir(), func(req *http.Request) (*http.Response, error) {
			calls++
			switch calls {
			case 1:
				return responseFor(200, landingRecord, map[string]string{
					"Expires": time.Now().Add(time.Minute).UTC().Format(http.TimeFormat),
					"ETag":    `"landing"`,
				}), nil
			case 2:
				if tag := req.Header.Get("If-None-Match"); tag != `"landing"` {
					t.Fatalf("missing validator: %q", tag)
				}
				return responseFor(304, "", nil), nil
			default:
				return responseFor(200, copies, nil), nil
			}
		})
		w := work.Work{DOI: "10.1000/example"}
		for i, want := range []int{1, 1, 3} {
			if i == 1 {
				time.Sleep(time.Minute)
			}
			if got, err := NewWithOptions(opts).Resolve(t.Context(), w); err != nil || len(got) != want {
				t.Fatalf("lookup %d: %v, %v", i, got, err)
			}
		}
	})
}

func TestDiskMissAndSourceIsolation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		opts := diskOptions(t.TempDir(), func(*http.Request) (*http.Response, error) {
			calls++
			if calls == 1 {
				return responseFor(404, `{"HTTP_status_code":404,"error":true,"message":"DOI not found."}`, nil), nil
			}
			return responseFor(200, copies, nil), nil
		})
		w := work.Work{DOI: "10.1000/example"}
		for range 2 {
			if got, err := NewWithOptions(opts).Resolve(t.Context(), w); err != nil || len(got) != 0 || calls != 1 {
				t.Fatalf("clean miss: %v, %v, calls %d", got, err, calls)
			}
		}
		official, other := opts, opts
		official.BaseURL = ""
		other.ContactEmail = "another@example.org"
		for _, isolated := range []Options{official, other} {
			if got, err := NewWithOptions(isolated).Resolve(t.Context(), w); err != nil || len(got) != 3 {
				t.Fatalf("crossed source boundary: %v, %v", got, err)
			}
		}
		time.Sleep(missTTL)
		if got, err := NewWithOptions(opts).Resolve(t.Context(), w); err != nil || len(got) != 3 || calls != 4 {
			t.Fatalf("expired miss: %v, %v, calls %d", got, err, calls)
		}
	})
}

func TestDiskPDFRequiresRevalidation(t *testing.T) {
	calls := 0
	opts := diskOptions(t.TempDir(), func(req *http.Request) (*http.Response, error) {
		calls++
		tag := req.Header.Get("If-None-Match")
		switch calls {
		case 1:
			return responseFor(200, copies, map[string]string{"ETag": `"a"`, "Cache-Control": "public, max-age=3600"}), nil
		case 2, 3:
			if tag != `"a"` {
				t.Fatalf("validator = %q", tag)
			}
			if calls == 2 {
				return responseFor(304, "", nil), nil
			}
			return responseFor(304, "", map[string]string{"ETag": `"other"`}), nil
		default:
			if tag != "" {
				t.Fatalf("validator survived mismatch: %q", tag)
			}
			return responseFor(200, landingRecord, nil), nil
		}
	})
	w := work.Work{DOI: "10.1000/example"}
	for i, want := range []int{3, 3, 0, 1} {
		got, err := NewWithOptions(opts).Resolve(t.Context(), w)
		if calls != i+1 || len(got) != want || (err != nil) != (i == 2) {
			t.Fatalf("lookup %d: %v, %v, calls %d", i, got, err, calls)
		}
	}
}

func TestDiskRejectsPrivateAndInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		header map[string]string
	}{
		{"no-store", 200, landingRecord, map[string]string{"Cache-Control": "public, no-store"}},
		{"private", 200, landingRecord, map[string]string{"Cache-Control": `private="other"`}},
		{"vary", 200, landingRecord, map[string]string{"Vary": "Accept"}},
		{"cookie", 200, landingRecord, map[string]string{"Set-Cookie": "name=value"}},
		{"no-store miss", 404, "", map[string]string{"Cache-Control": "no-store"}},
		{"challenge", 404, "<html>Access denied</html>", nil},
		{"conflicting miss", 404, `{"HTTP_status_code":404,"error":true,"message":"DOI not found.","doi":"10.1000/other"}`, nil},
		{"false miss", 404, `{"HTTP_status_code":404,"error":false,"message":"DOI not found."}`, nil},
		{"incomplete open record", 200, `{"doi":"10.1000/example","is_oa":true,"oa_locations":[{}]}`, nil},
		{"contradictory status", 200, `{"doi":"10.1000/example","is_oa":false,"HTTP_status_code":403}`, nil},
		{"invalid public directive", 200, landingRecord, map[string]string{"Cache-Control": `public="private"`}},
		{"refusal", 403, "", nil},
		{"rate limited", 429, "", nil},
		{"server error", 503, "", nil},
		{"policy", 200, `{"doi":"10.1000/example","is_oa":false,"error":"denied"}`, nil},
		{"missing flag", 200, `{"doi":"10.1000/example"}`, nil},
		{"conflict", 200, `{"doi":"10.1000/example","doi_url":"https://doi.org/10.1000/other","is_oa":false}`, nil},
		{"signed", 200, strings.Replace(copies, "/3.pdf", "/3.pdf?signature=SECRET", 1), nil},
		{"userinfo", 200, strings.Replace(landingRecord, "pub.example", "user:SECRET@pub.example", 1), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			opts := diskOptions(t.TempDir(), func(req *http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					resp := responseFor(tc.status, tc.body, tc.header)
					resp.Header.Set("ETag", `"bad"`)
					return resp, nil
				}
				if tag := req.Header.Get("If-None-Match"); tag != "" {
					t.Errorf("reused invalid validator %q", tag)
				}
				return responseFor(200, copies, nil), nil
			})
			w := work.Work{DOI: "10.1000/example"}
			_, _ = NewWithOptions(opts).Resolve(t.Context(), w)
			if files, err := os.ReadDir(filepath.Join(opts.CacheDir, diskDir)); !errors.Is(err, os.ErrNotExist) && (err != nil || len(files) != 0) {
				t.Fatalf("retained unsafe response: %v, %v", files, err)
			}
			if got, err := NewWithOptions(opts).Resolve(t.Context(), w); err != nil || len(got) != 3 || calls != 2 {
				t.Fatalf("retry: %v, %v, calls %d", got, err, calls)
			}
		})
	}
}

func TestDiskCorruptionAndUnavailableStorage(t *testing.T) {
	calls := 0
	opts := diskOptions(t.TempDir(), func(*http.Request) (*http.Response, error) {
		calls++
		return responseFor(200, landingRecord, nil), nil
	})
	w := work.Work{DOI: "10.1000/example"}
	lookup := func(wantCalls int) {
		t.Helper()
		got, err := NewWithOptions(opts).Resolve(t.Context(), w)
		if err != nil || len(got) != 1 || calls != wantCalls {
			t.Fatalf("lookup: %v, %v, calls %d, want %d", got, err, calls, wantCalls)
		}
	}
	lookup(1)
	dir := filepath.Join(opts.CacheDir, diskDir)
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 1 {
		t.Fatalf("cache files: %v, %v", files, err)
	}
	path := filepath.Join(dir, files[0].Name())
	if runtime.GOOS != "windows" {
		for _, p := range []string{dir, path} {
			if info, err := os.Stat(p); err != nil || info.Mode().Perm()&0o077 != 0 {
				t.Fatalf("not private: %v, %v", info, err)
			}
		}
	}
	if data, err := os.ReadFile(path); err != nil || strings.Contains(string(data), opts.ContactEmail) {
		t.Fatalf("unreadable entry or persisted contact, err %v", err)
	}
	if err := os.WriteFile(path, []byte("truncated"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup(2)
	lookup(2)
	opts.CacheDir = path // A file, not a cache parent.
	lookup(3)
}

func TestDiskRejectsWrongStoredDOI(t *testing.T) {
	calls := 0
	opts := diskOptions(t.TempDir(), func(*http.Request) (*http.Response, error) {
		calls++
		return responseFor(200, landingRecord, nil), nil
	})
	w := work.Work{DOI: "10.1000/example"}
	r := NewWithOptions(opts)
	if _, err := r.Resolve(t.Context(), w); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(filepath.Join(opts.CacheDir, diskDir))
	if err != nil || len(files) != 1 {
		t.Fatalf("cache files: %v, %v", files, err)
	}
	// A valid checksum does not grant authority for a different paper.
	dir := r.disk.open()
	if dir == nil {
		t.Fatal("cannot open the cache")
	}
	defer func() { _ = dir.Close() }()
	open := false
	wrong := &response{DOI: "10.1000/other", DOIURL: "https://doi.org/" + w.DOI, IsOA: &open}
	info, err := files[0].Info()
	if err != nil {
		t.Fatal(err)
	}
	saveEntry(dir, files[0].Name(), r.disk.scope+w.DOI, info, newEntry(wrong, nil, nil))
	if got, err := NewWithOptions(opts).Resolve(t.Context(), w); err != nil || len(got) != 1 || calls != 2 {
		t.Fatalf("trusted conflicting stored DOI: %v, %v, calls %d", got, err, calls)
	}
}

func TestDiskDropsSupersededValidatorAcrossResolvers(t *testing.T) {
	for _, variant := range []string{"no-store", "oversized", "mismatch"} {
		t.Run(variant, func(t *testing.T) {
			calls := 0
			opts := diskOptions(t.TempDir(), func(req *http.Request) (*http.Response, error) {
				calls++
				tag := req.Header.Get("If-None-Match")
				switch calls {
				case 1:
					return responseFor(200, copies, map[string]string{"ETag": `"old"`}), nil
				case 2:
					if tag != `"old"` {
						t.Fatalf("missing original validator: %q", tag)
					}
					switch variant {
					case "no-store":
						return responseFor(200, landingRecord, map[string]string{"Cache-Control": "no-store"}), nil
					case "oversized":
						body := strings.Replace(landingRecord, "Journal of Tests", strings.Repeat("x", maxDiskBytes), 1)
						return responseFor(200, body, nil), nil
					default:
						return responseFor(304, "", map[string]string{"ETag": `"other"`}), nil
					}
				}
				if tag != "" {
					t.Fatalf("sent superseded validator: %q", tag)
				}
				return responseFor(200, landingRecord, nil), nil
			})
			first := NewWithOptions(opts)
			w := work.Work{DOI: "10.1000/example"}
			if got, err := first.Resolve(t.Context(), w); err != nil || len(got) != 3 {
				t.Fatalf("initial: %v, %v", got, err)
			}
			if got, err := NewWithOptions(opts).Resolve(t.Context(), w); (err != nil) != (variant == "mismatch") || (len(got) == 1) != (err == nil) {
				t.Fatalf("replacement: %v, %v", got, err)
			}
			if got, err := first.Resolve(t.Context(), w); err != nil || len(got) != 1 || got[0].Direct || calls != 3 {
				t.Fatalf("after replacement: %v, %v, calls %d", got, err, calls)
			}
		})
	}
}

func TestDiskLateRevalidationDoesNotReplaceNewerRecord(t *testing.T) {
	w := work.Work{DOI: "10.1000/example"}
	calls := 0
	var opts Options
	opts = diskOptions(t.TempDir(), func(req *http.Request) (*http.Response, error) {
		calls++
		switch calls {
		case 1:
			return responseFor(200, copies, map[string]string{"ETag": `"old"`}), nil
		case 2:
			// A second resolver finishes replacing the record before
			// the first resolver receives its not-modified response.
			if got, err := NewWithOptions(opts).Resolve(t.Context(), w); err != nil || len(got) != 1 || got[0].Direct {
				t.Fatalf("replacement: %v, %v", got, err)
			}
			return responseFor(304, "", nil), nil
		case 3:
			return responseFor(200, landingRecord, nil), nil
		default:
			t.Fatalf("lost the newer landing record; request %d sent %q", calls, req.Header.Get("If-None-Match"))
			return nil, nil
		}
	})
	if got, err := NewWithOptions(opts).Resolve(t.Context(), w); err != nil || len(got) != 3 {
		t.Fatalf("initial representation: %v, %v", got, err)
	}
	for range 2 {
		if got, err := NewWithOptions(opts).Resolve(t.Context(), w); err != nil || len(got) != 1 || got[0].Direct {
			t.Fatalf("after late 304: %v, %v", got, err)
		}
	}
}

func TestEncodedPDFLandingRequiresRevalidation(t *testing.T) {
	calls := 0
	r := cachedResolver(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			body := strings.Replace(landingRecord, "/article", "/file%2EPDF", 1)
			return responseFor(200, body, map[string]string{"ETag": `"pdf"`}), nil
		}
		if tag := req.Header.Get("If-None-Match"); tag != `"pdf"` {
			t.Fatalf("validator: %q", tag)
		}
		return responseFor(200, copies, nil), nil
	})
	w := work.Work{DOI: "10.1000/example"}
	if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 1 {
		t.Fatalf("initial: %v, %v", got, err)
	}
	if got, err := r.Resolve(t.Context(), w); err != nil || len(got) != 3 || !got[0].Direct {
		t.Fatalf("changed copy: %v, %v", got, err)
	}
}
