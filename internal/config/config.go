// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.
// Package config loads ~/.config/papio/config.toml. The access mode is an
// explicit first-run choice: acquisition refuses to run without one (no silent
// automation default). Every job snapshots the policy it ran under.
package config

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"papio/internal/acquisitionagent"
	"papio/internal/bibparse"
	"papio/internal/credential"
	"papio/internal/protocol"
	"papio/internal/routes"

	toml "github.com/pelletier/go-toml/v2"
	"golang.org/x/net/idna"
)

// Access modes (stack plan "Access profiles").
const (
	ModeConservative = "conservative"
	ModeAssisted     = "assisted"
	ModeDelegated    = "delegated"
)

// Source names used across config, budgets, and resolver registry. The order
// here is sourceCatalog's order, which is normative: filtered to the
// acquisition role it is the resolver chain's priority order, and
// internal/bootstrap's entry list and internal/bench's fixture-backed overlay
// both derive their order from it.
const (
	SourceArXiv            = "arxiv"
	SourceEuropePMC        = "europepmc"
	SourceUnpaywall        = "unpaywall"
	SourceOpenAlex         = "openalex"
	SourceSemanticScholar  = "semanticscholar"
	SourceCORE             = "core"
	SourceCrossrefTDM      = "crossref_tdm"
	SourceCrossrefMetadata = "crossref_metadata"
	SourceRetractionWatch  = "retraction_watch"
	SourceOpenAIRE         = "openaire"
	SourceOpenBooks        = "open_books"
	SourceLibKey           = "libkey"
	SourcePubMed           = "pubmed"
)

// SourceRole is one job papio wires a source into, carried as a bit set in a
// catalog row. A source declares every role it plays, and every role has
// exactly one production constructor site. Tests in the package that owns the
// wiring compare the declared roles against that wiring in both directions, so
// a declared role with no constructor and a constructor with no declared role
// both fail — which is what keeps one catalog row plus one constructor per role
// the whole edit surface for adding a source.
//
// Roles are deliberately declarative data only: papio never constructs a
// provider by reflection, dynamic loading, or a name read from config.
type SourceRole uint8

const (
	// RoleAcquisitionResolver joins the acquisition resolver chain, in catalog
	// order (internal/bootstrap/bootstrap.go:resolverEntries). Enablement for
	// this role is sources.<name>.enabled.
	RoleAcquisitionResolver SourceRole = 1 << iota
	// RoleDiscoveryBackend can serve search and watches
	// (internal/bootstrap/bootstrap.go:discoverySources). Enablement for this
	// role is selection in discovery.sources, which is independent of
	// sources.<name>.enabled — see discoveryPolicy's rationale.
	RoleDiscoveryBackend
	// RoleMetadataEnricher supplies metadata enrichment
	// (internal/bootstrap/bootstrap.go's Service.MetadataEnrichers wiring).
	RoleMetadataEnricher
	// RoleRetractionSource feeds the retraction sentinel
	// (internal/bootstrap/bootstrap.go's retraction.New wiring).
	RoleRetractionSource
	// RoleInstitutionRouter answers what one institution's library offers for a
	// work after open access is exhausted (internal/bootstrap/bootstrap.go's
	// Service.LibKey wiring). It acts only for a profile that selects it, so
	// sources.<name>.enabled alone sends nothing.
	RoleInstitutionRouter
)

// has reports whether r declares role.
func (r SourceRole) has(role SourceRole) bool { return r&role != 0 }

// sourceCatalogEntry is one implemented source: its [sources.*] key, the roles
// papio wires it into, and the values Default() ships for it. Holding all three
// in one row is the point — the name set validate() fails closed against, the
// shipped defaults, and the wiring roles cannot drift apart when they are the
// same row.
type sourceCatalogEntry struct {
	Name    string
	Roles   SourceRole
	Default Source
}

// sourceCatalog is the exhaustive catalog of implemented sources, in wiring
// order. It is the single authority for four things that used to be four
// parallel lists: the [sources.*] keys papio understands, the error text that
// names them, the shipped [sources.*] baseline, and each source's roles.
//
// validate() fails closed against it, so a misspelled or reserved-but-
// unimplemented source name is a startup error instead of a silently ignored
// no-op (see the discovery.sources and validateLibrary rationale below).
var sourceCatalog = []sourceCatalogEntry{
	{Name: SourceArXiv, Roles: RoleAcquisitionResolver | RoleDiscoveryBackend, Default: Source{Enabled: true, RatePerSec: 1, Burst: 1}},
	{Name: SourceEuropePMC, Roles: RoleAcquisitionResolver, Default: Source{Enabled: true, RatePerSec: 2, Burst: 2}},
	{Name: SourceUnpaywall, Roles: RoleAcquisitionResolver, Default: Source{Enabled: true, RatePerSec: 1, Burst: 1}},
	// OpenAlex is the one provider papio uses in three roles against one
	// keyed daily allowance, which is why its credit fuse ships armed:
	// DailyCreditFraction is non-zero in the baseline so the fuse is not
	// inert on first install (papio init and Load's Default() overlay both
	// depend on that). It ships enabled: the resolver needs a contact email
	// and refuses before any request without one, exactly like Unpaywall, so
	// a missing email parks the source instead of failing jobs.
	{Name: SourceOpenAlex, Roles: RoleAcquisitionResolver | RoleDiscoveryBackend | RoleMetadataEnricher, Default: Source{Enabled: true, RatePerSec: 2, Burst: 2, DailyCreditFraction: DefaultDailyCreditFraction}},
	{Name: SourceSemanticScholar, Roles: RoleAcquisitionResolver | RoleDiscoveryBackend, Default: Source{Enabled: true, RatePerSec: 1, Burst: 1}},
	{Name: SourceCORE, Roles: RoleAcquisitionResolver, Default: Source{Enabled: false, RatePerSec: 0.4, Burst: 1}},
	{Name: SourceCrossrefTDM, Roles: RoleAcquisitionResolver, Default: Source{Enabled: false, RatePerSec: 1, Burst: 1}},
	{Name: SourceCrossrefMetadata, Roles: RoleMetadataEnricher, Default: Source{Enabled: true, RatePerSec: 1, Burst: 1}},
	{Name: SourceRetractionWatch, Roles: RoleRetractionSource, Default: Source{Enabled: true, RatePerSec: 1, Burst: 1}},
	// OpenAIRE publishes two ceilings, and papio paces to whichever tier the
	// request is actually made in (see ADR-0024: never to a response header,
	// which reports the authenticated ceiling even to keyless callers).
	// Keyless is 60 requests/hour, so the shipped rate spends 57.6 of them;
	// EffectiveSourcePolicy raises this row only when client credentials move
	// the source to the authenticated tier.
	{Name: SourceOpenAIRE, Roles: RoleAcquisitionResolver, Default: Source{Enabled: true, RatePerSec: OpenAIREKeylessRatePerSec, Burst: 1}},
	// open_books is the one source keyed on an ISBN, and only for a work whose
	// sole strong identifier is that ISBN (work.Work.OpenBooksEligible), so it
	// never runs for a DOI, PMID, arXiv or OpenAlex request. It reads public
	// open-access repositories with no credential, and ships on because an
	// ISBN-only work otherwise has no automatic route at all. Pacing is
	// deliberately slow: a lookup costs up to three requests per repository
	// and the repositories are small public services, not commercial APIs.
	{Name: SourceOpenBooks, Roles: RoleAcquisitionResolver, Default: Source{Enabled: true, RatePerSec: 0.5, Burst: 1}},
	// Only profiles that explicitly select api mode use the institutional router.
	{Name: SourceLibKey, Roles: RoleInstitutionRouter, Default: Source{Enabled: true, RatePerSec: 2, Burst: 2}},
	// pubmed only searches: it holds records, not PDFs, and the acquisition
	// resolvers already take the PMIDs it finds. Its one role is selected in
	// discovery.sources, so enabled ships false and changes nothing. The rate
	// is the keyless tier; EffectiveSourcePolicy raises it for an API key.
	{Name: SourcePubMed, Roles: RoleDiscoveryBackend, Default: Source{Enabled: false, RatePerSec: PubMedKeylessRatePerSec, Burst: PubMedKeylessBurst}},
}

// validSourceNames indexes sourceCatalog by name for validate(), which runs
// once per configured [sources.*] key.
var validSourceNames = func() map[string]SourceRole {
	names := make(map[string]SourceRole, len(sourceCatalog))
	for _, entry := range sourceCatalog {
		names[entry.Name] = entry.Roles
	}
	return names
}()

// SourceNames enumerates every implemented source, sorted, so a caller that
// must visit all of them reads the same authority validate() rejects against
// rather than keeping its own list to fall out of date.
func SourceNames() []string {
	names := catalogNames()
	sort.Strings(names)
	return names
}

// SourcesInRole names every catalog source that declares role, in catalog
// order. The order is the contract for RoleAcquisitionResolver: it is the
// resolver chain's priority order, so a caller that builds part of that chain
// (the benchmark's fixture-backed overlay) reproduces production precedence
// instead of restating it.
func SourcesInRole(role SourceRole) []string {
	names := make([]string, 0, len(sourceCatalog))
	for _, entry := range sourceCatalog {
		if entry.Roles.has(role) {
			names = append(names, entry.Name)
		}
	}
	return names
}

// removedSourceNames are names papio shipped in Default() at some point and no
// longer implements. Every config written by `papio init` or `papio config
// save` before the removal lists them, so rejecting one would make the whole
// file unparseable on upgrade — for a name that was already an inert no-op.
// They are therefore accepted and dropped on load, which preserves behaviour
// exactly and lets the next `papio config save` rewrite the file without them.
// Unknown names that were never ours stay a hard error: a silently ignored
// typo suppresses an acquisition route the user asked for.
var removedSourceNames = map[string]bool{
	// Reserved end-to-end (const, defaults row, resolver priority rank, docs)
	// but no adapter was ever written, so enabling it never did anything.
	"openalex_content": true,
}

// removedFieldKeys are config keys a released papio accepted and this build
// no longer reads. A config written for that release may still set one, so
// rejecting it would make the whole file unparseable on upgrade. Load accepts
// and drops them, naming each in Config.IgnoredKeys so doctor can say so, and
// Save never writes them again. Every other unknown key stays a hard error.
var removedFieldKeys = map[string]bool{
	// The separately built macOS helper that saved a PDF from Firefox's viewer.
	// The extension now saves that PDF itself (ADR-0029, 2026-09-24).
	"browser.native_viewer_helper": true,
}

// validSourceNamesList renders the catalog for error messages, in catalog
// order, so the names papio accepts and the names it advertises are one list.
var validSourceNamesList = strings.Join(catalogNames(), ", ")

// catalogNames lists every catalog name in catalog order.
func catalogNames() []string {
	names := make([]string, 0, len(sourceCatalog))
	for _, entry := range sourceCatalog {
		names = append(names, entry.Name)
	}
	return names
}

var validNotifyCategoryNames = map[string]bool{
	"request_outcome":  true,
	"decision_opened":  true,
	"decision_pending": true,
	"completion_batch": true,
	"discovery_new":    true,
	"integrity_notice": true,
	"system_degraded":  true,
}

// DefaultDailyCreditFraction is the shipped OpenAlex daily fuse fraction when
// the operator does not override daily_credit_fraction.
const DefaultDailyCreditFraction = 0.5

// Source is one resolver's policy knobs.
type Source struct {
	Enabled             bool    `toml:"enabled"`
	APIKey              string  `toml:"api_key,omitempty"`
	CredentialRef       string  `toml:"credential_ref,omitempty"`
	ClientID            string  `toml:"client_id,omitempty"`     // OpenAIRE registered service; non-expiring, unlike a personal token
	ClientSecret        string  `toml:"client_secret,omitempty"` // pairs with client_id
	RatePerSec          float64 `toml:"rate_per_sec,omitempty"`
	Burst               int     `toml:"burst,omitempty"`
	MaxCostUSD          float64 `toml:"max_cost_usd,omitempty"`          // monthly budget for paid sources
	DailyCreditFraction float64 `toml:"daily_credit_fraction,omitempty"` // daily credit fuse fraction; OpenAlex ships 0.5
	DailyCreditLimit    int     `toml:"daily_credit_limit,omitempty"`    // absolute daily credit cap; 0 = unmetered ceiling
	SiblingTitleSearch  bool    `toml:"sibling_title_search,omitempty"`  // OpenAlex fuzzy sibling title search; off by default (measured ≥138 credits per accepted artifact)
	AllowKeepAlives     bool    `toml:"allow_keep_alives,omitempty"`     // false = one connection per metadata GET (replay hygiene)
	BaseURLForDev       string  `toml:"base_url_for_dev,omitempty"`      // test/dev override; loopback only
}

// DisableKeepAlives reports whether metadata transports should disable
// connection reuse for this source. The zero value (AllowKeepAlives=false)
// means disabled, so absent config defaults to the safe replay-hygiene
// posture without pointer plumbing.
func (s Source) DisableKeepAlives() bool {
	return !s.AllowKeepAlives
}

// HasClientCredentials reports whether this source carries a registered-service
// credential pair. OpenAIRE is the only source that reads one today: its
// personal access tokens expire an hour after issue, so `api_key` cannot run
// unattended and a client id/secret exchange is the only durable path.
func (s Source) HasClientCredentials() bool {
	return strings.TrimSpace(s.ClientID) != "" && strings.TrimSpace(s.ClientSecret) != ""
}

// Fetch bounds every artifact download.
type Fetch struct {
	MaxBytes          int64 `toml:"max_bytes"`
	TimeoutSeconds    int   `toml:"timeout_seconds"`
	AllowHTTPLoopback bool  `toml:"allow_http_loopback,omitempty"` // tests/dev only
}

// HostSuppression paces the daemon away from publisher hosts that answer
// with access-control walls instead of files (ADR-0031). Thresholds below
// default to the measured cut: N kind-matching daemon failures with zero
// daemon fetch successes for the host inside the trailing window W. 429s
// never suppress; they back off per host up to RateLimitBackoffCapSeconds.
// ProbeIntervalDays bounds the revival probe to one real attempt per
// suppressed host per interval. ExcludedHosts names hosts that never
// suppress (pure redirectors such as doi.org); the zero-success gate stays
// on regardless, so this list only short-circuits the counting.
type HostSuppression struct {
	Enabled                 bool `toml:"enabled"`
	FailureThreshold        int  `toml:"failure_threshold"`
	WindowDays              int  `toml:"window_days"`
	ProbeIntervalDays       int  `toml:"probe_interval_days"`
	RateLimitBackoffCapSecs int  `toml:"rate_limit_backoff_cap_seconds"`
	// MinWallSpanHours requires the window's walls to span at least this
	// long before a host suppresses: a persistent wall, not one burst of
	// refusals from a host that serves intermittently. 0 disables the check.
	MinWallSpanHours int      `toml:"min_wall_span_hours"`
	ExcludedHosts    []string `toml:"excluded_hosts,omitempty"`
}

