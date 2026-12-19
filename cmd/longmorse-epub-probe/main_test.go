package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/LongMorse/LongMorse-EPUB/internal/config"
)

type rewriteProbeRT struct {
	srv *httptest.Server
}

func (r *rewriteProbeRT) RoundTrip(req *http.Request) (*http.Response, error) {
	cloned := req.Clone(req.Context())
	target, err := url.Parse(r.srv.URL)
	if err != nil {
		return nil, err
	}
	cloned.URL.Host = target.Host
	resp, err := r.srv.Client().Transport.RoundTrip(cloned)
	if err != nil {
		return nil, err
	}
	resp.Request = req
	return resp, nil
}

func mustWriteTestHTTP(t *testing.T, w http.ResponseWriter, body string) {
	t.Helper()
	if _, err := w.Write([]byte(body)); err != nil {
		t.Errorf("write mock probe body: %v", err)
	}
}

func TestProbeCLIFormatsRedirectsNotesAndExitCodes(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect-start":
			http.Redirect(w, r, "https://cdn.example/opds2-root.json", http.StatusFound)
		case "/opds2-root.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteTestHTTP(t, w, `{
				"metadata":{"title":"OPDS2 Root"},
				"links":[{"rel":"search","href":"/search{?query,author}","type":"application/opds+json","templated":true}],
				"navigation":[{"title":"All","href":"/all.json","type":"application/opds+json"}],
				"groups":[{"metadata":{"title":"Featured"},"publications":[{"metadata":{"title":"G Book"},"links":[{"rel":"http://opds-spec.org/acquisition/open-access","href":"https://dl.example/b1.epub","type":"application/epub+zip"}]}]}]
			}`)
		case "/opds2-navonly.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteTestHTTP(t, w, `{
				"metadata":{"title":"Nav Root"},
				"navigation":[{"title":"Browse","href":"/browse.json","type":"application/opds+json"}]
			}`)
		case "/opds2-same-title.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteTestHTTP(t, w, `{
				"metadata":{"title":"OPDS2 Root"},
				"navigation":[{"title":"Browse","href":"/browse.json","type":"application/opds+json"}]
			}`)
		case "/ebooks/search.opds/":
			w.Header().Set("Content-Type", "application/atom+xml")
			mustWriteTestHTTP(t, w, `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><entry><id>https://www.gutenberg.org/ebooks/1342.opds</id><title>Pride</title></entry></feed>`)
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			mustWriteTestHTTP(t, w, `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><entry><id>u1</id><title>A1</title><link rel="enclosure" type="application/epub+zip" href="https://files.example/1.epub"/></entry></feed>`)
		case "/bad.html":
			w.Header().Set("Content-Type", "text/html")
			mustWriteTestHTTP(t, w, `<html>not a feed</html>`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	run := func(args ...string) (int, string, string) {
		var outBuf, errBuf bytes.Buffer
		r := cliRunner{stdout: &outBuf, stderr: &errBuf, rt: &rewriteProbeRT{srv: srv}}
		code := r.execute(context.Background(), args)
		return code, outBuf.String(), errBuf.String()
	}

	// Usage errors -> exit 2.
	for _, badArgs := range [][]string{
		{"probe"},
		{"probe", "--json", "--report-json", "https://edge.example/redirect-start"},
		{"add-feed"},
		{"add-feed", "https://edge.example/redirect-start"},
		{"add-feed", "--id", "", "https://edge.example/redirect-start", "f.json"},
		{"unknown-cmd"},
	} {
		if code, _, _ := run(badArgs...); code != 2 {
			t.Fatalf("expected exit 2 for %v, got %d", badArgs, code)
		}
	}

	// probe --report-json emits diagnostic ProbeReport JSON.
	code, outStr, _ := run("probe", "--report-json", "https://edge.example/redirect-start")
	if code != 0 {
		t.Fatalf("probe --report-json exit=%d out=%s", code, outStr)
	}
	var rep ProbeReport
	if err := json.Unmarshal([]byte(outStr), &rep); err != nil {
		t.Fatalf("unmarshal report JSON: %v", err)
	}
	if rep.Format != "opds2" || rep.FinalURL != "https://cdn.example/opds2-root.json" || rep.EPUBCount != 1 || rep.SearchURL != "https://cdn.example/search" {
		t.Fatalf("unexpected OPDS2 probe report: %+v", rep)
	}
	wantHosts := []string{"edge.example", "cdn.example", "dl.example"}
	if strings.Join(rep.AllowedHosts, ",") != strings.Join(wantHosts, ",") {
		t.Fatalf("allowedHosts = %v, want %v", rep.AllowedHosts, wantHosts)
	}

	// probe --json emits directly valid feeds.json that passes validate-feeds --live verbatim.
	feedsCode, feedsOut, _ := run("probe", "--json", "https://edge.example/redirect-start")
	if feedsCode != 0 {
		t.Fatalf("probe --json exit=%d out=%s", feedsCode, feedsOut)
	}
	if strings.Contains(feedsOut, `"finalUrl"`) {
		t.Fatalf("probe --json must not contain unknown field finalUrl: %s", feedsOut)
	}
	directPath := filepath.Join(t.TempDir(), "direct-feeds.json")
	if err := os.WriteFile(directPath, []byte(feedsOut), 0o600); err != nil {
		t.Fatalf("write direct-feeds.json: %v", err)
	}
	if vCode, vOut, vErr := run("validate-feeds", "--live", directPath); vCode != 0 {
		t.Fatalf("probe --json output failed validate-feeds --live: code=%d out=%s err=%s", vCode, vOut, vErr)
	}

	// Text output prints copy-pasteable Suggested feeds.json entry using feedUrl.
	textCode, textOut, _ := run("probe", "https://edge.example/redirect-start")
	if textCode != 0 || !strings.Contains(textOut, "Suggested feeds.json entry:") || !strings.Contains(textOut, `"feedUrl"`) {
		t.Fatalf("expected Suggested feeds.json entry with feedUrl in text output: code=%d out=%s", textCode, textOut)
	}

	// Navigation-only OPDS2 root emits operator note on stderr for --json while keeping stdout valid feeds.json.
	code, outStr, errStr := run("probe", "--json", "https://cdn.example/opds2-navonly.json")
	if code != 0 || !strings.Contains(errStr, "0 EPUB acquisition links") || !strings.Contains(outStr, `"feeds"`) {
		t.Fatalf("navonly --json mismatch: code=%d out=%s err=%s", code, outStr, errStr)
	}
	code, outStr, _ = run("probe", "--report-json", "https://cdn.example/opds2-navonly.json")
	var navRep ProbeReport
	if code != 0 || json.Unmarshal([]byte(outStr), &navRep) != nil || navRep.EPUBCount != 0 || len(navRep.Notes) == 0 {
		t.Fatalf("expected note in --report-json for navonly root: %s", outStr)
	}

	// Gutenberg OPDS & Atom/RSS detection via --json.
	code, outStr, _ = run("probe", "--json", "https://www.gutenberg.org/ebooks/search.opds/")
	if code != 0 || !strings.Contains(outStr, `"gutenberg-opds"`) {
		t.Fatalf("expected gutenberg-opds detection, got code=%d out=%s", code, outStr)
	}
	code, outStr, _ = run("probe", "--json", "https://files.example/feed.xml")
	if code != 0 || !strings.Contains(outStr, `"atom-rss"`) {
		t.Fatalf("expected atom-rss detection, got code=%d out=%s", code, outStr)
	}

	// Unsupported HTML returns exit 1; --json leaves stdout empty and writes error to stderr, --report-json writes error field.
	code, outStr, errStr = run("probe", "--json", "https://files.example/bad.html")
	if code != 1 || outStr != "" || errStr == "" {
		t.Fatalf("expected exit 1 empty stdout + stderr for --json bad.html, got code=%d out=%q err=%q", code, outStr, errStr)
	}
	code, outStr, _ = run("probe", "--report-json", "https://files.example/bad.html")
	if code != 1 || !strings.Contains(outStr, `"error"`) {
		t.Fatalf("expected exit 1 with error field on --report-json bad.html, got code=%d out=%s", code, outStr)
	}

	// validate-feeds offline + --live.
	validPath := filepath.Join(t.TempDir(), "feeds.json")
	validJSON := `{"feeds":[{"id":"cat","title":"Cat","format":"opds2","feedUrl":"https://edge.example/redirect-start","allowedHosts":["edge.example","cdn.example","dl.example"]}]}`
	if err := os.WriteFile(validPath, []byte(validJSON), 0o600); err != nil {
		t.Fatalf("write feeds.json: %v", err)
	}
	if code, _, _ := run("validate-feeds", validPath); code != 0 {
		t.Fatalf("offline validate-feeds failed: code=%d", code)
	}
	if code, outStr, _ := run("validate-feeds", "--json", "--live", validPath); code != 0 || !strings.Contains(outStr, `"valid": true`) {
		t.Fatalf("live validate-feeds failed: code=%d out=%s", code, outStr)
	}

	// Missing allowedHost during --live check fails with exit 1.
	badLivePath := filepath.Join(t.TempDir(), "bad-live.json")
	badLiveJSON := `{"feeds":[{"id":"cat","title":"Cat","format":"opds2","feedUrl":"https://edge.example/redirect-start","allowedHosts":["edge.example"]}]}`
	if err := os.WriteFile(badLivePath, []byte(badLiveJSON), 0o600); err != nil {
		t.Fatalf("write bad-live.json: %v", err)
	}
	if code, _, _ := run("validate-feeds", "--json", "--live", badLivePath); code != 1 {
		t.Fatalf("expected live validate-feeds failure when redirect host missing, got code=%d", code)
	}
}

