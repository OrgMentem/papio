// Copyright 2026 OrgMentem. Licensed under MIT. See LICENSE.

package fetch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
)

// SecureHTTPClient is the resolver-facing HTTP client. It applies the same
// per-hop DNS/IP and redirect policy as artifact downloads while returning the
// response body to the caller for its source-specific bounded decoder.
type SecureHTTPClient struct {
	downloader *Downloader
	allowPost  bool
	observeHop HopObserver
}

// NewSecureHTTPClient constructs a direct, SSRF-resistant client. Policy bounds
// DNS, headers, body reads, redirects, total duration, and maximum body bytes.
// The returned client is GET-only.
func NewSecureHTTPClient(policy Policy, resolver Resolver, transport http.RoundTripper) (*SecureHTTPClient, error) {
	return newSecureHTTPClient(policy, resolver, transport, false, true)
}

// NewSecureHTTPClientNoRedirect constructs a GET-only client whose Do issues
// exactly one physical request: redirects are returned to the caller instead
// of being followed inside papio's hop loop.
func NewSecureHTTPClientNoRedirect(policy Policy, resolver Resolver, transport http.RoundTripper) (*SecureHTTPClient, error) {
	return newSecureHTTPClient(policy, resolver, transport, false, false)
}

// NewSecureHTTPClientWithPOST constructs an SSRF-resistant client that accepts
// GET and POST requests. POST is an explicit opt-in because metadata resolvers
// and discovery backends must remain GET-only.
func NewSecureHTTPClientWithPOST(policy Policy, resolver Resolver, transport http.RoundTripper) (*SecureHTTPClient, error) {
	return newSecureHTTPClient(policy, resolver, transport, true, true)
}

// WithPOST returns a separate client that permits GET and POST while retaining
// this client's transport, DNS/IP checks, redirect policy, and response bounds.
// It does not enable POST on the original metadata client.
func (c *SecureHTTPClient) WithPOST() *SecureHTTPClient {
	if c == nil {
		return nil
	}
	clone := *c
	clone.allowPost = true
	return &clone
}

// HopObserver admits one validated hop. Its completion runs when RoundTrip
// finishes, even if the caller has already left on a header deadline.
type HopObserver func(context.Context) (Hop, error)

// Hop distinguishes a confirmed request write from a possible send. Only
// confirmed writes or responses count as traffic; a possible send still
// prevents a refund when the connection fails mid-write.
type Hop struct {
	Sent   func()
	Finish func(possible bool, status int, header http.Header)
}

// WithHopObserver returns a client with per-transport-attempt accounting.
func (c *SecureHTTPClient) WithHopObserver(observe HopObserver) *SecureHTTPClient {
	clone := *c
	clone.observeHop = observe
	return &clone
}

func traceHop(ctx context.Context, hop Hop) (context.Context, func(*http.Response)) {
	// On cancellation net/http can return before its writer reports a
	// completed write. Once the transport has a connection a send is possible.
	var possible atomic.Bool
	var writes atomic.Uint32
	var first sync.Once
	trace := &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { possible.Store(true) },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			possible.Store(true)
			if hop.Sent == nil || info.Err != nil {
				return
			}
			if writes.Add(1) == 1 {
				first.Do(hop.Sent)
			} else {
				// A retry inside the transport is another physical request.
				hop.Sent()
			}
		},
	}
	return httptrace.WithClientTrace(ctx, trace), func(resp *http.Response) {
		if resp != nil {
			// Some transports return a response without a trace callback.
			if hop.Sent != nil {
				first.Do(hop.Sent)
			}
			hop.Finish(true, resp.StatusCode, resp.Header)
		} else {
			hop.Finish(possible.Load(), 0, nil)
		}
	}
}

func newSecureHTTPClient(policy Policy, resolver Resolver, transport http.RoundTripper, allowPost bool, followRedirects bool) (*SecureHTTPClient, error) {
	d, err := newDownloader(policy, resolver, transport, followRedirects)
	if err != nil {
		return nil, err
	}
	return &SecureHTTPClient{downloader: d, allowPost: allowPost}, nil
}

// Do implements the small HTTPClient interfaces used by metadata resolvers
// and ILLiad. Caller-supplied headers are removed on every redirect outside
// the origin.
func (c *SecureHTTPClient) Do(request *http.Request) (*http.Response, error) {
	return c.DoAdmittingRedirects(request, nil)
}