// DefaultHostSuppression is the shipped [host_suppression] baseline.
func DefaultHostSuppression() HostSuppression {
	return HostSuppression{
		Enabled:                 true,
		FailureThreshold:        3,
		WindowDays:              90,
		ProbeIntervalDays:       7,
		RateLimitBackoffCapSecs: 3600,
		MinWallSpanHours:        24,
		ExcludedHosts:           []string{"doi.org"},
	}
}

// validate fails closed on every knob: a threshold of zero would suppress on
// the first failure (or never probe), a negative window looks into the
// future, and an unparseable excluded host never matches anything it should.
func (h HostSuppression) validate() error {
	if h.FailureThreshold < 1 || h.FailureThreshold > 100 {
		return fmt.Errorf("host_suppression.failure_threshold must be in 1..100")
	}
	if h.WindowDays < 1 || h.WindowDays > 365 {
		return fmt.Errorf("host_suppression.window_days must be in 1..365")
	}
	if h.ProbeIntervalDays < 1 || h.ProbeIntervalDays > 90 {
		return fmt.Errorf("host_suppression.probe_interval_days must be in 1..90")
	}
	if h.RateLimitBackoffCapSecs < 60 || h.RateLimitBackoffCapSecs > 86400 {
		return fmt.Errorf("host_suppression.rate_limit_backoff_cap_seconds must be in 60..86400")
	}
	if h.MinWallSpanHours < 0 || h.MinWallSpanHours > 720 {
		return fmt.Errorf("host_suppression.min_wall_span_hours must be in 0..720")
	}
	for _, host := range h.ExcludedHosts {
		host = strings.TrimSpace(strings.ToLower(host))
		if host == "" || strings.ContainsAny(host, "/ :") {
			return fmt.Errorf("host_suppression.excluded_hosts %q must be a bare hostname", host)
		}
	}
	return nil
}

// PDF controls validation and OCR fallback.
type PDF struct {
	OCREnabled          bool    `toml:"ocr_enabled"`
	MinTextChars        int     `toml:"min_text_chars"`
	MaxOCRPages         int     `toml:"max_ocr_pages"`
	TitleMatchThreshold float64 `toml:"title_match_threshold"`
}

// Browser configures the Phase 2 ordinary-Chrome institutional handoff.
// Zero values disable the browser path entirely: no extension ID means the
// native host rejects every origin, and no OpenURL base means jobs never
// route to institutional access.
type Browser struct {
	// ExtensionID is the fixed Chrome extension ID allowed to talk to the
	// native host (32 chars, a-p). Empty disables the bridge.
	ExtensionID string `toml:"extension_id,omitempty"`
	// ExtensionIDs are additional Chrome-family (Chromium) extension IDs
	// allowed to reach the native host alongside ExtensionID — e.g. an Edge
	// Add-ons store copy or a second keyed build, which carry different IDs
	// than the Chrome Web Store package. Each is 32 chars a-p.
	ExtensionIDs []string `toml:"extension_ids,omitempty"`
	// FirefoxExtensionID is the Gecko add-on ID allowed to reach the native
	// host. Empty disables the Firefox bridge.
	FirefoxExtensionID string `toml:"firefox_extension_id,omitempty"`
	// DirectRoutesEnabled permits the daemon's packaged provider-direct URL
	// candidates to be offered once a compatible extension advertises support.
	// It defaults on; setting it false is a daemon-side kill switch.
	DirectRoutesEnabled bool `toml:"direct_routes_enabled"`
	// OpenURLBase is the default institution's OpenURL resolver base (https).
	OpenURLBase string `toml:"openurl_base_url,omitempty"`
	// ShibbolethEntityID is the default institution's Shibboleth IdP entityID;
	// empty disables federated login-routing.
	ShibbolethEntityID string `toml:"shibboleth_entity_id,omitempty"`
	// ProquestAccountID is the institution's ProQuest account id used to unlock
	// ProQuest's OpenURL link-resolver; empty disables.
	ProquestAccountID string `toml:"proquest_account_id,omitempty"`
	// OpenAthensDomain is the default institution's OpenAthens organisation
	// domain, the `<domain>` in `go.openathens.net/redirector/<domain>`. When
	// set, papio sends the DOI browser route through that redirector, which
	// signs in to the publisher with the institution's identity provider; empty
	// disables it. A bare lowercase DNS name, never a URL.
	OpenAthensDomain string `toml:"openathens_domain,omitempty"`
	// EZproxyPrefix is the default institution's EZproxy login prefix,
	// `https://<proxy-host>/login?url=` (or `qurl=`). When set, papio sends the
	// DOI browser route through that proxy; OpenAthensDomain wins when both are
	// set. Empty disables it.
	EZproxyPrefix string `toml:"ezproxy_prefix,omitempty"`
	// InstitutionName is the default institution's name as a publisher's
	// organisation search matches it. The acquisition agent may type it into
	// such a search; empty falls back to OpenAthensDomain. At most 200 code
	// points, no control characters.
	InstitutionName string `toml:"institution_name,omitempty"`
	// LibKeyMode selects the default institution's LibKey routing: "" or
	// "off" disables it; "link" routes DOI/PMID handoffs through the
	// documented keyless LibKey.io institution link ahead of the bare
	// OpenURL resolver; "api" asks Third Iron's article lookup, with a key,
	// what the library offers before any browser handoff (ADR-0016).
	LibKeyMode string `toml:"libkey_mode,omitempty"`
	// LibKeyLibraryID is the default institution's numeric Third Iron
	// library id, required when LibKeyMode is "link" or "api". It appears in
	// the institution's BrowZine/LibKey.io URL (…/libraries/<id>/…).
	LibKeyLibraryID int64 `toml:"libkey_library_id,omitempty"`
	// LibKeyAPIKey is the default institution's own Third Iron key. It
	// overrides sources.libkey for this profile (ADR-0016 Decision 2).
	LibKeyAPIKey string `toml:"libkey_api_key,omitempty"`
	// LibKeyCredentialRef selects that key from the credential store instead.
	LibKeyCredentialRef string `toml:"libkey_credential_ref,omitempty"`
	// Resolvers contains named institutional access profiles. Each named
	// profile carries its own OpenURL base and optional federated-login
	// identity, so a multi-institution user routes each job to the right
	// library. The top-level OpenURLBase / ShibbolethEntityID /
	// ProquestAccountID fields above are the implicit "default" profile.
	Resolvers map[string]Institution `toml:"resolvers,omitempty"`
	// ProfileResolvers maps opaque browser profile IDs to resolver names.
	// This is local routing policy, never evidence of a sign-in.
	ProfileResolvers map[string]string `toml:"profile_resolvers,omitempty"`
	// DefaultResolver selects the named browser resolver profile when a request
	// omits resolver. Empty preserves the historical default institution. Older
	// strict-mode daemons reject this unknown field, so config writers should
	// only emit it when talking to a daemon that supports resolver profiles.
	DefaultResolver string `toml:"default_resolver,omitempty"`
	// AdoptionRoot is the directory the browser downloads into for adoption;
	// the daemon rejects reported paths outside <root>/<job_id>/. Default:
	// <user downloads dir>/papio — it must be a "papio" directory inside the
	// browser's own download directory, because that is the only place
	// Chrome's onDeterminingFilename can steer a download to (see
	// AdoptionDirName). Setting it elsewhere disables adoption entirely, and
	// papio doctor fails on exactly that.
	AdoptionRoot string `toml:"download_adoption_root,omitempty"`
	// ActionExpirySeconds sets browser-offer expiry and the first human-action
	// reminder threshold. Subsequent reminders back off independently per action.
	ActionExpirySeconds int `toml:"action_expiry_seconds,omitempty"`
	// DocumentDelivery configures the default institution's document
	// delivery / ILL route (ADR-0017 Decision 2). Nil disables it — the
	// job falls back to the profile's plain OpenURL route.
	DocumentDelivery *DocumentDelivery `toml:"document_delivery,omitempty"`
}

// ChromiumExtensionIDs returns the deduplicated Chrome-family extension IDs
// allowed to reach the native host: the primary ExtensionID first, then any
// additional ExtensionIDs. Empty entries are dropped. Every Chromium browser
// (Chrome, Edge, Vivaldi, Brave, Opera, …) shares this same allowlist.
func (b Browser) ChromiumExtensionIDs() []string {
	seen := make(map[string]bool)
	ids := make([]string, 0, 1+len(b.ExtensionIDs))
	for _, id := range append([]string{b.ExtensionID}, b.ExtensionIDs...) {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		ids = append(ids, id)
	}
	return ids
}

// Institution is one library's institutional-access identity: its OpenURL
// link-resolver base plus the optional Shibboleth entityID and ProQuest
// account id used to auto-route provider login walls without a manual WAYF
// selection. Named institutions live in Browser.Resolvers; the default
// institution is expressed by the top-level Browser fields.
type Institution struct {
	// OpenURLBase is the institution's OpenURL resolver base (https).
	OpenURLBase string `toml:"openurl_base_url"`
	// ShibbolethEntityID is the institution's Shibboleth IdP entityID; empty
	// disables federated login-routing for this profile.
	ShibbolethEntityID string `toml:"shibboleth_entity_id,omitempty"`
	// ProquestAccountID unlocks this institution's ProQuest link-resolver;
	// empty disables the accountid append for this profile.
	ProquestAccountID string `toml:"proquest_account_id,omitempty"`
	// OpenAthensDomain is this profile's OpenAthens organisation domain; empty
	// disables the OpenAthens redirector route for this profile.
	OpenAthensDomain string `toml:"openathens_domain,omitempty"`
	// EZproxyPrefix is this profile's EZproxy login prefix; empty disables the
	// EZproxy route for this profile. OpenAthensDomain wins when both are set.
	EZproxyPrefix string `toml:"ezproxy_prefix,omitempty"`
	// InstitutionName is this profile's name as a publisher's organisation
	// search matches it; empty falls back to OpenAthensDomain.
	InstitutionName string `toml:"institution_name,omitempty"`
	// LibKeyMode selects this profile's LibKey routing: "" or "off"
	// disables it; "link" routes DOI/PMID handoffs through the keyless
	// LibKey.io institution link ahead of the bare OpenURL resolver; "api"
	// uses Third Iron's keyed article lookup (ADR-0016).
	LibKeyMode string `toml:"libkey_mode,omitempty"`
	// LibKeyLibraryID is this profile's numeric Third Iron library id,
	// required when LibKeyMode is "link" or "api".
	LibKeyLibraryID int64 `toml:"libkey_library_id,omitempty"`
	// LibKeyAPIKey is this profile's own Third Iron key; it overrides
	// sources.libkey.
	LibKeyAPIKey string `toml:"libkey_api_key,omitempty"`
	// LibKeyCredentialRef selects that key from the credential store instead.
	LibKeyCredentialRef string `toml:"libkey_credential_ref,omitempty"`
	// DocumentDelivery configures this profile's document delivery / ILL
	// route (ADR-0017 Decision 2). Nil disables it — the job falls back to
	// this profile's plain OpenURL route.
	DocumentDelivery *DocumentDelivery `toml:"document_delivery,omitempty"`
}

// UnmarshalText lets a resolver profile be written as a bare OpenURL base
// string — the shorthand `name = "https://…"` — in addition to a full
// institution table. go-toml routes scalar string values here and decodes
// tables through the struct fields normally (including DisallowUnknownFields),
// so the string form keeps pre-existing single-base resolver configs loading
// without a migration while the table form adds the per-profile login identity.
func (i *Institution) UnmarshalText(text []byte) error {
	i.OpenURLBase = string(text)
	return nil
}

// DocumentDelivery configures one institution profile's document delivery /
// ILL route: an OpenURL request form, a LibKey delivery route, or an
// institution-issued API integration (ADR-0017 Decision 2). Every credential
// here is read only by internal/delivery in the daemon — never sent to,
// stored in, or observable from the extension or the browser wire, the same
// boundary ADR-0013 draws for browser-local vs. daemon-owned state.
type DocumentDelivery struct {
	// Kind selects the delivery adapter: openurl | libkey | illiad | custom.
	// Required — papio never guesses which ILL system an institution runs
	// (ADR-0017 Decision 2).
	Kind string `toml:"kind,omitempty"`
	// BaseURL is the request form or API base (https), used for kind =
	// openurl/custom and as the ILLiad Web Platform base for kind = illiad.
	BaseURL string `toml:"base_url,omitempty"`
	// AllowedHosts restricts which hosts a prefilled request form or API
	// base may reach. An entry is a bare hostname or IP literal, with an
	// optional numeric port. An entry without a port matches its host on any
	// port; an entry with a port must match both the destination host and port.
	AllowedHosts []string `toml:"allowed_hosts,omitempty"`
	// SubmitPolicy narrows how a request may be created: never (default,
	// when empty) | prefill_only | auto_if_unconditional. It narrows what
	// the global access_mode permits, never widens it (ADR-0017 Decision 3B
	// condition 1).
	SubmitPolicy string `toml:"submit_policy,omitempty"`
	// RequestClasses lists the request classes this profile is declared
	// for. v1 recognizes only digital_journal_article (ADR-0017 Decision
	// 3A).
	RequestClasses []string `toml:"request_classes,omitempty"`
	// LegalBasis is the operator's declared legal basis for a request:
	// institution_policy | copyright_act_s49 | unknown (empty = unknown).
	// Configured, never inferred from a hostname (ADR-0017 Decision 3A).
	LegalBasis string `toml:"legal_basis,omitempty"`
	// PatronAttestation declares whether a per-request patron attestation
	// is required: not_required | standing_completed | per_request |
	// unknown (empty = unknown). standing_completed counts only when the
	// institution has confirmed a registration-time agreement covers this
	// request class — papio never infers it (ADR-0017 Decision 2).
	PatronAttestation string `toml:"patron_attestation,omitempty"`
	// PatronFeePolicy declares whether the patron is charged: zero_standard
	// | per_request | unknown (empty = unknown). Only zero_standard can
	// ever compile auto_capable (ADR-0017 Decision 3A).
	PatronFeePolicy string `toml:"patron_fee_policy,omitempty"`
	// MonthlyRequestCap bounds auto-submitted requests per month; 0 means
	// no cap declared.
	MonthlyRequestCap int `toml:"monthly_request_cap,omitempty"`
	// StatusPollMinutes sets the delivery status poll cadence; 0 uses
	// internal/delivery's default.
	StatusPollMinutes int `toml:"status_poll_minutes,omitempty"`
	// APIKey is the institution-issued application credential, permitted
	// only for kind = illiad — a key on a form-kind profile is dead config.
	// Read only by internal/delivery in the daemon (ADR-0017 Decision 2).
	// 0600 config only.
	APIKey        string `toml:"api_key,omitempty"`
	CredentialRef string `toml:"credential_ref,omitempty"`
	// PatronRef is a configured, non-secret patron reference used to map
	// papio's requests to the institution's system. Not a secret, but
	// personal identity data: 0600 config only, redacted from events,
	// diagnostics, and delivery provenance (ADR-0017 Decision 2).
	PatronRef string `toml:"patron_ref,omitempty"`
	// PatronWebBaseURL is the patron-facing request-management portal base
	// (https), distinct from BaseURL (the API base for kind = illiad).
	// Configured only — never derived from BaseURL/api_base_url, because an
	// institution's ILLiad Web Platform API host and its patron-facing
	// OPAC/ILLiadWeb host are commonly different deployments. Absent means
	// absent: a fulfilled request then opens the ADR-0017 Decision 4
	// reconciliation action instead of an automatic patron-web retrieval
	// route (see the 2026-08-07 amendment). Permitted only for kind =
	// illiad — set on a form-kind profile it is dead config, exactly like
	// APIKey above.
	PatronWebBaseURL string `toml:"patron_web_base_url,omitempty"`
}

