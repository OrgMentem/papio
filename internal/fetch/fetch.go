// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package fetch

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// Resolver resolves a host immediately before each request hop. Implementations
// must return every address they would use; a single forbidden address refuses
// the whole host rather than choosing a convenient public address.
type Resolver interface {
	LookupNetIP(context.Context, string, string) ([]netip.Addr, error)
}

// Downloader downloads candidates with an injected resolver and transport.
// It owns neither injected dependency and never changes a supplied transport.
type requestSchemeKey struct{}

// HostGate, when non-nil, runs before every request hop (initial URL and
// each redirect target) beside the SSRF policy. It reports whether the hop
// may proceed; a refusal aborts the download with a *Error naming the gate
// (ClassInvalid, HTTPStatus 0) before any request reaches that host. It is
// nil by default: the downloader alone never suppresses. The app wires its
// host-suppression state through this hook, so the check runs per hop inside
// the redirect loop rather than once on the candidate host.
type HostGate func(ctx context.Context, host string) error

type Downloader struct {
	policy          Policy
	resolver        Resolver
	transport       http.RoundTripper
	followRedirects bool
	hostGate        HostGate
}

// New constructs a bounded downloader. A nil resolver uses net.DefaultResolver
// and a nil transport uses a private clone of http.DefaultTransport.
func New(policy Policy, resolver Resolver, transport http.RoundTripper) (*Downloader, error) {
	return newDownloader(policy, resolver, transport, true)
}

func newDownloader(policy Policy, resolver Resolver, transport http.RoundTripper, followRedirects bool) (*Downloader, error) {
	if policy.HeaderTimeout == 0 {
		policy.HeaderTimeout = policy.Timeout
	}
	if policy.BodyTimeout == 0 {
		policy.BodyTimeout = policy.Timeout
	}
	if err := validatePolicy(policy); err != nil {
		return nil, err
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	if transport == nil {
		transport = http.DefaultTransport
	}
	d := &Downloader{policy: policy, resolver: resolver, followRedirects: followRedirects}
	d.transport = d.secureTransport(transport)
	return d, nil
}

// SetHostGate installs the per-hop host gate. A nil gate disables the check.
// It must be set before Download; changing it mid-download races.
func (d *Downloader) SetHostGate(gate HostGate) {
	d.hostGate = gate
}

func validatePolicy(p Policy) error {
	if p.MaxBytes <= 0 {
		return fmt.Errorf("fetch policy MaxBytes must be positive")
	}
	if p.Timeout <= 0 || p.ConnectTimeout <= 0 || p.HeaderTimeout <= 0 || p.BodyTimeout <= 0 {
		return fmt.Errorf("fetch policy timeouts must be positive")
	}
	if p.MaxRedirects < 0 {
		return fmt.Errorf("fetch policy MaxRedirects cannot be negative")
	}
	return nil
}

// Download fetches rawURL into quarantinePath. quarantinePath must not exist;
// it is opened once with O_EXCL and removed on every unsuccessful attempt.
func (d *Downloader) Download(ctx context.Context, rawURL, quarantinePath string) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Result{}, invalid("invalid request URL")
	}
	return d.DownloadRequest(ctx, req, quarantinePath)
}

// Fetch is an alias for Download.
func (d *Downloader) Fetch(ctx context.Context, rawURL, quarantinePath string) (Result, error) {
	return d.Download(ctx, rawURL, quarantinePath)
}

// DownloadWithHeaders downloads rawURL with ephemeral request headers. Headers
// are copied into the request and are never retained in Result or Error. On a
// redirect outside the original origin, every caller-supplied header is removed
// before the next hop so source credentials and request metadata cannot leak.
func (d *Downloader) DownloadWithHeaders(ctx context.Context, rawURL string, headers map[string]string, quarantinePath string) (Result, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return Result{}, invalid("invalid request URL")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	return d.DownloadRequest(ctx, req, quarantinePath)
}

