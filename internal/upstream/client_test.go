package upstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestValidateAllowedHTTPSURL(t *testing.T) {
	allowed := map[string]struct{}{"www.gutenberg.org": {}}

	okURLs := []string{
		"https://www.gutenberg.org/ebooks/1342.epub.noimages",
		"https://WWW.GUTENBERG.ORG:443/cache/epub/1342/pg1342.epub",
	}
	for _, raw := range okURLs {
		if _, err := ValidateAllowedHTTPSURL(raw, allowed); err != nil {
			t.Fatalf("expected valid URL %q, got %v", raw, err)
		}
	}

	badURLs := []string{
		"",
		"http://www.gutenberg.org/ebooks/1.epub",
		"https://user:pass@www.gutenberg.org/ebooks/1.epub",
		"https://www.gutenberg.org:8443/ebooks/1.epub",
		"https://www.gutenberg.org:/ebooks/1.epub",
		"https://www.gutenberg.org./ebooks/1.epub",
		"https://evil.example.com/ebooks/1.epub",
		"https://127.0.0.1/ebooks/1.epub",
		"https://www.gutenberg.org/a b",
	}
	for _, raw := range badURLs {
		if _, err := ValidateAllowedHTTPSURL(raw, allowed); !errors.Is(err, ErrDisallowedURL) {
			t.Fatalf("expected ErrDisallowedURL for %q, got %v", raw, err)
		}
	}
}

func TestIsBlockedIP(t *testing.T) {
	blocked := []string{
		"0.0.0.0",
		"0.0.0.1",
		"127.0.0.1",
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.1",
		"169.254.169.254",
		"100.64.0.1",
		"192.0.0.1",
		"192.0.2.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"240.0.0.1",
		"224.0.0.1",
		"::1",
		"::",
		"fe80::1",
		"fc00::1",
		"64:ff9b::127.0.0.1",
		"64:ff9b:1::10.0.0.1",
		"100::1",
		"2001::1",
		"2002::1",
		"::ffff:169.254.169.254",
	}
	for _, raw := range blocked {
		ip := netip.MustParseAddr(raw)
		if !IsBlockedIP(ip) {
			t.Fatalf("expected %s to be blocked", raw)
		}
	}

	if IsBlockedIP(netip.MustParseAddr("152.19.134.47")) {
		t.Fatalf("expected public IPv4 to be allowed")
	}
	if IsBlockedIP(netip.MustParseAddr("2606:4700::1")) {
		t.Fatalf("expected public IPv6 to be allowed")
	}
}

type hostRewriteRoundTripper struct {
	tlsSrv *httptest.Server
}

func (h *hostRewriteRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	targetBase, err := url.Parse(h.tlsSrv.URL)
	if err != nil {
		return nil, err
	}
	cloned.URL.Host = targetBase.Host
	resp, err := h.tlsSrv.Client().Transport.RoundTrip(cloned)
	if err != nil {
		return nil, err
	}
	resp.Request = req
	return resp, nil
}

func mustWriteTestBody(t *testing.T, w http.ResponseWriter, b []byte) {
	t.Helper()
	if _, err := w.Write(b); err != nil {
		t.Errorf("write test response: %v", err)
	}
}

func mustCreateTempEPUB(t *testing.T, pattern string) *os.File {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), pattern)
	if err != nil {
		t.Fatalf("CreateTemp: %v", err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Errorf("close temp file: %v", err)
		}
	})
	return f
}

func serveRedirectPayloadFixture(t *testing.T, w http.ResponseWriter, r *http.Request, hops *int) {
	t.Helper()
	switch r.URL.Path {
	case "/redirect-3":
		http.Redirect(w, r, "https://allowed.example/redirect-2", http.StatusFound)
	case "/redirect-2":
		http.Redirect(w, r, "https://allowed.example/redirect-1", http.StatusFound)
	case "/redirect-1":
		http.Redirect(w, r, "https://allowed.example/feed-ok", http.StatusFound)
	case "/redirect-4":
		http.Redirect(w, r, "https://allowed.example/redirect-3", http.StatusFound)
	case "/redirect-evil":
		http.Redirect(w, r, "https://evil.example/payload", http.StatusFound)
	case "/feed-ok":
		if got := r.Header.Get("If-None-Match"); got == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v2"`)
		mustWriteTestBody(t, w, []byte("<feed/>"))
	case "/feed-huge":
		mustWriteTestBody(t, w, bytes.Repeat([]byte("a"), int(MaxFeedBytes)+10))
	case "/book.epub.noimages":
		http.Redirect(w, r, "https://allowed.example/pg1.epub", http.StatusFound)
	case "/pg1.epub":
		*hops++
		w.Header().Set("Content-Type", "application/epub+zip")
		mustWriteTestBody(t, w, []byte("PK\x03\x04epub-bytes"))
	case "/html-interstitial":
		w.Header().Set("Content-Type", "text/html")
		mustWriteTestBody(t, w, []byte("<!DOCTYPE html><html>Download started</html>"))
	case "/epub-huge-cl":
		w.Header().Set("Content-Length", strconv.FormatInt(MaxEPUBBytes+1, 10))
		w.WriteHeader(http.StatusOK)
	case "/missing":
		http.NotFound(w, r)
	case "/slow":
		time.Sleep(150 * time.Millisecond)
		mustWriteTestBody(t, w, []byte("<feed/>"))
	default:
		http.NotFound(w, r)
	}
}

