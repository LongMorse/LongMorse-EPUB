// Package upstream implements the SSRF-hardened HTTPS client for
// allowlisted feed and EPUB fetches.
package upstream

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"syscall"
	"time"
)

const (
	// MaxFeedBytes caps upstream RSS/Atom XML responses at 4 MiB.
	MaxFeedBytes int64 = 4 * 1024 * 1024
	// MaxEPUBBytes caps downloaded EPUB archives at 50 MiB.
	MaxEPUBBytes int64 = 50 * 1024 * 1024

	defaultUserAgent = "LongMorse-EPUB/0.1.0 (+https://github.com/LongMorse/LongMorse-EPUB)"
	maxRedirects     = 3
)

var zipMagic = [4]byte{'P', 'K', 0x03, 0x04}

var deniedPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("::ffff:0:0:0/96"),
}

// Sentinel errors returned by upstream validation and streaming helpers.
var (
	ErrDisallowedURL      = errors.New("upstream URL blocked by allowlist")
	ErrBlockedAddress     = errors.New("upstream IP address blocked")
	ErrRedirectBlocked    = errors.New("upstream HTTP redirect blocked")
	ErrFeedTooLarge       = errors.New("upstream feed exceeded 4 MiB limit")
	ErrEPUBTooLarge       = errors.New("upstream EPUB exceeded 50 MiB limit")
	ErrInvalidEPUBPayload = errors.New("upstream response is not a valid ZIP/EPUB archive")
	ErrUpstreamNotFound   = errors.New("upstream resource returned HTTP 404")
)

// ErrorKind classifies upstream failures for HTTP status mapping.
type ErrorKind int

const (
	// KindUpstreamError maps to HTTP 502 upstream_error.
	KindUpstreamError ErrorKind = iota
	// KindTimeout maps to HTTP 504 upstream_timeout.
	KindTimeout
)

// AcceptMode selects the upstream Content-Type negotiation header for FetchFeed.
type AcceptMode int

const (
	// AcceptXML requests Atom/RSS/XML feed representations (default).
	AcceptXML AcceptMode = iota
	// AcceptOPDS2 requests OPDS 2.0 / JSON feed representations.
	AcceptOPDS2
)

// BlockStage identifies where a URL or network block occurred.
type BlockStage string

const (
	StagePreFetch       BlockStage = "pre_fetch"
	StageRedirect       BlockStage = "redirect"
	StageDial           BlockStage = "dial"
	StageLinkParse      BlockStage = "link_parse"
	StageTemplateExpand BlockStage = "template_expand"
	StageCacheRecheck   BlockStage = "cache_recheck"
)

// BlockReason classifies why an outbound target was rejected.
type BlockReason string

const (
	ReasonHostNotAllowed   BlockReason = "host_not_allowed"
	ReasonBlockedIP        BlockReason = "blocked_ip"
	ReasonDisallowedScheme BlockReason = "disallowed_scheme"
	ReasonTooManyRedirects BlockReason = "too_many_redirects"
	ReasonUnsafeTemplate   BlockReason = "unsafe_template"
)

// BlockError captures structured SSRF/allowlist rejection context while
// unwrapping to the underlying sentinel error.
type BlockError struct {
	Stage          BlockStage
	Reason         BlockReason
	TargetHost     string
	BlockedIPClass string
	Err            error
}

func (e *BlockError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("blocked at %s (%s)", e.Stage, e.Reason)
}

func (e *BlockError) Unwrap() error {
	return e.Err
}

// UpstreamError captures typed upstream fetch failures.
type UpstreamError struct {
	Kind       ErrorKind
	StatusCode int
	RetryAfter string
	FinalURL   string
	Err        error
}

func (e *UpstreamError) Error() string {
	if e.StatusCode > 0 {
		return fmt.Sprintf("upstream returned HTTP %d: %v", e.StatusCode, e.Err)
	}
	return e.Err.Error()
}

func (e *UpstreamError) Unwrap() error {
	return e.Err
}