// DownloadRequest downloads a GET request. It preserves request headers on the
// first hop only; on a redirect outside the original origin, it removes every
// caller-supplied header before the next hop.
func (d *Downloader) DownloadRequest(ctx context.Context, request *http.Request, quarantinePath string) (Result, error) {
	if request == nil || request.URL == nil {
		return Result{}, invalid("invalid request")
	}
	if request.Method != http.MethodGet {
		return Result{}, invalid("only GET requests are supported")
	}
	if quarantinePath == "" {
		return Result{}, invalid("quarantine path is required")
	}

	overall, cancelOverall := context.WithTimeout(ctx, d.policy.Timeout)
	defer cancelOverall()

	current := request.Clone(overall)
	current.Body = nil
	current.GetBody = nil
	current.Method = request.Method
	redirects := 0

	for {
		if err := d.validateURL(overall, current.URL); err != nil {
			return Result{}, err
		}
		if d.hostGate != nil {
			if err := d.hostGate(overall, strings.ToLower(current.URL.Hostname())); err != nil {
				return Result{}, err
			}
		}
		resp, err := d.roundTrip(overall, current, nil)
		if err != nil {
			return Result{}, classifyRequestError(err)
		}

		if d.followRedirects && isRedirect(resp.StatusCode) {
			location := resp.Header.Get("Location")
			closeBody(resp)
			if location == "" {
				return Result{}, answeredBy(invalidStatus(resp.StatusCode, "redirect missing location"), current.URL)
			}
			if redirects >= d.policy.MaxRedirects {
				return Result{}, answeredBy(invalidStatus(resp.StatusCode, "redirect limit exceeded"), current.URL)
			}
			nextURL, err := current.URL.Parse(location)
			if err != nil {
				return Result{}, answeredBy(invalidStatus(resp.StatusCode, "invalid redirect location"), current.URL)
			}
			next := current.Clone(overall)
			next.URL = nextURL
			next.Host = ""
			if !sameOrigin(current.URL, nextURL) {
				next.Header = crossHostHeaders(next.Header)
			}
			current = next
			redirects++
			continue
		}

		result, err := d.saveResponse(overall, resp, current.URL, quarantinePath)
		if err != nil {
			return Result{}, answeredBy(err, current.URL)
		}
		return result, nil
	}
}

// answeredBy names the host that answered on a failure the response itself
// decided: an HTTP status verdict, a challenge, a non-PDF payload, or a size
// violation. Failures with no answer to attribute (body read timeouts,
// network drops, local quarantine errors) keep FinalHost empty, so the
// store never records a responder that did not refuse anything.
func answeredBy(err error, u *url.URL) error {
	var fe *Error
	if !errors.As(err, &fe) || u == nil {
		return err
	}
	switch kind := fe.FailureKind(); {
	case fe.HTTPStatus > 0, kind == FetchKindChallenge, kind == FetchKindNotAPDF, kind == FetchKindSizeLimit:
		fe.FinalHost = strings.ToLower(u.Hostname())
	}
	return err
}

// errHeaderDeadline is the cause the header timer cancels with. It wraps
// context.DeadlineExceeded so a slow host classifies as a timeout, not as a
// caller cancellation. The header phase cannot be a plain WithTimeout: its
// context carries the response body, which must outlive the header deadline
// once headers arrive, so the timer is stopped rather than left to expire.
var errHeaderDeadline = fmt.Errorf("response header deadline: %w", context.DeadlineExceeded)

// headerErr reports why the header context ended: its own deadline, or else
// the error of the parent it inherited.
func headerErr(headerCtx context.Context) error {
	if cause := context.Cause(headerCtx); errors.Is(cause, errHeaderDeadline) {
		return cause
	}
	return headerCtx.Err()
}

