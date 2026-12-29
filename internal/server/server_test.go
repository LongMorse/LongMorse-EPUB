package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/cache"
	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
	"github.com/LongMorse/LongMorse-EPUB/internal/limiter"
	"github.com/LongMorse/LongMorse-EPUB/internal/obs"
	"github.com/LongMorse/LongMorse-EPUB/internal/samples"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

func newTestServer(t *testing.T) (*Server, string, []byte) {
	t.Helper()
	workerBytes := []byte(`export const ok = true;`)
	sum := sha256.Sum256(workerBytes)
	workerHash := hex.EncodeToString(sum[:])

	sampleBytes := []byte("PK\x03\x04fake-epub-payload")
	entries := []samples.Entry{
		{
			Slug:             "sample-one",
			ID:               "samples/sample-one",
			Title:            "Sample One",
			Subtitle:         "Author One",
			Language:         "en",
			ByteSizeEstimate: len(sampleBytes),
			ArchiveBytes:     sampleBytes,
		},
	}

	srv, err := New(entries, workerBytes)
	if err != nil {
		t.Fatalf("New server failed: %v", err)
	}
	return srv, workerHash, sampleBytes
}

func TestManifestAndClientWorker(t *testing.T) {
	srv, workerHash, _ := newTestServer(t)

	req := httptest.NewRequest(http.MethodGet, "/v1/manifest", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("manifest status = %d, want 200", rec.Code)
	}

	var manifest PluginManifest
	if err := json.Unmarshal(rec.Body.Bytes(), &manifest); err != nil {
		t.Fatalf("unmarshal manifest: %v", err)
	}
	wantEntry := "/v1/client/worker." + workerHash[:16] + ".js"
	if manifest.ID != "epub" || manifest.Version != PluginVersion || !manifest.Capabilities.Search || manifest.ClientPlugin == nil || manifest.ClientPlugin.Entry != wantEntry {
		t.Fatalf("unexpected manifest: %+v", manifest)
	}
	etag := rec.Header().Get("ETag")
	if !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("expected quoted ETag, got %q", etag)
	}

	// Weak and list If-None-Match return 304 without body.
	for _, inm := range []string{etag, "W/" + etag, `"other", W/` + etag, "*"} {
		inmReq := httptest.NewRequest(http.MethodGet, "/v1/manifest", nil)
		inmReq.Header.Set("If-None-Match", inm)
		inmRec := httptest.NewRecorder()
		srv.ServeHTTP(inmRec, inmReq)
		if inmRec.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match %q status = %d, want 304", inm, inmRec.Code)
		}
		if inmRec.Body.Len() != 0 || inmRec.Header().Get("ETag") != etag {
			t.Fatalf("unexpected 304 body/ETag for %q", inm)
		}
	}

	// Worker asset serves exact bytes with immutable cache & nosniff.
	wReq := httptest.NewRequest(http.MethodGet, wantEntry, nil)
	wRec := httptest.NewRecorder()
	srv.ServeHTTP(wRec, wReq)
	if wRec.Code != http.StatusOK || !strings.Contains(wRec.Header().Get("Content-Type"), "javascript") {
		t.Fatalf("unexpected worker asset response: %d %q", wRec.Code, wRec.Header().Get("Content-Type"))
	}
}

func assertBrowseBadPathsAndNotFound(t *testing.T, srv *Server) {
	t.Helper()
	badPaths := []string{
		"/v1/content//samples/sample-one",
		"/v1/content/samples/../sample-one",
		"/v1/content/samples%2Fsample-one",
		"/v1/browse%5Cfoo",
		"/v1/browse/..",
		"/v1/browse?node=%ZZ",
		"/v1/browse?cursor=abc",
		"/v1/browse?unknown=1",
	}
	for _, target := range badPaths {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %q status = %d, want 400", target, rec.Code)
		}
		var env errorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Error.Code != "invalid_request" {
			t.Fatalf("GET %q invalid error JSON: %s", target, rec.Body.String())
		}
	}

	for _, target := range []string{"/v1/browse?node=samples/unknown", "/v1/content/samples/unknown", "/v1/client/missing.js", "/unknown"} {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %q status = %d, want 404", target, rec.Code)
		}
		var env errorEnvelope
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil || env.Error.Code != "not_found" {
			t.Fatalf("GET %q invalid 404 JSON: %s", target, rec.Body.String())
		}
	}
}

func assertOfflineSearch(t *testing.T, srv *Server) {
	t.Helper()
	sReq := httptest.NewRequest(http.MethodGet, "/v1/search?q=Sample", nil)
	sRec := httptest.NewRecorder()
	srv.ServeHTTP(sRec, sReq)
	if sRec.Code != http.StatusOK {
		t.Fatalf("offline search status = %d", sRec.Code)
	}
	var sResp BrowseResponse
	if err := json.Unmarshal(sRec.Body.Bytes(), &sResp); err != nil || len(sResp.Nodes) != 1 || sResp.Nodes[0].ID != "samples/sample-one" {
		t.Fatalf("offline search mismatch: %s err=%v", sRec.Body.String(), err)
	}

	emptyReq := httptest.NewRequest(http.MethodGet, "/v1/search?q=nomatch", nil)
	emptyRec := httptest.NewRecorder()
	srv.ServeHTTP(emptyRec, emptyReq)
	if emptyRec.Code != http.StatusOK || !strings.Contains(emptyRec.Body.String(), `"nodes":[]`) {
		t.Fatalf("expected non-null empty nodes array, got %d %s", emptyRec.Code, emptyRec.Body.String())
	}

	for _, badSearch := range []string{"/v1/search", "/v1/search?q=sample&cursor=p2", "/v1/search?q=a%00b"} {
		req := httptest.NewRequest(http.MethodGet, badSearch, nil)
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %q status = %d, want 400", badSearch, rec.Code)
		}
	}
}

func TestBrowseContentAndErrorHandling(t *testing.T) {
	srv, _, sampleBytes := newTestServer(t)

	bReq := httptest.NewRequest(http.MethodGet, "/v1/browse", nil)
	bRec := httptest.NewRecorder()
	srv.ServeHTTP(bRec, bReq)
	if bRec.Code != http.StatusOK {
		t.Fatalf("browse status = %d", bRec.Code)
	}
	if strings.Contains(bRec.Body.String(), "downloadable") {
		t.Fatalf("browse payload should omit deprecated downloadable field: %s", bRec.Body.String())
	}

	cReq := httptest.NewRequest(http.MethodGet, "/v1/content/samples/sample-one", nil)
	cRec := httptest.NewRecorder()
	srv.ServeHTTP(cRec, cReq)
	if cRec.Code != http.StatusOK || cRec.Body.String() != string(sampleBytes) {
		t.Fatalf("content GET failed: status=%d", cRec.Code)
	}

	hReq := httptest.NewRequest(http.MethodHead, "/v1/content/samples/sample-one", nil)
	hRec := httptest.NewRecorder()
	srv.ServeHTTP(hRec, hReq)
	if hRec.Code != http.StatusOK || hRec.Body.Len() != 0 {
		t.Fatalf("content HEAD failed: status=%d bodyLen=%d", hRec.Code, hRec.Body.Len())
	}

	pReq := httptest.NewRequest(http.MethodPost, "/v1/manifest", nil)
	pRec := httptest.NewRecorder()
	srv.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusMethodNotAllowed || pRec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST status=%d Allow=%q", pRec.Code, pRec.Header().Get("Allow"))
	}

	assertBrowseBadPathsAndNotFound(t, srv)
	assertOfflineSearch(t, srv)
}

type mockTLSRoundTripper struct {
	tlsSrv *httptest.Server
}

func (m *mockTLSRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	targetBase, err := url.Parse(m.tlsSrv.URL)
	if err != nil {
		return nil, err
	}
	cloned.URL.Host = targetBase.Host
	resp, err := m.tlsSrv.Client().Transport.RoundTrip(cloned)
	if err != nil {
		return nil, err
	}
	resp.Request = req
	return resp, nil
}

func mustWriteHTTP(t *testing.T, w http.ResponseWriter, body []byte) {
	t.Helper()
	if _, err := w.Write(body); err != nil {
		t.Errorf("write mock upstream body: %v", err)
	}
}

type phase2TestHarness struct {
	srv         *Server
	diskCache   *cache.Cache
	cacheDir    string
	now         *time.Time
	mu          *sync.Mutex
	upstreamErr *atomic.Bool
	hits        map[string]int
}

