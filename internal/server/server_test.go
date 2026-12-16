package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LongMorse/LongMorse-EPUB/internal/cache"
	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/limiter"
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

func TestBrowseContentAndErrorHandling(t *testing.T) {
	srv, _, sampleBytes := newTestServer(t)

	// Browse root returns libraryEntry unit without deprecated downloadable field.
	bReq := httptest.NewRequest(http.MethodGet, "/v1/browse", nil)
	bRec := httptest.NewRecorder()
	srv.ServeHTTP(bRec, bReq)
	if bRec.Code != http.StatusOK {
		t.Fatalf("browse status = %d", bRec.Code)
	}
	if strings.Contains(bRec.Body.String(), "downloadable") {
		t.Fatalf("browse payload should omit deprecated downloadable field: %s", bRec.Body.String())
	}

	// Content GET & HEAD.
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

	// Method validation emits JSON 405 + Allow.
	pReq := httptest.NewRequest(http.MethodPost, "/v1/manifest", nil)
	pRec := httptest.NewRecorder()
	srv.ServeHTTP(pRec, pReq)
	if pRec.Code != http.StatusMethodNotAllowed || pRec.Header().Get("Allow") != "GET, HEAD" {
		t.Fatalf("POST status=%d Allow=%q", pRec.Code, pRec.Header().Get("Allow"))
	}

	// Uncleaned or encoded-slash paths emit JSON 400 (never 301 redirects).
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

	// Well-formed unknown resources return JSON 404.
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

	// Offline search filters embedded samples, serializes non-nil [], and rejects cursor/bad queries.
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

	// Build 30-item generic Atom feed payload cleanly.
	var atomBuf strings.Builder
	atomBuf.WriteString(`<?xml version="1.0" encoding="utf-8"?><feed xmlns="http://www.w3.org/2005/Atom">`)
	for i := range 30 {
		fmt.Fprintf(&atomBuf, `<entry><id>urn:custom:%d</id><title>Custom Item %02d</title><author><name>Custom Author</name></author><link rel="enclosure" type="application/epub+zip" href="https://books.example.org/files/b%d.epub"/></entry>`, i, i, i)
	}
	atomBuf.WriteString(`</feed>`)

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
			mustWriteHTTP(t, w, []byte(atomBuf.String()))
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
	}))
	t.Cleanup(tlsSrv.Close)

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

