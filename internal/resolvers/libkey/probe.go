// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package libkey

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/fetch"
	"papio/internal/work"
)

const (
	probeDOI     = "10.1038/nature12373"
	probeTimeout = 5 * time.Second
	maxListBytes = 8 << 20
	listProbe    = "libraries"
	articleProbe = "article"
	linkProbe    = "link"
)

type probeResult struct {
	Outcome   Outcome   `json:"outcome"`
	Libraries []Library `json:"data"`
}

// Probe never creates a job or a route cache entry. Only a partner key can
// verify library identity; the other checks return an empty name.
func Probe(ctx context.Context, cfg config.Config, budgets Budgets, source config.Source, inst config.Institution) (Outcome, string) {
	kind := listProbe
	switch {
	case inst.LibKeyMode == config.LibKeyModeLink:
		kind = linkProbe
		source.APIKey = ""
	case inst.LibKeyMode != config.LibKeyModeAPI:
		return OutcomeOff, ""
	case inst.LibKeyAPIKey != "" || inst.LibKeyCredentialRef != "":
		kind = articleProbe
		source.APIKey = config.LibKeyKeyFor(inst, source)
	}
	result := probe(ctx, cfg, budgets, source, kind, inst)
	if kind != listProbe || result.Outcome != OutcomeResolved {
		return result.Outcome, ""
	}
	for _, library := range result.Libraries {
		if library.ID == inst.LibKeyLibraryID {
			return OutcomeResolved, library.Name
		}
	}
	return OutcomeNotFound, ""
}