func servePhase2Upstream(t *testing.T, w http.ResponseWriter, r *http.Request, key, atomPayload string, transientRecovered *atomic.Bool) {
	t.Helper()
	switch key {
	case "/ebooks/search.opds/?sort_order=downloads":
		w.Header().Set("ETag", `"pop-v1"`)
		if r.Header.Get("If-None-Match") == `"pop-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/atom+xml")
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><link rel="next" href="/ebooks/search.opds/?sort_order=downloads&amp;start_index=26"/><entry><id>https://www.gutenberg.org/ebooks/1342.opds</id><title>Pride and Prejudice</title><content type="text">Jane Austen</content></entry></feed>`))
	case "/ebooks/search.opds/?sort_order=downloads&start_index=26":
		w.Header().Set("Content-Type", "application/atom+xml")
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><entry><id>https://www.gutenberg.org/ebooks/84.opds</id><title>Frankenstein</title><content type="text">Mary Shelley</content></entry></feed>`))
	case "/ebooks/search.opds/?query=Sample":
		w.Header().Set("Content-Type", "application/atom+xml")
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><link rel="next" href="/ebooks/search.opds/?query=Sample&amp;start_index=26"/><entry><id>https://www.gutenberg.org/ebooks/55.opds</id><title>Sample Gutenberg Book</title><content type="text">Author G</content></entry></feed>`))
	case "/ebooks/search.opds/?query=Sample&start_index=26":
		w.Header().Set("Content-Type", "application/atom+xml")
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><entry><id>https://www.gutenberg.org/ebooks/77.opds</id><title>Page 2 Book</title><content type="text">Author P2</content></entry></feed>`))
	case "/ebooks/search.opds/?query=test":
		w.Header().Set("Content-Type", "application/atom+xml")
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom"><entry><id>https://www.gutenberg.org/ebooks/11.opds</id><title>Alice Test</title><content type="text">Lewis Carroll</content></entry></feed>`))
	case "/feed.xml":
		w.Header().Set("Content-Type", "application/atom+xml")
		mustWriteHTTP(t, w, []byte(atomPayload))
	case "/ebooks/1342.epub.noimages":
		http.NotFound(w, r)
	case "/ebooks/1342.epub3.images":
		w.Header().Set("Content-Type", "application/epub+zip")
		mustWriteHTTP(t, w, []byte("PK\x03\x04gutenberg-epub3-fallback"))
	case "/ebooks/888888.epub.noimages":
		if !transientRecovered.Swap(true) {
			http.Error(w, "blip", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/epub+zip")
		mustWriteHTTP(t, w, []byte("PK\x03\x04recovered-888888"))
	case "/files/b0.epub":
		w.Header().Set("Content-Type", "application/epub+zip")
		mustWriteHTTP(t, w, []byte("PK\x03\x04custom-item-0-epub-bytes"))
	case "/ebooks/55.epub.noimages":
		w.Header().Set("Content-Type", "application/epub+zip")
		mustWriteHTTP(t, w, []byte("PK\x03\x04large-book-55"))
	case "/ebooks/42.epub.noimages":
		w.Header().Set("Content-Type", "application/epub+zip")
		mustWriteHTTP(t, w, []byte("PK\x03\x04user-bob-book-42"))
	default:
		http.NotFound(w, r)
	}
}

func buildPhase2AtomFixture() string {
	var atomBuf strings.Builder
	atomBuf.WriteString(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	for i := range 30 {
		fmt.Fprintf(&atomBuf, `<entry><id>urn:custom:%d</id><title>Custom Item %02d</title><author><name>Custom Author</name></author><link rel="enclosure" type="application/epub+zip" href="https://books.example.org/files/b%d.epub"/></entry>`, i, i, i)
	}
	atomBuf.WriteString(`</feed>`)
	return atomBuf.String()
}

func newPhase2TLSServer(t *testing.T, mu *sync.Mutex, hits map[string]int, failUpstream *atomic.Bool) *httptest.Server {
	t.Helper()
	atomPayload := buildPhase2AtomFixture()
	var transientRecovered atomic.Bool
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		mu.Lock()
		hits[key]++
		mu.Unlock()

		if failUpstream.Load() {
			http.Error(w, "upstream outage", http.StatusInternalServerError)
			return
		}
		servePhase2Upstream(t, w, r, key, atomPayload, &transientRecovered)
	}))
	t.Cleanup(tlsSrv.Close)
	return tlsSrv
}

func newPhase2TestHarness(t *testing.T, cacheMaxBytes int64, userBurst int) *phase2TestHarness {
	t.Helper()
	now := time.Date(2026, 12, 16, 1, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	var mu sync.Mutex
	hits := make(map[string]int)
	var failUpstream atomic.Bool
	tlsSrv := newPhase2TLSServer(t, &mu, hits, &failUpstream)

	cacheDir := t.TempDir()
	diskCache, err := cache.New(cache.Options{
		RootDir:  cacheDir,
		MaxBytes: cacheMaxBytes,
		Now:      clock,
	})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	t.Cleanup(func() {
		if err := diskCache.Close(); err != nil {
			t.Errorf("close diskCache: %v", err)
		}
	})

	feedSem, err := limiter.NewSemaphore(1)
	if err != nil {
		t.Fatalf("feedSem: %v", err)
	}
	contentSem, err := limiter.NewSemaphore(1)
	if err != nil {
		t.Fatalf("contentSem: %v", err)
	}

	cfg := config.Config{
		ListenAddr:              ":0",
		EnableFeeds:             true,
		HasGutenbergSearch:      true,
		CacheDir:                cacheDir,
		FeedFreshTTL:            time.Hour,
		FeedMinRefreshInterval:  60 * time.Second,
		CacheMaxBytes:           cacheMaxBytes,
		FeedUpstreamTimeout:     5 * time.Second,
		ContentUpstreamTimeout:  10 * time.Second,
		FeedGlobalRatePerMin:    600,
		FeedGlobalRateBurst:     50,
		FeedGlobalMaxHour:       500,
		ContentGlobalRatePerMin: 600,
		ContentGlobalRateBurst:  50,
		ContentGlobalMaxHour:    500,
		UserRatePerMin:          6,
		UserRateBurst:           userBurst,
		AnonRatePerMin:          60,
		AnonRateBurst:           20,
		AnonMaxHour:             100,
		FeedMaxConcurrency:      1,
		ContentMaxConcurrency:   1,
		Feeds: []config.FeedConfig{
			{
				ID:             "gutenberg-popular",
				Title:          "Project Gutenberg — Popular",
				Format:         config.FormatGutenbergOPDS,
				FeedURL:        "https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads",
				AllowedHosts:   []string{"www.gutenberg.org"},
				AllowedHostSet: map[string]struct{}{"www.gutenberg.org": {}},
			},
			{
				ID:             "custom-atom",
				Title:          "Custom Atom",
				Format:         config.FormatAtomRSS,
				FeedURL:        "https://books.example.org/feed.xml",
				AllowedHosts:   []string{"books.example.org"},
				AllowedHostSet: map[string]struct{}{"books.example.org": {}},
			},
		},
	}

	workerBytes := []byte(`export const phase2 = true;`)
	sampleBytes := []byte("PK\x03\x04sample-epub")
	entries := []samples.Entry{
		{
			Slug:             "sample-one",
			ID:               "samples/sample-one",
			Title:            "Sample One",
			Subtitle:         "Author One",
			Language:         "en",
			ByteSizeEstimate: len(sampleBytes),
			ArchiveBytes:     sampleBytes,
		},
	}

	srv, err := NewWithDependencies(Dependencies{
		Samples:              entries,
		WorkerJS:             workerBytes,
		Config:               cfg,
		Cache:                diskCache,
		SearchCache:          cache.NewSearchCache(clock),
		NegativeCache:        cache.NewNegativeCache(clock),
		Upstream:             upstream.NewTestClient(&mockTLSRoundTripper{tlsSrv: tlsSrv}, upstream.Options{}),
		UserLimiter:          limiter.NewUserLimiter(cfg.UserRatePerMin, cfg.UserRateBurst, clock),
		AnonLimiter:          limiter.NewGlobalLimiter(cfg.AnonRatePerMin, cfg.AnonRateBurst, cfg.AnonMaxHour, clock),
		FeedGlobalLimiter:    limiter.NewGlobalLimiter(cfg.FeedGlobalRatePerMin, cfg.FeedGlobalRateBurst, cfg.FeedGlobalMaxHour, clock),
		ContentGlobalLimiter: limiter.NewGlobalLimiter(cfg.ContentGlobalRatePerMin, cfg.ContentGlobalRateBurst, cfg.ContentGlobalMaxHour, clock),
		FeedSem:              feedSem,
		ContentSem:           contentSem,
		Now:                  clock,
	})
	if err != nil {
		t.Fatalf("NewWithDependencies: %v", err)
	}

	return &phase2TestHarness{
		srv:         srv,
		diskCache:   diskCache,
		cacheDir:    cacheDir,
		now:         &now,
		mu:          &clockMu,
		upstreamErr: &failUpstream,
		hits:        hits,
	}
}

func (h *phase2TestHarness) advanceTime(d time.Duration) {
	h.mu.Lock()
	*h.now = h.now.Add(d)
	h.mu.Unlock()
}

func assertPhase2GutenbergRefreshAndCursors(t *testing.T, h *phase2TestHarness) {
	t.Helper()
	p1Rec := httptest.NewRecorder()
	h.srv.ServeHTTP(p1Rec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular", nil))
	var p1Resp BrowseResponse
	if err := json.Unmarshal(p1Rec.Body.Bytes(), &p1Resp); err != nil || p1Resp.NextCursor != "p26" || len(p1Resp.Nodes) != 1 || p1Resp.Nodes[0].ID != "gutenberg/1342" {
		t.Fatalf("gutenberg p1 mismatch: %s err=%v", p1Rec.Body.String(), err)
	}

	anonRefresh := httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular", nil)
	anonRefresh.Header.Set("Cache-Control", "no-cache")
	h.srv.ServeHTTP(httptest.NewRecorder(), anonRefresh)

	userEarly := httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular", nil)
	userEarly.Header.Set("X-LongMorse-User-Id", "u1")
	userEarly.Header.Set("X-LongMorse-Role", "user")
	userEarly.Header.Set("Cache-Control", "no-cache")
	h.srv.ServeHTTP(httptest.NewRecorder(), userEarly)
	if h.hits["/ebooks/search.opds/?sort_order=downloads"] != 1 {
		t.Fatalf("expected 1 upstream hit during anon/cooldown refresh, got %d", h.hits["/ebooks/search.opds/?sort_order=downloads"])
	}

	h.advanceTime(61 * time.Second)
	userRefresh := httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular", nil)
	userRefresh.Header.Set("X-LongMorse-User-Id", "u1")
	userRefresh.Header.Set("X-LongMorse-Role", "user")
	userRefresh.Header.Set("Cache-Control", "no-cache")
	refRec := httptest.NewRecorder()
	h.srv.ServeHTTP(refRec, userRefresh)
	if refRec.Code != http.StatusOK || h.hits["/ebooks/search.opds/?sort_order=downloads"] != 2 {
		t.Fatalf("expected 304 conditional refresh hit=2, code=%d hits=%d", refRec.Code, h.hits["/ebooks/search.opds/?sort_order=downloads"])
	}

	h.advanceTime(2 * time.Hour)
	h.upstreamErr.Store(true)
	staleRec := httptest.NewRecorder()
	h.srv.ServeHTTP(staleRec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular", nil))
	if staleRec.Code != http.StatusOK || staleRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("expected stale fallback 200 no-store, got %d %q", staleRec.Code, staleRec.Header().Get("Cache-Control"))
	}
	h.upstreamErr.Store(false)

	for _, bad := range []string{"p1", "p02", "o25"} {
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular&cursor="+bad, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for cursor %q, got %d", bad, rec.Code)
		}
	}
}

