// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package unpaywall

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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