func (d *Downloader) roundTrip(overall context.Context, request *http.Request, complete func(*http.Response)) (*http.Response, error) {
	headerCtx, cancelHeader := context.WithCancelCause(overall)
	headerCtx = context.WithValue(headerCtx, requestSchemeKey{}, strings.ToLower(request.URL.Scheme))
	timer := time.AfterFunc(d.policy.HeaderTimeout, func() { cancelHeader(errHeaderDeadline) })
	defer timer.Stop()
	req := request.Clone(headerCtx)
	if req.Header.Get("User-Agent") == "" && d.policy.UserAgent != "" {
		req.Header.Set("User-Agent", d.policy.UserAgent)
	}
	type roundTripResult struct {
		response *http.Response
		err      error
	}
	result := make(chan roundTripResult, 1)
	go func() {
		response, err := d.transport.RoundTrip(req) //nolint:bodyclose // late responses are drained/closed via closeBody in the deadline branch below; the success path returns the body to the caller who closes it.
		if complete != nil {
			// Headers have arrived. Accounting still has the overall deadline,
			// but a slow ledger must not turn timely headers into a timeout.
			timer.Stop()
			complete(response)
		}
		result <- roundTripResult{response: response, err: err}
	}()

	select {
	case done := <-result:
		// A transport may complete at the same time as the header deadline.
		// Prefer the deadline so a late response can never bypass this bound.
		if headerCtx.Err() != nil {
			closeBody(done.response)
			return nil, headerErr(headerCtx)
		}
		if done.err != nil {
			cancelHeader(nil)
			return nil, done.err
		}
		if done.response == nil || done.response.Body == nil {
			cancelHeader(nil)
			return nil, errors.New("transport returned an empty response")
		}
		return done.response, nil
	case <-headerCtx.Done():
		// A non-conforming injected transport may ignore request contexts. Return
		// at the deadline anyway, then close a late response without surfacing it.
		go func() {
			done := <-result
			closeBody(done.response)
		}()
		return nil, headerErr(headerCtx)
	}
}

func (d *Downloader) saveResponse(overall context.Context, resp *http.Response, u *url.URL, quarantinePath string) (result Result, retErr error) {
	if err := statusError(resp); err != nil {
		closeBody(resp)
		return Result{}, err
	}
	if err := contentLengthAllowed(resp, d.policy.MaxBytes); err != nil {
		closeBody(resp)
		return Result{}, err
	}

	f, err := os.OpenFile(quarantinePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		closeBody(resp)
		return Result{}, invalid("unable to create quarantine file")
	}
	keep := false
	defer func() {
		closeErr := f.Close()
		if retErr == nil && closeErr != nil {
			result = Result{}
			retErr = retryable("unable to finalize quarantine file")
		}
		if !keep || retErr != nil {
			_ = os.Remove(quarantinePath)
		}
	}()

	// The body context ends with saveResponse, so a plain deadline bounds it:
	// its expiry reads as context.DeadlineExceeded, a timeout.
	bodyCtx, cancelBody := context.WithTimeout(overall, d.policy.BodyTimeout)
	defer cancelBody()

	hash := sha256.New()
	var sample []byte
	var head []byte
	var written int64
	buf := make([]byte, 32*1024)
	reader := newBodyReader(resp.Body)
	defer reader.stop()
	for {
		if err := bodyCtx.Err(); err != nil {
			return Result{}, classifyContextError(err)
		}
		n, readErr := reader.read(bodyCtx, buf)
		if n > 0 {
			if int64(n) > d.policy.MaxBytes-written {
				return Result{}, invalid("response body exceeds configured size limit")
			}
			chunk := buf[:n]
			if len(sample) < 512 {
				need := 512 - len(sample)
				if need > len(chunk) {
					need = len(chunk)
				}
				sample = append(sample, chunk[:need]...)
			}
			// head is the bounded prefix the body-marker scan reads. It rides
			// the chunks the daemon already streams, so the scan never issues
			// another read and never holds more than bodyChallengePrefixBytes.
			if len(head) < bodyChallengePrefixBytes {
				need := bodyChallengePrefixBytes - len(head)
				if need > len(chunk) {
					need = len(chunk)
				}
				head = append(head, chunk[:need]...)
			}
			if _, err := f.Write(chunk); err != nil {
				return Result{}, retryable("unable to write quarantine file")
			}
			if _, err := hash.Write(chunk); err != nil {
				return Result{}, retryable("unable to hash response")
			}
			written += int64(n)
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			if bodyCtx.Err() != nil {
				return Result{}, classifyContextError(bodyCtx.Err())
			}
			return Result{}, retryable("response body read failed")
		}
	}

	if err := bodyCtx.Err(); err != nil {
		return Result{}, classifyContextError(err)
	}
	sniffed := http.DetectContentType(sample)
	declared := mediaType(resp.Header.Get("Content-Type"))
	// A soft challenge arrives as 200 HTML where a PDF was asked for. The
	// header classifier lets it through, so the bounded head gets a marker
	// scan before the generic payload rejection. bodyChallenge never fires
	// on a PDF prefix, so a 200 that is a PDF keeps its existing verdict.
	if rule := bodyChallenge(head); rule != "" {
		return Result{}, invalidStatus(resp.StatusCode, "anti-bot challenge response")
	}
	if unsafePayload(sample, sniffed, declared) {
		return Result{}, invalid("response payload is not an acceptable PDF")
	}

	keep = true
	return Result{
		TempPath:    quarantinePath,
		SHA256:      fmt.Sprintf("%x", hash.Sum(nil)),
		SizeBytes:   written,
		SniffedMIME: sniffed,
		ContentType: resp.Header.Get("Content-Type"),
		HTTPStatus:  resp.StatusCode,
		FinalHost:   u.Hostname(),
	}, nil
}