func probe(ctx context.Context, cfg config.Config, budgets Budgets, source config.Source, kind string, inst config.Institution) probeResult {
	if !source.Enabled {
		return probeResult{Outcome: OutcomeOff}
	}
	source.APIKey = strings.TrimSpace(source.APIKey)
	if kind != linkProbe && source.APIKey == "" {
		return probeResult{Outcome: OutcomeNoKey}
	}
	id := inst.LibKeyLibraryID
	if kind == listProbe {
		id = 0 // One directory per partner key, shared across setup and profiles.
	}
	fingerprint := sha256.Sum256([]byte(fmt.Sprintf("%s:%s:%d:%s:%s", kind, budget.IdentityFor(source), id, source.BaseURLForDev, probeDOI)))
	path := filepath.Join(cfg.DataDir, fmt.Sprintf("libkey-%x.json", fingerprint[:16]))
	if cfg.DataDir != "" {
		if cached, ok := readProbe(path, kind, source.APIKey); ok {
			return cached
		}
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	policy := fetch.DefaultPolicy()
	policy.AllowHTTPLoopback = cfg.Fetch.AllowHTTPLoopback
	policy.MaxBytes = maxListBytes
	client, err := fetch.NewSecureHTTPClientNoRedirect(policy, nil, fetch.MetadataTransport(source.DisableKeepAlives()))
	if err != nil {
		return probeResult{Outcome: OutcomeUnavailable}
	}
	if err := budgets.Acquire(ctx, config.SourceLibKey, source, 0); err != nil {
		var deferred *budget.ErrDeferred
		var exceeded *budget.ErrExceeded
		if errors.As(err, &deferred) || errors.As(err, &exceeded) {
			return probeResult{Outcome: OutcomeRateLimited}
		}
		return probeResult{Outcome: OutcomeUnavailable}
	}
	r := NewRouter(Options{Client: client, Budgets: budgets})
	var result probeResult
	if kind == articleProbe {
		result.Outcome = r.request(ctx, inst, source, work.Work{DOI: probeDOI}).Outcome
	} else {
		result = r.probeEndpoint(ctx, source, kind, id)
	}
	// A transient failure should not mask a repair or extend Retry-After.
	if cfg.DataDir != "" && result.Outcome == OutcomeResolved {
		writeProbe(path, result)
	}
	return result
}

func (r *Router) probeEndpoint(ctx context.Context, source config.Source, kind string, id int64) probeResult {
	base := strings.TrimRight(source.BaseURLForDev, "/")
	var endpoint string
	if kind == linkProbe {
		if base == "" {
			base = "https://libkey.io"
		}
		endpoint = fmt.Sprintf("%s/libraries/%d/%s", base, id, probeDOI)
	} else {
		if base == "" {
			base = defaultBaseURL
		}
		endpoint = base + "/libraries?filter%5Blibkey_subscription_status%5D=active"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return probeResult{Outcome: OutcomeUnavailable}
	}
	if kind == listProbe {
		req.Header.Set("Authorization", "Bearer "+source.APIKey)
		req.Header.Set("Accept", "application/json")
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return probeResult{Outcome: OutcomeUnavailable}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusTooManyRequests:
		now := r.now()
		_ = r.budgets.Defer(ctx, config.SourceLibKey, source, now.Add(rateLimitWait(resp.Header.Get("Retry-After"), now)))
		return probeResult{Outcome: OutcomeRateLimited}
	case http.StatusUnauthorized, http.StatusForbidden:
		if kind == listProbe {
			return probeResult{Outcome: OutcomeCredentialRejected}
		}
	case http.StatusOK:
		if kind == listProbe {
			return decodeDirectory(resp.Body, source.APIKey)
		}
		return probeResult{Outcome: OutcomeResolved}
	case 301, 302, 303, 307, 308:
		if kind == linkProbe && resp.Header.Get("Location") != "" {
			return probeResult{Outcome: OutcomeResolved}
		}
	}
	return probeResult{Outcome: OutcomeUnavailable}
}

func decodeDirectory(body io.Reader, token string) probeResult {
	var result probeResult
	data, err := io.ReadAll(io.LimitReader(body, maxListBytes+1))
	if err != nil || len(data) > maxListBytes || json.Unmarshal(data, &result) != nil || result.Libraries == nil {
		return probeResult{Outcome: OutcomeInvalidResponse}
	}
	guard := routePolicy{token: token}
	valid := result.Libraries[:0]
	for _, library := range result.Libraries {
		name := strings.TrimSpace(library.Name)
		if library.ID <= 0 || name == "" || len(name) > 512 || guard.carriesToken(name) ||
			strings.Contains(name, "://") || strings.IndexFunc(name, unsafeNameRune) >= 0 {
			continue
		}
		library.Name = strings.Join(strings.Fields(name), " ")
		u, err := url.Parse(library.Homepage)
		library.Homepage = ""
		if err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil && !guard.carriesToken(u.String()) {
			library.Homepage = u.Scheme + "://" + u.Host
		}
		valid = append(valid, library)
	}
	if len(valid) == 0 && len(result.Libraries) != 0 {
		return probeResult{Outcome: OutcomeInvalidResponse}
	}
	return probeResult{Outcome: OutcomeResolved, Libraries: valid}
}

func unsafeNameRune(r rune) bool {
	return unicode.IsControl(r) || (!unicode.IsPrint(r) && !unicode.IsSpace(r))
}

func readProbe(path, kind, token string) (probeResult, bool) {
	file, err := os.Open(path)
	if err != nil {
		return probeResult{}, false
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || time.Since(info.ModTime()) < 0 || time.Since(info.ModTime()) >= 24*time.Hour {
		return probeResult{}, false
	}
	if kind == listProbe {
		result := decodeDirectory(file, token)
		return result, result.Outcome == OutcomeResolved
	}
	var result probeResult
	ok := json.NewDecoder(io.LimitReader(file, 1024)).Decode(&result) == nil && result.Outcome == OutcomeResolved
	return result, ok
}

// Cache failures do not change a good provider answer. Rename a private file
// so a concurrent reader sees either the previous complete answer or the new one.
func writeProbe(path string, result probeResult) {
	file, err := os.CreateTemp(filepath.Dir(path), ".libkey-*")
	if err != nil {
		return
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(result)
	if file.Close() == nil && err == nil {
		_ = os.Rename(file.Name(), path)
	}
}