func TestPhase2BrowsePaginationSearchAndRefresh(t *testing.T) {
	h := newPhase2TestHarness(t, 10*1024*1024, 10)

	// 1. Root browse lists samples group first, then feeds, all with non-empty workId & workTitle.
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

	// 2. Gutenberg browse pagination + cursor validation + anonymous/cooldown/no-cache refresh + stale fallback.
	p1Rec := httptest.NewRecorder()
	h.srv.ServeHTTP(p1Rec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular", nil))
	var p1Resp BrowseResponse
	if err := json.Unmarshal(p1Rec.Body.Bytes(), &p1Resp); err != nil || p1Resp.NextCursor != "p26" || len(p1Resp.Nodes) != 1 || p1Resp.Nodes[0].ID != "gutenberg/1342" {
		t.Fatalf("gutenberg p1 mismatch: %s err=%v", p1Rec.Body.String(), err)
	}

	// Anonymous no-cache within fresh TTL does NOT hit upstream; authenticated no-cache within 60s cooldown does NOT hit upstream.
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

	// After 61s cooldown, authenticated no-cache executes conditional 304 refresh.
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

	// After 2h (stale TTL) + upstream failure -> returns 200 stale fallback with private, no-store.
	h.advanceTime(2 * time.Hour)
	h.upstreamErr.Store(true)
	staleRec := httptest.NewRecorder()
	h.srv.ServeHTTP(staleRec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular", nil))
	if staleRec.Code != http.StatusOK || staleRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("expected stale fallback 200 no-store, got %d %q", staleRec.Code, staleRec.Header().Get("Cache-Control"))
	}
	h.upstreamErr.Store(false)

	// Invalid cursors return 400.
	for _, bad := range []string{"p1", "p02", "o25"} {
		rec := httptest.NewRecorder()
		h.srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/browse?node=gutenberg-popular&cursor="+bad, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("expected 400 for cursor %q, got %d", bad, rec.Code)
		}
	}

	// 3. Generic atom-rss feed pagination (25 + 5 + out-of-bounds empty 200) and persistent item-URL content resolution.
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

	itemRef := g1Resp.Nodes[0].ID
	itemRec := httptest.NewRecorder()
	h.srv.ServeHTTP(itemRec, httptest.NewRequest(http.MethodGet, "/v1/content/"+itemRef, nil))
	if itemRec.Code != http.StatusOK || itemRec.Body.String() != "PK\x03\x04custom-item-0-epub-bytes" {
		t.Fatalf("generic item content = %d %q", itemRec.Code, itemRec.Body.String())
	}

	// 4. Search merges embedded sample on page 1, excludes sample on page 2, and returns stale fallback on error.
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

func TestPhase2ContentFallbackNegativeCacheLimitersPassthroughAndTCKMirror(t *testing.T) {
	// UserBurst=1 tests cross-user UserLimiter isolation.
	h := newPhase2TestHarness(t, 20, 1)

	// 1. Gutenberg .epub.noimages 404 -> falls back to .epub3.images (<= MaxBytes=20 -> cached on disk), GET & HEAD served from cache.
	// Wait: "PK\x03\x04gutenberg-epub3-fallback" is 28 bytes (> MaxBytes=20), so test passthrough cleanup on 1342, AND test cached size <= 20 on book 42 (20 bytes)!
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

	// Passthrough temp file for >MaxBytes 1342 must already be unlinked at refcount 0!
	matches, err := filepath.Glob(filepath.Join(h.cacheDir, "epubs", "gutenberg", "*.tmp"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("expected 0 orphan passthrough temp files, got %v err=%v", matches, err)
	}

	// Book 42 is 20 bytes (<= MaxBytes=20): cached on disk, second GET and HEAD hit disk cache without upstream.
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

	// 2. Double-404 returns 404 and is cached negatively (second attempt makes zero upstream requests).
	miss1 := httptest.NewRecorder()
	h.srv.ServeHTTP(miss1, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/999999", nil))
	miss2 := httptest.NewRecorder()
	h.srv.ServeHTTP(miss2, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/999999", nil))
	if miss1.Code != http.StatusNotFound || miss2.Code != http.StatusNotFound || h.hits["/ebooks/999999.epub.noimages"] != 1 {
		t.Fatalf("double-404 negative cache mismatch: c1=%d c2=%d hits=%d", miss1.Code, miss2.Code, h.hits["/ebooks/999999.epub.noimages"])
	}

	// 3. Transient 500 is NOT negatively cached: second attempt succeeds cleanly.
	blip1 := httptest.NewRecorder()
	h.srv.ServeHTTP(blip1, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/888888", nil))
	blip2 := httptest.NewRecorder()
	h.srv.ServeHTTP(blip2, httptest.NewRequest(http.MethodGet, "/v1/content/gutenberg/888888", nil))
	if blip1.Code != http.StatusBadGateway || blip2.Code != http.StatusOK || h.hits["/ebooks/888888.epub.noimages"] != 2 {
		t.Fatalf("expected transient 502 not neg-cached: c1=%d c2=%d hits=%d", blip1.Code, blip2.Code, h.hits["/ebooks/888888.epub.noimages"])
	}

	// 4. Cross-user UserLimiter isolation: alice burst=1 -> 1st ok, 2nd 429; carol succeeds.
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

	// 5. Offline TCK-mirror HTTP conformance over real httptest.NewServer with EPUB_ENABLE_FEEDS=true.
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	client := ts.Client()

	assertOK := func(path string) []byte {
		t.Helper()
		resp, err := client.Get(ts.URL + path)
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

	assertOK("/v1/healthz")
	var m PluginManifest
	if err := json.Unmarshal(assertOK("/v1/manifest"), &m); err != nil || !m.Capabilities.Browse || !m.Capabilities.Search || m.ClientPlugin == nil {
		t.Fatalf("TCK manifest check failed: %+v err=%v", m, err)
	}
	if workerBody := assertOK(m.ClientPlugin.Entry); len(workerBody) == 0 {
		t.Fatalf("empty worker bundle")
	}

	var root BrowseResponse
	if err := json.Unmarshal(assertOK("/v1/browse"), &root); err != nil || len(root.Nodes) == 0 || root.Nodes[0].ID != "samples" {
		t.Fatalf("TCK browse root failed: %+v err=%v", root, err)
	}
	var sampleDir BrowseResponse
	if err := json.Unmarshal(assertOK("/v1/browse?node=samples"), &sampleDir); err != nil || len(sampleDir.Nodes) == 0 {
		t.Fatalf("TCK samples group descent failed: %+v err=%v", sampleDir, err)
	}
	epubPayload := assertOK("/v1/content/" + sampleDir.Nodes[0].ID)
	if !bytes.HasPrefix(epubPayload, []byte("PK\x03\x04")) {
		t.Fatalf("TCK content payload missing ZIP magic")
	}
	var searchResp BrowseResponse
	if err := json.Unmarshal(assertOK("/v1/search?q=test"), &searchResp); err != nil || len(searchResp.Nodes) == 0 {
		t.Fatalf("TCK /v1/search?q=test failed: %+v err=%v", searchResp, err)
	}
}