// Zotio configures the credential-owning Zotero CLI boundary. papio invokes
// this executable but never reads or stores Zotero credentials itself.
type Zotio struct {
	Executable     string `toml:"executable"`
	TimeoutSeconds int    `toml:"timeout_seconds"`
	AttachmentMode string `toml:"attachment_mode"`
	AutoImport     bool   `toml:"auto_import"`
	AutoEnrich     bool   `toml:"auto_enrich"`
	// AutoImportPaused suspends automatic imports, including retries of jobs
	// whose saved policy enables import. It preserves those policies and the
	// Zotero integration; explicit imports remain available. Off by default.
	AutoImportPaused bool `toml:"auto_import_paused"`
	// ExceptionTags enables the reconciled Zotero exception-tag ledger:
	// papio:needs-action / papio:unavailable written as automatic tags on
	// linked items in the user's personal library. Off by default because it
	// mutates the user's library beyond attaching requested PDFs.
	ExceptionTags bool `toml:"exception_tags"`
	// RetractionTags enables the reconciled `papio:retracted` automatic tag
	// on personal-library items whose DOI exactly matches a current verified
	// retraction notice from the retraction sentinel. Corrections and
	// expressions of concern are never tagged. Off by default because it
	// mutates the user's library; needs the retraction_watch source.
	RetractionTags bool `toml:"retraction_tags"`
	// ImportTags are Zotero tags put on every paper papio imports, beside the
	// tags the request itself names. They are copied into a job's policy when
	// it is queued. Empty by default, and omitted from a saved config when
	// empty so an older strict-mode binary still loads it.
	ImportTags []string `toml:"import_tags,omitempty"`
	// UnavailableRecheckDays is how long an unavailable outcome parks an item
	// before backfill re-checks it (OA availability drifts upward). Range
	// 1..365, default 14.
	UnavailableRecheckDays int `toml:"unavailable_recheck_days"`
}

// Captures keeps browser diagnostics in papio's own data directory so fixture
// investigation does not scatter unexplained files through Downloads. Config
// decoding is strict, so a config with this new table must deploy with a binary
// that understands it; an older binary otherwise rejects every command.
type Captures struct {
	Enabled bool `toml:"enabled"`
	// MaxPerHost keeps one broken provider page from crowding out every other
	// diagnostic. Range 1..1000, default 10.
	MaxPerHost int `toml:"max_per_host"`
	// MaxAgeDays prevents diagnostic fixtures from silently consuming the
	// volume long after they stop helping. Range 1..365, default 14.
	MaxAgeDays int `toml:"max_age_days"`
}

// Retention limits acquisition history only. Zero keeps all history.
type Retention struct {
	HistoryDays int `toml:"history_days"`
}

// NotifyCategory overrides one category's independent desktop and webhook
// routing. Map keys are validated against the closed notification vocabulary.
type NotifyCategory struct {
	Desktop       string `toml:"desktop"`
	Webhook       string `toml:"webhook"`
	WindowSeconds int    `toml:"window_seconds"`
}

// Webhook formats accepted by Notify.WebhookFormat. An empty value means
// WebhookFormatJSON so existing configs keep their exact request shape.
const (
	WebhookFormatJSON  = "json"
	WebhookFormatNtfy  = "ntfy"
	WebhookFormatSlack = "slack"
)

// EffectiveWebhookFormat returns the webhook format in force: the configured
// value, or WebhookFormatJSON when none is set.
func (n Notify) EffectiveWebhookFormat() string {
	if n.WebhookFormat == "" {
		return WebhookFormatJSON
	}
	return n.WebhookFormat
}

// Notify configures daemon-owned notification routing. Desktop delivery is
// best effort; webhook delivery is an independent automation channel.
type Notify struct {
	Enabled                  bool                      `toml:"enabled"`
	Preset                   string                    `toml:"preset"`
	MaxPerHour               int                       `toml:"max_per_hour"`
	QuietHours               string                    `toml:"quiet_hours"`
	QuietMode                string                    `toml:"quiet_mode"`
	DigestEveryMinutes       int                       `toml:"digest_every_minutes"`
	CompletionQuietMinutes   int                       `toml:"completion_quiet_minutes"`
	CompletionMaxHoldMinutes int                       `toml:"completion_max_hold_minutes"`
	StallAfterMinutes        int                       `toml:"stall_after_minutes"`
	Categories               map[string]NotifyCategory `toml:"categories,omitempty"`
	// WebhookURL, when set, receives every notification as a JSON POST in
	// addition to (not instead of) the local desktop channel.
	WebhookURL string `toml:"webhook_url"`
	// WebhookSecret, when set, is sent as "Authorization: Bearer <secret>".
	WebhookSecret string `toml:"webhook_secret"`
	// WebhookFormat selects the request shape the webhook receives: "json"
	// (the default when empty), "ntfy", or "slack". It applies to
	// webhook_url and to a webhook credential record alike, since neither
	// carries a format of its own.
	WebhookFormat        string `toml:"webhook_format,omitempty"`
	WebhookCredentialRef string `toml:"webhook_credential_ref,omitempty"`
	// WebhookEvents opts into individual activity records in addition to
	// category notifications. It never enables desktop notifications.
	WebhookEvents []string `toml:"webhook_events,omitempty"`
}

// Hooks configures best-effort local commands the daemon runs at job
// lifecycle points. Hooks are fire-and-forget: a failing hook never fails
// the job that triggered it, and papio never retries a hook.
type Hooks struct {
	// OnReady, when set, runs once via the system shell each time a job
	// reaches the ready state (validated artifact). Empty disables it.
	OnReady string `toml:"on_ready"`
	// TimeoutSeconds bounds one hook run. Default 120, range 5..600.
	TimeoutSeconds int `toml:"timeout_seconds"`
}

// Retraction controls which local DOI corpus the daily retraction sentinel
// checks. The default keeps the historical papio-acquired scope.
type Retraction struct {
	Scope string `toml:"scope"`
}

const (
	RetractionScopeAcquired = "acquired"
	RetractionScopeLibrary  = "library"
)

// Library declares the libraries papio may consult to answer "do I already hold
// this paper?" for users who do not run Zotero. See ADR-0008: a source emits
// only positive holdings claims, and a source papio cannot read makes the answer
// *incomplete* rather than negative — suppressing an acquisition on a failed
// lookup would silently withhold a paper the user asked for.
type Library struct {
	Sources []LibrarySource `toml:"sources"`
}

// LibrarySource is one holdings feed.
type LibrarySource struct {
	// Name identifies the source in health reporting and doctor output. It must
	// be unique: it is the only handle a user has on one feed among several.
	Name string `toml:"name"`
	// Kind is "file" (read a bibliographic export) or "command" (run a program
	// whose stdout is the export). A PDF-folder scanner is planned (ADR-0008);
	// unknown kinds are rejected rather than ignored.
	Kind string `toml:"kind"`
	// Path is the bibliographic export to read, for kind = "file". It must be
	// empty for kind = "command".
	Path string `toml:"path"`
	// Format names the encoding: bibtex, ris, csl-json, or nbib. Empty means
	// detect from the path (file sources only) and content.
	Format string `toml:"format"`
	// Claim is what this source asserts about every record it emits:
	// "pdf_present" (entries whose full text you hold, so a match may suppress
	// acquisition) or "record_present" (citations only, which may annotate search
	// results but must never suppress). There is deliberately no default:
	// guessing would let papio skip acquisitions a source never vouched for. papio
	// also does not infer this from per-manager attachment fields (BibTeX `file`,
	// papis `files`, CSL `note`) — that is manager convention knowledge this
	// abstraction must not carry, and CSL `note` is free text, not a contract.
	Claim string `toml:"claim"`
	// Argv is the program and arguments for kind = "command", run directly
	// with no shell. argv[0] must be an absolute path (a leading "~/" expands
	// at run time). A bare program name is rejected rather than looked up on
	// PATH: the daemon's PATH differs from the shell that ran doctor, so a
	// lookup would make one config mean different programs. Argv is kept as
	// written. A pipeline names its shell explicitly, e.g.
	// ["/bin/sh", "-c", "…"], so the shell is visible in the config. The
	// command must print only the records its claim covers: papio does not
	// filter its output by attachment status.
	Argv []string `toml:"argv,omitempty"`
	// TimeoutSeconds bounds one command run, for kind = "command". Zero means
	// DefaultLibraryCommandTimeoutSeconds.
	TimeoutSeconds int `toml:"timeout_seconds,omitempty"`
	// MaxOutputBytes caps a command's stdout, for kind = "command". Output past
	// the cap fails the read rather than indexing a truncated library. Zero
	// means DefaultLibraryCommandMaxOutputBytes.
	MaxOutputBytes int64 `toml:"max_output_bytes,omitempty"`
	// RefreshSeconds is how long one successful command run answers lookups
	// before the command runs again, for kind = "command". Zero means
	// DefaultLibraryCommandRefreshSeconds.
	RefreshSeconds int `toml:"refresh_seconds,omitempty"`
}

// Claim values for LibrarySource.Claim.
const (
	LibraryClaimPDFPresent    = "pdf_present"
	LibraryClaimRecordPresent = "record_present"
)

// Source kinds for LibrarySource.Kind.
const (
	LibraryKindFile    = "file"
	LibraryKindCommand = "command"
)

// Bounds for command sources (ADR-0008). A command runs at most once per
// refresh interval, never once per work, so the defaults favour a complete
// read over a fast one.
const (
	DefaultLibraryCommandTimeoutSeconds = 30
	MaxLibraryCommandTimeoutSeconds     = 300
	DefaultLibraryCommandMaxOutputBytes = 32 << 20
	MaxLibraryCommandMaxOutputBytes     = 128 << 20
	DefaultLibraryCommandRefreshSeconds = 300
	MinLibraryCommandRefreshSeconds     = 10
	MaxLibraryCommandRefreshSeconds     = 86400
)

// LibraryCommandLimits are a command source's resolved execution bounds.
type LibraryCommandLimits struct {
	Timeout        time.Duration
	MaxOutputBytes int64
	Refresh        time.Duration
}

// CommandLimits resolves a command source's bounds, substituting the default
// for each zero field and rejecting any value outside its range. Validation and
// the loader share it so the two can never disagree about a bound.
func (s LibrarySource) CommandLimits() (LibraryCommandLimits, error) {
	limits := LibraryCommandLimits{
		Timeout:        DefaultLibraryCommandTimeoutSeconds * time.Second,
		MaxOutputBytes: DefaultLibraryCommandMaxOutputBytes,
		Refresh:        DefaultLibraryCommandRefreshSeconds * time.Second,
	}
	if s.TimeoutSeconds != 0 {
		if s.TimeoutSeconds < 1 || s.TimeoutSeconds > MaxLibraryCommandTimeoutSeconds {
			return LibraryCommandLimits{}, fmt.Errorf("timeout_seconds must be between 1 and %d", MaxLibraryCommandTimeoutSeconds)
		}
		limits.Timeout = time.Duration(s.TimeoutSeconds) * time.Second
	}
	if s.MaxOutputBytes != 0 {
		if s.MaxOutputBytes < 1 || s.MaxOutputBytes > MaxLibraryCommandMaxOutputBytes {
			return LibraryCommandLimits{}, fmt.Errorf("max_output_bytes must be between 1 and %d", MaxLibraryCommandMaxOutputBytes)
		}
		limits.MaxOutputBytes = s.MaxOutputBytes
	}
	if s.RefreshSeconds != 0 {
		if s.RefreshSeconds < MinLibraryCommandRefreshSeconds || s.RefreshSeconds > MaxLibraryCommandRefreshSeconds {
			return LibraryCommandLimits{}, fmt.Errorf("refresh_seconds must be between %d and %d", MinLibraryCommandRefreshSeconds, MaxLibraryCommandRefreshSeconds)
		}
		limits.Refresh = time.Duration(s.RefreshSeconds) * time.Second
	}
	return limits, nil
}

// MaxLibrarySources bounds per-lookup work: every configured source is consulted
// on every search, batch, and watch pass.
const MaxLibrarySources = 8

// Discovery selects which discovery backends serve search and watches, in
// merge-preference order. Empty means OpenAlex only (the historical default).
// Per-backend API keys and dev base URLs live in the existing [sources] map
// under the same name (e.g. sources.semanticscholar.api_key).
type Discovery struct {
	Sources []string `toml:"sources"`
}

// DefaultDSpaceServer is the one DSpace 7 repository the open_books source
// searches unless the operator lists others: the World Health Organization's
// IRIS, whose publications are openly licensed (CC BY-NC-SA 3.0 IGO) and which
// holds ISBN-identified books no other open source indexes. It is the REST
// root (the host's dspace.server.url); the source appends "/api".
const DefaultDSpaceServer = "https://iris.who.int/server"

// MaxDSpaceServers bounds dspace_servers: a lookup asks each server in turn,
// so the list is the multiplier on the requests one ISBN costs.
const MaxDSpaceServers = 8

// OpenBooks configures the open_books acquisition source (sources.open_books
// carries its enablement and pacing). It reads open-access book repositories
// by ISBN: the DSpace 7 servers listed here, and the OAPEN Library.
type OpenBooks struct {
	// DSpaceServers are DSpace 7 REST roots, each https (http only for a
	// loopback host) with no credentials, query or fragment. Only a record
	// whose own ISBN field equals the requested ISBN and that carries an
	// open licence statement is ever a candidate, so listing a repository
	// that also holds restricted items is safe.
	DSpaceServers []string `toml:"dspace_servers"`
	// OAPEN turns the OAPEN Library lookup on or off. Every OAPEN book is
	// open access by definition. It is off by default: its REST API refused
	// the network it was built on (HTTP 403), so the lookup has never been
	// verified against the live service.
	OAPEN bool `toml:"oapen"`
}

