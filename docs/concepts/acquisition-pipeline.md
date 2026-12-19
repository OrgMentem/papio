# Acquisition pipeline

An acquisition is a job: it turns a request into a validated PDF, or
records why that did not happen. *papio* keeps the request separate from the
eventual zotio export, so a finished acquisition is not rewritten by a later
preview or apply.

## How work is saved

A local database stores each request and its identifiers, the policy in force
when it ran, its current state, the chosen candidate, the resulting file, and (if
it ended) why. Companion records track each source lookup and download attempt,
candidate observations, human decisions, a full event history, exports, and
per-source budgets. Sensitive browser and credential material is never stored:
cookies, page contents, screenshots, and secret-bearing URL values stay out of the database.

Each step is recorded so it happens once, even if repeated. If *papio* is
interrupted, an unfinished job resumes from its last saved point instead of
downloading again.

## Resolution and selection

Sources return candidates, not decisions. Free and identifier-based lookups can
run at the same time within their limits, but their results are ranked by one
fixed set of rules:

1. Identity confidence; an explicit mismatch rejects the candidate.
2. Legitimate access basis and user policy.
3. Requested or default version preference.
4. Directness and historical source reliability.
5. Reuse-license clarity.
6. Monetary cost and quota impact.
7. Stable source tie-breaker.

*papio* does not accept the first URL it sees. It gathers candidates, downloads
them in ranked order, validates each result, and moves on after a failed or
invalid one.

*papio* tries sources in this order:

1. Files *papio* has already validated for the same work.
2. Identifier-native open sources: arXiv, PubMed Central/Europe PMC where applicable.
3. Unpaywall OA locations.
4. OpenAlex work locations, with account-keyed capacity when `sources.openalex` credentials are configured.
5. CORE and other identifier-native repositories with configured API keys/terms.
6. Crossref full-text/TDM links only when the specific publisher/API credential and use are configured; a link is metadata, not entitlement.
7. Open-access sibling versions (off by default; set
   `sibling_title_search = true` under `[sources.openalex]`; each search costs 10 credits, see the [config reference](../reference/config-reference.md)): when the requested
   identifier itself yields no legal candidate, OpenAlex is searched for the same work under another
   DOI (a preprint or repository copy) with strict title, year, and author
   matching — a paywalled paper with a free SSRN or arXiv copy is fetched
   from there instead of parking.
8. Institution OpenURL.
9. Document-delivery/controlled-loan/manual action when no entitled candidate exists.

Institutional access starts with your library's OpenURL resolver, not a guessed
publisher login. See [browser handoff](browser-handoff.md) for the
user-controlled institutional path and [configuration reference](../reference/config-reference.md)
for access policy and source settings.

## Fetch, quarantine, and validation

A fetch is constrained by source-specific host policy, a redirect cap, deadlines, a
response-size cap, and retry budget. Redirects are resolved and validated;
authorization headers do not cross hosts. The response streams to a
same-filesystem quarantine file, with both early `Content-Length` enforcement
and independent byte counting. HTML, audio, JSON, and login pages are rejected
before adoption; a PDF, a generic file download, or an unlabeled response is only
provisionally accepted.

Validation decides whether the quarantined file can become a permanent, trusted
PDF. *papio* checks its structure, size and content hash, page count, text, and
whether it matches the requested work. Conflicting identity is rejected; ambiguous identity moves
to review rather than being silently accepted. Read [validation and
provenance](validation-and-provenance.md) for the complete acceptance and
provenance record.

## Job lifecycle

```mermaid
stateDiagram-v2
    [*] --> queued
    queued --> resolving
    resolving --> fetching
    resolving --> ready: validated cache hit
    fetching --> validating
    validating --> ready
    ready --> imported

    resolving --> awaiting_human
    fetching --> awaiting_human
    awaiting_human --> resolving
    awaiting_human --> fetching

    resolving --> retry_wait
    fetching --> retry_wait
    retry_wait --> resolving
    retry_wait --> fetching

    resolving --> needs_review
    fetching --> needs_review
    needs_review --> resolving
    needs_review --> fetching
    needs_review --> cancelled

    resolving --> unavailable
    fetching --> unavailable
    resolving --> failed
    fetching --> failed
    resolving --> cancelled
    fetching --> cancelled
```

`ready` and `imported` are the acquisition's terminal states. A job that
reaches `ready` holds a validated PDF; its only further transition is to
`imported`, recorded once the corresponding zotio export completes, which is
itself terminal. A retryable outcome enters `retry_wait` before resolution or
fetching resumes. `awaiting_human` represents a required user action;
`needs_review` preserves ambiguity for an explicit decision. `unavailable`,
`failed`, and `cancelled` end the current acquisition path without a file.
