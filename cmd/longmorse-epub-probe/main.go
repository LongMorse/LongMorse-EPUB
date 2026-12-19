// Command longmorse-epub-probe inspects public OPDS/Atom/RSS feeds and validates
// static EPUB_FEEDS_FILE configurations without relaxing server SSRF rules.
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/opds2"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

const (
	probeTimeout      = 15 * time.Second
	probeMaxRedirects = 3
	probeUserAgent    = "LongMorse-EPUB-Probe/0.1.0 (+https://github.com/LongMorse/LongMorse-EPUB)"
)

var (
	errCLIUsage       = errors.New("usage error")
	gutenbergBookIDRe = regexp.MustCompile(`^https?://(?:www\.)?gutenberg\.org/ebooks/([1-9][0-9]{0,7})\.opds$`)
)

// ProbeReport holds diagnostic inspection results emitted by `probe --report-json`.
type ProbeReport struct {
	Format        string             `json:"format,omitempty"`
	FinalURL      string             `json:"finalUrl,omitempty"`
	AllowedHosts  []string           `json:"allowedHosts"`
	SearchURL     string             `json:"searchUrl,omitempty"`
	EPUBCount     int                `json:"epubCount"`
	Notes         []string           `json:"notes,omitempty"`
	SuggestedFeed *config.FeedConfig `json:"-"`
	Error         string             `json:"error,omitempty"`
}

type feedsFileDoc struct {
	Feeds []config.FeedConfig `json:"feeds"`
}

type probeOutputMode int

const (
	probeText probeOutputMode = iota
	probeFeedsJSON
	probeReportJSON
)

type validateEntryReport struct {
	ID           string   `json:"id"`
	Format       string   `json:"format"`
	FeedURL      string   `json:"feedUrl"`
	FinalURL     string   `json:"finalUrl,omitempty"`
	AllowedHosts []string `json:"allowedHosts"`
	EPUBCount    int      `json:"epubCount,omitempty"`
	Notes        []string `json:"notes,omitempty"`
	Error        string   `json:"error,omitempty"`
}

type validateReport struct {
	Valid   bool                  `json:"valid"`
	FeedCnt int                   `json:"feedCount"`
	Feeds   []validateEntryReport `json:"feeds,omitempty"`
	Error   string                `json:"error,omitempty"`
}

type cliRunner struct {
	stdout io.Writer
	stderr io.Writer
	rt     http.RoundTripper
}

func main() {
	runner := cliRunner{stdout: os.Stdout, stderr: os.Stderr}
	code := runner.execute(context.Background(), os.Args[1:])
	os.Exit(code)
}

func (c cliRunner) execute(ctx context.Context, args []string) int {
	if len(args) == 0 {
		_ = c.printUsage() //nolint:errcheck // writing CLI usage to stderr
		return 2
	}
	var err error
	switch args[0] {
	case "probe":
		err = c.runProbeCmd(ctx, args[1:])
	case "add-feed":
		err = c.runAddFeedCmd(ctx, args[1:])
	case "validate-feeds":
		err = c.runValidateCmd(ctx, args[1:])
	case "-h", "--help", "help":
		_ = c.printUsage() //nolint:errcheck // writing CLI usage to stdout
		return 0
	default:
		_ = c.printUsage() //nolint:errcheck // writing CLI usage to stderr
		return 2
	}
	if err == nil {
		return 0
	}
	if errors.Is(err, errCLIUsage) {
		return 2
	}
	return 1
}

func (c cliRunner) printUsage() error {
	_, err := fmt.Fprintln(c.stderr, "Usage: longmorse-epub-probe <probe [--json | --report-json] <url> | add-feed [--id <id>] [--title <title>] <url> <path> | validate-feeds [--json] [--live] <path>>")
	return err
}

func (c cliRunner) runProbeCmd(ctx context.Context, args []string) error {
	mode, target, ok := parseProbeArgs(args)
	if !ok {
		_ = c.printUsage() //nolint:errcheck // writing CLI usage
		return errCLIUsage
	}
	report, err := c.probeURL(ctx, target)
	if err != nil {
		report.Error = err.Error()
	}
	return c.emitProbeOutput(mode, report, err)
}