// IsTimeout reports whether err represents a deadline or network timeout.
func IsTimeout(err error) bool {
	var ue *UpstreamError
	if errors.As(err, &ue) && ue.Kind == KindTimeout {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// Options configures a hardened upstream HTTP client.
type Options struct {
	UserAgent string
}

// ConditionalHeaders carries optional HTTP validators and Accept mode for feed requests.
type ConditionalHeaders struct {
	ETag         string
	LastModified string
	Accept       AcceptMode
}

// FeedFetchResult describes the outcome of FetchFeed.
type FeedFetchResult struct {
	Body         []byte
	NotModified  bool
	ETag         string
	LastModified string
	FinalURL     string
	ContentType  string
}

// EPUBFetchResult describes a verified streamed EPUB payload.
type EPUBFetchResult struct {
	SizeBytes  int64
	SourceHost string
}

type allowedHostsCtxKey struct{}

// Client fetches allowlisted HTTPS feeds and EPUB payloads with SSRF and redirect controls.
type Client struct {
	httpClient *http.Client
	userAgent  string
}

// NewClient constructs a hardened production HTTP client with post-DNS SSRF blocking.
func NewClient(opts Options) *Client {
	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		Control:   ssrfDialControl,
	}
	tr := &http.Transport{
		DialContext:           dialer.DialContext,
		Proxy:                 nil,
		DialTLSContext:        nil,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: 0,
		IdleConnTimeout:       30 * time.Second,
	}
	return newClientWithRoundTripper(tr, opts)
}

// NewTestClient constructs a Client using a caller-supplied RoundTripper for offline unit tests.
func NewTestClient(rt http.RoundTripper, opts Options) *Client {
	return newClientWithRoundTripper(rt, opts)
}

func newClientWithRoundTripper(rt http.RoundTripper, opts Options) *Client {
	ua := strings.TrimSpace(opts.UserAgent)
	if ua == "" {
		ua = defaultUserAgent
	}
	hc := &http.Client{
		Transport:     rt,
		Jar:           nil,
		Timeout:       0,
		CheckRedirect: checkAllowedRedirect(ua),
	}
	return &Client{httpClient: hc, userAgent: ua}
}

// ValidateAllowedHTTPSURL verifies rawURL uses https, port empty/443, empty userinfo,
// non-opaque paths, no trailing DNS dot, and a host present in allowedHosts.
func ValidateAllowedHTTPSURL(rawURL string, allowedHosts map[string]struct{}) (*url.URL, error) {
	if rawURL == "" || hasControlOrSpace(rawURL) {
		return nil, &BlockError{Stage: StagePreFetch, Reason: ReasonHostNotAllowed, Err: ErrDisallowedURL}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, &BlockError{Stage: StagePreFetch, Reason: ReasonHostNotAllowed, Err: fmt.Errorf("%w: %w", ErrDisallowedURL, err)}
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" {
		return nil, &BlockError{Stage: StagePreFetch, Reason: ReasonDisallowedScheme, TargetHost: host, Err: ErrDisallowedURL}
	}
	if u.Opaque != "" || u.User != nil || u.Host == "" || strings.Contains(u.Host, "@") || strings.HasSuffix(u.Host, ":") {
		return nil, &BlockError{Stage: StagePreFetch, Reason: ReasonHostNotAllowed, TargetHost: host, Err: ErrDisallowedURL}
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, &BlockError{Stage: StagePreFetch, Reason: ReasonHostNotAllowed, TargetHost: host, Err: ErrDisallowedURL}
	}
	if host == "" || strings.HasSuffix(host, ".") {
		return nil, &BlockError{Stage: StagePreFetch, Reason: ReasonHostNotAllowed, TargetHost: host, Err: ErrDisallowedURL}
	}
	if ip, ipErr := netip.ParseAddr(host); ipErr == nil {
		if ipClass := ClassifyBlockedIP(ip); ipClass != "" {
			return nil, &BlockError{Stage: StagePreFetch, Reason: ReasonBlockedIP, TargetHost: host, BlockedIPClass: ipClass, Err: ErrDisallowedURL}
		}
	}
	if _, ok := allowedHosts[host]; !ok {
		return nil, &BlockError{Stage: StagePreFetch, Reason: ReasonHostNotAllowed, TargetHost: host, Err: ErrDisallowedURL}
	}
	return u, nil
}

// ClassifyBlockedIP returns the IP block class ("unspecified", "loopback",
// "private", "link_local", "multicast", or "reserved") for blocked addresses,
// or "" when addr is globally routable unicast outside denied prefixes.
func ClassifyBlockedIP(addr netip.Addr) string {
	if !addr.IsValid() {
		return "unspecified"
	}
	ip := addr.Unmap()
	if ip.IsUnspecified() {
		return "unspecified"
	}
	if ip.IsLoopback() {
		return "loopback"
	}
	if ip.IsPrivate() {
		return "private"
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return "link_local"
	}
	if ip.IsMulticast() {
		return "multicast"
	}
	if !ip.IsGlobalUnicast() {
		return "reserved"
	}
	for _, p := range deniedPrefixes {
		if p.Contains(ip) {
			return "reserved"
		}
	}
	return ""
}

// IsBlockedIP reports whether ip falls into loopback, private, link-local,
// multicast, unspecified, or reserved IPv4/IPv6 ranges after IPv4-unmapping.
func IsBlockedIP(addr netip.Addr) bool {
	return ClassifyBlockedIP(addr) != ""
}

func ssrfDialControl(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return &BlockError{Stage: StageDial, Reason: ReasonBlockedIP, BlockedIPClass: "unspecified", Err: ErrBlockedAddress}
	}
	if ipClass := ClassifyBlockedIP(ap.Addr()); ipClass != "" {
		return &BlockError{
			Stage:          StageDial,
			Reason:         ReasonBlockedIP,
			TargetHost:     ap.Addr().String(),
			BlockedIPClass: ipClass,
			Err:            ErrBlockedAddress,
		}
	}
	return nil
}