func TestAddFeedCommandWorkflowsAndGuards(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect-start":
			http.Redirect(w, r, "https://cdn.example/opds2-root.json", http.StatusFound)
		case "/opds2-root.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteTestHTTP(t, w, `{"metadata":{"title":"Catalog Main"},"navigation":[{"title":"All","href":"/all.json","type":"application/opds+json"}]}`)
		case "/opds2-mirror.json":
			w.Header().Set("Content-Type", "application/opds+json")
			mustWriteTestHTTP(t, w, `{"metadata":{"title":"Catalog Main"},"navigation":[{"title":"All","href":"/all.json","type":"application/opds+json"}]}`)
		case "/feed.xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			mustWriteTestHTTP(t, w, `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Atom Books</title><entry><id>u1</id><title>A1</title><link rel="enclosure" type="application/epub+zip" href="https://files.example/1.epub"/></entry></feed>`)
		case "/feed2.xml":
			w.Header().Set("Content-Type", "application/atom+xml")
			mustWriteTestHTTP(t, w, `<?xml version="1.0"?><feed xmlns="http://www.w3.org/2005/Atom"><title>Atom Two</title><entry><id>u2</id><title>A2</title><link rel="enclosure" type="application/epub+zip" href="https://files.example/2.epub"/></entry></feed>`)
		case "/bad":
			http.Error(w, "nope", http.StatusNotFound)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	run := func(args ...string) (int, string, string) {
		var outBuf, errBuf bytes.Buffer
		r := cliRunner{stdout: &outBuf, stderr: &errBuf, rt: &rewriteProbeRT{srv: srv}}
		code := r.execute(context.Background(), args)
		return code, outBuf.String(), errBuf.String()
	}

	target := filepath.Join(t.TempDir(), "feeds.json")

	// 1. Creating a brand-new feeds.json file succeeds and produces valid 0644 config passing validate-feeds --live.
	code, outStr, errStr := run("add-feed", "https://edge.example/redirect-start", target)
	if code != 0 || !strings.Contains(outStr, `Added feed "catalog-main"`) || !strings.Contains(outStr, "Note:") {
		t.Fatalf("add-feed create failed: code=%d out=%s err=%s", code, outStr, errStr)
	}
	info, err := os.Stat(target)
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("expected 0644 permissions on created feeds.json: err=%v info=%v", err, info)
	}

	// 2. Duplicate final feedUrl is rejected cleanly without altering existing feeds.
	if code, _, errStr := run("add-feed", "https://edge.example/redirect-start", target); code != 1 || !strings.Contains(errStr, "already configured") {
		t.Fatalf("expected duplicate feedUrl rejection, got code=%d err=%s", code, errStr)
	}

	// 3. Auto-derived ID collision with different URL disambiguates cleanly with -2.
	if code, outStr, errStr := run("add-feed", "https://cdn.example/opds2-mirror.json", target); code != 0 || !strings.Contains(outStr, `"catalog-main-2"`) {
		t.Fatalf("expected -2 ID disambiguation, got code=%d out=%s err=%s", code, outStr, errStr)
	}

	// 4. Explicit --id and --title overrides work, and duplicate explicit --id fails cleanly.
	if code, outStr, errStr := run("add-feed", "--id", "atom_books", "--title=Custom Atom", "https://files.example/feed.xml", target); code != 0 || !strings.Contains(outStr, `"atom_books"`) {
		t.Fatalf("expected --id/--title override add-feed, got code=%d out=%s err=%s", code, outStr, errStr)
	}
	if code, _, errStr := run("add-feed", "--id=catalog-main", "https://files.example/feed2.xml", target); code != 1 || !strings.Contains(errStr, "already exists") {
		t.Fatalf("expected duplicate explicit --id rejection, got code=%d err=%s", code, errStr)
	}

	// 5. Probe failure leaves existing feeds.json intact, and full file passes validate-feeds --live.
	beforeFail, err := os.ReadFile(target)
	if err != nil {
		t.Fatalf("read feeds.json: %v", err)
	}
	if code, _, _ := run("add-feed", "https://cdn.example/bad", target); code != 1 {
		t.Fatalf("expected exit 1 on failed probe in add-feed, got %d", code)
	}
	afterFail, err := os.ReadFile(target)
	if err != nil || !bytes.Equal(beforeFail, afterFail) {
		t.Fatalf("failed add-feed mutated existing file")
	}

	parsed, err := config.LoadFeedsFile(target)
	if err != nil || len(parsed) != 3 || parsed[2].Title != "Custom Atom" {
		t.Fatalf("unexpected final feeds.json: len=%d err=%v feeds=%+v", len(parsed), err, parsed)
	}
	if vCode, vOut, vErr := run("validate-feeds", "--live", target); vCode != 0 {
		t.Fatalf("final validate-feeds --live failed: code=%d out=%s err=%s", vCode, vOut, vErr)
	}
}