func (c cliRunner) emitProbeOutput(mode probeOutputMode, report ProbeReport, probeErr error) error {
	switch mode {
	case probeFeedsJSON:
		if probeErr != nil || report.SuggestedFeed == nil {
			_, _ = fmt.Fprintf(c.stderr, "probe error: %v\n", probeErr) //nolint:errcheck // writing CLI error
			return probeErr
		}
		for _, n := range report.Notes {
			_, _ = fmt.Fprintf(c.stderr, "Note: %s\n", n) //nolint:errcheck // writing CLI note
		}
		return writeIndentedJSON(c.stdout, feedsFileDoc{Feeds: []config.FeedConfig{*report.SuggestedFeed}})
	case probeReportJSON:
		if encErr := writeIndentedJSON(c.stdout, report); encErr != nil {
			return encErr
		}
		return probeErr
	default:
		if writeErr := printProbeText(c.stdout, report); writeErr != nil {
			return writeErr
		}
		return probeErr
	}
}

func parseProbeArgs(args []string) (probeOutputMode, string, bool) {
	mode := probeText
	hasModeFlag := false
	var target string
	for _, a := range args {
		switch a {
		case "--json":
			if hasModeFlag && mode != probeFeedsJSON {
				return probeText, "", false
			}
			mode = probeFeedsJSON
			hasModeFlag = true
		case "--report-json":
			if hasModeFlag && mode != probeReportJSON {
				return probeText, "", false
			}
			mode = probeReportJSON
			hasModeFlag = true
		default:
			if strings.HasPrefix(a, "-") || target != "" {
				return probeText, "", false
			}
			target = a
		}
	}
	return mode, target, target != ""
}

type addFeedArgs struct {
	id    string
	title string
	url   string
	path  string
}

func (c cliRunner) runAddFeedCmd(ctx context.Context, args []string) error {
	opts, ok := parseAddFeedArgs(args)
	if !ok {
		_ = c.printUsage() //nolint:errcheck // writing CLI usage
		return errCLIUsage
	}
	report, err := c.probeURL(ctx, opts.url)
	if err != nil || report.SuggestedFeed == nil {
		_, _ = fmt.Fprintf(c.stderr, "add-feed probe error: %v\n", err) //nolint:errcheck // writing CLI error
		if err != nil {
			return err
		}
		return errors.New("probe did not produce a valid feed configuration")
	}

	existing, err := loadExistingFeedsForAdd(opts.path)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "add-feed error: %v\n", err) //nolint:errcheck // writing CLI error
		return err
	}
	updated, added, err := mergeAddedFeedEntry(existing, *report.SuggestedFeed, opts.id, opts.title)
	if err != nil {
		_, _ = fmt.Fprintf(c.stderr, "add-feed error: %v\n", err) //nolint:errcheck // writing CLI error
		return err
	}
	if err := writeValidatedFeedsFileAtomic(opts.path, updated); err != nil {
		_, _ = fmt.Fprintf(c.stderr, "add-feed error: %v\n", err) //nolint:errcheck // writing CLI error
		return err
	}
	if _, err := fmt.Fprintf(c.stdout, "Added feed %q (%s) to %s (%d feed(s) total)\n", added.ID, added.Format, opts.path, len(updated)); err != nil {
		return err
	}
	for _, n := range report.Notes {
		if _, err := fmt.Fprintf(c.stdout, "Note: %s\n", n); err != nil {
			return err
		}
	}
	return nil
}

func parseAddFeedArgs(args []string) (addFeedArgs, bool) {
	var opts addFeedArgs
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if v, ok := consumeFlagValue(args, &i, "--id"); ok {
			if v == "" {
				return addFeedArgs{}, false
			}
			opts.id = v
			continue
		}
		if v, ok := consumeFlagValue(args, &i, "--title"); ok {
			if v == "" {
				return addFeedArgs{}, false
			}
			opts.title = v
			continue
		}
		if strings.HasPrefix(a, "-") {
			return addFeedArgs{}, false
		}
		pos = append(pos, a)
	}
	if len(pos) != 2 {
		return addFeedArgs{}, false
	}
	opts.url, opts.path = pos[0], pos[1]
	return opts, opts.url != "" && opts.path != ""
}