// pathologicalBodyGrace bounds the wait for a body whose Close does not unblock
// a Read already in flight. Stock net/http bodies do unblock — HTTP/1's
// bodyEOFSignal.Close signals the read loop, HTTP/2's transportResponseBody.Close
// aborts the stream — but Downloader accepts an injected http.RoundTripper, so
// the guarantee cannot rest on the transport being stock.
const pathologicalBodyGrace = 100 * time.Millisecond

// bodyReader serves every chunk of ONE response body from a single goroutine.
// Reading a 32 KiB chunk directly on the caller's goroutine is simpler, but it
// has no escape: a body whose Read never returns hangs the download forever,
// and a daemon goroutine parked in a syscall is this repository's most
// expensive failure shape to diagnose. Spawning a goroutine per chunk has the
// escape and costs one goroutine per 32 KiB — 32 added goroutines were measured
// against an 18 limit. One goroutine for the whole body keeps the escape at
// constant cost.
type bodyReader struct {
	body     io.ReadCloser
	closed   bool
	requests chan []byte
	results  chan bodyReadResult
}

type bodyReadResult struct {
	n   int
	err error
}

func newBodyReader(body io.ReadCloser) *bodyReader {
	r := &bodyReader{
		body:     body,
		requests: make(chan []byte),
		// Buffered, so the reader can deposit the result of a read the caller
		// has already abandoned and then exit, rather than blocking forever on
		// a send nobody will receive.
		results: make(chan bodyReadResult, 1),
	}
	go func() {
		for buffer := range r.requests {
			n, err := r.body.Read(buffer)
			r.results <- bodyReadResult{n: n, err: err}
		}
	}()
	return r
}

// stop releases the reader goroutine. A goroutine blocked in Read exits once
// that read returns, because its result lands in the buffered channel and the
// closed request channel then ends the loop.
func (r *bodyReader) stop() {
	close(r.requests)
	if !r.closed {
		_ = r.body.Close()
	}
}