func validateOpenBooks(o OpenBooks) error {
	if len(o.DSpaceServers) > MaxDSpaceServers {
		return fmt.Errorf("open_books.dspace_servers lists %d servers, maximum %d", len(o.DSpaceServers), MaxDSpaceServers)
	}
	seen := make(map[string]bool, len(o.DSpaceServers))
	for _, raw := range o.DSpaceServers {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" {
			return fmt.Errorf("open_books.dspace_servers entry %q is not a plain URL (no credentials, query or fragment)", raw)
		}
		if parsed.Scheme != "https" && !loopbackDevURL(raw) {
			return fmt.Errorf("open_books.dspace_servers entry %q must use https (http is allowed only for a loopback host)", raw)
		}
		key := strings.ToLower(parsed.Scheme + "://" + parsed.Host + strings.TrimRight(parsed.Path, "/"))
		if seen[key] {
			return fmt.Errorf("open_books.dspace_servers lists %q twice", raw)
		}
		seen[key] = true
	}
	return nil
}

// Updates configures the optional daily release check.
type Updates struct {
	Check bool `toml:"check"`
	// ControlURL overrides where the daemon fetches the signed adapter control
	// document when Check is on. Empty means the raw file in the papio
	// repository (adaptercontrol.DefaultURL). It must be https, or http to a
	// loopback host.
	ControlURL string `toml:"control_url"`
}

// Actions configures how long an open human action may wait before listings
// call it stale.
//
// Separate from browser.action_expiry_seconds on purpose: that value (default
// 30 minutes) is a REMINDER cadence — "nudge me about this again" — and reusing
// it as a staleness threshold would report a handoff queued over lunch as
// abandoned. This one answers "has anyone given up on this?", so its scale is
// days.
type Actions struct {
	// StaleAfterSeconds marks an open action stale once it has waited this
	// long. 0 selects the default; a negative value is rejected. Marking is all
	// it does: nothing expires, cancels, or is swept as a consequence, because
	// abandoning an acquisition is a human's call, not a timer's.
	StaleAfterSeconds int `toml:"stale_after_seconds,omitempty"`
}

// DefaultActionStaleAfterSeconds is a week: long enough that an ordinary
// weekday-to-weekday gap, a conference, or a library ticket in flight does not
// look abandoned, short enough that a handoff nobody ever opened stops hiding
// among the fresh ones.
const DefaultActionStaleAfterSeconds = 7 * 24 * 60 * 60

// EffectiveActionStaleAfter resolves the staleness threshold the way every
// reader must apply it, so a listing and a consumer reading the same config
// cannot disagree about which rows are stale.
func (a Actions) EffectiveActionStaleAfter() time.Duration {
	if a.StaleAfterSeconds <= 0 {
		return DefaultActionStaleAfterSeconds * time.Second
	}
	return time.Duration(a.StaleAfterSeconds) * time.Second
}

// Drive configures the paced drive: a daemon maintenance pass that opens the
// parked handoff backlog one paper at a time, through the same server path
// `papio actions open` uses, so the backlog moves without an operator at the
// keyboard. It is off by default: opening human work without a person asking
// is the autonomous drain ADR-0009 refused until the operator decision of
// 2026-09-23, and that decision authorizes it per machine, not per install.
//
// Every duration field reads 0 as "use the default", like
// actions.stale_after_seconds, so a config that only sets `enabled = true`
// gets the safe pacing.
type Drive struct {
	// Enabled turns the pacer on. Default false.
	Enabled bool `toml:"enabled"`
	// MaxOpensPerHour caps paced opens in any rolling hour.
	MaxOpensPerHour int `toml:"max_opens_per_hour,omitempty"`
	// JobBackoffHours is how long the pacer leaves a paper it opened alone,
	// whatever happened to it.
	JobBackoffHours int `toml:"job_backoff_hours,omitempty"`
	// SignInWaitMinutes is how long a paced paper's institutional sign-in
	// may wait for its return. After that the pacer settles that paper and
	// cools its route; two such stalls in a row on different providers
	// pause the drive and ask for a person.
	SignInWaitMinutes int `toml:"sign_in_wait_minutes,omitempty"`
	// SettleMinutes bounds how long one paced open counts as in flight when
	// the browser reports nothing about it.
	SettleMinutes int `toml:"settle_minutes,omitempty"`
}

// The paced drive's defaults. Ten opens an hour is one paper every six
// minutes at most, which is slower than an operator batch and far slower
// than any provider's documented page rate.
const (
	DefaultDriveMaxOpensPerHour   = 10
	DefaultDriveJobBackoffHours   = 6
	DefaultDriveSignInWaitMinutes = 10
	DefaultDriveSettleMinutes     = 30
)

// EffectiveMaxOpensPerHour resolves drive.max_opens_per_hour.
func (d Drive) EffectiveMaxOpensPerHour() int {
	if d.MaxOpensPerHour <= 0 {
		return DefaultDriveMaxOpensPerHour
	}
	return d.MaxOpensPerHour
}

// EffectiveJobBackoff resolves drive.job_backoff_hours.
func (d Drive) EffectiveJobBackoff() time.Duration {
	if d.JobBackoffHours <= 0 {
		return DefaultDriveJobBackoffHours * time.Hour
	}
	return time.Duration(d.JobBackoffHours) * time.Hour
}

// EffectiveSignInWait resolves drive.sign_in_wait_minutes.
func (d Drive) EffectiveSignInWait() time.Duration {
	if d.SignInWaitMinutes <= 0 {
		return DefaultDriveSignInWaitMinutes * time.Minute
	}
	return time.Duration(d.SignInWaitMinutes) * time.Minute
}

// EffectiveSettle resolves drive.settle_minutes.
func (d Drive) EffectiveSettle() time.Duration {
	if d.SettleMinutes <= 0 {
		return DefaultDriveSettleMinutes * time.Minute
	}
	return time.Duration(d.SettleMinutes) * time.Minute
}

func (d Drive) validate() error {
	for _, field := range []struct {
		name     string
		value    int
		maxValue int
	}{
		{"drive.max_opens_per_hour", d.MaxOpensPerHour, 60},
		{"drive.job_backoff_hours", d.JobBackoffHours, 168},
		{"drive.sign_in_wait_minutes", d.SignInWaitMinutes, 1440},
		{"drive.settle_minutes", d.SettleMinutes, 1440},
	} {
		if field.value < 0 || field.value > field.maxValue {
			return fmt.Errorf("%s must be in 0..%d", field.name, field.maxValue)
		}
	}
	return nil
}

// Agent enrolls this profile in optional acquisition decisions. Credentials
// remain in the OS credential store, never in this configuration. A zero
// limit means its default, so a section written by an older papio loads
// unchanged and Save never adds keys an older binary would reject.
type Agent struct {
	// Backend is "", "typesafe", "openai" or "command"; empty disables
	// stored-key lookup.
	Backend string `toml:"backend,omitempty"`
	// Model is required for openai and overrides jev-latest for typesafe.
	Model string `toml:"model,omitempty"`
	// BaseURL is the openai API root: https, or http for a loopback host.
	BaseURL string `toml:"base_url,omitempty"`
	// Command is the command backend's argv; no shell, absolute program.
	Command        []string `toml:"command,omitempty"`
	CredentialRef  string   `toml:"credential_ref,omitempty"`
	MaxDecisions   int      `toml:"max_decisions,omitempty"`
	AttemptSeconds int      `toml:"attempt_seconds,omitempty"`
	RequestSeconds int      `toml:"request_seconds,omitempty"`
}

// Agent backends and limit defaults.
const (
	AgentBackendTypeSafe = "typesafe"
	AgentBackendOpenAI   = "openai"
	AgentBackendCommand  = "command"

	DefaultAgentMaxDecisions   = 60
	DefaultAgentAttemptSeconds = 600
	DefaultAgentRequestSeconds = 30
)

// AgentLimits are the effective ceilings of one drive attempt and of one
// backend request.
type AgentLimits struct {
	MaxDecisions int
	Attempt      time.Duration
	Request      time.Duration
}

// Limits returns the effective ceilings; a nil section uses every default.
func (a *Agent) Limits() AgentLimits {
	l := AgentLimits{DefaultAgentMaxDecisions, DefaultAgentAttemptSeconds * time.Second, DefaultAgentRequestSeconds * time.Second}
	if a == nil {
		return l
	}
	if a.MaxDecisions > 0 {
		l.MaxDecisions = a.MaxDecisions
	}
	if a.AttemptSeconds > 0 {
		l.Attempt = time.Duration(a.AttemptSeconds) * time.Second
	}
	if a.RequestSeconds > 0 {
		l.Request = time.Duration(a.RequestSeconds) * time.Second
	}
	return l
}

// CommandArgv returns the command with a leading "~/" in its program
// expanded at run time; the configuration keeps argv as written.
func (a *Agent) CommandArgv() []string {
	if a == nil || len(a.Command) == 0 {
		return nil
	}
	argv := slices.Clone(a.Command)
	argv[0] = expandHome(argv[0])
	return argv
}

// validate checks the section's own keys; credential_ref is checked with the
// other references. Messages name the key and never quote its value.
func (a *Agent) validate() error {
	if a == nil {
		return nil
	}
	switch a.Backend {
	case "", AgentBackendTypeSafe, AgentBackendOpenAI, AgentBackendCommand:
	default:
		return errors.New("agent.backend must be empty, typesafe, openai or command")
	}
	if a.Model != "" && a.Backend != AgentBackendTypeSafe && a.Backend != AgentBackendOpenAI {
		return errors.New("agent.model requires backend typesafe or openai")
	}
	if a.Model != "" && !acquisitionagent.IsModelName(a.Model) {
		return errors.New("agent.model must be at most 200 characters of letters, digits and . _ : / @ + -, starting with a letter or digit")
	}
	if a.Backend == AgentBackendOpenAI && a.Model == "" {
		return errors.New("agent.model is required for backend openai")
	}
	if a.BaseURL != "" && a.Backend != AgentBackendOpenAI {
		return errors.New("agent.base_url requires backend openai")
	}
	if a.Backend == AgentBackendOpenAI {
		if a.BaseURL == "" {
			return errors.New("agent.base_url is required for backend openai")
		}
		if _, err := acquisitionagent.ValidateBaseURL(a.BaseURL); err != nil {
			return fmt.Errorf("agent.base_url %w", err)
		}
	}
	if a.Command != nil && a.Backend != AgentBackendCommand {
		return errors.New("agent.command requires backend command")
	}
	if a.Backend == AgentBackendCommand {
		if err := validateLibraryCommandArgv(a.Command); err != nil {
			return errors.New("agent.command must be a non-empty argv whose first element is an absolute program path (a leading \"~/\" is allowed), with no NUL byte")
		}
	}
	for _, limit := range []struct {
		name          string
		value, lo, hi int
	}{
		{"agent.max_decisions", a.MaxDecisions, 1, 500},
		// The extension ends an attempt after 600 s and discards a decision
		// request after 45 s; a longer ceiling here would never be honored.
		{"agent.attempt_seconds", a.AttemptSeconds, 30, 600},
		{"agent.request_seconds", a.RequestSeconds, 5, 40},
	} {
		if limit.value != 0 && (limit.value < limit.lo || limit.value > limit.hi) {
			return fmt.Errorf("%s must be in %d..%d", limit.name, limit.lo, limit.hi)
		}
	}
	return nil
}

// Filing enables the durable, replay-safe folder destination. Empty disables it.
type Filing struct {
	Folder string `toml:"folder"`
}

// Config is the loaded, validated configuration.
type Config struct {
	AccessMode      string            `toml:"access_mode"`
	Email           string            `toml:"email"`
	DataDir         string            `toml:"data_dir"`
	Fetch           Fetch             `toml:"fetch"`
	HostSuppression HostSuppression   `toml:"host_suppression"`
	PDF             PDF               `toml:"pdf"`
	Browser         Browser           `toml:"browser"`
	Captures        Captures          `toml:"captures"`
	Retention       Retention         `toml:"retention"`
	Zotio           Zotio             `toml:"zotio"`
	Notify          Notify            `toml:"notify"`
	Hooks           Hooks             `toml:"hooks"`
	Filing          Filing            `toml:"filing"`
	Library         Library           `toml:"library"`
	Retraction      Retraction        `toml:"retraction"`
	Updates         Updates           `toml:"updates"`
	Discovery       Discovery         `toml:"discovery"`
	OpenBooks       OpenBooks         `toml:"open_books"`
	Actions         Actions           `toml:"actions"`
	Drive           Drive             `toml:"drive"`
	Agent           *Agent            `toml:"agent,omitempty"`
	Acquisition     Acquisition       `toml:"acquisition,omitempty"`
	Sources         map[string]Source `toml:"sources"`

	// Path this config was loaded from ("" for defaults).
	Path string `toml:"-"`
	// IgnoredKeys names removedFieldKeys the file still sets, in file order.
	// Their values are dropped on load and never read.
	IgnoredKeys []string `toml:"-"`
}