func consumeFlagValue(args []string, idx *int, flagName string) (string, bool) {
	a := args[*idx]
	if val, ok := strings.CutPrefix(a, flagName+"="); ok {
		return val, true
	}
	if a == flagName {
		if *idx+1 >= len(args) {
			return "", true
		}
		*idx++
		return args[*idx], true
	}
	return "", false
}

func loadExistingFeedsForAdd(path string) ([]config.FeedConfig, error) {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return config.LoadFeedsFile(path)
}

func mergeAddedFeedEntry(existing []config.FeedConfig, cand config.FeedConfig, idOverride, titleOverride string) ([]config.FeedConfig, config.FeedConfig, error) {
	if titleOverride != "" {
		cand.Title = titleOverride
	}
	for _, f := range existing {
		if f.FeedURL == cand.FeedURL {
			return nil, config.FeedConfig{}, fmt.Errorf("feedUrl %q is already configured under id %q", cand.FeedURL, f.ID)
		}
	}
	usedIDs := make(map[string]struct{}, len(existing))
	for _, f := range existing {
		usedIDs[f.ID] = struct{}{}
	}
	if idOverride != "" {
		if _, dup := usedIDs[idOverride]; dup {
			return nil, config.FeedConfig{}, fmt.Errorf("feed id %q already exists", idOverride)
		}
		cand.ID = idOverride
	} else {
		cand.ID = resolveUniqueFeedID(cand.ID, usedIDs)
	}
	out := make([]config.FeedConfig, 0, len(existing)+1)
	out = append(out, existing...)
	out = append(out, cand)
	return out, cand, nil
}

func resolveUniqueFeedID(baseID string, used map[string]struct{}) string {
	if _, dup := used[baseID]; !dup {
		return baseID
	}
	for n := 2; ; n++ {
		suffix := fmt.Sprintf("-%d", n)
		prefix := baseID
		if len(prefix)+len(suffix) > 63 {
			prefix = strings.TrimRight(prefix[:63-len(suffix)], "-")
		}
		cand := prefix + suffix
		if _, dup := used[cand]; !dup {
			return cand
		}
	}
}

func writeValidatedFeedsFileAtomic(path string, feedsList []config.FeedConfig) error {
	payload, err := json.MarshalIndent(feedsFileDoc{Feeds: feedsList}, "", "  ")
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	tmpFile, err := os.CreateTemp(filepath.Dir(path), ".feeds-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath) //nolint:errcheck // best-effort temp file cleanup
		}
	}()

	if err := finalizeFeedsTempFile(tmpFile, payload); err != nil {
		return err
	}
	if _, err := config.LoadFeedsFile(tmpPath); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func finalizeFeedsTempFile(f *os.File, payload []byte) error {
	if _, err := f.Write(payload); err != nil {
		_ = f.Close() //nolint:errcheck // cleanup close on write error
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close() //nolint:errcheck // cleanup close on chmod error
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close() //nolint:errcheck // cleanup close on sync error
		return err
	}
	return f.Close()
}

func (c cliRunner) runValidateCmd(ctx context.Context, args []string) error {
	jsonOut, live, filePath, ok := parseValidateArgs(args)
	if !ok {
		_ = c.printUsage() //nolint:errcheck // writing CLI usage
		return errCLIUsage
	}
	feedsCfg, err := config.LoadFeedsFile(filePath)
	if err != nil {
		return c.emitValidateFailure(jsonOut, err)
	}
	rep := validateReport{
		Valid:   true,
		FeedCnt: len(feedsCfg),
		Feeds:   make([]validateEntryReport, 0, len(feedsCfg)),
	}
	for _, f := range feedsCfg {
		entry := validateEntryReport{
			ID:           f.ID,
			Format:       string(f.Format),
			FeedURL:      f.FeedURL,
			AllowedHosts: slices.Clone(f.AllowedHosts),
		}
		if live {
			c.runLiveFeedValidation(ctx, f, &entry, &rep)
		}
		rep.Feeds = append(rep.Feeds, entry)
	}
	return c.emitValidateResult(jsonOut, rep)
}