func assertRedirectAndFeedChecks(t *testing.T, ctx context.Context, client *Client, allowed map[string]struct{}) {
	t.Helper()
	res3, err := client.FetchFeed(ctx, "https://allowed.example/redirect-3", allowed, ConditionalHeaders{})
	if err != nil || string(res3.Body) != "<feed/>" {
		t.Fatalf("3 redirects failed: res=%+v err=%v", res3, err)
	}
	if _, err := client.FetchFeed(ctx, "https://allowed.example/redirect-4", allowed, ConditionalHeaders{}); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked on 4th redirect, got %v", err)
	}
	if _, err := client.FetchFeed(ctx, "https://allowed.example/redirect-evil", allowed, ConditionalHeaders{}); !errors.Is(err, ErrRedirectBlocked) {
		t.Fatalf("expected ErrRedirectBlocked on cross-host redirect, got %v", err)
	}

	res304, err := client.FetchFeed(ctx, "https://allowed.example/feed-ok", allowed, ConditionalHeaders{ETag: `"v1"`, LastModified: "Mon, 01 Dec 2026 00:00:00 GMT"})
	if err != nil || !res304.NotModified || res304.ETag != `"v1"` || res304.LastModified == "" {
		t.Fatalf("unexpected 304 result: %+v err=%v", res304, err)
	}

	if _, err := client.FetchFeed(ctx, "https://allowed.example/feed-huge", allowed, ConditionalHeaders{}); !errors.Is(err, ErrFeedTooLarge) {
		t.Fatalf("expected ErrFeedTooLarge, got %v", err)
	}
}

func assertEPUBFetchAndErrorChecks(t *testing.T, ctx context.Context, client *Client, allowed map[string]struct{}, hops *int) {
	t.Helper()
	tmpOK := mustCreateTempEPUB(t, "ok-*.epub")
	epubRes, err := client.FetchEPUBToFile(ctx, "https://allowed.example/book.epub.noimages", allowed, tmpOK)
	if err != nil || epubRes.SourceHost != "allowed.example" || epubRes.SizeBytes != int64(len("PK\x03\x04epub-bytes")) {
		t.Fatalf("FetchEPUBToFile ok = (%+v, %v)", epubRes, err)
	}
	if _, err := tmpOK.Seek(0, io.SeekStart); err != nil {
		t.Fatalf("Seek: %v", err)
	}
	gotBytes, err := io.ReadAll(tmpOK)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if string(gotBytes) != "PK\x03\x04epub-bytes" || *hops != 1 {
		t.Fatalf("unexpected streamed EPUB: %q hops=%d", gotBytes, *hops)
	}

	tmpBad := mustCreateTempEPUB(t, "bad-*.epub")
	if _, err := client.FetchEPUBToFile(ctx, "https://allowed.example/html-interstitial", allowed, tmpBad); !errors.Is(err, ErrInvalidEPUBPayload) {
		t.Fatalf("expected ErrInvalidEPUBPayload, got %v", err)
	}
	if _, err := client.FetchEPUBToFile(ctx, "https://allowed.example/epub-huge-cl", allowed, tmpBad); !errors.Is(err, ErrEPUBTooLarge) {
		t.Fatalf("expected ErrEPUBTooLarge on Content-Length, got %v", err)
	}
	if _, err := client.FetchEPUBToFile(ctx, "https://allowed.example/missing", allowed, tmpBad); !errors.Is(err, ErrUpstreamNotFound) {
		t.Fatalf("expected ErrUpstreamNotFound, got %v", err)
	}

	shortCtx, cancel := context.WithTimeout(ctx, 25*time.Millisecond)
	defer cancel()
	if _, err := client.FetchFeed(shortCtx, "https://allowed.example/slow", allowed, ConditionalHeaders{}); !IsTimeout(err) {
		t.Fatalf("expected IsTimeout, got %v", err)
	}
}