// DoAdmittingRedirects is Do with a per-hop admission check: beforeRedirect
// runs before every redirected request this client would issue, and its error
// is returned unchanged with no further request sent. It lets a budget gate
// that admitted the first request account for each physical request the
// provider sees, instead of one per logical call. A nil beforeRedirect is Do.
func (c *SecureHTTPClient) DoAdmittingRedirects(request *http.Request, beforeRedirect func(context.Context) error) (*http.Response, error) {
	if c == nil || c.downloader == nil || request == nil || request.URL == nil {
		closeRequestBody(request)
		return nil, invalid("invalid request")
	}
	if request.Method != http.MethodGet && (!c.allowPost || request.Method != http.MethodPost) {
		closeRequestBody(request)
		return nil, invalid("only GET requests are supported")
	}
	d := c.downloader
	overall, cancelOverall := context.WithTimeout(request.Context(), d.policy.Timeout)
	current := request.Clone(overall)
	if current.Method == http.MethodGet {
		closeRequestBody(current)
		current.Body = nil
		current.GetBody = nil
	}
	redirects := 0
	for {
		if err := d.validateURL(overall, current.URL); err != nil {
			closeRequestBody(current)
			cancelOverall()
			return nil, err
		}
		hopCtx := overall
		var complete func(*http.Response)
		if c.observeHop != nil {
			hop, err := c.observeHop(overall)
			if err != nil {
				closeRequestBody(current)
				cancelOverall()
				return nil, err
			}
			hopCtx, complete = traceHop(overall, hop)
		}
		resp, err := d.roundTrip(hopCtx, current, complete)
		if err != nil {
			cancelOverall()
			return nil, classifyRequestError(err)
		}
		if c.downloader.followRedirects && isRedirect(resp.StatusCode) {
			if current.Method != http.MethodGet {
				closeBody(resp)
				cancelOverall()
				return nil, invalidStatus(resp.StatusCode, "redirects are not followed for non-GET requests")
			}
			location := resp.Header.Get("Location")
			closeBody(resp)
			if location == "" {
				cancelOverall()
				return nil, invalidStatus(resp.StatusCode, "redirect missing location")
			}
			if redirects >= d.policy.MaxRedirects {
				cancelOverall()
				return nil, invalidStatus(resp.StatusCode, "redirect limit exceeded")
			}
			nextURL, err := current.URL.Parse(location)
			if err != nil {
				cancelOverall()
				return nil, invalidStatus(resp.StatusCode, "invalid redirect location")
			}
			next := current.Clone(overall)
			next.URL = nextURL
			next.Host = ""
			if !sameOrigin(current.URL, nextURL) {
				next.Header = crossHostHeaders(next.Header)
			}
			current = next
			redirects++
			if beforeRedirect != nil {
				if err := beforeRedirect(overall); err != nil {
					cancelOverall()
					return nil, err
				}
			}
			continue
		}
		if resp.ContentLength > d.policy.MaxBytes {
			closeBody(resp)
			cancelOverall()
			return nil, invalid("response body exceeds configured size limit")
		}
		bodyCtx, cancelBody := context.WithTimeout(overall, d.policy.BodyTimeout)
		resp.Body = &secureResponseBody{
			body:      resp.Body,
			ctx:       bodyCtx,
			cancel:    func() { cancelBody(); cancelOverall() },
			remaining: d.policy.MaxBytes,
		}
		resp.Request = current
		return resp, nil
	}
}

func closeRequestBody(request *http.Request) {
	if request != nil && request.Body != nil {
		_ = request.Body.Close()
	}
}

type secureResponseBody struct {
	body      io.ReadCloser
	ctx       context.Context
	cancel    context.CancelFunc
	remaining int64
	once      sync.Once
	scratch   [32 << 10]byte
	failed    error
}

func (b *secureResponseBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.failed != nil {
		return 0, b.failed
	}
	type result struct {
		n   int
		err error
	}
	if b.remaining == 0 {
		var probe [1]byte
		done := make(chan result, 1)
		go func() {
			n, err := b.body.Read(probe[:])
			done <- result{n: n, err: err}
		}()
		select {
		case got := <-done:
			if got.n == 0 && errors.Is(got.err, io.EOF) {
				return 0, io.EOF
			}
			if got.n > 0 {
				b.failed = errors.New("response body exceeds configured size limit")
				_ = b.Close()
				return 0, b.failed
			}
			return 0, got.err
		case <-b.ctx.Done():
			b.failed = fmt.Errorf("response body deadline: %w", b.ctx.Err())
			_ = b.Close()
			return 0, b.failed
		}
	}
	size := int64(len(p))
	if size > int64(len(b.scratch)) {
		size = int64(len(b.scratch))
	}
	if size > b.remaining {
		size = b.remaining
	}
	buffer := b.scratch[:size]
	done := make(chan result, 1)
	go func() {
		n, err := b.body.Read(buffer)
		done <- result{n: n, err: err}
	}()
	select {
	case got := <-done:
		b.remaining -= int64(got.n)
		copy(p, buffer[:got.n])
		return got.n, got.err
	case <-b.ctx.Done():
		b.failed = fmt.Errorf("response body deadline: %w", b.ctx.Err())
		_ = b.Close()
		return 0, b.failed
	}
}

func (b *secureResponseBody) Close() error {
	var err error
	b.once.Do(func() {
		b.cancel()
		err = b.body.Close()
	})
	return err
}

var _ interface {
	Do(*http.Request) (*http.Response, error)
} = (*SecureHTTPClient)(nil)