func (c cliRunner) runLiveFeedValidation(ctx context.Context, f config.FeedConfig, entry *validateEntryReport, rep *validateReport) {
	pr, err := c.probeURL(ctx, f.FeedURL)
	if err != nil {
		entry.Error = err.Error()
		rep.Valid = false
		return
	}
	entry.FinalURL = pr.FinalURL
	entry.EPUBCount = pr.EPUBCount
	entry.Notes = pr.Notes
	if pr.Format != string(f.Format) {
		entry.Error = fmt.Sprintf("format mismatch: configured %q, detected %q", f.Format, pr.Format)
		rep.Valid = false
		return
	}
	for _, h := range pr.AllowedHosts {
		if _, ok := f.AllowedHostSet[h]; !ok {
			entry.Error = fmt.Sprintf("host %q discovered during live probe is missing from allowedHosts", h)
			rep.Valid = false
			return
		}
	}
}

func parseValidateArgs(args []string) (bool, bool, string, bool) {
	jsonOut := false
	live := false
	var filePath string
	for _, a := range args {
		switch a {
		case "--json":
			jsonOut = true
		case "--live":
			live = true
		default:
			if strings.HasPrefix(a, "-") || filePath != "" {
				return false, false, "", false
			}
			filePath = a
		}
	}
	return jsonOut, live, filePath, filePath != ""
}

func (c cliRunner) emitValidateFailure(jsonOut bool, err error) error {
	rep := validateReport{Valid: false, Error: err.Error()}
	if jsonOut {
		_ = writeIndentedJSON(c.stdout, rep) //nolint:errcheck // best-effort error output
		return err
	}
	_, _ = fmt.Fprintf(c.stderr, "validate-feeds error: %v\n", err) //nolint:errcheck // writing CLI error
	return err
}

func (c cliRunner) emitValidateResult(jsonOut bool, rep validateReport) error {
	if jsonOut {
		if err := writeIndentedJSON(c.stdout, rep); err != nil {
			return err
		}
		if !rep.Valid {
			return errors.New("feed validation failed")
		}
		return nil
	}
	if err := c.printValidateText(rep); err != nil {
		return err
	}
	if !rep.Valid {
		return errors.New("feed validation failed")
	}
	return nil
}

func (c cliRunner) printValidateText(rep validateReport) error {
	if rep.Valid {
		_, err := fmt.Fprintf(c.stdout, "OK: %d feed(s) valid\n", rep.FeedCnt)
		return err
	}
	for _, f := range rep.Feeds {
		if f.Error != "" {
			_, _ = fmt.Fprintf(c.stderr, "FAIL %s: %s\n", f.ID, f.Error) //nolint:errcheck // writing CLI error
		}
	}
	return nil
}

func (c cliRunner) probeURL(ctx context.Context, rawURL string) (ProbeReport, error) {
	report := ProbeReport{AllowedHosts: []string{}}
	u, err := validateProbeStartURL(rawURL)
	if err != nil {
		return report, err
	}

	var hops []string
	hc := newProbeHTTPClient(c.rt, &hops)
	ctxTimeout, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctxTimeout, http.MethodGet, u.String(), nil)
	if err != nil {
		return report, err
	}
	req.Header.Set("User-Agent", probeUserAgent)
	req.Header.Set("Accept", "application/opds+json, application/json;q=0.9, application/atom+xml, application/rss+xml, application/xml;q=0.8")

	resp, err := hc.Do(req)
	if err != nil {
		return report, err
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort response close

	finalURL := u.String()
	if resp.Request != nil && resp.Request.URL != nil {
		finalURL = resp.Request.URL.String()
	}
	report.FinalURL = finalURL

	if resp.StatusCode != http.StatusOK {
		return report, fmt.Errorf("upstream returned HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > upstream.MaxFeedBytes {
		return report, upstream.ErrFeedTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, upstream.MaxFeedBytes+1))
	if err != nil {
		return report, err
	}
	if int64(len(body)) > upstream.MaxFeedBytes {
		return report, upstream.ErrFeedTooLarge
	}

	return inspectFeedPayload(&report, u, finalURL, resp.Header.Get("Content-Type"), body, hops)
}

func validateProbeStartURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return nil, errors.New("probe URL must be an https URL without credentials")
	}
	if port := u.Port(); port != "" && port != "443" {
		return nil, errors.New("probe URL must use default HTTPS port 443")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" || strings.HasSuffix(host, ".") {
		return nil, errors.New("probe URL has invalid hostname")
	}
	if ip, ipErr := netip.ParseAddr(host); ipErr == nil && upstream.IsBlockedIP(ip) {
		return nil, upstream.ErrBlockedAddress
	}
	return u, nil
}

