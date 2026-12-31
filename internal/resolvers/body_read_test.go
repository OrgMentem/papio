// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package resolvers_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"

	"papio/internal/budget"
	"papio/internal/resolver"
	"papio/internal/resolvers/arxiv"
	"papio/internal/resolvers/core"
	"papio/internal/resolvers/crossreftdm"
	"papio/internal/resolvers/europepmc"
	"papio/internal/resolvers/openaire"
	"papio/internal/resolvers/openalex"
	"papio/internal/resolvers/openbooks"
	"papio/internal/resolvers/semanticscholar"
	"papio/internal/resolvers/unpaywall"
	"papio/internal/work"
)

type failedBody struct{ err error }

func (r failedBody) Read([]byte) (int, error) { return 0, r.err }

type bodyReadTransport struct{ err error }

func (c bodyReadTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var body io.Reader = strings.NewReader("<")
	if c.err != nil {
		body = io.MultiReader(body, failedBody(c))
	}
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(body),
		Request:    req,
	}, nil
}

type resolverCase struct {
	adapter resolver.Resolver
	work    work.Work
}

func transportResolvers(client *http.Client) []resolverCase {
	doi := work.Work{DOI: "10.1000/example"}
	return []resolverCase{
		{arxiv.NewWithOptions(arxiv.Options{Client: client}), work.Work{ArXiv: "2301.08745"}},
		{core.New(client, "key"), doi},
		{crossreftdm.New(client, "key"), doi},
		{europepmc.NewWithOptions(europepmc.Options{Client: client}), doi},
		{openaire.NewWithOptions(openaire.Options{Client: client}), doi},
		{openalex.New(client, "contact@example.org"), doi},
		{openbooks.NewWithOptions(openbooks.Options{Client: client, DSpaceServers: []string{"https://repository.example/server"}, RequestGap: -1}), work.Work{ISBN: "9780262033848"}},
		{semanticscholar.NewWithOptions(semanticscholar.Options{Client: client}), doi},
		{unpaywall.NewWithOptions(unpaywall.Options{Client: client, ContactEmail: "contact@example.org"}), doi},
	}
}

type refusedTransport struct{ err error }

func (c refusedTransport) RoundTrip(*http.Request) (*http.Response, error) { return nil, c.err }

func TestResolverWireRefusalSurvivesWithoutTransportDetails(t *testing.T) {
	until := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, cause := range []error{
		&budget.ErrDeferred{Source: "source", Until: until},
		&budget.ErrExceeded{Source: "source", Kind: budget.KindCredits, Until: until},
		errors.New("transport failed with PRIVATE-HEADER"),
	} {
		for _, source := range transportResolvers(&http.Client{Transport: refusedTransport{cause}}) {
			t.Run(source.adapter.Name(), func(t *testing.T) {
				_, err := source.adapter.Resolve(t.Context(), source.work)
				if err == nil || strings.Contains(err.Error(), "PRIVATE-HEADER") || strings.Contains(err.Error(), "https://") {
					t.Fatalf("lost failure or exposed transport details: %v", err)
				}
				var deferred *budget.ErrDeferred
				var exceeded *budget.ErrExceeded
				var refused *budget.ErrDeferred
				var spent *budget.ErrExceeded
				switch {
				case errors.As(cause, &refused):
					if !errors.As(err, &deferred) || !deferred.Until.Equal(until) || deferred.Quota {
						t.Fatalf("lost cooldown: %v", err)
					}
				case errors.As(cause, &spent):
					if !errors.As(err, &exceeded) || exceeded.Kind != budget.KindCredits || !exceeded.Until.Equal(until) {
						t.Fatalf("lost credit refusal: %v", err)
					}
				default:
					if _, ok := resolver.Temporary(err); !ok || errors.As(err, &deferred) || errors.As(err, &exceeded) {
						t.Fatalf("unexpected transport classification: %v", err)
					}
				}
			})
		}
	}
}

func TestResolverBodyReadFailuresAreTemporary(t *testing.T) {
	for _, failure := range []struct {
		name string
		err  error
	}{
		{"timeout", context.DeadlineExceeded},
		{"reset", syscall.ECONNRESET},
		{"truncated transport", io.ErrUnexpectedEOF},
		{"complete malformed response", nil},
	} {
		t.Run(failure.name, func(t *testing.T) {
			client := &http.Client{Transport: bodyReadTransport{err: failure.err}}
			for _, source := range transportResolvers(client) {
				t.Run(source.adapter.Name(), func(t *testing.T) {
					candidates, err := source.adapter.Resolve(context.Background(), source.work)
					if err == nil || len(candidates) != 0 {
						t.Fatalf("Resolve = (%+v, %v), want no candidates and an error", candidates, err)
					}
					if _, temporary := resolver.Temporary(err); temporary != (failure.err != nil) {
						t.Fatalf("Temporary(%v) = %v, want %v", err, temporary, failure.err != nil)
					}
					if failure.err != nil && !errors.Is(err, failure.err) {
						t.Fatalf("error %v does not preserve body failure %v", err, failure.err)
					}
				})
			}
		})
	}
}
