// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

// Package accessgap reports, journal by journal, the papers a researcher's
// institutional access did not cover. It reads the local store only.
//
// Two outcomes count, and they are kept apart because they prove different
// things. Refused: the library's route was tried and gave no entitled full
// text. NotAsked: no open copy was found and no library route was tried
// (conservative mode, or no resolver configured), which says nothing about
// what the library holds. Transient failures, identity problems, user choices,
// jobs still waiting for a person, and browser_rejected (the browser dropped
// the handoff without a provider reason) are evidence of neither.
package accessgap

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"papio/internal/cite"
	"papio/internal/job"
	"papio/internal/store"
	"papio/internal/work"
)

// Evidence values of a Gap.
const (
	Refused  = "library_refused"
	NotAsked = "library_not_asked"
)

const (
	// JournalLimitDefault and JournalLimitMax bound one page of journals.
	JournalLimitDefault = 20
	JournalLimitMax     = 200
	// WorksPageMax bounds one page of works, well inside the IPC result cap.
	WorksPageMax = 100
)

// Gap is one paper the user's access did not cover under one resolver profile.
type Gap struct {
	JobID            string     `json:"job_id"`
	Work             work.Work  `json:"work"`
	Venue            work.Venue `json:"venue"`
	Resolver         string     `json:"resolver"`
	Evidence         string     `json:"evidence"`
	Reason           string     `json:"reason"`
	DocumentDelivery bool       `json:"document_delivery"`
}

// Record projects the gap into a citation, with its journal.
func (g Gap) Record() cite.Record {
	record := cite.FromWork(g.Work)
	record.Container, record.ISSN = g.Venue.Container, g.Venue.ISSN
	return record
}

// ReasonCount is one job outcome and how many papers had it.
type ReasonCount struct {
	Reason string `json:"reason"`
	Papers int    `json:"papers"`
}

// YearBucket counts the papers published in one decade. From and To are both
// zero for papers whose year is unknown.
type YearBucket struct {
	From             int `json:"from"`
	To               int `json:"to"`
	Papers           int `json:"papers"`
	LibraryRefused   int `json:"library_refused"`
	LibraryNotAsked  int `json:"library_not_asked"`
	DocumentDelivery int `json:"document_delivery"`
}

// Journal is one journal's gaps under one resolver profile. Journal and ISSN
// are empty when no source has named the journal; DOIPrefix then says which
// registrant the papers share, when they have a DOI.
type Journal struct {
	Journal          string        `json:"journal"`
	ISSN             string        `json:"issn"`
	DOIPrefix        string        `json:"doi_prefix"`
	Resolver         string        `json:"resolver"`
	Papers           int           `json:"papers"`
	LibraryRefused   int           `json:"library_refused"`
	LibraryNotAsked  int           `json:"library_not_asked"`
	DocumentDelivery int           `json:"document_delivery"`
	Reasons          []ReasonCount `json:"reasons"`
	Years            []YearBucket  `json:"years"`
	ExampleJobID     string        `json:"example_job_id"`
}