func newProbeHTTPClient(customRT http.RoundTripper, hops *[]string) *http.Client {
	rt := customRT
	if rt == nil {
		dialer := &net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
			Control:   probeDialControl,
		}
		rt = &http.Transport{
			DialContext:     dialer.DialContext,
			Proxy:           nil,
			DialTLSContext:  nil,
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		}
	}
	return &http.Client{
		Transport: rt,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > probeMaxRedirects {
				return upstream.ErrRedirectBlocked
			}
			if _, err := validateProbeStartURL(req.URL.String()); err != nil {
				return upstream.ErrRedirectBlocked
			}
			*hops = append(*hops, strings.ToLower(req.URL.Hostname()))
			req.Header.Set("User-Agent", probeUserAgent)
			return nil
		},
	}
}

func probeDialControl(_ string, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil || upstream.IsBlockedIP(ap.Addr()) {
		return upstream.ErrBlockedAddress
	}
	return nil
}

func inspectFeedPayload(
	report *ProbeReport,
	initialURL *url.URL,
	finalURL string,
	contentType string,
	body []byte,
	hops []string,
) (ProbeReport, error) {
	finalU, err := url.Parse(finalURL)
	if err != nil {
		return *report, err
	}
	hostSet := newOrderedSet(strings.ToLower(initialURL.Hostname()), hops, strings.ToLower(finalU.Hostname()))

	if feed, ok := tryDetectOPDS2(body, contentType); ok {
		inspectOPDS2(report, feed, finalU, hostSet)
		report.AllowedHosts = hostSet.list
		report.SuggestedFeed = buildSuggestedFeed(report, feed.Metadata.Title.String(), finalU)
		return *report, nil
	}
	if rootLocal, ok := sniffXMLRoot(body); ok {
		title := inspectXMLFeed(report, rootLocal, finalU, body, hostSet)
		if report.Format != "" {
			report.AllowedHosts = hostSet.list
			report.SuggestedFeed = buildSuggestedFeed(report, title, finalU)
			return *report, nil
		}
	}
	report.AllowedHosts = hostSet.list
	return *report, errors.New("unsupported feed format (expected OPDS 2.0 JSON, Gutenberg OPDS XML, or Atom/RSS XML)")
}

func tryDetectOPDS2(body []byte, contentType string) (opds2.Feed, bool) {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return opds2.Feed{}, false
	}
	feed, err := opds2.ParseFeed(trimmed)
	if err != nil {
		return opds2.Feed{}, false
	}
	hasOPDSKeys := feed.Metadata.Title.String() != "" ||
		len(feed.Links) > 0 ||
		len(feed.Navigation) > 0 ||
		len(feed.Groups) > 0 ||
		len(feed.Publications) > 0 ||
		len(feed.Facets) > 0
	if !hasOPDSKeys {
		return opds2.Feed{}, false
	}
	if contentType != "" && !opds2.IsJSONOrOPDSMediaType(contentType) {
		return opds2.Feed{}, false
	}
	return feed, true
}

func inspectOPDS2(report *ProbeReport, feed opds2.Feed, finalU *url.URL, hostSet *orderedSet) {
	report.Format = string(config.FormatOPDS2)
	if sl, ok := opds2.FindSearchLink(feed); ok {
		if tmpl, tErr := opds2.ParseSearchTemplate(sl.Href, finalU.String()); tErr == nil {
			report.SearchURL = resolveAndRecordHost(finalU, tmpl.BaseURL, hostSet)
		}
	}
	for _, ln := range feed.Navigation {
		resolveAndRecordHost(finalU, ln.Href, hostSet)
	}
	for _, grp := range feed.Groups {
		for _, ln := range grp.Links {
			resolveAndRecordHost(finalU, ln.Href, hostSet)
		}
		for _, ln := range grp.Navigation {
			resolveAndRecordHost(finalU, ln.Href, hostSet)
		}
		report.EPUBCount += countOPDS2EPUBs(grp.Publications, finalU, hostSet)
	}
	report.EPUBCount += countOPDS2EPUBs(feed.Publications, finalU, hostSet)
	if report.EPUBCount == 0 {
		report.Notes = append(report.Notes, "Root feed contains 0 EPUB acquisition links (navigation-only root); child collections may serve EPUBs from additional hosts.")
	}
}

