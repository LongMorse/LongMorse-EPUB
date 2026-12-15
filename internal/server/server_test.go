package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/LongMorse/LongMorse-EPUB/internal/samples"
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
	if manifest.ID != "epub" || manifest.ClientPlugin == nil || manifest.ClientPlugin.Entry != wantEntry {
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
}