func checkAllowedRedirect(userAgent string) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		targetHost := ""
		if req.URL != nil {
			targetHost = strings.ToLower(req.URL.Hostname())
		}
		if len(via) > maxRedirects {
			return &BlockError{Stage: StageRedirect, Reason: ReasonTooManyRedirects, TargetHost: targetHost, Err: ErrRedirectBlocked}
		}
		allowedHosts, ok := req.Context().Value(allowedHostsCtxKey{}).(map[string]struct{})
		if !ok || len(allowedHosts) == 0 {
			return &BlockError{Stage: StageRedirect, Reason: ReasonHostNotAllowed, TargetHost: targetHost, Err: ErrRedirectBlocked}
		}
		if _, err := ValidateAllowedHTTPSURL(req.URL.String(), allowedHosts); err != nil {
			var be *BlockError
			if errors.As(err, &be) {
				return &BlockError{
					Stage:          StageRedirect,
					Reason:         be.Reason,
					TargetHost:     be.TargetHost,
					BlockedIPClass: be.BlockedIPClass,
					Err:            ErrRedirectBlocked,
				}
			}
			return &BlockError{Stage: StageRedirect, Reason: ReasonHostNotAllowed, TargetHost: targetHost, Err: ErrRedirectBlocked}
		}
		stripSensitiveHeaders(req.Header)
		req.Header.Set("User-Agent", userAgent)
		return nil
	}
}

func stripSensitiveHeaders(h http.Header) {
	h.Del("Referer")
	h.Del("Cookie")
	h.Del("Authorization")
	for k := range h {
		if strings.HasPrefix(strings.ToLower(k), "x-longmorse-") {
			h.Del(k)
		}
	}
}

// FetchFeed retrieves an allowlisted feed document up to MaxFeedBytes with optional validators.
func (c *Client) FetchFeed(ctx context.Context, feedURL string, allowedHosts map[string]struct{}, cond ConditionalHeaders) (FeedFetchResult, error) {
	if _, err := ValidateAllowedHTTPSURL(feedURL, allowedHosts); err != nil {
		return FeedFetchResult{}, &UpstreamError{Kind: KindUpstreamError, Err: err}
	}
	reqCtx := context.WithValue(ctx, allowedHostsCtxKey{}, allowedHosts)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, feedURL, nil)
	if err != nil {
		return FeedFetchResult{}, &UpstreamError{Kind: KindUpstreamError, Err: err}
	}
	req.Header.Set("User-Agent", c.userAgent)
	if cond.Accept == AcceptOPDS2 {
		req.Header.Set("Accept", "application/opds+json, application/json;q=0.9")
	} else {
		req.Header.Set("Accept", "application/atom+xml, application/rss+xml, application/xml, text/xml;q=0.9")
	}
	if cond.ETag != "" {
		req.Header.Set("If-None-Match", cond.ETag)
	}
	if cond.LastModified != "" {
		req.Header.Set("If-Modified-Since", cond.LastModified)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return FeedFetchResult{}, classifyTransportError(err)
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort response close

	finalURL := finalURLFromResp(resp, feedURL)
	contentType := strings.TrimSpace(resp.Header.Get("Content-Type"))

	if resp.StatusCode == http.StatusNotModified {
		return FeedFetchResult{
			NotModified:  true,
			ETag:         firstNonEmpty(resp.Header.Get("ETag"), cond.ETag),
			LastModified: firstNonEmpty(resp.Header.Get("Last-Modified"), cond.LastModified),
			FinalURL:     finalURL,
			ContentType:  contentType,
		}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return FeedFetchResult{}, &UpstreamError{
			Kind:       KindUpstreamError,
			StatusCode: resp.StatusCode,
			RetryAfter: strings.TrimSpace(resp.Header.Get("Retry-After")),
			FinalURL:   finalURL,
			Err:        errors.New("unexpected upstream feed HTTP status"),
		}
	}
	if cond.Accept == AcceptOPDS2 && !isOPDS2JSONMediaType(contentType) {
		return FeedFetchResult{}, &UpstreamError{
			Kind:     KindUpstreamError,
			FinalURL: finalURL,
			Err:      fmt.Errorf("unexpected OPDS 2.0 upstream content-type %q", contentType),
		}
	}
	if resp.ContentLength > MaxFeedBytes {
		return FeedFetchResult{}, &UpstreamError{Kind: KindUpstreamError, FinalURL: finalURL, Err: ErrFeedTooLarge}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxFeedBytes+1))
	if err != nil {
		return FeedFetchResult{}, classifyTransportError(err)
	}
	if int64(len(body)) > MaxFeedBytes {
		return FeedFetchResult{}, &UpstreamError{Kind: KindUpstreamError, FinalURL: finalURL, Err: ErrFeedTooLarge}
	}
	return FeedFetchResult{
		Body:         body,
		ETag:         strings.TrimSpace(resp.Header.Get("ETag")),
		LastModified: strings.TrimSpace(resp.Header.Get("Last-Modified")),
		FinalURL:     finalURL,
		ContentType:  contentType,
	}, nil
}