// read fills buffer with the next chunk, returning the context's error instead
// if the context is done first. Only one read is ever outstanding, which is why
// a single-slot result buffer is sufficient.
func (r *bodyReader) read(ctx context.Context, buffer []byte) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	select {
	case r.requests <- buffer:
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	select {
	case res := <-r.results:
		return res.n, res.err
	case <-ctx.Done():
		// Only the caller with an outstanding read reaches this branch.
		// An injected body need not support repeated or concurrent Close.
		_ = r.body.Close()
		r.closed = true
		select {
		case <-r.results:
		case <-time.After(pathologicalBodyGrace):
		}
		return 0, ctx.Err()
	}
}

func (d *Downloader) validateURL(ctx context.Context, u *url.URL) error {
	if u == nil || u.Host == "" || u.User != nil {
		return blocked("destination is not permitted")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return blocked("destination scheme is not permitted")
	}
	if scheme == "http" && !d.policy.AllowHTTPLoopback {
		return blocked("destination scheme is not permitted")
	}
	host := u.Hostname()
	if host == "" {
		return blocked("destination is not permitted")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if (scheme == "http" && !ip.IsLoopback()) || d.addressBlocked(ip, scheme) {
			return blocked("destination address is not permitted")
		}
		return nil
	}
	lookupCtx, cancelLookup := context.WithTimeout(ctx, d.policy.ConnectTimeout)
	addresses, err := d.resolver.LookupNetIP(lookupCtx, "ip", host)
	lookupErr := lookupCtx.Err()
	cancelLookup()
	if err != nil || len(addresses) == 0 {
		if lookupErr != nil {
			return classifyContextError(lookupErr)
		}
		return retryable("destination lookup failed")
	}
	for _, ip := range addresses {
		if (scheme == "http" && !ip.IsLoopback()) || d.addressBlocked(ip, scheme) {
			return blocked("destination address is not permitted")
		}
	}
	return nil
}

func (d *Downloader) addressBlocked(addr netip.Addr, scheme string) bool {
	addr = addr.Unmap()
	if d.policy.AllowHTTPLoopback && scheme == "http" && addr.IsLoopback() {
		return false
	}
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() || addr.IsPrivate() || !addr.IsGlobalUnicast() {
		return true
	}
	if addr.Is4() {
		return inPrefixes(addr, blockedV4)
	}
	return inPrefixes(addr, blockedV6)
}

var blockedV4 = mustPrefixes(
	"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24",
	"192.31.196.0/24", "192.52.193.0/24", "192.88.99.0/24", "192.175.48.0/24",
	"198.18.0.0/15", "198.51.100.0/24",
	"203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
)

var blockedV6 = mustPrefixes(
	"::/96", "::ffff:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64",
	"100:0:0:1::/64", "2001::/32", "2001:2::/48", "2001:10::/28", "2001:20::/28", "2001:db8::/32",
	"2002::/16", "fc00::/7", "fe80::/10", "ff00::/8",
)

func mustPrefixes(values ...string) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(values))
	for _, value := range values {
		prefixes = append(prefixes, netip.MustParsePrefix(value))
	}
	return prefixes
}

