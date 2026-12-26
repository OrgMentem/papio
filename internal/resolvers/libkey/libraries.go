// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package libkey

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strings"
	"unicode"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
	"golang.org/x/text/unicode/norm"

	"papio/internal/budget"
	"papio/internal/config"
	"papio/internal/store"
)

// Library retains only the public directory fields used by setup and doctor.
type Library struct {
	ID       int64  `json:"id"`
	Name     string `json:"name"`
	Homepage string `json:"homepageUrl"`
}

// Libraries asks for active subscriptions with the resolved partner key. Init
// has no daemon budget manager; share its durable gate and request ledger.
func Libraries(ctx context.Context, cfg config.Config, source config.Source) ([]Library, error) {
	unavailable := errors.New("LibKey library list unavailable")
	if !source.Enabled || strings.TrimSpace(source.APIKey) == "" || cfg.DataDir == "" {
		return nil, unavailable
	}
	ctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	db, err := store.Open(ctx, cfg.DataDir)
	if err != nil {
		return nil, unavailable
	}
	defer db.Close()
	result := probe(ctx, cfg, budget.New(db), source, listProbe, config.Institution{})
	if result.Outcome != OutcomeResolved {
		return nil, unavailable
	}
	return result.Libraries, nil
}

// MatchLibraries returns all ties at the strongest matching level. An empty
// name must never make every directory entry a substring match.
func MatchLibraries(libraries []Library, name, homepage string) []Library {
	name = normalizedName(name)
	domain := libraryDomain(homepage)
	var matches []Library
	best := 0
	for _, library := range libraries {
		candidate := normalizedName(library.Name)
		rank := 0
		switch {
		case name != "" && name == candidate:
			rank = 3
		case best < 3 && domain != "" && domain == libraryDomain(library.Homepage):
			rank = 2
		case best < 2 && name != "" && strings.Contains(candidate, name):
			rank = 1
		default:
			continue
		}
		if rank > best {
			best, matches = rank, matches[:0]
		}
		matches = append(matches, library)
	}
	return matches
}

func normalizedName(name string) string {
	folded := strings.Map(func(r rune) rune {
		switch {
		case unicode.Is(unicode.Mn, r):
			return -1
		case unicode.IsLetter(r), unicode.IsNumber(r):
			return unicode.ToLower(r)
		default:
			return ' '
		}
	}, norm.NFD.String(name))
	return strings.Join(strings.Fields(folded), " ")
}

func libraryDomain(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") {
		return ""
	}
	host, err := idna.Lookup.ToASCII(strings.TrimSuffix(u.Hostname(), "."))
	if err != nil || net.ParseIP(host) != nil {
		return ""
	}
	domain, _ := publicsuffix.EffectiveTLDPlusOne(host)
	return domain
}