// Works returns one Gap per distinct work and resolver profile, newest first.
// Several jobs for one work count once, by its newest gap. A work papio later
// obtained under the same profile is no longer a gap, except when it came
// through document delivery: the library then had to borrow it.
func Works(ctx context.Context, s *store.Store, refusedOnly bool) ([]Gap, error) {
	rows, err := s.DB().QueryContext(ctx, `
		WITH observed AS (
			SELECT j.id, j.work_request_id, j.state, j.policy_json, j.created_at,
			       COALESCE(j.terminal_reason, '') AS terminal_reason,
			       (j.delivery_request_id IS NOT NULL
			        OR EXISTS (SELECT 1 FROM delivery_requests d WHERE d.job_id = j.id)
			        OR EXISTS (SELECT 1 FROM human_actions a WHERE a.job_id = j.id AND a.kind = ?)) AS delivery
			FROM jobs j
			WHERE j.forgotten_at IS NULL
		)
		SELECT o.id, o.state, o.policy_json, o.terminal_reason, o.delivery,
		       (o.delivery AND EXISTS (SELECT 1 FROM delivery_requests d
		          WHERE (d.job_id = o.id OR d.id = (SELECT delivery_request_id FROM jobs WHERE id = o.id))
		            AND d.state = 'fulfilled')),
		       (o.delivery AND EXISTS (SELECT 1 FROM events e
		          WHERE e.job_id = o.id AND e.kind = 'browser.no_entitlement_requeue')),
		       (o.state = 'unavailable' AND EXISTS (SELECT 1 FROM events e
		          WHERE e.job_id = o.id AND e.kind = 'delivery.route_discovered')),
		       COALESCE(w.title, ''), COALESCE(w.authors_json, ''), COALESCE(w.year, 0),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'doi'), ''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'pmid'), ''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'pmcid'), ''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'arxiv'), ''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'isbn'), ''),
		       COALESCE((SELECT value FROM identifiers WHERE work_request_id = w.id AND kind = 'openalex'), ''),
		       COALESCE(v.container, ''), COALESCE(v.issn, '')
		FROM observed o
		JOIN work_requests w ON w.id = o.work_request_id
		LEFT JOIN work_request_venues v ON v.work_request_id = w.id
		WHERE o.state IN ('unavailable', 'ready', 'imported') OR o.delivery
		ORDER BY o.created_at DESC, o.id DESC`, job.ActionKindDocumentDelivery)
	if err != nil {
		return nil, fmt.Errorf("reading access gaps: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []Gap{}
	seen := make(map[string]int)          // identity and profile -> index in out, -1 when obtained
	venues := make(map[string]work.Venue) // identity -> best observation on any of its jobs
	for rows.Next() {
		var gap Gap
		var state, policyJSON, terminal, authorsJSON string
		var fulfilled, refusedBeforeDelivery, deliveryDiscovered bool
		if err := rows.Scan(&gap.JobID, &state, &policyJSON, &terminal, &gap.DocumentDelivery,
			&fulfilled, &refusedBeforeDelivery, &deliveryDiscovered,
			&gap.Work.Title, &authorsJSON, &gap.Work.Year, &gap.Work.DOI, &gap.Work.PMID, &gap.Work.PMCID,
			&gap.Work.ArXiv, &gap.Work.ISBN, &gap.Work.OpenAlex, &gap.Venue.Container, &gap.Venue.ISSN); err != nil {
			return nil, err
		}
		if authorsJSON != "" {
			if err := json.Unmarshal([]byte(authorsJSON), &gap.Work.Authors); err != nil {
				return nil, fmt.Errorf("job %s authors: %w", gap.JobID, err)
			}
		}
		var policy job.Policy
		if err := json.Unmarshal([]byte(policyJSON), &policy); err != nil {
			return nil, fmt.Errorf("job %s policy: %w", gap.JobID, err)
		}
		gap.Resolver = policy.Resolver
		if gap.Resolver == "" {
			gap.Resolver = "default"
		}
		identity := cite.FromWork(gap.Work).Identity()
		venues[identity] = venues[identity].Prefer(gap.Venue)

		obtained := (state == job.StateReady || state == job.StateImported) && !fulfilled
		switch reason := job.TerminalReason(terminal); {
		case obtained:
		case refusedBeforeDelivery:
			gap.Evidence, gap.Reason = Refused, string(job.TerminalReasonNoEntitlement)
		case state != job.StateUnavailable:
		case reason == job.TerminalReasonNoEntitlement:
			gap.Evidence, gap.Reason = Refused, terminal
		case reason == job.TerminalReasonDocumentDeliveryAvailable:
			gap.Evidence, gap.Reason, gap.DocumentDelivery = Refused, terminal, true
		case reason == job.TerminalReasonNoLegalCandidates:
			gap.Evidence, gap.Reason = NotAsked, terminal
		}
		if !obtained && gap.Evidence == "" {
			continue
		}
		gap.DocumentDelivery = gap.DocumentDelivery || deliveryDiscovered
		key := gap.Resolver + "\x00" + identity
		if held, ok := seen[key]; ok {
			// A later no-library pass does not undo an earlier refusal.
			if held >= 0 && out[held].Evidence == NotAsked && gap.Evidence == Refused {
				out[held] = gap
			}
			continue
		}
		if obtained {
			seen[key] = -1
			continue
		}
		seen[key] = len(out)
		out = append(out, gap)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	kept := out[:0]
	for _, gap := range out {
		if refusedOnly && gap.Evidence != Refused {
			continue
		}
		gap.Venue = venues[cite.FromWork(gap.Work).Identity()]
		kept = append(kept, gap)
	}
	return kept, nil
}

// Journals groups gaps by resolver profile and journal, most library refusals
// first. The ISSN decides when a source gave one; a title-only observation
// joins the ISSN its normalized title names, if exactly one does.
func Journals(gaps []Gap) []Journal {
	issnByTitle := make(map[string]string)
	for _, gap := range gaps {
		title := titleKey(gap.Venue.Container)
		if title == "" || gap.Venue.ISSN == "" {
			continue
		}
		if held, ok := issnByTitle[title]; ok && held != gap.Venue.ISSN {
			issnByTitle[title] = "" // ambiguous title: never guess
			continue
		}
		issnByTitle[title] = gap.Venue.ISSN
	}
	type group struct {
		Journal
		reasons map[string]int
		years   map[int]*YearBucket
	}
	groups := make(map[string]*group)
	for _, gap := range gaps {
		issn, title := gap.Venue.ISSN, titleKey(gap.Venue.Container)
		if issn == "" {
			issn = issnByTitle[title]
		}
		prefix, key := "", ""
		switch {
		case issn != "":
			key = "issn:" + issn
		case title != "":
			key = "title:" + title
		default:
			prefix, _, _ = strings.Cut(gap.Work.DOI, "/")
			key = "prefix:" + prefix
		}
		key = gap.Resolver + "\x00" + key
		g := groups[key]
		if g == nil {
			g = &group{
				Journal: Journal{ISSN: issn, DOIPrefix: prefix, Resolver: gap.Resolver, ExampleJobID: gap.JobID},
				reasons: make(map[string]int), years: make(map[int]*YearBucket),
			}
			groups[key] = g
		}
		if g.Journal.Journal == "" {
			g.Journal.Journal = gap.Venue.Container
		}
		from, to := 0, 0
		if gap.Work.Year > 0 {
			from = gap.Work.Year / 10 * 10
			to = from + 9
		}
		bucket := g.years[from]
		if bucket == nil {
			bucket = &YearBucket{From: from, To: to}
			g.years[from] = bucket
		}
		g.Papers++
		bucket.Papers++
		if gap.Evidence == Refused {
			if g.LibraryRefused == 0 {
				g.ExampleJobID = gap.JobID // prefer an example of the stronger evidence
			}
			g.LibraryRefused++
			bucket.LibraryRefused++
		} else {
			g.LibraryNotAsked++
			bucket.LibraryNotAsked++
		}
		if gap.DocumentDelivery {
			g.DocumentDelivery++
			bucket.DocumentDelivery++
		}
		g.reasons[gap.Reason]++
	}
	out := make([]Journal, 0, len(groups))
	for _, g := range groups {
		for reason, papers := range g.reasons {
			g.Reasons = append(g.Reasons, ReasonCount{Reason: reason, Papers: papers})
		}
		sort.Slice(g.Reasons, func(i, j int) bool {
			if g.Reasons[i].Papers != g.Reasons[j].Papers {
				return g.Reasons[i].Papers > g.Reasons[j].Papers
			}
			return g.Reasons[i].Reason < g.Reasons[j].Reason
		})
		for _, bucket := range g.years {
			g.Years = append(g.Years, *bucket)
		}
		sort.Slice(g.Years, func(i, j int) bool { return g.Years[i].From < g.Years[j].From })
		out = append(out, g.Journal)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		switch {
		case a.LibraryRefused != b.LibraryRefused:
			return a.LibraryRefused > b.LibraryRefused
		case a.Papers != b.Papers:
			return a.Papers > b.Papers
		case a.Journal != b.Journal:
			return a.Journal < b.Journal
		case a.ISSN != b.ISSN:
			return a.ISSN < b.ISSN
		case a.DOIPrefix != b.DOIPrefix:
			return a.DOIPrefix < b.DOIPrefix
		default:
			return a.Resolver < b.Resolver
		}
	})
	return out
}

// titleKey folds case, spacing, a leading article and "&" so two sources'
// spellings of one journal title meet.
func titleKey(title string) string {
	key := strings.Join(strings.Fields(strings.ReplaceAll(strings.ToLower(title), "&", " and ")), " ")
	return strings.TrimPrefix(key, "the ")
}

// EffectiveJournalLimit resolves the public journals page limit.
func EffectiveJournalLimit(limit int) int {
	switch {
	case limit == 0:
		return JournalLimitDefault
	case limit < 1:
		return 1
	case limit > JournalLimitMax:
		return JournalLimitMax
	default:
		return limit
	}
}