func inPrefixes(addr netip.Addr, prefixes []netip.Prefix) bool {
	for _, prefix := range prefixes {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// secureTransport pins direct dials to addresses resolved and validated by this
// downloader. Non-standard RoundTrippers remain injectable for deterministic
// tests, while URL validation still occurs before every request they receive.
func (d *Downloader) secureTransport(base http.RoundTripper) http.RoundTripper {
	t, ok := base.(*http.Transport)
	if !ok {
		return base
	}
	clone := t.Clone()
	// A proxy chooses its own destination and could therefore bypass the
	// resolver/IP policy. All fetches use the validated direct dialer below.
	clone.Proxy = nil
	dialer := &net.Dialer{Timeout: d.policy.ConnectTimeout}
	// Disable every custom TLS dialer so HTTPS also flows through the validated,
	// context-cancellable DialContext below. DialTLS is deprecated precisely
	// because it cannot cancel a dial via context; a value carried over from the
	// injected base would otherwise satisfy hasCustomTLSDialer and bypass
	// DialContext, so it is cleared even though referencing the field warns.
	clone.DialTLS = nil //nolint:staticcheck // clearing the deprecated non-cancellable TLS dialer preserves the security invariant
	clone.DialTLSContext = nil
	clone.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		var addresses []netip.Addr
		if ip, err := netip.ParseAddr(host); err == nil {
			addresses = []netip.Addr{ip}
		} else {
			lookupCtx, cancelLookup := context.WithTimeout(ctx, d.policy.ConnectTimeout)
			addresses, err = d.resolver.LookupNetIP(lookupCtx, "ip", host)
			lookupErr := lookupCtx.Err()
			cancelLookup()
			if err != nil || len(addresses) == 0 || lookupErr != nil {
				return nil, errors.New("destination lookup failed")
			}
		}
		scheme, _ := ctx.Value(requestSchemeKey{}).(string)
		if scheme == "" {
			scheme = "https"
		}
		for _, ip := range addresses {
			if (scheme == "http" && !ip.IsLoopback()) || d.addressBlocked(ip, scheme) {
				return nil, errDialDestinationBlocked
			}
		}
		var lastErr error
		for _, ip := range addresses {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
	clone.TLSHandshakeTimeout = d.policy.ConnectTimeout
	clone.ResponseHeaderTimeout = d.policy.HeaderTimeout
	return clone
}

func contentLengthAllowed(resp *http.Response, max int64) error {
	for _, value := range resp.Header.Values("Content-Length") {
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil || n < 0 {
			return invalidStatus(resp.StatusCode, "invalid Content-Length")
		}
		if n > max {
			return invalidStatus(resp.StatusCode, "response exceeds configured size limit")
		}
	}
	if resp.ContentLength < -1 {
		return invalidStatus(resp.StatusCode, "invalid Content-Length")
	}
	if resp.ContentLength > max {
		return invalidStatus(resp.StatusCode, "response exceeds configured size limit")
	}
	return nil
}

func statusError(resp *http.Response) error {
	status := resp.StatusCode
	// A bot wall names its challenge in a header, whatever the status: AWS WAF
	// answers a challenge with 202 and an empty body and a CAPTCHA with 405,
	// both carrying x-amzn-waf-action, and Cloudflare sets cf-mitigated. This
	// client cannot pass one and a retry cannot either, but an ordinary browser
	// can, so the candidate is invalid here and the message says challenge,
	// which is what lets an open-access candidate take the browser route.
	// A 429 is a rate limit even when a WAF names a challenge beside it: the
	// host asks papio to slow down, and a retry after Retry-After is the
	// answer. Reading it as a challenge would drop Retry-After and count a
	// pacing signal as an access-control wall (ADR-0031).
	if status == http.StatusTooManyRequests {
		return &Error{Class: ClassRetryable, HTTPStatus: status, RetryAfter: retryAfter(resp.Header.Get("Retry-After")), Msg: "temporary HTTP response"}
	}
	if botChallenge(resp.Header) {
		return invalidStatus(status, "anti-bot challenge response")
	}
	switch {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusNotFound || status == http.StatusGone || status == http.StatusUnauthorized || status == http.StatusForbidden:
		return invalidStatus(status, "permanent HTTP response")
	case status == http.StatusRequestTimeout || status == http.StatusTooEarly || status == http.StatusTooManyRequests || status >= 500:
		return &Error{Class: ClassRetryable, HTTPStatus: status, RetryAfter: retryAfter(resp.Header.Get("Retry-After")), Msg: "temporary HTTP response"}
	default:
		return invalidStatus(status, "HTTP response rejected")
	}
}

func botChallenge(header http.Header) bool {
	switch strings.ToLower(strings.TrimSpace(header.Get("X-Amzn-Waf-Action"))) {
	case "challenge", "captcha":
		return true
	}
	return strings.EqualFold(strings.TrimSpace(header.Get("Cf-Mitigated")), "challenge")
}

func retryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil && seconds >= 0 {
		const maxRetrySeconds = int64((1<<63 - 1) / int64(time.Second))
		if seconds <= maxRetrySeconds {
			return time.Duration(seconds) * time.Second
		}
	}
	if when, err := http.ParseTime(value); err == nil {
		if delay := time.Until(when); delay > 0 {
			return delay
		}
	}
	return 0
}

func unsafePayload(sample []byte, sniffed, declared string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(string(sample)))
	if strings.HasPrefix(trimmed, "<!doctype html") || strings.HasPrefix(trimmed, "<html") ||
		strings.HasPrefix(trimmed, "<head") || strings.HasPrefix(trimmed, "<body") ||
		strings.HasPrefix(trimmed, "<form") {
		return true
	}
	if len(sample) >= 3 && string(sample[:3]) == "ID3" {
		return true
	}
	if len(sample) >= 2 && sample[0] == 0xff && (sample[1]&0xe0) == 0xe0 {
		return true
	}
	if strings.HasPrefix(strings.ToLower(sniffed), "text/html") || strings.HasPrefix(strings.ToLower(sniffed), "audio/") {
		return true
	}
	if declared == "text/html" || strings.HasPrefix(declared, "audio/") {
		return true
	}
	// A claimed application/pdf is not evidence: a valid candidate must still
	// have the PDF signature. This admits generic downloads only when their
	// bytes independently look like a PDF.
	return !pdfLike(sample)
}

func pdfLike(sample []byte) bool {
	return len(sample) >= 5 && string(sample[:5]) == "%PDF-"
}

func mediaType(value string) string {
	if value == "" {
		return ""
	}
	parsed, _, err := mime.ParseMediaType(value)
	if err != nil {
		return strings.ToLower(strings.TrimSpace(strings.Split(value, ";")[0]))
	}
	return strings.ToLower(parsed)
}

func isRedirect(status int) bool {
	return status == http.StatusMovedPermanently || status == http.StatusFound ||
		status == http.StatusSeeOther || status == http.StatusTemporaryRedirect ||
		status == http.StatusPermanentRedirect
}

func sameOrigin(a, b *url.URL) bool {
	return strings.EqualFold(a.Scheme, b.Scheme) &&
		strings.EqualFold(a.Hostname(), b.Hostname()) &&
		effectivePort(a) == effectivePort(b)
}

func effectivePort(u *url.URL) string {
	if port := u.Port(); port != "" {
		return port
	}
	switch strings.ToLower(u.Scheme) {
	case "http":
		return "80"
	case "https":
		return "443"
	default:
		return ""
	}
}

// crossHostHeaders creates an empty header set for another origin. Candidate
// headers are entirely ephemeral and may contain credentials under arbitrary
// names, so keeping even apparently benign caller headers is unsafe.
func crossHostHeaders(http.Header) http.Header {
	return make(http.Header)
}

func closeBody(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
}

func blocked(msg string) *Error { return &Error{Class: ClassBlocked, Msg: msg} }
func invalid(msg string) *Error { return &Error{Class: ClassInvalid, Msg: msg} }
func invalidStatus(status int, msg string) *Error {
	return &Error{Class: ClassInvalid, HTTPStatus: status, Msg: msg}
}
func retryable(msg string) *Error { return &Error{Class: ClassRetryable, Msg: msg} }

var errDialDestinationBlocked = errors.New("destination address is not permitted")

func classifyRequestError(err error) error {
	if errors.Is(err, errDialDestinationBlocked) {
		return blocked("destination address is not permitted")
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return classifyContextError(err)
	}
	return retryable("network request failed")
}

func classifyContextError(err error) error {
	if errors.Is(err, context.Canceled) {
		return retryable("request cancelled")
	}
	return retryable("request timed out")
}