func assertPhase2GenericAtomAndSearch(t *testing.T, h *phase2TestHarness) {
	t.Helper()
	g1Rec := httptest.NewRecorder()
	h.srv.ServeHTTP(g1Rec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=custom-atom", nil))
	var g1Resp BrowseResponse
	if err := json.Unmarshal(g1Rec.Body.Bytes(), &g1Resp); err != nil || len(g1Resp.Nodes) != 25 || g1Resp.NextCursor != "o25" {
		t.Fatalf("generic p1 = (%d, %q) err=%v", len(g1Resp.Nodes), g1Resp.NextCursor, err)
	}
	g2Rec := httptest.NewRecorder()
	h.srv.ServeHTTP(g2Rec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=custom-atom&cursor=o25", nil))
	var g2Resp BrowseResponse
	if err := json.Unmarshal(g2Rec.Body.Bytes(), &g2Resp); err != nil || len(g2Resp.Nodes) != 5 || g2Resp.NextCursor != "" {
		t.Fatalf("generic p2 = (%d, %q) err=%v", len(g2Resp.Nodes), g2Resp.NextCursor, err)
	}
	gEmptyRec := httptest.NewRecorder()
	h.srv.ServeHTTP(gEmptyRec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=custom-atom&cursor=o100", nil))
	if gEmptyRec.Code != http.StatusOK || !strings.Contains(gEmptyRec.Body.String(), `"nodes":[]`) {
		t.Fatalf("generic OOB offset = %d %s", gEmptyRec.Code, gEmptyRec.Body.String())
	}

	itemRec := httptest.NewRecorder()
	h.srv.ServeHTTP(itemRec, httptest.NewRequest(http.MethodGet, "/v1/content/"+g1Resp.Nodes[0].ID, nil))
	if itemRec.Code != http.StatusOK || itemRec.Body.String() != "PK\x03\x04custom-item-0-epub-bytes" {
		t.Fatalf("generic item content = %d %q", itemRec.Code, itemRec.Body.String())
	}

	s1Rec := httptest.NewRecorder()
	h.srv.ServeHTTP(s1Rec, httptest.NewRequest(http.MethodGet, "/v1/search?q=Sample", nil))
	var s1Resp BrowseResponse
	if err := json.Unmarshal(s1Rec.Body.Bytes(), &s1Resp); err != nil || len(s1Resp.Nodes) != 2 || s1Resp.NextCursor != "p26" || s1Resp.Nodes[0].ID != "samples/sample-one" {
		t.Fatalf("search p1 = %s err=%v", s1Rec.Body.String(), err)
	}
	s2Rec := httptest.NewRecorder()
	h.srv.ServeHTTP(s2Rec, httptest.NewRequest(http.MethodGet, "/v1/search?q=Sample&cursor=p26", nil))
	var s2Resp BrowseResponse
	if err := json.Unmarshal(s2Rec.Body.Bytes(), &s2Resp); err != nil || len(s2Resp.Nodes) != 1 || s2Resp.Nodes[0].ID != "gutenberg/77" {
		t.Fatalf("search p2 = %s err=%v", s2Rec.Body.String(), err)
	}

	h.advanceTime(2 * time.Hour)
	h.upstreamErr.Store(true)
	coldSearchRec := httptest.NewRecorder()
	h.srv.ServeHTTP(coldSearchRec, httptest.NewRequest(http.MethodGet, "/v1/search?q=ColdError", nil))
	if coldSearchRec.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 on cold search failure, got %d", coldSearchRec.Code)
	}
	staleSearchRec := httptest.NewRecorder()
	h.srv.ServeHTTP(staleSearchRec, httptest.NewRequest(http.MethodGet, "/v1/search?q=Sample", nil))
	if staleSearchRec.Code != http.StatusOK || staleSearchRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("expected stale search 200 no-store, got %d %q", staleSearchRec.Code, staleSearchRec.Header().Get("Cache-Control"))
	}
}

func TestPhase2BrowsePaginationSearchAndRefresh(t *testing.T) {
	h := newPhase2TestHarness(t, 10*1024*1024, 10)

	rootRec := httptest.NewRecorder()
	h.srv.ServeHTTP(rootRec, httptest.NewRequest(http.MethodGet, "/v1/browse", nil))
	if rootRec.Code != http.StatusOK {
		t.Fatalf("root browse status = %d", rootRec.Code)
	}
	var rootResp BrowseResponse
	if err := json.Unmarshal(rootRec.Body.Bytes(), &rootResp); err != nil || len(rootResp.Nodes) != 3 {
		t.Fatalf("unexpected root browse: %s err=%v", rootRec.Body.String(), err)
	}
	if rootResp.Nodes[0].ID != "samples" || rootResp.Nodes[0].Kind != "group" || rootResp.Nodes[0].WorkID != "samples" || rootResp.Nodes[0].WorkTitle == "" {
		t.Fatalf("samples must be first group with required workId/workTitle: %+v", rootResp.Nodes[0])
	}

	assertPhase2GutenbergRefreshAndCursors(t, h)
	assertPhase2GenericAtomAndSearch(t, h)
}

func assertPhase2ContentFallbackAndCache(t *testing.T, h *phase2TestHarness) {
	t.Helper()
	dl1342 := httptest.NewRecorder()
	req1342 := httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/1342", nil)
	req1342.Header.Set("X-LongMorse-User-Id", "bob")
	req1342.Header.Set("X-LongMorse-Role", "user")
	h.srv.ServeHTTP(dl1342, req1342)
	if dl1342.Code != http.StatusOK || dl1342.Body.String() != "PK\x03\x04gutenberg-epub3-fallback" {
		t.Fatalf("gutenberg 1342 fallback = %d %q", dl1342.Code, dl1342.Body.String())
	}
	if h.hits["/ebooks/1342.epub.noimages"] != 1 || h.hits["/ebooks/1342.epub3.images"] != 1 {
		t.Fatalf("expected primary + fallback hits=1, got %v", h.hits)
	}

	matches, err := filepath.Glob(filepath.Join(h.cacheDir, "epubs", "gutenberg", "*.tmp"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("expected 0 orphan passthrough temp files, got %v err=%v", matches, err)
	}

	dl42 := httptest.NewRecorder()
	h.srv.ServeHTTP(dl42, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/42", nil))
	if dl42.Code != http.StatusOK || dl42.Body.String() != "PK\x03\x04user-bob-book-42" {
		t.Fatalf("gutenberg 42 = %d %q", dl42.Code, dl42.Body.String())
	}
	head42 := httptest.NewRecorder()
	h.srv.ServeHTTP(head42, httptest.NewRequest(http.MethodHead, "/v1/content/gutenberg/42", nil))
	if head42.Code != http.StatusOK || head42.Body.Len() != 0 || head42.Header().Get("Content-Length") != "20" || h.hits["/ebooks/42.epub.noimages"] != 1 {
		t.Fatalf("cached HEAD 42 = %d len=%d cl=%q hits=%d", head42.Code, head42.Body.Len(), head42.Header().Get("Content-Length"), h.hits["/ebooks/42.epub.noimages"])
	}

	miss1 := httptest.NewRecorder()
	h.srv.ServeHTTP(miss1, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/999999", nil))
	miss2 := httptest.NewRecorder()
	h.srv.ServeHTTP(miss2, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/999999", nil))
	if miss1.Code != http.StatusNotFound || miss2.Code != http.StatusNotFound || h.hits["/ebooks/999999.epub.noimages"] != 1 {
		t.Fatalf("double-404 negative cache mismatch: c1=%d c2=%d hits=%d", miss1.Code, miss2.Code, h.hits["/ebooks/999999.epub.noimages"])
	}

	blip1 := httptest.NewRecorder()
	h.srv.ServeHTTP(blip1, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/888888", nil))
	blip2 := httptest.NewRecorder()
	h.srv.ServeHTTP(blip2, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/888888", nil))
	if blip1.Code != http.StatusBadGateway || blip2.Code != http.StatusOK || h.hits["/ebooks/888888.epub.noimages"] != 2 {
		t.Fatalf("expected transient 502 not neg-cached: c1=%d c2=%d hits=%d", blip1.Code, blip2.Code, h.hits["/ebooks/888888.epub.noimages"])
	}
}

func assertPhase2UserLimiterIsolation(t *testing.T, h *phase2TestHarness) {
	t.Helper()
	alice1 := httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/55", nil)
	alice1.Header.Set("X-LongMorse-User-Id", "alice")
	alice1.Header.Set("X-LongMorse-Role", "user")
	a1Rec := httptest.NewRecorder()
	h.srv.ServeHTTP(a1Rec, alice1)
	if a1Rec.Code != http.StatusOK {
		t.Fatalf("alice1 = %d", a1Rec.Code)
	}
	alice2 := httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/56", nil)
	alice2.Header.Set("X-LongMorse-User-Id", "alice")
	alice2.Header.Set("X-LongMorse-Role", "user")
	a2Rec := httptest.NewRecorder()
	h.srv.ServeHTTP(a2Rec, alice2)
	if a2Rec.Code != http.StatusTooManyRequests || a2Rec.Header().Get("Retry-After") == "" {
		t.Fatalf("expected alice2 429 with Retry-After, got %d %q", a2Rec.Code, a2Rec.Header().Get("Retry-After"))
	}
	carol := httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular", nil)
	carol.Header.Set("X-LongMorse-User-Id", "carol")
	carol.Header.Set("X-LongMorse-Role", "user")
	cRec := httptest.NewRecorder()
	h.srv.ServeHTTP(cRec, carol)
	if cRec.Code != http.StatusOK {
		t.Fatalf("carol isolated browse = %d", cRec.Code)
	}
}

func httpGetOK(t *testing.T, client *http.Client, baseURL, path string) []byte {
	t.Helper()
	resp, err := client.Get(baseURL + path)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	defer func() {
		if cErr := resp.Body.Close(); cErr != nil {
			t.Errorf("close body %s: %v", path, cErr)
		}
	}()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", path, resp.StatusCode)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return buf.Bytes()
}

func assertTCKMirrorConformance(t *testing.T, h *phase2TestHarness) {
	t.Helper()
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	client := ts.Client()

	httpGetOK(t, client, ts.URL, "/v1/healthz")
	var m PluginManifest
	if err := json.Unmarshal(httpGetOK(t, client, ts.URL, "/v1/manifest"), &m); err != nil || !m.Capabilities.Browse || !m.Capabilities.Search || m.ClientPlugin == nil {
		t.Fatalf("TCK manifest check failed: %+v err=%v", m, err)
	}
	if workerBody := httpGetOK(t, client, ts.URL, m.ClientPlugin.Entry); len(workerBody) == 0 {
		t.Fatalf("empty worker bundle")
	}

	var root BrowseResponse
	if err := json.Unmarshal(httpGetOK(t, client, ts.URL, "/v1/browse"), &root); err != nil || len(root.Nodes) == 0 || root.Nodes[0].ID != "samples" {
		t.Fatalf("TCK browse root failed: %+v err=%v", root, err)
	}
	var sampleDir BrowseResponse
	if err := json.Unmarshal(httpGetOK(t, client, ts.URL, "/v1/browse?node=samples"), &sampleDir); err != nil || len(sampleDir.Nodes) == 0 {
		t.Fatalf("TCK samples group descent failed: %+v err=%v", sampleDir, err)
	}
	epubPayload := httpGetOK(t, client, ts.URL, "/v1/content/"+sampleDir.Nodes[0].ID)
	if !bytes.HasPrefix(epubPayload, []byte("PK\x03\x04")) {
		t.Fatalf("TCK content payload missing ZIP magic")
	}
	var searchResp BrowseResponse
	if err := json.Unmarshal(httpGetOK(t, client, ts.URL, "/v1/search?q=test"), &searchResp); err != nil || len(searchResp.Nodes) == 0 {
		t.Fatalf("TCK /v1/search?q=test failed: %+v err=%v", searchResp, err)
	}
}

func TestPhase2ContentFallbackNegativeCacheLimitersPassthroughAndTCKMirror(t *testing.T) {
	h := newPhase2TestHarness(t, 20, 1)
	assertPhase2ContentFallbackAndCache(t, h)
	assertPhase2UserLimiterIsolation(t, h)
	assertTCKMirrorConformance(t, h)
}

type opds2TestEnv struct {
	srv       *Server
	diskCache *cache.Cache
	navTokens *cache.NavTokenLRU
	logBuf    *bytes.Buffer
	clockMu   *sync.Mutex
	now       *time.Time
	hits      map[string]int
}

func newOPDS2TestEnv(t *testing.T, feedsCfg []config.FeedConfig, handler http.HandlerFunc) *opds2TestEnv {
	t.Helper()
	now := time.Date(2026, 12, 19, 1, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	var hitMu sync.Mutex
	hits := make(map[string]int)
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		hitMu.Lock()
		hits[key]++
		hitMu.Unlock()
		handler(w, r)
	}))
	t.Cleanup(tlsSrv.Close)

	cacheDir := t.TempDir()
	diskCache, err := cache.New(cache.Options{
		RootDir:  cacheDir,
		MaxBytes: 1024 * 1024,
		Now:      clock,
	})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	t.Cleanup(func() {
		if err := diskCache.Close(); err != nil {
			t.Errorf("close cache: %v", err)
		}
	})

	feedSem, err := limiter.NewSemaphore(2)
	if err != nil {
		t.Fatalf("feedSem: %v", err)
	}
	contentSem, err := limiter.NewSemaphore(1)
	if err != nil {
		t.Fatalf("contentSem: %v", err)
	}

	var logBuf bytes.Buffer
	logger := obs.NewLogger(&logBuf).WithClock(clock)
	navTokens := cache.NewNavTokenLRU()
	sampleBytes := []byte("PK\x03\x04local-sample")
	cfg := config.Config{
		ListenAddr:              ":0",
		EnableFeeds:             true,
		CacheDir:                cacheDir,
		FeedFreshTTL:            time.Hour,
		FeedMinRefreshInterval:  60 * time.Second,
		CacheMaxBytes:           1024 * 1024,
		FeedUpstreamTimeout:     5 * time.Second,
		ContentUpstreamTimeout:  5 * time.Second,
		FeedGlobalRatePerMin:    300,
		FeedGlobalRateBurst:     50,
		FeedGlobalMaxHour:       300,
		ContentGlobalRatePerMin: 300,
		ContentGlobalRateBurst:  50,
		ContentGlobalMaxHour:    300,
		UserRatePerMin:          60,
		UserRateBurst:           20,
		AnonRatePerMin:          60,
		AnonRateBurst:           20,
		AnonMaxHour:             100,
		FeedMaxConcurrency:      2,
		ContentMaxConcurrency:   1,
		Feeds:                   feedsCfg,
	}

	srv, err := NewWithDependencies(Dependencies{
		Samples: []samples.Entry{{
			Slug:             "sample-one",
			ID:               "samples/sample-one",
			Title:            "Sample Book",
			ByteSizeEstimate: len(sampleBytes),
			ArchiveBytes:     sampleBytes,
		}},
		WorkerJS:             []byte("export const v=1;"),
		Config:               cfg,
		Cache:                diskCache,
		NavTokens:            navTokens,
		Upstream:             upstream.NewTestClient(&mockTLSRoundTripper{tlsSrv: tlsSrv}, upstream.Options{}),
		UserLimiter:          limiter.NewUserLimiter(cfg.UserRatePerMin, cfg.UserRateBurst, clock),
		AnonLimiter:          limiter.NewGlobalLimiter(cfg.AnonRatePerMin, cfg.AnonRateBurst, cfg.AnonMaxHour, clock),
		FeedGlobalLimiter:    limiter.NewGlobalLimiter(cfg.FeedGlobalRatePerMin, cfg.FeedGlobalRateBurst, cfg.FeedGlobalMaxHour, clock),
		ContentGlobalLimiter: limiter.NewGlobalLimiter(cfg.ContentGlobalRatePerMin, cfg.ContentGlobalRateBurst, cfg.ContentGlobalMaxHour, clock),
		FeedSem:              feedSem,
		ContentSem:           contentSem,
		Logger:               logger,
		Now:                  clock,
		BootBackoff:          func(int) time.Duration { return 5 * time.Millisecond },
	})
	if err != nil {
		t.Fatalf("NewWithDependencies: %v", err)
	}
	return &opds2TestEnv{
		srv:       srv,
		diskCache: diskCache,
		navTokens: navTokens,
		logBuf:    &logBuf,
		clockMu:   &clockMu,
		now:       &now,
		hits:      hits,
	}
}

func (e *opds2TestEnv) advance(d time.Duration) {
	e.clockMu.Lock()
	*e.now = e.now.Add(d)
	e.clockMu.Unlock()
}

func waitForCondition(t *testing.T, timeout time.Duration, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s", msg)
}

func assertOPDS2WarmRestartZeroHits(t *testing.T, env *opds2TestEnv, feedsCfg []config.FeedConfig) {
	t.Helper()
	hitsBeforeRestart := env.hits["/root1.json"]
	srv2, err := NewWithDependencies(Dependencies{
		Samples:     env.srv.samplesList,
		WorkerJS:    []byte("export const v=1;"),
		Config:      config.Config{EnableFeeds: true, FeedFreshTTL: time.Hour, Feeds: feedsCfg[:2]},
		Cache:       env.diskCache,
		Upstream:    env.srv.upstream,
		FeedSem:     env.srv.feedSem,
		Logger:      env.srv.logger,
		Now:         func() time.Time { return *env.now },
		BootBackoff: func(int) time.Duration { return time.Millisecond },
	})
	if err != nil {
		t.Fatalf("NewWithDependencies srv2: %v", err)
	}
	srv2.StartBootWarm()
	waitForCondition(t, 2*time.Second, "srv2 bootWarmDone never became true", srv2.bootWarmDone.Load)
	if env.hits["/root1.json"] != hitsBeforeRestart {
		t.Fatalf("warm restart hit upstream /root1.json: before=%d after=%d", hitsBeforeRestart, env.hits["/root1.json"])
	}
	r2 := httptest.NewRecorder()
	srv2.ServeHTTP(r2, httptest.NewRequest(http.MethodGet, "/v1/browse", nil))
	if r2.Header().Get("Cache-Control") != "private, max-age=300" {
		t.Fatalf("expected max-age=300 when all feeds cached, got %q", r2.Header().Get("Cache-Control"))
	}
}

func TestOPDS2BootWarmColdSearchAndDeduplication(t *testing.T) {
	var cat2RetryCalls atomic.Int32
	feedsCfg := []config.FeedConfig{
		{
			ID:             "cat1",
			Title:          "Catalog One",
			Format:         config.FormatOPDS2,
			FeedURL:        "https://cat.example/root1.json",
			AllowedHosts:   []string{"cat.example"},
			AllowedHostSet: map[string]struct{}{"cat.example": {}},
		},
		{
			ID:             "cat1-dup",
			Title:          "Catalog Duplicate Search",
			Format:         config.FormatOPDS2,
			FeedURL:        "https://cat.example/root-dup.json",
			AllowedHosts:   []string{"cat.example"},
			AllowedHostSet: map[string]struct{}{"cat.example": {}},
		},
		{
			ID:             "cat-flaky",
			Title:          "Catalog Flaky",
			Format:         config.FormatOPDS2,
			FeedURL:        "https://flaky.example/root.json",
			AllowedHosts:   []string{"flaky.example"},
			AllowedHostSet: map[string]struct{}{"flaky.example": {}},
		},
	}

	env := newOPDS2TestEnv(t, feedsCfg, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/root1.json", "/root-dup.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{"metadata":{"title":"Cat1"},"links":[{"rel":"search","href":"https://cat.example/search{?query,author_name}","type":"application/opds+json","templated":true}]}`))
		case "/root.json":
			if cat2RetryCalls.Add(1) <= 3 {
				http.Error(w, "temporary outage", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{"metadata":{"title":"Recovered"}}`))
		case "/search":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{"metadata":{"title":"Results"},"publications":[{"metadata":{"title":"Search Hit"},"links":[{"rel":"http://opds-spec.org/acquisition/open-access","href":"https://cat.example/hit.epub","type":"application/epub+zip"}]}]}`))
		default:
			http.NotFound(w, r)
		}
	})

	preRec := httptest.NewRecorder()
	env.srv.ServeHTTP(preRec, httptest.NewRequest(http.MethodGet, "/v1/browse", nil))
	if preRec.Code != http.StatusOK || preRec.Header().Get("Cache-Control") != "private, no-cache" {
		t.Fatalf("expected private, no-cache before warm, got %d %q", preRec.Code, preRec.Header().Get("Cache-Control"))
	}

	coldSearch := httptest.NewRecorder()
	env.srv.ServeHTTP(coldSearch, httptest.NewRequest(http.MethodGet, "/v1/search?q=austen&scope=cat1", nil))
	if coldSearch.Code != http.StatusServiceUnavailable || coldSearch.Header().Get("Retry-After") != "5" {
		t.Fatalf("expected 503 Retry-After: 5 on cold unwarmed search, got %d retry=%q", coldSearch.Code, coldSearch.Header().Get("Retry-After"))
	}
	waitForCondition(t, 2*time.Second, "cat1 root never became searchable", func() bool {
		return env.srv.getOrLoadRootDesc("cat1").state == rootDescSearchable
	})
	warmSearch := httptest.NewRecorder()
	env.srv.ServeHTTP(warmSearch, httptest.NewRequest(http.MethodGet, "/v1/search?q=austen&scope=cat1", nil))
	if warmSearch.Code != http.StatusOK {
		t.Fatalf("expected 200 after background root warm, got %d %s", warmSearch.Code, warmSearch.Body.String())
	}

	env.srv.StartBootWarm()
	waitForCondition(t, 2*time.Second, "bootWarmDone never became true", env.srv.bootWarmDone.Load)
	if got := cat2RetryCalls.Load(); got != 3 {
		t.Fatalf("expected 3 attempts (initial + 2 retries) for flaky host, got %d", got)
	}

	rootRec := httptest.NewRecorder()
	env.srv.ServeHTTP(rootRec, httptest.NewRequest(http.MethodGet, "/v1/browse", nil))
	if rootRec.Header().Get("Cache-Control") != "private, max-age=30" {
		t.Fatalf("expected max-age=30 while flaky stayed unloaded, got %q", rootRec.Header().Get("Cache-Control"))
	}
	var rootResp BrowseResponse
	if err := json.Unmarshal(rootRec.Body.Bytes(), &rootResp); err != nil {
		t.Fatalf("unmarshal root browse: %v", err)
	}
	if rootResp.Search == nil || !rootResp.Search.Supported || len(rootResp.Search.Scopes) != 1 || rootResp.Search.Scopes[0].ID != "cat1" {
		t.Fatalf("expected deduplicated scopes [cat1], got %+v", rootResp.Search)
	}

	assertOPDS2WarmRestartZeroHits(t, env, feedsCfg)
}

func assertOPDS2NavTokenRecoveryAndErrors(t *testing.T, env *opds2TestEnv, subToken string) {
	t.Helper()
	recSub1 := httptest.NewRecorder()
	env.srv.ServeHTTP(recSub1, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(subToken), nil))
	if recSub1.Code != http.StatusOK {
		t.Fatalf("sub1 = %d", recSub1.Code)
	}
	env.srv.navTokens = cache.NewNavTokenLRU()
	hitsBefore := env.hits["/subnav.json"]
	recSub2 := httptest.NewRecorder()
	env.srv.ServeHTTP(recSub2, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(subToken), nil))
	if recSub2.Code != http.StatusOK || env.hits["/subnav.json"] != hitsBefore {
		t.Fatalf("expected fresh O(1) disk hit without upstream call: code=%d hits=%d vs %d", recSub2.Code, env.hits["/subnav.json"], hitsBefore)
	}
	env.srv.navTokens = cache.NewNavTokenLRU()
	env.advance(2 * time.Hour)
	recSub3 := httptest.NewRecorder()
	env.srv.ServeHTTP(recSub3, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(subToken), nil))
	if recSub3.Code != http.StatusOK || env.hits["/subnav.json"] != hitsBefore+1 {
		t.Fatalf("expected stale CanonicalURL 304 revalidation, code=%d hits=%d", recSub3.Code, env.hits["/subnav.json"])
	}

	missingTok := "n/cat/" + strings.Repeat("f", 22)
	recMissing := httptest.NewRecorder()
	env.srv.ServeHTTP(recMissing, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+missingTok, nil))
	if recMissing.Code != http.StatusGone || !strings.Contains(recMissing.Body.String(), "browse_token_expired") {
		t.Fatalf("expected 410 browse_token_expired, got %d %s", recMissing.Code, recMissing.Body.String())
	}

	legacyHash := strings.Repeat("e", 22)
	if _, err := env.diskCache.PutBrowse("cat", "n_"+legacyHash, feeds.ParsedPage{SchemaVersion: 1}, "", ""); err != nil {
		t.Fatalf("PutBrowse legacy: %v", err)
	}
	env.advance(2 * time.Hour)
	recLegacy := httptest.NewRecorder()
	env.srv.ServeHTTP(recLegacy, httptest.NewRequest(http.MethodGet, "/v1/browse?node=n/cat/"+legacyHash, nil))
	if recLegacy.Code != http.StatusGone || !strings.Contains(recLegacy.Body.String(), "browse_token_expired") {
		t.Fatalf("expected 410 on stale legacy page without CanonicalURL, got %d %s", recLegacy.Code, recLegacy.Body.String())
	}

	badCur := httptest.NewRecorder()
	env.srv.ServeHTTP(badCur, httptest.NewRequest(http.MethodGet, "/v1/browse?node=g/cat/root/0&cursor=n/cat/"+strings.Repeat("a", 22), nil))
	if badCur.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 on cursor with inline group, got %d", badCur.Code)
	}
	badGrp := httptest.NewRecorder()
	env.srv.ServeHTTP(badGrp, httptest.NewRequest(http.MethodGet, "/v1/browse?node=g/cat/root/99", nil))
	if badGrp.Code != http.StatusGone {
		t.Fatalf("expected 410 on missing inline group idx, got %d", badGrp.Code)
	}
}

func serveOPDS2BrowseFixture(t *testing.T, w http.ResponseWriter, r *http.Request) {
	t.Helper()
	switch r.URL.Path + "?" + r.URL.RawQuery {
	case "/root.json?":
		w.Header().Set("Content-Type", "application/opds+json")
		mustWriteHTTP(t, w, []byte(`{
				"metadata":{"title":"Catalog"},
				"links":[{"rel":"next","href":"/root.json?page=2","type":"application/opds+json"}],
				"navigation":[{"title":"Sub Nav","href":"/subnav.json","type":"application/opds+json"}],
				"groups":[
					{
						"metadata":{"title":"Inline Sec"},
						"publications":[{"metadata":{"title":"Inline EPUB"},"links":[{"rel":"http://opds-spec.org/acquisition/open-access","href":"https://cdn.example/inline.epub","type":"application/epub+zip"}]}]
					}
				]
			}`))
	case "/root.json?page=2":
		w.Header().Set("Content-Type", "application/opds+json")
		mustWriteHTTP(t, w, []byte(`{
				"metadata":{"title":"Page 2"},
				"links":[{"rel":"next","href":"/root.json?page=3","type":"application/opds+json"}],
				"publications":[]
			}`))
	case "/subnav.json?":
		if r.Header.Get("If-None-Match") == `"sub-v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"sub-v1"`)
		w.Header().Set("Content-Type", "application/opds+json")
		mustWriteHTTP(t, w, []byte(`{"metadata":{"title":"Sub Nav Page"},"publications":[]}`))
	case "/inline.epub?":
		w.Header().Set("Content-Type", "application/epub+zip")
		mustWriteHTTP(t, w, []byte("PK\x03\x04opds2-inline-epub"))
	default:
		http.NotFound(w, r)
	}
}

func TestOPDS2BrowseInlineGroupsRecoveryAndContent(t *testing.T) {
	feedsCfg := []config.FeedConfig{
		{
			ID:             "cat",
			Title:          "Catalog",
			Format:         config.FormatOPDS2,
			FeedURL:        "https://cat.example/root.json",
			AllowedHosts:   []string{"cat.example", "cdn.example"},
			AllowedHostSet: map[string]struct{}{"cat.example": {}, "cdn.example": {}},
		},
	}

	env := newOPDS2TestEnv(t, feedsCfg, func(w http.ResponseWriter, r *http.Request) {
		serveOPDS2BrowseFixture(t, w, r)
	})

	recRoot := httptest.NewRecorder()
	env.srv.ServeHTTP(recRoot, httptest.NewRequest(http.MethodGet, "/v1/browse?node=cat", nil))
	if recRoot.Code != http.StatusOK {
		t.Fatalf("root browse = %d %s", recRoot.Code, recRoot.Body.String())
	}
	var rootPage BrowseResponse
	if err := json.Unmarshal(recRoot.Body.Bytes(), &rootPage); err != nil {
		t.Fatalf("unmarshal rootPage: %v", err)
	}
	if len(rootPage.Nodes) != 2 || rootPage.Nodes[1].ID != "g/cat/root/0" || rootPage.NextCursor == "" {
		t.Fatalf("unexpected OPDS2 root page: %+v", rootPage)
	}

	recGrp := httptest.NewRecorder()
	env.srv.ServeHTTP(recGrp, httptest.NewRequest(http.MethodGet, "/v1/browse?node=g/cat/root/0", nil))
	if recGrp.Code != http.StatusOK {
		t.Fatalf("inline group = %d %s", recGrp.Code, recGrp.Body.String())
	}
	var grpPage BrowseResponse
	if err := json.Unmarshal(recGrp.Body.Bytes(), &grpPage); err != nil || len(grpPage.Nodes) != 1 {
		t.Fatalf("unexpected inline group response: %+v err=%v", grpPage, err)
	}

	dlRec := httptest.NewRecorder()
	env.srv.ServeHTTP(dlRec, httptest.NewRequest(http.MethodGet, "/v1/content/"+grpPage.Nodes[0].WorkID, nil))
	if dlRec.Code != http.StatusOK || dlRec.Body.String() != "PK\x03\x04opds2-inline-epub" {
		t.Fatalf("content OPDS2 = %d %q", dlRec.Code, dlRec.Body.String())
	}

	recP2 := httptest.NewRecorder()
	env.srv.ServeHTTP(recP2, httptest.NewRequest(http.MethodGet, "/v1/browse?node=cat&cursor="+url.QueryEscape(rootPage.NextCursor), nil))
	if recP2.Code != http.StatusOK {
		t.Fatalf("cursor p2 = %d %s", recP2.Code, recP2.Body.String())
	}
	var p2Resp BrowseResponse
	if err := json.Unmarshal(recP2.Body.Bytes(), &p2Resp); err != nil || p2Resp.Nodes == nil || len(p2Resp.Nodes) != 0 || p2Resp.NextCursor == "" {
		t.Fatalf("expected empty nodes[] + preserved nextCursor on p2, got %+v", p2Resp)
	}

	assertOPDS2NavTokenRecoveryAndErrors(t, env, rootPage.Nodes[0].ID)
}

func assertScopedSearchBadAndFilter(t *testing.T, env *opds2TestEnv) {
	t.Helper()
	badCases := []string{
		"/v1/search?q=Sample&scope=searchless",
		"/v1/search?q=Sample&scope=cat&field_unknown=1",
		"/v1/search?q=Sample&scope=cat&field_query=dup",
		"/v1/search?scope=cat&field_author_name=" + strings.Repeat("x", 257),
		"/v1/search?q=&scope=cat",
	}
	for _, target := range badCases {
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("GET %q = %d, want 400", target, rec.Code)
		}
	}

	fRec := httptest.NewRecorder()
	env.srv.ServeHTTP(fRec, httptest.NewRequest(http.MethodGet, "/v1/search?scope=cat&field_author_name=Austen", nil))
	if fRec.Code != http.StatusOK {
		t.Fatalf("filter-only search = %d %s", fRec.Code, fRec.Body.String())
	}
	var fResp BrowseResponse
	if err := json.Unmarshal(fRec.Body.Bytes(), &fResp); err != nil {
		t.Fatalf("unmarshal filter search: %v", err)
	}
	if len(fResp.Nodes) != 1 || fResp.Nodes[0].Title != "Emma" || len(fResp.Facets) != 1 || len(fResp.Facets[0].Options) != 1 {
		t.Fatalf("unexpected scoped search response: %+v", fResp)
	}
	facetRec := httptest.NewRecorder()
	env.srv.ServeHTTP(facetRec, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(fResp.Facets[0].Options[0].ID), nil))
	if facetRec.Code != http.StatusOK {
		t.Fatalf("facet follow = %d %s", facetRec.Code, facetRec.Body.String())
	}
}

func assertCooldownAndObsLogs(t *testing.T, env *opds2TestEnv, upstreamMode *atomic.Int32) {
	t.Helper()
	upstreamMode.Store(1)
	hitsBefore := env.hits["/search?query=throttle"]
	t1 := httptest.NewRecorder()
	env.srv.ServeHTTP(t1, httptest.NewRequest(http.MethodGet, "/v1/search?q=throttle&scope=cat", nil))
	if t1.Code != http.StatusTooManyRequests || t1.Header().Get("Retry-After") == "" {
		t.Fatalf("expected 429 Retry-After on cold upstream 429, got %d retry=%q", t1.Code, t1.Header().Get("Retry-After"))
	}
	t2 := httptest.NewRecorder()
	env.srv.ServeHTTP(t2, httptest.NewRequest(http.MethodGet, "/v1/search?q=throttle2&scope=cat", nil))
	if t2.Code != http.StatusTooManyRequests || env.hits["/search?query=throttle2"] != 0 || env.hits["/search?query=throttle"] != hitsBefore+1 {
		t.Fatalf("expected active cooldown fast-fail with zero upstream hit, code=%d hits=%d", t2.Code, env.hits["/search?query=throttle2"])
	}

	env.advance(25 * time.Second)
	upstreamMode.Store(0)
	tRecov := httptest.NewRecorder()
	env.srv.ServeHTTP(tRecov, httptest.NewRequest(http.MethodGet, "/v1/search?q=throttle&scope=cat", nil))
	if tRecov.Code != http.StatusOK {
		t.Fatalf("expected recovery after cooldown, got %d %s", tRecov.Code, tRecov.Body.String())
	}

	logs := env.logBuf.String()
	if !strings.Contains(logs, `"alert":true`) || !strings.Contains(logs, `"alert_event":"ssrf_blocked"`) || !strings.Contains(logs, `"request_id":"req-ssrf-77"`) {
		t.Fatalf("missing expected ssrf_blocked alert log in:\n%s", logs)
	}
	if !strings.Contains(logs, `"event":"upstream_throttled"`) || !strings.Contains(logs, `"level":"WARN"`) {
		t.Fatalf("missing expected upstream_throttled warn log in:\n%s", logs)
	}
}

func TestOPDS2ScopedSearchFacetsCooldownAndObsLogging(t *testing.T) {
	var upstreamMode atomic.Int32
	feedsCfg := []config.FeedConfig{
		{
			ID:             "cat",
			Title:          "Catalog",
			Format:         config.FormatOPDS2,
			FeedURL:        "https://cat.example/root.json",
			AllowedHosts:   []string{"cat.example"},
			AllowedHostSet: map[string]struct{}{"cat.example": {}},
		},
		{
			ID:             "searchless",
			Title:          "Browse Only",
			Format:         config.FormatOPDS2,
			FeedURL:        "https://cat.example/browse-only.json",
			AllowedHosts:   []string{"cat.example"},
			AllowedHostSet: map[string]struct{}{"cat.example": {}},
		},
	}

	env := newOPDS2TestEnv(t, feedsCfg, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/root.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{
				"metadata":{"title":"Cat"},
				"links":[{"rel":"search","href":"/search{?query,author_name}","type":"application/opds+json","templated":true}],
				"navigation":[{"title":"Blocked Host","href":"https://evil.example/x.json","type":"application/opds+json"}]
			}`))
		case "/browse-only.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{"metadata":{"title":"No Search"}}`))
		case "/search":
			switch upstreamMode.Load() {
			case 1:
				w.Header().Set("Retry-After", "20")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			case 2:
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{
				"metadata":{"title":"Search Results"},
				"publications":[{"metadata":{"title":"Emma"},"links":[{"rel":"http://opds-spec.org/acquisition/open-access","href":"https://cat.example/emma.epub","type":"application/epub+zip"}]}],
				"facets":[{"metadata":{"title":"Sort By"},"links":[{"title":"Title","href":"/search?author_name=Austen&sort=title","type":"application/opds+json","properties":{"numberOfItems":5,"active":true}}]}]
			}`))
		default:
			http.NotFound(w, r)
		}
	})

	warmReq := httptest.NewRequest(http.MethodGet, "/v1/browse?node=cat", nil)
	warmReq.Header.Set("X-Request-ID", "req-ssrf-77")
	env.srv.ServeHTTP(httptest.NewRecorder(), warmReq)
	env.srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/v1/browse?node=searchless", nil))

	assertScopedSearchBadAndFilter(t, env)
	assertCooldownAndObsLogs(t, env, &upstreamMode)

	if _, err := os.Stat(filepath.Join(env.srv.cfg.CacheDir, "feeds", "browse", "cat", "root.dat.gz")); err != nil {
		t.Fatalf("expected cached root file: %v", err)
	}
}

func assertRateLimitAndSemaphoreTimeoutLogs(t *testing.T, env *opds2TestEnv) {
	t.Helper()
	env.srv.anonLimiter = limiter.NewGlobalLimiter(1, 1, 1, func() time.Time { return *env.now })
	env.srv.anonLimiter.Allow()
	cToken := "n/cat/" + feeds.Sha256Hex("https://cat.example/c.json")[:22]
	env.navTokens.PutBatch("cat", []feeds.NavLink{{Token: cToken, Kind: "page", CanonicalURL: "https://cat.example/c.json"}}, *env.now, time.Hour)
	rlRec := httptest.NewRecorder()
	env.srv.ServeHTTP(rlRec, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(cToken), nil))
	if rlRec.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on exhausted anonLimiter, got %d", rlRec.Code)
	}

	ctxTO, cancelTO := context.WithTimeout(context.Background(), 5*time.Millisecond)
	defer cancelTO()
	sem1, err := limiter.NewSemaphore(1)
	if err != nil {
		t.Fatalf("NewSemaphore: %v", err)
	}
	if err := sem1.Acquire(context.Background()); err != nil {
		t.Fatalf("sem1.Acquire: %v", err)
	}
	if err := acquireUpstreamSlotAndQuotaWithObs(ctxTO, env.srv.logger, sem1, nil, "feed_global", "feed_concurrency", "/v1/browse", "rate"); err == nil {
		t.Fatalf("expected semaphore acquisition timeout")
	}
	sem1.Release()

	logs := env.logBuf.String()
	if !strings.Contains(logs, `"event":"upstream_rate_limited"`) || !strings.Contains(logs, `"limiter":"anon"`) || !strings.Contains(logs, `"limit_kind":"hourly_cap"`) {
		t.Fatalf("missing anon upstream_rate_limited log in:\n%s", logs)
	}
	if !strings.Contains(logs, `"event":"upstream_concurrency_timeout"`) || !strings.Contains(logs, `"limiter":"feed_concurrency"`) {
		t.Fatalf("missing upstream_concurrency_timeout log in:\n%s", logs)
	}
}

func assertHalfOpenProbeWaiter(t *testing.T, env *opds2TestEnv, aToken, bToken string, phase *atomic.Int32, probeEntered, releaseProbe chan struct{}) {
	t.Helper()
	r503 := httptest.NewRecorder()
	env.srv.ServeHTTP(r503, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(aToken), nil))
	if r503.Code != http.StatusServiceUnavailable || r503.Header().Get("Retry-After") != "10" {
		t.Fatalf("expected 503 Retry-After: 10, got %d retry=%q", r503.Code, r503.Header().Get("Retry-After"))
	}
	env.advance(11 * time.Second)
	phase.Store(1)

	probeDone := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		env.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(aToken), nil))
		probeDone <- rec.Code
	}()
	select {
	case <-probeEntered:
	case <-time.After(2 * time.Second):
		t.Fatalf("half-open probe did not enter upstream")
	}

	waiter := httptest.NewRecorder()
	env.srv.ServeHTTP(waiter, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(bToken), nil))
	if waiter.Code != http.StatusServiceUnavailable || waiter.Header().Get("Retry-After") != "5" {
		t.Fatalf("expected concurrent waiter 503 Retry-After: 5 during half-open probe, got %d retry=%q", waiter.Code, waiter.Header().Get("Retry-After"))
	}

	close(releaseProbe)
	if code := <-probeDone; code != http.StatusOK {
		t.Fatalf("expected half-open probe 200, got %d", code)
	}
}

func TestHalfOpenProbeConcurrencyRateLimitAndSearchlessFallback(t *testing.T) {
	probeEntered := make(chan struct{})
	releaseProbe := make(chan struct{})
	var phase atomic.Int32

	feedsCfg := []config.FeedConfig{
		{
			ID:             "cat",
			Title:          "Catalog",
			Format:         config.FormatOPDS2,
			FeedURL:        "https://cat.example/root.json",
			AllowedHosts:   []string{"cat.example"},
			AllowedHostSet: map[string]struct{}{"cat.example": {}},
		},
	}

	env := newOPDS2TestEnv(t, feedsCfg, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/root.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{"metadata":{"title":"Searchless Root"},"navigation":[{"title":"A","href":"/a.json","type":"application/opds+json"}]}`))
		case "/a.json":
			if phase.Load() == 0 {
				w.Header().Set("Retry-After", "10")
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			close(probeEntered)
			<-releaseProbe
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{"metadata":{"title":"Recovered A"}}`))
		case "/b.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteHTTP(t, w, []byte(`{"metadata":{"title":"Waiter B"}}`))
		default:
			http.NotFound(w, r)
		}
	})

	recRoot := httptest.NewRecorder()
	env.srv.ServeHTTP(recRoot, httptest.NewRequest(http.MethodGet, "/v1/browse?node=cat", nil))
	var rootResp BrowseResponse
	if err := json.Unmarshal(recRoot.Body.Bytes(), &rootResp); err != nil || len(rootResp.Nodes) != 1 {
		t.Fatalf("root browse = %d err=%v", recRoot.Code, err)
	}
	bToken := "n/cat/" + feeds.Sha256Hex("https://cat.example/b.json")[:22]
	env.navTokens.PutBatch("cat", []feeds.NavLink{{Token: bToken, Kind: "page", CanonicalURL: "https://cat.example/b.json"}}, *env.now, time.Hour)

	uSearch := httptest.NewRecorder()
	env.srv.ServeHTTP(uSearch, httptest.NewRequest(http.MethodGet, "/v1/search?q=Sample", nil))
	if uSearch.Code != http.StatusOK || !strings.Contains(uSearch.Body.String(), "samples/sample-one") {
		t.Fatalf("expected unscoped searchless fallback to Samples, got %d %s", uSearch.Code, uSearch.Body.String())
	}

	assertHalfOpenProbeWaiter(t, env, rootResp.Nodes[0].ID, bToken, &phase, probeEntered, releaseProbe)
	assertRateLimitAndSemaphoreTimeoutLogs(t, env)
}

func newIssue21TestServer(t *testing.T, getHitsOut *func(string) int) *Server {
	t.Helper()
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	var mu sync.Mutex
	hits := make(map[string]int)
	*getHitsOut = func(path string) int {
		mu.Lock()
		defer mu.Unlock()
		return hits[path]
	}

	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.URL.Path
		if r.URL.RawQuery != "" {
			key += "?" + r.URL.RawQuery
		}
		mu.Lock()
		hits[key]++
		mu.Unlock()
		serveIssue21Fixture(t, w, r, key)
	}))
	t.Cleanup(tlsSrv.Close)

	cacheDir := t.TempDir()
	diskCache, err := cache.New(cache.Options{RootDir: cacheDir, MaxBytes: 10 * 1024 * 1024, Now: clock})
	if err != nil {
		t.Fatalf("cache.New: %v", err)
	}
	t.Cleanup(func() {
		if err := diskCache.Close(); err != nil {
			t.Errorf("close diskCache: %v", err)
		}
	})

	feedSem, err := limiter.NewSemaphore(4)
	if err != nil {
		t.Fatalf("feedSem: %v", err)
	}
	contentSem, err := limiter.NewSemaphore(2)
	if err != nil {
		t.Fatalf("contentSem: %v", err)
	}

	cfg := config.Config{
		ListenAddr:              ":0",
		EnableFeeds:             true,
		HasGutenbergSearch:      true,
		CacheDir:                cacheDir,
		FeedFreshTTL:            time.Hour,
		FeedMinRefreshInterval:  60 * time.Second,
		CacheMaxBytes:           10 * 1024 * 1024,
		FeedUpstreamTimeout:     5 * time.Second,
		ContentUpstreamTimeout:  10 * time.Second,
		FeedGlobalRatePerMin:    600,
		FeedGlobalRateBurst:     50,
		FeedGlobalMaxHour:       500,
		ContentGlobalRatePerMin: 600,
		ContentGlobalRateBurst:  50,
		ContentGlobalMaxHour:    500,
		UserRatePerMin:          60,
		UserRateBurst:           20,
		AnonRatePerMin:          60,
		AnonRateBurst:           20,
		AnonMaxHour:             100,
		FeedMaxConcurrency:      4,
		ContentMaxConcurrency:   2,
		Feeds: []config.FeedConfig{
			{
				ID:             "gutenberg-popular",
				Title:          "Project Gutenberg — Popular",
				Format:         config.FormatGutenbergOPDS,
				FeedURL:        "https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads",
				AllowedHosts:   []string{"www.gutenberg.org"},
				AllowedHostSet: map[string]struct{}{"www.gutenberg.org": {}},
			},
		},
	}

	srv, err := NewWithDependencies(Dependencies{
		WorkerJS:             []byte(`export const ok = true;`),
		Config:               cfg,
		Cache:                diskCache,
		SearchCache:          cache.NewSearchCache(clock),
		NegativeCache:        cache.NewNegativeCache(clock),
		Upstream:             upstream.NewTestClient(&mockTLSRoundTripper{tlsSrv: tlsSrv}, upstream.Options{}),
		UserLimiter:          limiter.NewUserLimiter(cfg.UserRatePerMin, cfg.UserRateBurst, clock),
		AnonLimiter:          limiter.NewGlobalLimiter(cfg.AnonRatePerMin, cfg.AnonRateBurst, cfg.AnonMaxHour, clock),
		FeedGlobalLimiter:    limiter.NewGlobalLimiter(cfg.FeedGlobalRatePerMin, cfg.FeedGlobalRateBurst, cfg.FeedGlobalMaxHour, clock),
		ContentGlobalLimiter: limiter.NewGlobalLimiter(cfg.ContentGlobalRatePerMin, cfg.ContentGlobalRateBurst, cfg.ContentGlobalMaxHour, clock),
		FeedSem:              feedSem,
		ContentSem:           contentSem,
		Now:                  clock,
	})
	if err != nil {
		t.Fatalf("NewWithDependencies: %v", err)
	}
	return srv
}

func serveIssue21Fixture(t *testing.T, w http.ResponseWriter, r *http.Request, key string) {
	t.Helper()
	w.Header().Set("Content-Type", "application/atom+xml")
	switch key {
	case "/ebooks/search.opds/?query=Carol":
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <entry><id>https://www.gutenberg.org/ebooks/19337.opds</id><title>A Christmas Carol</title><content type="text">Charles Dickens</content></entry>
  <entry><id>https://www.gutenberg.org/ebooks/24022.opds</id><title>A Christmas Carol</title><content type="text">Charles Dickens</content></entry>
  <entry><id>https://www.gutenberg.org/ebooks/19505.opds</id><title>A Christmas Carol</title><content type="text">Charles Dickens</content></entry>
</feed>`))
	case "/ebooks/19337.opds":
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom"><entry>
  <id>https://www.gutenberg.org/ebooks/19337.opds</id>
  <title>A Christmas Carol</title>
  <author><name>Charles Dickens</name></author>
  <language>en</language>
  <content type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml"><p>Downloads: 350</p><p>Category: Fiction</p></div></content>
  <link rel="http://opds-spec.org/acquisition" type="application/epub+zip" href="/ebooks/19337.epub.noimages" length="95000"/>