func TestRedirectsHeaders304AndPayloadChecks(t *testing.T) {
	var hops int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveRedirectPayloadFixture(t, w, r, &hops)
	}))
	defer srv.Close()

	rt := &hostRewriteRoundTripper{tlsSrv: srv}
	client := NewTestClient(rt, Options{})
	allowed := map[string]struct{}{"allowed.example": {}}
	ctx := context.Background()

	assertRedirectAndFeedChecks(t, ctx, client, allowed)
	assertEPUBFetchAndErrorChecks(t, ctx, client, allowed, &hops)
}

func serveOPDS2ClientFixture(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	switch r.URL.Path {
	case "/opds2.json":
		if got := r.Header.Get("Accept"); got != "application/opds+json, application/json;q=0.9" {
			http.Error(w, "bad accept: "+got, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/opds+json; charset=utf-8")
		mustWriteTestBody(t, w, []byte(`{"metadata":{"title":"Catalog"}}`))
	case "/opds2-html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		mustWriteTestBody(t, w, []byte("<html>interstitial</html>"))
	case "/throttled":
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
	default:
		http.NotFound(w, r)
	}
}

func assertBlockErrors(t *testing.T, ctx context.Context, client *Client, allowed map[string]struct{}) {
	t.Helper()
	_, err := client.FetchFeed(ctx, "http://allowed.example/opds2.json", allowed, ConditionalHeaders{})
	var be *BlockError
	if !errors.As(err, &be) || be.Stage != StagePreFetch || be.Reason != ReasonDisallowedScheme || !errors.Is(err, ErrDisallowedURL) {
		t.Fatalf("unexpected scheme BlockError: %+v err=%v", be, err)
	}

	_, err = client.FetchFeed(ctx, "https://evil.example/opds2.json", allowed, ConditionalHeaders{})
	if !errors.As(err, &be) || be.Stage != StagePreFetch || be.Reason != ReasonHostNotAllowed || be.TargetHost != "evil.example" {
		t.Fatalf("unexpected host BlockError: %+v err=%v", be, err)
	}

	dialErr := ssrfDialControl("tcp", "127.0.0.1:443", nil)
	if !errors.As(dialErr, &be) || be.Stage != StageDial || be.Reason != ReasonBlockedIP || be.BlockedIPClass != "loopback" || !errors.Is(dialErr, ErrBlockedAddress) {
		t.Fatalf("unexpected dial BlockError: %+v err=%v", be, dialErr)
	}
}

func TestOPDS2AcceptFinalURLRetryAfterAndBlockError(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		serveOPDS2ClientFixture(t, w, r)
	}))
	defer srv.Close()

	rt := &hostRewriteRoundTripper{tlsSrv: srv}
	client := NewTestClient(rt, Options{})
	allowed := map[string]struct{}{"allowed.example": {}}
	ctx := context.Background()

	res, err := client.FetchFeed(ctx, "https://allowed.example/opds2.json", allowed, ConditionalHeaders{Accept: AcceptOPDS2})
	if err != nil {
		t.Fatalf("FetchFeed OPDS2: %v", err)
	}
	if res.FinalURL != "https://allowed.example/opds2.json" || res.ContentType == "" {
		t.Fatalf("unexpected FinalURL/ContentType: %+v", res)
	}

	if _, err := client.FetchFeed(ctx, "https://allowed.example/opds2-html", allowed, ConditionalHeaders{Accept: AcceptOPDS2}); err == nil {
		t.Fatalf("expected error for text/html on AcceptOPDS2")
	}

	_, err = client.FetchFeed(ctx, "https://allowed.example/throttled", allowed, ConditionalHeaders{Accept: AcceptOPDS2})
	var ue *UpstreamError
	if !errors.As(err, &ue) || ue.StatusCode != http.StatusTooManyRequests || ue.RetryAfter != "45" || ue.FinalURL != "https://allowed.example/throttled" {
		t.Fatalf("unexpected UpstreamError: %+v err=%v", ue, err)
	}

	assertBlockErrors(t, ctx, client, allowed)
}