// LibraryFingerprint identifies the normalized generic holdings sources. It is
// stable across declaration order and changes whenever a source's semantics do.
// An empty library has no generic source fingerprint.
func (c Config) LibraryFingerprint() string {
	if len(c.Library.Sources) == 0 {
		return ""
	}

	sources := slices.Clone(c.Library.Sources)
	slices.SortFunc(sources, func(a, b LibrarySource) int {
		return strings.Compare(a.Name, b.Name)
	})

	hash := sha256.New()
	var length [8]byte
	for _, source := range sources {
		for _, value := range [...]string{
			source.Name,
			source.Kind,
			normalizeLibrarySourcePath(source.Path),
			source.Format,
			source.Claim,
		} {
			binary.BigEndian.PutUint64(length[:], uint64(len(value)))
			_, _ = hash.Write(length[:])
			_, _ = hash.Write([]byte(value))
		}
		// Only a command source carries an argv block, and its kind is already
		// hashed above, so the encoding stays unambiguous while file-source
		// fingerprints stay what they were before command sources existed.
		if source.Kind == LibraryKindCommand {
			binary.BigEndian.PutUint64(length[:], uint64(len(source.Argv)))
			_, _ = hash.Write(length[:])
			for _, arg := range source.Argv {
				binary.BigEndian.PutUint64(length[:], uint64(len(arg)))
				_, _ = hash.Write(length[:])
				_, _ = hash.Write([]byte(arg))
			}
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// Dir returns the papio config directory, honoring PAPIO_CONFIG_DIR for tests.
func Dir() string {
	if d := os.Getenv("PAPIO_CONFIG_DIR"); d != "" {
		return d
	}
	if runtime.GOOS == "windows" {
		if appData := os.Getenv("APPDATA"); appData != "" {
			return filepath.Join(appData, "papio")
		}
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return filepath.Join(home, ".config", "papio")
}

// defaultDataDir is the baseline data directory: %LOCALAPPDATA%\papio on Windows
// (non-roaming, the right home for a database), ~/.local/share/papio elsewhere.
func defaultDataDir() string {
	if runtime.GOOS == "windows" {
		if localAppData := os.Getenv("LOCALAPPDATA"); localAppData != "" {
			return filepath.Join(localAppData, "papio")
		}
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "papio")
}

// Default returns the baseline configuration. AccessMode is deliberately empty:
// callers that acquire must see ErrAccessModeUnset until the user chooses.
func Default() Config {
	return Config{
		DataDir:         defaultDataDir(),
		Fetch:           Fetch{MaxBytes: 100 << 20, TimeoutSeconds: 120},
		HostSuppression: DefaultHostSuppression(),
		PDF:             PDF{OCREnabled: true, MinTextChars: 400, MaxOCRPages: 4, TitleMatchThreshold: 0.6},
		Browser:         Browser{DirectRoutesEnabled: true, ActionExpirySeconds: 1800},
		Captures:        Captures{Enabled: true, MaxPerHost: 10, MaxAgeDays: 14},
		Actions:         Actions{StaleAfterSeconds: DefaultActionStaleAfterSeconds},
		Drive:           Drive{MaxOpensPerHour: DefaultDriveMaxOpensPerHour, JobBackoffHours: DefaultDriveJobBackoffHours, SignInWaitMinutes: DefaultDriveSignInWaitMinutes, SettleMinutes: DefaultDriveSettleMinutes},
		Zotio:           Zotio{Executable: "zotio", TimeoutSeconds: 120, AttachmentMode: "stored", AutoImport: false, AutoEnrich: true, UnavailableRecheckDays: 14},
		Retraction:      Retraction{Scope: RetractionScopeAcquired},
		Notify: Notify{
			Enabled: true, Preset: "milestones", MaxPerHour: 6,
			QuietMode: "hold", DigestEveryMinutes: 240,
			CompletionQuietMinutes: 10, CompletionMaxHoldMinutes: 120,
			StallAfterMinutes: 30,
		},
		Hooks:     Hooks{TimeoutSeconds: 120},
		OpenBooks: OpenBooks{DSpaceServers: []string{DefaultDSpaceServer}},
		Sources:   defaultSources(),
	}
}

// defaultSources is the shipped [sources.*] baseline, one row per catalog
// entry: the catalog carries the values, so `papio init` and Load's Default()
// overlay cannot ship a source the validator rejects, or omit one it accepts.
// A fresh map each call keeps a caller's mutation out of the catalog.
func defaultSources() map[string]Source {
	sources := make(map[string]Source, len(sourceCatalog))
	for _, entry := range sourceCatalog {
		sources[entry.Name] = entry.Default
	}
	return sources
}

// OpenAIRE's two documented rate ceilings, and the pacing papio uses inside
// each. Both leave headroom against a fixed hourly window, where the hour's
// budget is burst + rate_per_sec × 3600: keyless spends 58.6 of 60, and
// authenticated 6,845 of 7,200.
const (
	// OpenAIREKeylessRatePerSec paces the 60 requests/hour that OpenAIRE
	// allows an unauthenticated caller.
	OpenAIREKeylessRatePerSec = 0.016
	// OpenAIREAuthenticatedRatePerSec paces the 7,200 requests/hour that a
	// registered service is allowed — 120x the keyless allowance.
	OpenAIREAuthenticatedRatePerSec = 1.9
	// OpenAIREAuthenticatedBurst absorbs the bursty arrival pattern papio
	// actually generates, which a burst of 1 turns into refusals.
	OpenAIREAuthenticatedBurst = 5
)

// NCBI's two documented E-utilities ceilings are 3 requests per second without
// an API key and 10 with one. Any one-second window can hold burst +
// rate_per_sec requests, so each tier's pair adds up to its ceiling.
const (
	PubMedKeylessRatePerSec = 2
	PubMedKeylessBurst      = 1
	PubMedKeyedRatePerSec   = 8
	PubMedKeyedBurst        = 2
)

// EffectiveSourcePolicy raises pacing that is still at a tier's shipped default
// when the configured credentials move the source to a higher tier. Without it a
// registered-service credential would authenticate correctly and change nothing
// observable, because rate_per_sec would still be metering out the keyless
// allowance — two knobs for one intent. An operator who sets any other rate
// keeps it: only the untouched default is derived.
//
// It is a pure function of one Source and never writes to Config.Sources, so the
// derived rate cannot be persisted by Save. For OpenAIRE only client credentials
// promote the tier: a personal access token also raises OpenAIRE's ceiling, but expires an
// hour after issue, and pacing to the authenticated ceiling on a credential that
// can vanish mid-hour leaves papio at 120x what a keyless caller may do.
// Credential references alone do not promote a tier; runtime callers supply
// the resolved policy. This function does not access the credential store.
func EffectiveSourcePolicy(name string, s Source) Source {
	if name == SourcePubMed {
		// An NCBI key does not expire, so unlike an OpenAIRE token it promotes
		// the tier. Rate and burst share one ceiling, so they move together:
		// raising one beside an operator's value for the other could pass it.
		keyed := strings.TrimSpace(s.APIKey) != ""
		switch {
		case keyed && ((s.RatePerSec == PubMedKeylessRatePerSec && s.Burst == PubMedKeylessBurst) ||
			s.RatePerSec <= 0 || s.RatePerSec+float64(max(s.Burst, 1)) > PubMedKeyedRatePerSec+PubMedKeyedBurst):
			s.RatePerSec, s.Burst = PubMedKeyedRatePerSec, PubMedKeyedBurst
		case !keyed && (s.RatePerSec <= 0 || s.RatePerSec+float64(max(s.Burst, 1)) > PubMedKeylessRatePerSec+PubMedKeylessBurst):
			// A pace written for a key must not be sent anonymously when that
			// key is missing.
			s.RatePerSec, s.Burst = PubMedKeylessRatePerSec, PubMedKeylessBurst
		}
		return s
	}
	if name != SourceOpenAIRE || !s.HasClientCredentials() {
		return s
	}
	if s.RatePerSec == OpenAIREKeylessRatePerSec {
		s.RatePerSec = OpenAIREAuthenticatedRatePerSec
	}
	if s.Burst <= 1 {
		s.Burst = OpenAIREAuthenticatedBurst
	}
	return s
}

// ErrAccessModeUnset is returned by RequireAccessMode until first-run setup.
type ErrAccessModeUnset struct{ Path string }

func (e *ErrAccessModeUnset) Error() string {
	return fmt.Sprintf("access_mode is not set in %s: choose conservative, assisted, or delegated (explicit first-run decision; no silent automation default). Run 'papio init' (or 'papio config init --access-mode MODE'), then 'papio daemon stop' so the next command starts the daemon with the new config", e.Path)
}

// ErrUnknownFields is returned by Load when the file is valid TOML but names
// fields this build does not know. Fields lists their dotted keys.
type ErrUnknownFields struct {
	Path   string
	Fields []string
}

func (e *ErrUnknownFields) Error() string {
	return fmt.Sprintf("config %s contains fields this papio build does not recognize (%s). If the config was written for a newer papio, update papio; if a field name is a typo, correct it", e.Path, strings.Join(e.Fields, ", "))
}

// Load reads path (or the default location when path is empty), layering the
// file over Default(). A missing file yields defaults with AccessMode unset.
func Load(path string) (Config, error) {
	cfg := Default()
	if path == "" {
		path = filepath.Join(Dir(), "config.toml")
	}
	cfg.Path = path
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("reading config %s: %w", path, err)
	}
	cfg, err = decodeConfig(data, path)
	if err != nil {
		return cfg, err
	}
	return cfg.withExpandedPaths(), nil
}

// decodeConfig strictly decodes and validates config file bytes over
// Default(). Paths keep the "~/" spelling the file uses; Load expands them.
func decodeConfig(data []byte, path string) (Config, error) {
	cfg := Default()
	cfg.Path = path
	dec := toml.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		var missing *toml.StrictMissingError
		if !errors.As(err, &missing) {
			var decodeErr *toml.DecodeError
			if errors.As(err, &decodeErr) {
				row, column := decodeErr.Position()
				return cfg, fmt.Errorf("parsing config %s at line %d, column %d: %w", path, row, column, err)
			}
			return cfg, fmt.Errorf("parsing config %s: %w", path, err)
		}
		var fields, ignored []string
		for _, decodeErr := range missing.Errors {
			key := strings.Join(decodeErr.Key(), ".")
			if removedFieldKeys[key] {
				ignored = append(ignored, key)
			} else {
				fields = append(fields, key)
			}
		}
		if len(fields) > 0 {
			return cfg, &ErrUnknownFields{Path: path, Fields: fields}
		}
		// Only removed keys were unknown, so a lenient decode reads exactly
		// what a strict one would have read, without them.
		cfg = Default()
		cfg.Path = path
		if err := toml.Unmarshal(data, &cfg); err != nil {
			return cfg, fmt.Errorf("parsing config %s: %w", path, err)
		}
		cfg.IgnoredKeys = ignored
	}
	if err := cfg.validate(); err != nil {
		return cfg, fmt.Errorf("config %s: %w", path, err)
	}
	for name := range removedSourceNames {
		delete(cfg.Sources, name)
	}
	return cfg, nil
}

func (c Config) withExpandedPaths() Config {
	c.DataDir = expandHome(c.DataDir)
	c.Browser.AdoptionRoot = expandHome(c.Browser.AdoptionRoot)
	c.Zotio.Executable = expandHome(c.Zotio.Executable)
	return c
}

func expandHome(p string) string {
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func normalizeLibrarySourcePath(path string) string {
	if path == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return path
	}
	path = expandHome(path)
	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}
	return path
}

// validateLibraryCommandArgv checks a command source's argv without changing
// it, so LibraryFingerprint hashes argv exactly as written. argv[0] must be an
// absolute path after "~/" expands. A bare program name is rejected rather than
// resolved on PATH: validation must not depend on the loading process's PATH,
// and the daemon's PATH is not the PATH of the shell that ran doctor. A
// relative path is rejected because it would depend on the daemon's working
// directory. Errors start with the field name.
// validateControlURL accepts an empty value (the default) or an https URL, or
// an http URL to a loopback host, which lets a test server stand in for the
// repository. The signed document is verified regardless of transport.
func validateControlURL(raw string) error {
	if raw == "" {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Fragment != "" {
		return fmt.Errorf("updates.control_url %q is not a plain URL", raw)
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if ip := net.ParseIP(parsed.Hostname()); parsed.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("updates.control_url %q must use https (http is allowed only for a loopback host)", raw)
}

func validateLibraryCommandArgv(argv []string) error {
	if len(argv) == 0 {
		return fmt.Errorf("argv is required for kind %q", LibraryKindCommand)
	}
	for i, arg := range argv {
		if strings.ContainsRune(arg, 0) {
			return fmt.Errorf("argv[%d] must not contain a NUL byte", i)
		}
	}
	program := argv[0]
	if program == "" || strings.TrimSpace(program) != program {
		return errors.New("argv[0] must name a program without surrounding whitespace")
	}
	if !filepath.IsAbs(expandHome(program)) {
		return fmt.Errorf("argv[0] %q must be an absolute path (a leading \"~/\" is allowed); papio does not look programs up on PATH", program)
	}
	return nil
}

func (c *Config) validate() error {
	if c.Filing.Folder != "" && (!filepath.IsAbs(c.Filing.Folder) || strings.TrimSpace(c.Filing.Folder) != c.Filing.Folder) {
		return errors.New("filing.folder must be an absolute path without surrounding whitespace")
	}
	if err := c.validateCredentialReferences(); err != nil {
		return err
	}
	if err := c.Agent.validate(); err != nil {
		return err
	}
	if err := c.Acquisition.validate(); err != nil {
		return err
	}
	switch c.AccessMode {
	case "", ModeConservative, ModeAssisted, ModeDelegated:
	default:
		return fmt.Errorf("invalid access_mode %q (conservative, assisted, or delegated)", c.AccessMode)
	}
	if c.Fetch.MaxBytes < 1<<20 {
		return fmt.Errorf("fetch.max_bytes %d below 1 MiB floor", c.Fetch.MaxBytes)
	}
	if c.Fetch.TimeoutSeconds < 5 || c.Fetch.TimeoutSeconds > 3600 {
		return fmt.Errorf("fetch.timeout_seconds must be in 5..3600")
	}
	if err := c.HostSuppression.validate(); err != nil {
		return err
	}
	if c.PDF.TitleMatchThreshold <= 0 || c.PDF.TitleMatchThreshold > 1 {
		return fmt.Errorf("pdf.title_match_threshold must be in (0,1]")
	}
	if c.Browser.ExtensionID != "" && !extensionIDRE.MatchString(c.Browser.ExtensionID) {
		return fmt.Errorf("browser.extension_id must be 32 chars a-p")
	}
	for _, id := range c.Browser.ExtensionIDs {
		if !extensionIDRE.MatchString(id) {
			return fmt.Errorf("browser.extension_ids entries must each be 32 chars a-p")
		}
	}
	if c.Browser.FirefoxExtensionID != "" && !firefoxExtensionIDRE.MatchString(c.Browser.FirefoxExtensionID) {
		return fmt.Errorf("browser.firefox_extension_id must be a Gecko email-like ID or braced GUID")
	}
	if c.Browser.OpenURLBase != "" {
		if err := validateOpenURLBase(c.Browser.OpenURLBase); err != nil {
			return fmt.Errorf("browser.openurl_base_url %w", err)
		}
		if _, err := protocol.ResolverOrigin(c.Browser.OpenURLBase); err != nil {
			return fmt.Errorf("browser.openurl_base_url %w", err)
		}
	}
	if c.Browser.ShibbolethEntityID != "" {
		if err := validateOpenURLBase(c.Browser.ShibbolethEntityID); err != nil {
			return fmt.Errorf("browser.shibboleth_entity_id %w", err)
		}
	}
	if c.Browser.ProquestAccountID != "" && (len(c.Browser.ProquestAccountID) > 64 || !proquestAccountIDRE.MatchString(c.Browser.ProquestAccountID)) {
		return fmt.Errorf("browser.proquest_account_id must be digits (max 64)")
	}
	if c.Browser.OpenAthensDomain != "" {
		if err := ValidateOpenAthensDomain(c.Browser.OpenAthensDomain); err != nil {
			return fmt.Errorf("browser.openathens_domain %w", err)
		}
	}
	if c.Browser.EZproxyPrefix != "" {
		if err := ValidateEZproxyPrefix(c.Browser.EZproxyPrefix); err != nil {
			return fmt.Errorf("browser.ezproxy_prefix %w", err)
		}
		if c.Browser.OpenURLBase == "" {
			return fmt.Errorf("browser.ezproxy_prefix requires browser.openurl_base_url")
		}
	}
	if err := validateInstitutionName(c.Browser.InstitutionName); err != nil {
		return fmt.Errorf("browser.institution_name %w", err)
	}
	defaultInstitution, _ := c.InstitutionFor("")
	if err := validateLibKey(defaultInstitution, c.Sources[SourceLibKey]); err != nil {
		return fmt.Errorf("browser.%w", err)
	}
	if (c.Browser.LibKeyMode == LibKeyModeLink || c.Browser.LibKeyMode == LibKeyModeAPI) && strings.TrimSpace(c.Browser.OpenURLBase) == "" {
		// Without a resolver base the default profile never opens an
		// institutional handoff, so a LibKey route configured here would sit
		// validated but unreachable — the silently-dead-config shape again.
		return fmt.Errorf("browser.libkey_mode %q requires browser.openurl_base_url: LibKey augments the institutional route, and without a resolver base the default profile opens no handoff to route", c.Browser.LibKeyMode)
	}
	if err := validateDocumentDelivery("browser.document_delivery.", c.Browser.DocumentDelivery); err != nil {
		return err
	}
	for name, inst := range c.Browser.Resolvers {
		// "default" is the implicit top-level institution, not a valid map key:
		// InstitutionFor resolves name == "default" to the top-level Browser
		// fields (OpenURLBase, ShibbolethEntityID, ProquestAccountID) before
		// any map lookup, so a profile under this key can never be reached —
		// it is silently dead and, when the top-level fields are also populated,
		// causes ResolverNames() to duplicate "default" and
		// ResolverProfileForOrigin to misroute jobs.
		if name == "default" {
			return fmt.Errorf("browser.resolvers.default is a reserved name (use the top-level browser.openurl_base_url, browser.shibboleth_entity_id, and browser.proquest_account_id fields for the default institution)")
		}
		if routes.IsProviderHint(name) {
			return fmt.Errorf("browser.resolvers.%s collides with packaged provider route hint %q; choose an institution name outside the provider-hint namespace", name, name)
		}
		if !resolverNameRE.MatchString(name) {
			return fmt.Errorf("browser.resolvers.%s name must be lowercase alphanumeric", name)
		}
		if err := validateOpenURLBase(inst.OpenURLBase); err != nil {
			return fmt.Errorf("browser.resolvers.%s.openurl_base_url %w", name, err)
		}
		if _, err := protocol.ResolverOrigin(inst.OpenURLBase); err != nil {
			return fmt.Errorf("browser.resolvers.%s.openurl_base_url %w", name, err)
		}
		if inst.ShibbolethEntityID != "" {
			if err := validateOpenURLBase(inst.ShibbolethEntityID); err != nil {
				return fmt.Errorf("browser.resolvers.%s.shibboleth_entity_id %w", name, err)
			}
		}
		if inst.ProquestAccountID != "" && (len(inst.ProquestAccountID) > 64 || !proquestAccountIDRE.MatchString(inst.ProquestAccountID)) {
			return fmt.Errorf("browser.resolvers.%s.proquest_account_id must be digits (max 64)", name)
		}
		if inst.OpenAthensDomain != "" {
			if err := ValidateOpenAthensDomain(inst.OpenAthensDomain); err != nil {
				return fmt.Errorf("browser.resolvers.%s.openathens_domain %w", name, err)
			}
		}
		if inst.EZproxyPrefix != "" {
			if err := ValidateEZproxyPrefix(inst.EZproxyPrefix); err != nil {
				return fmt.Errorf("browser.resolvers.%s.ezproxy_prefix %w", name, err)
			}
		}
		if err := validateInstitutionName(inst.InstitutionName); err != nil {
			return fmt.Errorf("browser.resolvers.%s.institution_name %w", name, err)
		}
		if err := validateLibKey(inst, c.Sources[SourceLibKey]); err != nil {
			return fmt.Errorf("browser.resolvers.%s.%w", name, err)
		}
		if err := validateDocumentDelivery(fmt.Sprintf("browser.resolvers.%s.document_delivery.", name), inst.DocumentDelivery); err != nil {
			return err
		}
	}
	for id, resolver := range c.Browser.ProfileResolvers {
		if !ValidBrowserProfileID(id) {
			return fmt.Errorf("browser.profile_resolvers keys must match %s", browserProfileIDRE)
		}
		if _, ok := c.InstitutionFor(resolver); resolver == "" || !ok {
			return fmt.Errorf("browser.profile_resolvers values must name a configured resolver (use default for browser.openurl_base_url)")
		}
	}
	if n := len(c.resolverOriginList()); n > MaxResolverOrigins {
		// hello_ack carries at most MaxResolverOrigins origins. Truncating
		// would leave the origins that sort last configured but without an
		// extension host permission, so their handoffs could never be steered.
		return fmt.Errorf("browser resolvers name %d distinct https origins, maximum %d (the extension is granted host permission for each)", n, MaxResolverOrigins)
	}
	if defaultResolver := strings.TrimSpace(c.Browser.DefaultResolver); defaultResolver != "" {
		if _, ok := c.InstitutionFor(defaultResolver); !ok {
			names := c.ResolverNames()
			if len(names) == 0 {
				return fmt.Errorf("browser.default_resolver %q is not configured (configured profiles: none)", defaultResolver)
			}
			return fmt.Errorf("browser.default_resolver %q is not configured (configured profiles: %s)", defaultResolver, strings.Join(names, ", "))
		}
		c.Browser.DefaultResolver = defaultResolver
	}
	// Both fields are multiplied by time.Second by their consumers, so an
	// unbounded value wraps time.Duration negative and makes every derived
	// deadline expire immediately instead of far in the future.
	if c.Browser.ActionExpirySeconds < 0 || c.Browser.ActionExpirySeconds > 30*24*60*60 {
		return fmt.Errorf("browser.action_expiry_seconds must be in 0..2592000")
	}
	if c.Actions.StaleAfterSeconds < 0 || c.Actions.StaleAfterSeconds > 365*24*60*60 {
		return fmt.Errorf("actions.stale_after_seconds must be in 0..31536000")
	}
	if err := c.Drive.validate(); err != nil {
		return err
	}
	if c.Captures.MaxPerHost < 1 || c.Captures.MaxPerHost > 1000 {
		return fmt.Errorf("captures.max_per_host must be in 1..1000")
	}
	if c.Captures.MaxAgeDays < 1 || c.Captures.MaxAgeDays > 365 {
		return fmt.Errorf("captures.max_age_days must be in 1..365")
	}
	if c.Retention.HistoryDays < 0 || c.Retention.HistoryDays > 36500 {
		return fmt.Errorf("retention.history_days must be in 0..36500")
	}
	switch c.Retraction.Scope {
	case RetractionScopeAcquired, RetractionScopeLibrary:
	default:
		return fmt.Errorf("retraction.scope must be acquired or library")
	}
	if err := validateControlURL(c.Updates.ControlURL); err != nil {
		return err
	}
	if strings.TrimSpace(c.Zotio.Executable) == "" && c.Zotio.AutoImport {
		return fmt.Errorf("zotio.auto_import requires zotio.executable")
	}
	if c.Zotio.TimeoutSeconds < 5 || c.Zotio.TimeoutSeconds > 600 {
		return fmt.Errorf("zotio.timeout_seconds must be in 5..600")
	}
	if c.Zotio.AttachmentMode != "stored" && c.Zotio.AttachmentMode != "linked-file" {
		return fmt.Errorf("zotio.attachment_mode must be stored or linked-file")
	}
	if c.Zotio.UnavailableRecheckDays < 1 || c.Zotio.UnavailableRecheckDays > 365 {
		return fmt.Errorf("zotio.unavailable_recheck_days must be in 1..365")
	}
	if err := protocol.ValidateTags("zotio.import_tags", c.Zotio.ImportTags); err != nil {
		return err
	}
	if strings.TrimSpace(c.Zotio.Executable) == "" && c.Zotio.ExceptionTags {
		return fmt.Errorf("zotio.exception_tags requires zotio.executable")
	}
	if strings.TrimSpace(c.Zotio.Executable) == "" && c.Zotio.RetractionTags {
		return fmt.Errorf("zotio.retraction_tags requires zotio.executable")
	}
	for name, s := range c.Sources {
		// A misspelled or reserved-but-unimplemented [sources.*] name is
		// otherwise accepted and silently does nothing, suppressing an
		// acquisition route the user asked for — the same failure mode
		// validateLibrary's doc comment argues must be a startup error.
		if _, known := validSourceNames[name]; !known && !removedSourceNames[name] {
			return fmt.Errorf("sources.%s is not a recognized source name (valid names: %s)", name, validSourceNamesList)
		}
		if s.BaseURLForDev != "" && !loopbackDevURL(s.BaseURLForDev) {
			return fmt.Errorf("sources.%s.base_url_for_dev must be an http URL on a loopback host (localhost, 127.0.0.1, or [::1])", name)
		}
		// A negative value does not throttle harder, it removes the throttle:
		// takeToken treats rate <= 0 as unlimited and reserve treats a limit
		// <= 0 as unmetered. So a typed minus sign silently deletes the exact
		// protection it appears to configure, and the operator has no way to
		// tell from the outside. Zero keeps its documented meaning — no
		// pacing, no ceiling — because that is a deliberate choice someone can
		// state; a negative number never is.
		if s.RatePerSec < 0 {
			return fmt.Errorf("sources.%s.rate_per_sec must not be negative (0 disables pacing)", name)
		}
		if s.Burst < 0 {
			return fmt.Errorf("sources.%s.burst must not be negative", name)
		}
		if s.MaxCostUSD < 0 {
			return fmt.Errorf("sources.%s.max_cost_usd must not be negative (0 means unmetered)", name)
		}
		if s.DailyCreditFraction < 0 || s.DailyCreditFraction > 1 {
			return fmt.Errorf("sources.%s.daily_credit_fraction must be in [0,1]", name)
		}
		if s.DailyCreditLimit < 0 {
			return fmt.Errorf("sources.%s.daily_credit_limit must not be negative (0 means unmetered ceiling)", name)
		}
	}
	if err := validateNotify(c.Notify); err != nil {
		return err
	}
	if c.Notify.WebhookURL != "" && !credential.ValidWebhookURL(c.Notify.WebhookURL) {
		return fmt.Errorf("notify.webhook_url must be an absolute https URL (plain http is accepted only for a loopback host)")
	}
	switch c.Notify.WebhookFormat {
	case "", WebhookFormatJSON, WebhookFormatNtfy, WebhookFormatSlack:
	default:
		return fmt.Errorf("notify.webhook_format must be %q, %q, or %q", WebhookFormatJSON, WebhookFormatNtfy, WebhookFormatSlack)
	}
	if c.Notify.WebhookSecret != "" && c.Notify.WebhookURL == "" {
		return fmt.Errorf("notify.webhook_secret is set but notify.webhook_url is empty")
	}
	if c.Hooks.OnReady != "" && (c.Hooks.TimeoutSeconds < 5 || c.Hooks.TimeoutSeconds > 600) {
		return fmt.Errorf("hooks.timeout_seconds must be in 5..600")
	}
	if err := validateOnReadyShell(c.Hooks.OnReady, runtime.GOOS); err != nil {
		return err
	}
	if err := validateOpenBooks(c.OpenBooks); err != nil {
		return err
	}
	if err := c.validateLibrary(); err != nil {
		return err
	}
	seenDiscovery := map[string]bool{}
	for _, name := range c.Discovery.Sources {
		// Selection here is discovery's own enablement, so a name papio has no
		// discovery backend for must fail closed rather than silently drop out
		// of the merge order — the same rule the [sources.*] keys above follow.
		if !validSourceNames[name].has(RoleDiscoveryBackend) {
			return fmt.Errorf("discovery.sources entry %q must be one of: %s", name, strings.Join(SourcesInRole(RoleDiscoveryBackend), ", "))
		}
		if seenDiscovery[name] {
			return fmt.Errorf("discovery.sources lists %q twice", name)
		}
		seenDiscovery[name] = true
	}
	return nil

}
func validateNotify(n Notify) error {
	if err := n.ValidateWebhookEvents(); err != nil {
		return err
	}
	switch n.Preset {
	case "", "quiet", "milestones", "verbose":
	default:
		return fmt.Errorf("notify.preset must be quiet, milestones, or verbose")
	}
	if n.MaxPerHour < 0 || n.MaxPerHour > 10000 {
		return fmt.Errorf("notify.max_per_hour must be in 0..10000")
	}
	switch n.QuietMode {
	case "", "hold", "drop":
	default:
		return fmt.Errorf("notify.quiet_mode must be hold or drop")
	}
	if n.DigestEveryMinutes < 0 || n.DigestEveryMinutes > 10080 {
		return fmt.Errorf("notify.digest_every_minutes must be in 0..10080")
	}
	if n.CompletionQuietMinutes < 0 || n.CompletionQuietMinutes > 1440 {
		return fmt.Errorf("notify.completion_quiet_minutes must be in 0..1440")
	}
	if n.CompletionMaxHoldMinutes < 0 || n.CompletionMaxHoldMinutes > 10080 {
		return fmt.Errorf("notify.completion_max_hold_minutes must be in 0..10080")
	}
	if n.StallAfterMinutes < 0 || n.StallAfterMinutes > 10080 {
		return fmt.Errorf("notify.stall_after_minutes must be in 0..10080")
	}
	if n.QuietHours != "" {
		if _, _, err := parseQuietHours(n.QuietHours); err != nil {
			return fmt.Errorf("notify.quiet_hours %w", err)
		}
	}
	for name, category := range n.Categories {
		if !validNotifyCategoryNames[name] {
			return fmt.Errorf("notify.categories.%s is not a recognized category", name)
		}
		if !validNotifyMode(category.Desktop) {
			return fmt.Errorf("notify.categories.%s.desktop must be off, digest, or immediate", name)
		}
		if !validNotifyMode(category.Webhook) {
			return fmt.Errorf("notify.categories.%s.webhook must be off, digest, or immediate", name)
		}
		if category.WindowSeconds < 0 || category.WindowSeconds > 86400 {
			return fmt.Errorf("notify.categories.%s.window_seconds must be in 0..86400", name)
		}
	}
	if n.CompletionMaxHoldMinutes > 0 && n.CompletionQuietMinutes > n.CompletionMaxHoldMinutes {
		return fmt.Errorf("notify.completion_quiet_minutes cannot exceed completion_max_hold_minutes")
	}
	return nil
}

// ValidateWebhookEvents keeps the outbound activity stream closed. In
// particular, notify.* audit events can never feed back into the webhook.
func (n Notify) ValidateWebhookEvents() error {
	for i, kind := range n.WebhookEvents {
		switch kind {
		case "job.transition", "campaign.chunk_submitted", "campaign.completed":
		default:
			return errors.New("notify.webhook_events accepts only job.transition, campaign.chunk_submitted and campaign.completed")
		}
		if slices.Contains(n.WebhookEvents[:i], kind) {
			return fmt.Errorf("notify.webhook_events lists %q twice", kind)
		}
	}
	return nil
}

func validNotifyMode(value string) bool {
	return value == "" || value == "off" || value == "digest" || value == "immediate"
}

func parseQuietHours(value string) (time.Duration, time.Duration, error) {
	if len(value) != 11 || value[5] != '-' || value[2] != ':' || value[8] != ':' {
		return 0, 0, fmt.Errorf("must use HH:MM-HH:MM")
	}
	parse := func(text string) (time.Duration, error) {
		for _, i := range [...]int{0, 1, 3, 4} {
			if text[i] < '0' || text[i] > '9' {
				return 0, fmt.Errorf("must use valid local times")
			}
		}
		hour := int(text[0]-'0')*10 + int(text[1]-'0')
		minute := int(text[3]-'0')*10 + int(text[4]-'0')
		if hour > 23 || minute > 59 {
			return 0, fmt.Errorf("must use valid local times")
		}
		return time.Duration(hour)*time.Hour + time.Duration(minute)*time.Minute, nil
	}
	start, err := parse(value[:5])
	if err != nil {
		return 0, 0, err
	}
	end, err := parse(value[6:])
	if err != nil {
		return 0, 0, err
	}
	if start == end {
		return 0, 0, fmt.Errorf("start and end must differ")
	}
	return start, end, nil
}

// validateLibrary is fail-closed on every field. A misconfigured holdings source
// must be a startup error, not a silently degraded one: the failure mode of a
// source papio half-understands is suppressing an acquisition the user wanted.
func (c *Config) validateLibrary() error {
	if len(c.Library.Sources) > MaxLibrarySources {
		return fmt.Errorf("library.sources lists %d sources, maximum %d", len(c.Library.Sources), MaxLibrarySources)
	}
	seen := make(map[string]bool, len(c.Library.Sources))
	for i, source := range c.Library.Sources {
		if source.Name == "" {
			return fmt.Errorf("library.sources[%d].name is required", i)
		}
		if strings.TrimSpace(source.Name) != source.Name {
			return fmt.Errorf("library.sources[%d].name must not have surrounding whitespace", i)
		}
		name := source.Name
		if seen[name] {
			return fmt.Errorf("library.sources lists name %q twice", name)
		}
		seen[name] = true
		switch source.Kind {
		case LibraryKindFile:
			source.Path = normalizeLibrarySourcePath(source.Path)
			c.Library.Sources[i].Path = source.Path
			if strings.TrimSpace(source.Path) == "" {
				return fmt.Errorf("library.sources[%q].path is required for kind %q", name, LibraryKindFile)
			}
			if !filepath.IsAbs(source.Path) {
				return fmt.Errorf("library.sources[%q].path must be absolute", name)
			}
			if len(source.Argv) > 0 || source.TimeoutSeconds != 0 || source.MaxOutputBytes != 0 || source.RefreshSeconds != 0 {
				return fmt.Errorf("library.sources[%q]: argv, timeout_seconds, max_output_bytes, and refresh_seconds apply only to kind %q", name, LibraryKindCommand)
			}
		case LibraryKindCommand:
			// The command's stdout is the export. A path beside it would be a
			// second, contradictory answer to "what does this source read?".
			if source.Path != "" {
				return fmt.Errorf("library.sources[%q].path must be empty for kind %q (the command's stdout is the export)", name, LibraryKindCommand)
			}
			if err := validateLibraryCommandArgv(source.Argv); err != nil {
				return fmt.Errorf("library.sources[%q].%w", name, err)
			}
			if _, err := source.CommandLimits(); err != nil {
				return fmt.Errorf("library.sources[%q].%w", name, err)
			}
		case "":
			return fmt.Errorf("library.sources[%q].kind is required (%q or %q)", name, LibraryKindFile, LibraryKindCommand)
		default:
			return fmt.Errorf("library.sources[%q].kind %q is not supported (only %q or %q)", name, source.Kind, LibraryKindFile, LibraryKindCommand)
		}
		switch source.Format {
		case "", string(bibparse.FormatBibTeX), string(bibparse.FormatRIS), string(bibparse.FormatCSLJSON), string(bibparse.FormatNBIB):
		default:
			return fmt.Errorf("library.sources[%q].format %q must be empty or one of %s, %s, %s, %s",
				name, source.Format,
				bibparse.FormatBibTeX, bibparse.FormatRIS, bibparse.FormatCSLJSON, bibparse.FormatNBIB)
		}
		switch source.Claim {
		case LibraryClaimPDFPresent, LibraryClaimRecordPresent:
		default:
			return fmt.Errorf("library.sources[%q].claim must be %q or %q", name, LibraryClaimPDFPresent, LibraryClaimRecordPresent)
		}
	}
	return nil
}

// extensionIDRE matches Chrome's a-p base16 extension ID alphabet.
var extensionIDRE = regexp.MustCompile(`^[a-p]{32}$`)

// firefoxExtensionIDRE matches Gecko's email-like or braced-GUID add-on ID.
var firefoxExtensionIDRE = regexp.MustCompile(`^[a-zA-Z0-9._%+-]+@[a-zA-Z0-9.-]+$|^\{[0-9a-fA-F-]{36}\}$`)

var resolverNameRE = regexp.MustCompile(`^[a-z0-9]+$`)
var proquestAccountIDRE = regexp.MustCompile(`^[0-9]+$`)
var browserProfileIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// ValidBrowserProfileID matches a profile ID exactly, without folding or trimming.
func ValidBrowserProfileID(id string) bool { return browserProfileIDRE.MatchString(id) }

// validateInstitutionName bounds the name the acquisition agent may type into
// a publisher's organisation search: at most 200 code points and no control
// characters. The error reads as the tail of a "browser.institution_name "
// message.
func validateInstitutionName(name string) error {
	if !utf8.ValidString(name) || utf8.RuneCountInString(name) > 200 || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return fmt.Errorf("must be at most 200 characters with no control characters")
	}
	return nil
}

// openAthensDomainRE matches a bare lowercase DNS name of at least two labels:
// letters, digits and hyphens, no label starting or ending with a hyphen.
var openAthensDomainRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// ValidateOpenAthensDomain checks an OpenAthens organisation domain, the
// `<domain>` in `go.openathens.net/redirector/<domain>`. It is spliced into a
// URL path, so it must be a bare lowercase DNS name: no scheme, slash, port,
// query, userinfo, whitespace or percent escape. The error reads as the tail of
// a "browser.openathens_domain " message. The URL builder calls this too, so a
// value that bypassed config loading still cannot reach a URL.
func ValidateOpenAthensDomain(domain string) error {
	if len(domain) > 253 || !openAthensDomainRE.MatchString(domain) {
		return fmt.Errorf("must be a bare lowercase DNS name such as example.edu (letters, digits, hyphens and dots; no scheme, slash, port or query)")
	}
	return nil
}

// validateOpenURLBase requires an absolute https URL that can carry an OpenURL
// query. A fragment is refused because callers append the query to the base:
// "…#home?url_ver=…" puts every parameter in client-side fragment data, so the
// resolver receives none of them. Userinfo is refused because nothing in a
// resolver or entityID URL legitimately carries a credential.
func validateOpenURLBase(base string) error {
	u, err := url.Parse(base)
	if err != nil || u.Scheme != "https" || u.Host == "" || strings.TrimSpace(base) != base {
		return fmt.Errorf("must be an absolute https URL")
	}
	if u.Fragment != "" || strings.Contains(base, "#") {
		return fmt.Errorf("must not contain a fragment (#…); the OpenURL query is appended to the base")
	}
	if u.User != nil {
		return fmt.Errorf("must not contain userinfo")
	}
	return nil
}

// loopbackDevURL reports whether raw is a plain-http URL whose host is exactly
// loopback. The override receives the source's stored API credential, so a
// textual prefix test is not enough: "http://localhost.attacker.example" and
// "http://127.0.0.1.attacker.example" begin with a loopback spelling yet
// resolve anywhere, and userinfo would let "http://localhost@evil" pass too.
func loopbackDevURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "http" && u.User == nil && credential.LoopbackHost(u.Hostname())
}

var documentDeliveryHostRE = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*$`)

// canonicalizeDocumentDeliveryHost returns the shared key used for both
// allowed_hosts entries and destination URLs.
func canonicalizeDocumentDeliveryHost(raw string) (string, error) {
	host := strings.TrimSuffix(strings.ToLower(raw), ".")
	if host == "" {
		return "", errors.New("empty host")
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}
	// Use the Lookup profile, not Display, because this value is a DNS lookup
	// key, not a presentation name. Lookup applies UTS #46 mapping and strict
	// label validation.
	host, err := idna.Lookup.ToASCII(host)
	if err != nil {
		return "", err
	}
	host = strings.ToLower(host)
	if !documentDeliveryHostRE.MatchString(host) {
		return "", errors.New("invalid host")
	}
	return host, nil
}

func parseDocumentDeliveryAllowedHost(raw string) (string, string, error) {
	const reason = "must be a bare hostname with an optional numeric port"
	if raw == "" || strings.TrimSpace(raw) != raw || strings.ContainsAny(raw, "/?#@\\") {
		return "", "", errors.New(reason)
	}
	// Handle IP literals before url.Parse. url.Parse treats an unbracketed
	// IPv6 literal as a malformed authority, and it has no unambiguous port.
	if net.ParseIP(strings.TrimSuffix(raw, ".")) != nil {
		host, err := canonicalizeDocumentDeliveryHost(raw)
		if err != nil {
			return "", "", errors.New(reason)
		}
		return host, "", nil
	}
	u, err := url.Parse("//" + raw)
	if err != nil || u.Scheme != "" || u.Host == "" || u.User != nil || u.Path != "" || u.RawPath != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", errors.New(reason)
	}
	hostPort := u.Host
	host := ""
	port := ""
	switch {
	case strings.HasPrefix(hostPort, "["):
		host, port, err = net.SplitHostPort(hostPort)
		if err != nil {
			if !strings.HasSuffix(hostPort, "]") {
				return "", "", errors.New(reason)
			}
			host, port, err = net.SplitHostPort(hostPort + ":")
			if err != nil {
				return "", "", errors.New(reason)
			}
		} else if port == "" {
			return "", "", errors.New(reason)
		}
	case strings.Count(hostPort, ":") == 0:
		host = hostPort
	case strings.Count(hostPort, ":") == 1:
		host, port, err = net.SplitHostPort(hostPort)
		if err != nil || port == "" {
			return "", "", errors.New(reason)
		}
	default:
		// An unbracketed IPv6 literal has no unambiguous port separator.
		host = hostPort
	}
	host, err = canonicalizeDocumentDeliveryHost(host)
	if err != nil {
		return "", "", errors.New(reason)
	}
	if strings.HasPrefix(hostPort, "[") {
		ip := net.ParseIP(host)
		if ip == nil || ip.To4() != nil {
			return "", "", errors.New(reason)
		}
	}
	if port != "" {
		if len(port) < 1 || len(port) > 5 {
			return "", "", errors.New(reason)
		}
		for _, r := range port {
			if r < '0' || r > '9' {
				return "", "", errors.New(reason)
			}
		}
	}
	return host, port, nil
}

func validateDocumentDeliveryDestination(prefix, field, raw string, allowed map[string][]string) error {
	u, err := url.Parse(raw)
	host := ""
	port := ""
	if err == nil {
		canonicalHost, hostErr := canonicalizeDocumentDeliveryHost(u.Hostname())
		if hostErr == nil {
			host = canonicalHost
		}
		// Keep host empty on conversion failure: it must fail closed.
		port = u.Port()
		if port == "" && u.Scheme == "https" {
			port = "443"
		}
	}
	for _, allowedPort := range allowed[host] {
		if allowedPort == "" || allowedPort == port {
			return nil
		}
	}
	return fmt.Errorf("%s%s host %q is not allowed by allowed_hosts", prefix, field, host)
}

// AllowsForm checks a provider-supplied form against the same host and port
// rules used for configured delivery destinations.
func (d *DocumentDelivery) AllowsForm(raw string) bool {
	return validateDocumentDeliveryAllowedHosts("", &DocumentDelivery{BaseURL: raw, AllowedHosts: d.AllowedHosts}) == nil
}

// An allowlist entry without a port matches its host on any port; an entry
// with a port must match both the destination host and its effective port.
func validateDocumentDeliveryAllowedHosts(prefix string, d *DocumentDelivery) error {
	if len(d.AllowedHosts) == 0 {
		return nil
	}
	allowed := make(map[string][]string, len(d.AllowedHosts))
	for _, raw := range d.AllowedHosts {
		host, port, err := parseDocumentDeliveryAllowedHost(raw)
		if err != nil {
			return fmt.Errorf("%sallowed_hosts entry %q %w", prefix, raw, err)
		}
		allowed[host] = append(allowed[host], port)
	}
	if d.BaseURL != "" {
		if err := validateDocumentDeliveryDestination(prefix, "base_url", d.BaseURL, allowed); err != nil {
			return err
		}
	}
	if d.PatronWebBaseURL != "" {
		if err := validateDocumentDeliveryDestination(prefix, "patron_web_base_url", d.PatronWebBaseURL, allowed); err != nil {
			return err
		}
	}
	return nil
}

// documentDeliveryKinds is the exhaustive set of document_delivery.kind
// values v1's adapter has shipped (ADR-0017 Decision 2): a kind whose
// implementation does not exist must not parse, the same fail-closed rule
// validSourceNames applies to sources.
var documentDeliveryKinds = map[string]bool{
	"openurl": true,
	"libkey":  true,
	"illiad":  true,
	"custom":  true,
}

// documentDeliveryAutoCapableKinds is v1's set of kinds that can compile
// auto_capable (ADR-0017 Decision 3A): only source-controlled API
// integrations with a deterministic submission-and-reconciliation contract.
// openurl, libkey, and custom route to a form and are permanently
// prefill-only.
var documentDeliveryAutoCapableKinds = map[string]bool{
	"illiad": true,
}

// validateDocumentDelivery is fail-closed on every field (ADR-0017 Decision
// 2 and 3A): a misconfigured or half-declared document-delivery profile must
// be a startup error, not a route that silently compiles prefill_only, or
// worse, silently auto-submits. prefix already ends in "." and names the
// document_delivery table (e.g. "browser.document_delivery."), so every
// message below starts with the field name.
func validateDocumentDelivery(prefix string, d *DocumentDelivery) error {
	if d == nil {
		return nil
	}
	kind := strings.TrimSpace(d.Kind)
	switch {
	case kind == "":
		return fmt.Errorf("%skind is required (openurl, libkey, illiad, or custom)", prefix)
	case kind == "oclc" || kind == "rapido":
		return fmt.Errorf("%skind %q is not implemented; the ADR names them as intended providers", prefix, kind)
	case !documentDeliveryKinds[kind]:
		return fmt.Errorf("%skind %q is not a recognized document-delivery kind (openurl, libkey, illiad, or custom)", prefix, kind)
	}
	if d.BaseURL != "" {
		if err := validateOpenURLBase(d.BaseURL); err != nil {
			return fmt.Errorf("%sbase_url %w", prefix, err)
		}
	}
	switch d.SubmitPolicy {
	case "", "never", "prefill_only", "auto_if_unconditional":
	default:
		return fmt.Errorf("%ssubmit_policy must be never, prefill_only, or auto_if_unconditional", prefix)
	}
	if d.SubmitPolicy == "auto_if_unconditional" && !documentDeliveryAutoCapableKinds[kind] {
		// V1's only source-controlled API integration with a deterministic
		// submission-and-reconciliation contract is illiad; openurl, libkey,
		// and custom route to a form and supply no such contract, so they
		// are permanently prefill-only (ADR-0017 Decision 3A).
		return fmt.Errorf("%ssubmit_policy \"auto_if_unconditional\" requires kind \"illiad\" (openurl, libkey, and custom route to a form and are permanently prefill-only; ADR-0017 Decision 3A)", prefix)
	}
	switch d.LegalBasis {
	case "", "institution_policy", "copyright_act_s49", "unknown":
	default:
		return fmt.Errorf("%slegal_basis must be institution_policy, copyright_act_s49, or unknown", prefix)
	}
	switch d.PatronAttestation {
	case "", "not_required", "standing_completed", "per_request", "unknown":
	default:
		return fmt.Errorf("%spatron_attestation must be not_required, standing_completed, per_request, or unknown", prefix)
	}
	switch d.PatronFeePolicy {
	case "", "zero_standard", "per_request", "unknown":
	default:
		return fmt.Errorf("%spatron_fee_policy must be zero_standard, per_request, or unknown", prefix)
	}
	for _, class := range d.RequestClasses {
		if class != "digital_journal_article" {
			return fmt.Errorf("%srequest_classes entry %q is not modelled yet (only digital_journal_article)", prefix, class)
		}
	}
	if d.APIKey != "" && kind != "illiad" {
		// A key on a form-kind profile is dead config: openurl, libkey, and
		// custom route to a form the browser opens and never call an API
		// with a credential (ADR-0017 Decision 2).
		return fmt.Errorf("%sapi_key is set but kind is %q, not \"illiad\" (a key on a form-kind profile is dead config)", prefix, kind)
	}
	if d.PatronWebBaseURL != "" {
		if err := validateOpenURLBase(d.PatronWebBaseURL); err != nil {
			return fmt.Errorf("%spatron_web_base_url %w", prefix, err)
		}
		if kind != "illiad" {
			// Same fail-closed rule as api_key above: only illiad's
			// fulfilled-request retrieval route (2026-08-07 ADR-0017
			// amendment) ever reads this field.
			return fmt.Errorf("%spatron_web_base_url is set but kind is %q, not \"illiad\" (a form-kind profile has no fulfilled-request retrieval route; this is dead config)", prefix, kind)
		}
	}
	if err := validateDocumentDeliveryAllowedHosts(prefix, d); err != nil {
		return err
	}
	return nil
}

// EffectiveAdoptionRoot returns the directory papio steers browser downloads
// into and creates per-job landing directories under: download_adoption_root
// when set, otherwise DefaultAdoptionRoot (<user downloads dir>/papio).
//
// The default is derived from the browser's download directory rather than
// the data directory because browser steering has no other reachable target
// (see config.AdoptionDirName). The historical <data_dir>/adoptions default
// was addressable only by the daemon, so a default install adopted nothing;
// LegacyAdoptionRoot keeps it in the read path so that is fixed without
// stranding anything already sitting there.
func (c *Config) EffectiveAdoptionRoot() string {
	if c.Browser.AdoptionRoot != "" {
		return c.Browser.AdoptionRoot
	}
	return DefaultAdoptionRoot()
}

// LegacyAdoptionRoot returns the superseded <data_dir>/adoptions root, or ""
// when there is no distinct one to consider. It is a drain-only location:
// papio still adopts settled files and collects terminal job directories
// there, and never creates new landing directories in it.
func (c *Config) LegacyAdoptionRoot() string {
	if c.DataDir == "" {
		return ""
	}
	legacy := filepath.Join(c.DataDir, legacyAdoptionDirName)
	if legacy == c.EffectiveAdoptionRoot() {
		return ""
	}
	return legacy
}

// AdoptionRoots is the ordered adoption search path: the effective root
// first, then the legacy root when it is distinct. Every reader (sweeps,
// per-job scans, path confinement) walks this list; every writer uses
// EffectiveAdoptionRoot alone.
func (c *Config) AdoptionRoots() []string {
	if legacy := c.LegacyAdoptionRoot(); legacy != "" {
		return []string{c.EffectiveAdoptionRoot(), legacy}
	}
	return []string{c.EffectiveAdoptionRoot()}
}

// RequireAccessMode returns the mode or ErrAccessModeUnset.
func (c *Config) RequireAccessMode() (string, error) {
	if c.AccessMode == "" {
		return "", &ErrAccessModeUnset{Path: c.Path}
	}
	return c.AccessMode, nil
}

// EffectiveAccessMode resolves the access mode governing one job, given that
// job's snapshotted Policy.AccessMode.
//
// Two rules compose here, and both are needed.
//
// The snapshot is honoured, because Submit records the mode in force for the
// job including a per-request access_mode_override, and a decision path that
// read c.AccessMode directly silently discarded the override. That was a live
// defect: the override was validated, snapshotted, and printed by diagnose
// while every code path that actually decided whether to open an institutional
// handoff consulted the daemon-wide default instead.
//
// The snapshot is also re-clamped against the current configuration, because
// the daemon-wide mode is the operator's standing decision and must keep
// restraining work already in the queue. Honouring the snapshot alone would
// make the ceiling apply only at submit, so an operator tightening
// delegated -> conservative would not stop jobs already recorded from opening
// the handoff tabs they just revoked — inverting the invariant the clamp
// exists to protect. Re-clamping is monotone: it can only ever lower the mode.
//
// A row written before policies carried a mode falls back to the configured
// value, as does a job whose pinned mode Retry released.
func (c *Config) EffectiveAccessMode(policyMode string) string {
	return c.NarrowAccessMode(c.AccessMode, strings.TrimSpace(policyMode))
}

// accessModeRank orders the modes by how much papio will do without a human.
var accessModeRank = map[string]int{ModeConservative: 0, ModeAssisted: 1, ModeDelegated: 2}

// NarrowAccessMode returns whichever of the configured mode and a per-request
// override does less without a human.
//
// A per-request override may narrow, never widen. The daemon-wide access_mode
// is the operator's standing decision — first-run setup refuses to select one
// silently — and it is also the only brake that exists: papio has no admission
// control, no queue cap, and no drain, so under assisted or delegated an
// exhausted work parks on a human action that never expires. If a submitter
// could raise the mode, any process reaching the owner-only IPC socket,
// including an agent driving the MCP surface, could mint unbounded handoff tabs
// on a daemon whose operator deliberately opted out of opening any.
//
// Narrowing stays fully supported, which is what the override is actually for:
// a cohort submitter asking for conservative on a delegated daemon gets
// conservative. An operator who genuinely wants more automation edits their
// configuration, which is a deliberate act rather than a request parameter.
func (c *Config) NarrowAccessMode(configured, override string) string {
	configuredRank, knownConfigured := accessModeRank[configured]
	if !knownConfigured {
		// No operator ceiling on record. RequireAccessMode refuses to submit in
		// this state, so reaching it on a read means the mode was removed or
		// corrupted after the job was recorded — and deleting access_mode is the
		// most drastic tightening an operator can perform. Returning the job's
		// own mode here would make that gesture the one setting that WIDENS,
		// leaving already-recorded delegated jobs unrestrained. Fail closed.
		return ModeConservative
	}
	if override == "" {
		return configured
	}
	overrideRank, knownOverride := accessModeRank[override]
	if !knownOverride {
		// An unreadable snapshot is not evidence of permission. Submit validates
		// the enum, so a value that is not a known mode means corrupt or
		// hand-edited policy_json, and resolving it to the daemon-wide default
		// would let corruption raise a job to whatever the daemon allows.
		return ModeConservative
	}
	if overrideRank >= configuredRank {
		return configured
	}
	return override
}

// FetchTimeout is Fetch.TimeoutSeconds as a duration.
func (c *Config) FetchTimeout() time.Duration {
	return time.Duration(c.Fetch.TimeoutSeconds) * time.Second
}

// SourcePolicy returns the effective source policy (zero value when absent).
// Pacing is derived here rather than stored, because Save marshals Sources:
// writing a derived rate back into config.toml would turn it into an explicit
// operator setting that outlives the credential that justified it, and removing
// the credential would then leave papio pacing an unauthenticated tier at 120x
// its allowance.
func (c *Config) SourcePolicy(name string) Source {
	return EffectiveSourcePolicy(name, c.Sources[name])
}

// InstitutionFor returns the institutional-access identity for a resolver
// profile. The empty name (and the explicit "default" name) select the default
// institution expressed by the top-level Browser fields; any other name selects
// a named profile from Browser.Resolvers. The boolean reports whether a usable
// profile exists (default: a non-empty OpenURL base; named: map presence).
func (c *Config) InstitutionFor(name string) (Institution, bool) {
	if name == "" || name == "default" {
		inst := Institution{
			OpenURLBase:         c.Browser.OpenURLBase,
			ShibbolethEntityID:  c.Browser.ShibbolethEntityID,
			ProquestAccountID:   c.Browser.ProquestAccountID,
			OpenAthensDomain:    c.Browser.OpenAthensDomain,
			EZproxyPrefix:       c.Browser.EZproxyPrefix,
			InstitutionName:     c.Browser.InstitutionName,
			LibKeyMode:          c.Browser.LibKeyMode,
			LibKeyLibraryID:     c.Browser.LibKeyLibraryID,
			LibKeyAPIKey:        c.Browser.LibKeyAPIKey,
			LibKeyCredentialRef: c.Browser.LibKeyCredentialRef,
			DocumentDelivery:    c.Browser.DocumentDelivery,
		}
		return inst, inst.OpenURLBase != ""
	}
	inst, ok := c.Browser.Resolvers[name]
	return inst, ok
}

// OpenURLBaseFor returns the configured OpenURL base for a resolver profile.
// Its boolean result distinguishes a configured profile from one that is merely
// unavailable because no base has been configured.
func (c *Config) OpenURLBaseFor(name string) (string, bool) {
	inst, ok := c.InstitutionFor(name)
	return inst.OpenURLBase, ok
}

// ResolverNames returns the selectable resolver profiles in stable order.
func (c *Config) ResolverNames() []string {
	names := make([]string, 0, len(c.Browser.Resolvers)+1)
	if c.Browser.OpenURLBase != "" {
		names = append(names, "default")
	}
	for name := range c.Browser.Resolvers {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// ResolverOrigins returns the distinct https origins of every configured OpenURL
// resolver base (default plus each named profile), sorted. The extension needs a
// host permission on a resolver origin to steer its "full text options" menu; it
// requests exactly these origins and drops any already covered by a static
// host_permission. Institution identity therefore lives only in the user's
// config, never in extension code.
func (c *Config) ResolverOrigins() []string {
	origins := c.resolverOriginList()
	// Defensive only: validate rejects configs beyond the protocol cap.
	if len(origins) > MaxResolverOrigins {
		origins = origins[:MaxResolverOrigins]
	}
	return origins
}

// MaxResolverOrigins is the hello_ack.resolver_origins protocol cap.
const MaxResolverOrigins = 32

func (c *Config) resolverOriginList() []string {
	seen := make(map[string]struct{})
	origins := make([]string, 0, len(c.Browser.Resolvers)+1)
	add := func(base string) {
		if base == "" {
			return
		}
		// Validate refuses a base without a canonical origin; a Config built
		// without Validate skips it rather than emit a hello_ack entry the
		// extension would refuse.
		origin, err := protocol.ResolverOrigin(base)
		if err != nil {
			return
		}
		if _, dup := seen[origin]; dup {
			return
		}
		seen[origin] = struct{}{}

		origins = append(origins, origin)
	}
	add(c.Browser.OpenURLBase)
	for _, inst := range c.Browser.Resolvers {
		add(inst.OpenURLBase)
	}
	slices.Sort(origins)
	return origins
}

// ResolverProfilesForOrigin returns every configured profile served by one
// resolver origin, in stable order. Matching includes the effective HTTPS port
// because two profiles on the same hostname may legitimately use different
// resolver listeners.
//
// It returns the whole set rather than failing closed on a shared origin
// because that decision does not belong here: whether those profiles may
// share one observation depends on whether they share one human sign-in
// entry, which is the daemon's authentication claim, not a config fact. The
// caller resolves the set against that claim
// (browser.Bridge.profilesSharingOneClaim) and fails closed across claims.
//
// The single-profile form used to answer "ambiguous" here, and the config
// format invites exactly the ambiguity it refused: the operator's primary
// institution is configured at the top level AND named under
// [browser.resolvers.<name>] so a job can request it explicitly, both
// entries carrying one openurl_base_url. Every uncorrelated
// session_evidence frame for their own library was therefore dropped, with
// no profile evidence row and no sibling re-offer. Measured live 2026-08-20:
// two browser.session_evidence events landed the moment a real library
// sign-in completed, and nothing was recorded or released.
func (c *Config) ResolverProfilesForOrigin(origin string) []string {
	origin = strings.TrimSpace(origin)
	u, err := url.Parse(origin)
	if err != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return nil
	}
	// Both sides go through the hello_ack canonical form, so a configured
	// zero-padded or explicit-443 port matches the origin the browser reports.
	want, err := protocol.ResolverOrigin(origin)
	if err != nil {
		return nil
	}
	var matches []string
	seen := make(map[string]struct{})
	for _, name := range c.ResolverNames() {
		inst, ok := c.InstitutionFor(name)
		if !ok || inst.OpenURLBase == "" {
			continue
		}
		if got, err := protocol.ResolverOrigin(inst.OpenURLBase); err != nil || got != want {
			continue
		}
		canonical := resolverProfileName(name)
		if _, dup := seen[canonical]; dup {
			continue
		}
		seen[canonical] = struct{}{}
		matches = append(matches, canonical)
	}
	slices.Sort(matches)
	return matches
}

func resolverProfileName(name string) string {
	if name == "" || name == "default" {
		return "default"
	}
	return name
}

var cmdPapioPercentRef = regexp.MustCompile(`(?i)%PAPIO_`)

// validateOnReadyShell refuses, on Windows, an on_ready command that expands a
// PAPIO_* variable with %NAME%. cmd.exe substitutes the value into the command
// line before parsing it, so remote metadata such as a title would be read as
// command syntax.
func validateOnReadyShell(command, goos string) error {
	if goos == "windows" && cmdPapioPercentRef.MatchString(command) {
		return fmt.Errorf("hooks.on_ready must not reference %%PAPIO_*%% on Windows: cmd.exe expands it before parsing, so job metadata would run as commands; read the values inside a script instead (PowerShell $env:PAPIO_TITLE, or a batch file using setlocal EnableDelayedExpansion and !PAPIO_TITLE!)")
	}
	return nil
}