</entry></feed>`))
	case "/ebooks/24022.opds":
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom"><entry>
  <id>https://www.gutenberg.org/ebooks/24022.opds</id>
  <title>A Christmas Carol</title>
  <author><name>Charles Dickens</name></author>
  <language>en</language>
  <content type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml"><p>Illustrator: Arthur Rackham</p><p>Published: 1915</p><p>Downloads: 900</p><p>Category: Fiction</p></div></content>
  <link rel="http://opds-spec.org/acquisition" type="application/epub+zip" href="/ebooks/24022.epub.noimages" length="111000"/>
</entry></feed>`))
	case "/ebooks/19505.opds":
		mustWriteHTTP(t, w, []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom"><entry>
  <id>https://www.gutenberg.org/ebooks/19505.opds</id>
  <title>A Christmas Carol</title>
  <author><name>Charles Dickens</name></author>
  <content type="xhtml"><div xmlns="http://www.w3.org/1999/xhtml"><p>Category: Sound</p></div></content>
  <link rel="http://opds-spec.org/acquisition" type="audio/mpeg" href="/files/19505/audio.mp3" length="500000"/>
</entry></feed>`))
	default:
		http.NotFound(w, r)
	}
}

func assertHitsEqual(t *testing.T, getHits func(string) int, paths []string, want int, label string) {
	t.Helper()
	for _, p := range paths {
		if got := getHits(p); got != want {
			t.Fatalf("expected %d hits for %s (%s), got %d", want, p, label, got)
		}
	}
}

func TestIssue21GutenbergDuplicateGroupingAndLazyEnrichment(t *testing.T) {
	var getHits func(string) int
	srv := newIssue21TestServer(t, &getHits)
	detailPaths := []string{"/ebooks/19337.opds", "/ebooks/24022.opds", "/ebooks/19505.opds"}

	searchRec := httptest.NewRecorder()
	srv.ServeHTTP(searchRec, httptest.NewRequest(http.MethodGet, "/v1/search?q=Carol", nil))
	if searchRec.Code != http.StatusOK {
		t.Fatalf("search status = %d: %s", searchRec.Code, searchRec.Body.String())
	}
	var searchResp BrowseResponse
	if err := json.Unmarshal(searchRec.Body.Bytes(), &searchResp); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if len(searchResp.Nodes) != 1 {
		t.Fatalf("expected 1 grouped search node, got %d: %+v", len(searchResp.Nodes), searchResp.Nodes)
	}
	groupNode := searchResp.Nodes[0]
	if groupNode.ID != "gutenberg-group/19337,24022,19505" || groupNode.Kind != "group" || !strings.Contains(groupNode.EditionDetail, "3 editions") {
		t.Fatalf("unexpected group node: %+v", groupNode)
	}
	assertHitsEqual(t, getHits, detailPaths, 0, "during search")

	grpRec := httptest.NewRecorder()
	srv.ServeHTTP(grpRec, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(groupNode.ID), nil))
	if grpRec.Code != http.StatusOK {
		t.Fatalf("group browse status = %d: %s", grpRec.Code, grpRec.Body.String())
	}
	var grpResp BrowseResponse
	if err := json.Unmarshal(grpRec.Body.Bytes(), &grpResp); err != nil {
		t.Fatalf("decode group browse: %v", err)
	}
	if len(grpResp.Nodes) != 2 {
		t.Fatalf("expected 2 EPUB editions (Sound filtered out), got %d: %+v", len(grpResp.Nodes), grpResp.Nodes)
	}
	if grpResp.Nodes[0].ID != "gutenberg/24022" || grpResp.Nodes[1].ID != "gutenberg/19337" {
		t.Fatalf("expected sorted [gutenberg/24022, gutenberg/19337], got [%s, %s]", grpResp.Nodes[0].ID, grpResp.Nodes[1].ID)
	}
	if grpResp.Nodes[0].ByteSizeEstimate != 111000 || grpResp.Nodes[1].ByteSizeEstimate != 95000 {
		t.Fatalf("unexpected byte sizes: %d, %d", grpResp.Nodes[0].ByteSizeEstimate, grpResp.Nodes[1].ByteSizeEstimate)
	}
	if !strings.Contains(grpResp.Nodes[0].EditionDetail, "Illus. Arthur Rackham") || grpResp.Nodes[0].EditionDetail == grpResp.Nodes[1].EditionDetail {
		t.Fatalf("unexpected editionDetails: %q vs %q", grpResp.Nodes[0].EditionDetail, grpResp.Nodes[1].EditionDetail)
	}
	assertHitsEqual(t, getHits, detailPaths, 1, "lazy detail enrichment")

	grpRec2 := httptest.NewRecorder()
	srv.ServeHTTP(grpRec2, httptest.NewRequest(http.MethodGet, "/v1/browse?node="+url.QueryEscape(groupNode.ID), nil))
	if grpRec2.Code != http.StatusOK {
		t.Fatalf("repeat group browse status = %d: %s", grpRec2.Code, grpRec2.Body.String())
	}
	assertHitsEqual(t, getHits, detailPaths, 1, "cached repeat browse")
}