func countOPDS2EPUBs(pubs []opds2.Publication, base *url.URL, hostSet *orderedSet) int {
	cnt := 0
	for _, p := range pubs {
		if hasOpenAccessEPUBLink(p.Links, base, hostSet) {
			cnt++
		}
	}
	return cnt
}

func hasOpenAccessEPUBLink(links []opds2.Link, base *url.URL, hostSet *orderedSet) bool {
	matched := false
	for _, ln := range links {
		if !isEPUBContentType(ln.Type) {
			continue
		}
		if resolveAndRecordHost(base, ln.Href, hostSet) != "" {
			matched = true
		}
	}
	return matched
}

type atomProbeDoc struct {
	Title string `xml:"title"`
	Links []struct {
		Rel  string `xml:"rel,attr"`
		Type string `xml:"type,attr"`
		Href string `xml:"href,attr"`
	} `xml:"link"`
	Entries []struct {
		ID    string `xml:"id"`
		Links []struct {
			Type string `xml:"type,attr"`
			Href string `xml:"href,attr"`
		} `xml:"link"`
	} `xml:"entry"`
}

func inspectXMLFeed(report *ProbeReport, rootLocal string, finalU *url.URL, body []byte, hostSet *orderedSet) string {
	if rootLocal == "rss" {
		report.Format = string(config.FormatAtomRSS)
		cnt, title := inspectRSSEnclosuresAndTitle(body, finalU, hostSet)
		report.EPUBCount = cnt
		return title
	}
	if rootLocal != "feed" {
		return ""
	}
	var atom atomProbeDoc
	if err := xml.Unmarshal(body, &atom); err != nil {
		return ""
	}
	if strings.EqualFold(finalU.Hostname(), "www.gutenberg.org") && hasGutenbergEntryIDs(atom) {
		report.Format = string(config.FormatGutenbergOPDS)
		report.EPUBCount = len(atom.Entries)
		report.SearchURL = findAtomSearchURL(atom, finalU, hostSet)
		return atom.Title
	}
	report.Format = string(config.FormatAtomRSS)
	report.EPUBCount = countAtomEPUBEntries(atom, finalU, hostSet)
	return atom.Title
}

func findAtomSearchURL(atom atomProbeDoc, base *url.URL, hostSet *orderedSet) string {
	for _, ln := range atom.Links {
		if strings.EqualFold(strings.TrimSpace(ln.Rel), "search") {
			return resolveAndRecordHost(base, ln.Href, hostSet)
		}
	}
	return ""
}

func countAtomEPUBEntries(atom atomProbeDoc, base *url.URL, hostSet *orderedSet) int {
	cnt := 0
	for _, e := range atom.Entries {
		for _, ln := range e.Links {
			if isEPUBContentType(ln.Type) && resolveAndRecordHost(base, ln.Href, hostSet) != "" {
				cnt++
				break
			}
		}
	}
	return cnt
}

func hasGutenbergEntryIDs(atom atomProbeDoc) bool {
	for _, e := range atom.Entries {
		if gutenbergBookIDRe.MatchString(strings.TrimSpace(e.ID)) {
			return true
		}
	}
	return false
}

func inspectRSSEnclosuresAndTitle(body []byte, base *url.URL, hostSet *orderedSet) (int, string) {
	var rss struct {
		Channel struct {
			Title string `xml:"title"`
			Items []struct {
				Enclosures []struct {
					URL  string `xml:"url,attr"`
					Type string `xml:"type,attr"`
				} `xml:"enclosure"`
			} `xml:"item"`
		} `xml:"channel"`
	}
	if err := xml.Unmarshal(body, &rss); err != nil {
		return 0, ""
	}
	cnt := 0
	for _, it := range rss.Channel.Items {
		for _, enc := range it.Enclosures {
			if isEPUBContentType(enc.Type) && resolveAndRecordHost(base, enc.URL, hostSet) != "" {
				cnt++
				break
			}
		}
	}
	return cnt, rss.Channel.Title
}