// FetchEPUBToFile streams an allowlisted EPUB archive directly to dst while
// enforcing Content-Length bounds, leading PK\x03\x04 magic bytes, and MaxEPUBBytes.
func (c *Client) FetchEPUBToFile(ctx context.Context, rawURL string, allowedHosts map[string]struct{}, dst *os.File) (EPUBFetchResult, error) {
	if _, err := ValidateAllowedHTTPSURL(rawURL, allowedHosts); err != nil {
		return EPUBFetchResult{}, &UpstreamError{Kind: KindUpstreamError, Err: err}
	}
	reqCtx := context.WithValue(ctx, allowedHostsCtxKey{}, allowedHosts)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return EPUBFetchResult{}, &UpstreamError{Kind: KindUpstreamError, Err: err}
	}
	req.Header.Set("User-Agent", c.userAgent)
	req.Header.Set("Accept", "application/epub+zip, application/octet-stream;q=0.8")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return EPUBFetchResult{}, classifyTransportError(err)
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort response close

	finalURL := finalURLFromResp(resp, rawURL)
	if resp.StatusCode == http.StatusNotFound {
		return EPUBFetchResult{}, ErrUpstreamNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return EPUBFetchResult{}, &UpstreamError{
			Kind:       KindUpstreamError,
			StatusCode: resp.StatusCode,
			RetryAfter: strings.TrimSpace(resp.Header.Get("Retry-After")),
			FinalURL:   finalURL,
			Err:        errors.New("unexpected upstream EPUB HTTP status"),
		}
	}
	if resp.ContentLength > MaxEPUBBytes {
		return EPUBFetchResult{}, &UpstreamError{Kind: KindUpstreamError, FinalURL: finalURL, Err: ErrEPUBTooLarge}
	}

	total, err := copyVerifiedEPUBStream(resp.Body, dst)
	if err != nil {
		return EPUBFetchResult{}, err
	}

	sourceHost := ""
	if resp.Request != nil && resp.Request.URL != nil {
		sourceHost = strings.ToLower(resp.Request.URL.Hostname())
	}
	return EPUBFetchResult{SizeBytes: total, SourceHost: sourceHost}, nil
}

func copyVerifiedEPUBStream(body io.Reader, dst *os.File) (int64, error) {
	var magic [4]byte
	if _, err := io.ReadFull(body, magic[:]); err != nil {
		if IsTimeout(err) {
			return 0, &UpstreamError{Kind: KindTimeout, Err: err}
		}
		if errors.Is(err, context.Canceled) {
			return 0, err
		}
		return 0, &UpstreamError{Kind: KindUpstreamError, Err: ErrInvalidEPUBPayload}
	}
	if !bytes.Equal(magic[:], zipMagic[:]) {
		return 0, &UpstreamError{Kind: KindUpstreamError, Err: ErrInvalidEPUBPayload}
	}
	if _, err := dst.Write(magic[:]); err != nil {
		return 0, err
	}

	n, err := io.Copy(dst, io.LimitReader(body, MaxEPUBBytes-4+1))
	if err != nil {
		return 0, classifyTransportError(err)
	}
	total := 4 + n
	if total > MaxEPUBBytes {
		return 0, &UpstreamError{Kind: KindUpstreamError, Err: ErrEPUBTooLarge}
	}
	return total, nil
}

func classifyTransportError(err error) error {
	if IsTimeout(err) {
		return &UpstreamError{Kind: KindTimeout, Err: err}
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	return &UpstreamError{Kind: KindUpstreamError, Err: err}
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func firstNonEmpty(a, b string) string {
	if trimmed := strings.TrimSpace(a); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(b)
}

func finalURLFromResp(resp *http.Response, fallback string) string {
	if resp != nil && resp.Request != nil && resp.Request.URL != nil {
		return resp.Request.URL.String()
	}
	return fallback
}

func isOPDS2JSONMediaType(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return false
	}
	lower := strings.ToLower(mediaType)
	return lower == "application/opds+json" ||
		lower == "application/json" ||
		strings.HasSuffix(lower, "+json")
}