func sniffXMLRoot(raw []byte) (string, bool) {
	dec := xml.NewDecoder(bytes.NewReader(raw))
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", false
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name.Local, true
		}
	}
}

func resolveAndRecordHost(base *url.URL, rawHref string, hostSet *orderedSet) string {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" {
		return ""
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	resolved := base.ResolveReference(ref)
	if resolved.Scheme != "https" || resolved.Hostname() == "" {
		return ""
	}
	hostSet.add(strings.ToLower(resolved.Hostname()))
	return resolved.String()
}

func isEPUBContentType(raw string) bool {
	mediaType, _, err := mime.ParseMediaType(strings.TrimSpace(raw))
	return err == nil && strings.EqualFold(mediaType, "application/epub+zip")
}

type orderedSet struct {
	seen map[string]struct{}
	list []string
}

func newOrderedSet(first string, more []string, last string) *orderedSet {
	s := &orderedSet{seen: make(map[string]struct{})}
	s.add(first)
	for _, item := range more {
		s.add(item)
	}
	s.add(last)
	return s
}

func (s *orderedSet) add(val string) {
	v := strings.ToLower(strings.TrimSpace(val))
	if v == "" {
		return
	}
	if _, ok := s.seen[v]; ok {
		return
	}
	s.seen[v] = struct{}{}
	s.list = append(s.list, v)
}

func writeIndentedJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printProbeText(w io.Writer, rep ProbeReport) error {
	if _, err := fmt.Fprintf(w, "Format:       %s\nFinal URL:    %s\nAllowedHosts: %s\nEPUB Count:   %d\n",
		rep.Format, rep.FinalURL, strings.Join(rep.AllowedHosts, ", "), rep.EPUBCount); err != nil {
		return err
	}
	if rep.SearchURL != "" {
		if _, err := fmt.Fprintf(w, "Search URL:   %s\n", rep.SearchURL); err != nil {
			return err
		}
	}
	for _, n := range rep.Notes {
		if _, err := fmt.Fprintf(w, "Note:         %s\n", n); err != nil {
			return err
		}
	}
	if rep.SuggestedFeed != nil {
		if _, err := fmt.Fprintln(w, "Suggested feeds.json entry:"); err != nil {
			return err
		}
		if err := writeIndentedJSON(w, rep.SuggestedFeed); err != nil {
			return err
		}
	}
	if rep.Error != "" {
		if _, err := fmt.Fprintf(w, "Error:        %s\n", rep.Error); err != nil {
			return err
		}
	}
	return nil
}

func buildSuggestedFeed(rep *ProbeReport, rawTitle string, finalU *url.URL) *config.FeedConfig {
	title := sanitizeFeedTitle(rawTitle, finalU.Hostname())
	allowed := slices.Clone(rep.AllowedHosts)
	if rep.Format == string(config.FormatGutenbergOPDS) {
		allowed = []string{"www.gutenberg.org"}
	}
	return &config.FeedConfig{
		ID:           deriveFeedID(title, finalU.Hostname()),
		Title:        title,
		Format:       config.FeedFormat(rep.Format),
		FeedURL:      rep.FinalURL,
		AllowedHosts: allowed,
	}
}

func sanitizeFeedTitle(rawTitle, fallbackHost string) string {
	var b strings.Builder
	for _, r := range strings.TrimSpace(rawTitle) {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	title := strings.TrimSpace(b.String())
	if title == "" {
		title = strings.TrimSpace(fallbackHost)
	}
	if title == "" {
		title = "Custom Feed"
	}
	if utf8.RuneCountInString(title) > 200 {
		count := 0
		for i := range title {
			if count == 200 {
				return strings.TrimSpace(title[:i])
			}
			count++
		}
	}
	return title
}

func deriveFeedID(title, host string) string {
	if id := slugifyFeedID(title); id != "" && id != "samples" && id != "gutenberg" {
		return id
	}
	if id := slugifyFeedID(host); id != "" && id != "samples" && id != "gutenberg" {
		return id
	}
	return "custom-feed"
}

func slugifyFeedID(raw string) string {
	var b strings.Builder
	lastDash := true
	for _, r := range strings.ToLower(raw) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash {
			b.WriteByte('-')
			lastDash = true
		}
		if b.Len() >= 63 {
			break
		}
	}
	return strings.TrimRight(b.String(), "-")
}
