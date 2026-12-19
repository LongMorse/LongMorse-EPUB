// Package feeds parses allowlisted OPDS/Atom and RSS 2.0 ebook feeds into
// normalized browse items and canonical pagination cursors.
package feeds

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"html"
	"mime"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

const (
	// PageSize is the number of items returned per feed browse page.
	PageSize       = 25
	maxParsedItems = 1000
	maxFieldBytes  = 1024
	epubMIME       = "application/epub+zip"
	opdsAcqRel     = "http://opds-spec.org/acquisition"
)

var (
	// ErrInvalidCursor reports malformed or out-of-range pagination cursors.
	ErrInvalidCursor = errors.New("invalid pagination cursor")
	// ErrInvalidFeedXML reports malformed XML or unsupported root feed documents.
	ErrInvalidFeedXML = errors.New("invalid upstream feed XML")

	gutenbergCursorRe = regexp.MustCompile(`^p([2-9]|[1-9][0-9]{1,3}|10000)$`)
	offsetCursorRe    = regexp.MustCompile(`^o([1-9][0-9]{0,5})$`)
	gutenbergBookIDRe = regexp.MustCompile(`^https?://(?:www\.)?gutenberg\.org/ebooks/([1-9][0-9]{0,7})\.opds$`)
	gutenbergGroupRe  = regexp.MustCompile(`^gutenberg-group/([1-9][0-9]{0,7}(?:,[1-9][0-9]{0,7}){1,11})$`)
	downloadsOnlyRe   = regexp.MustCompile(`^[0-9]+\s+downloads$`)
	bcp47Re           = regexp.MustCompile(`^[a-zA-Z]{2,3}(-[a-zA-Z0-9]{2,8})*$`)
	lifespanSuffixRe  = regexp.MustCompile(`,\s*(?:\d{4}|\?)?\s*-\s*(?:\d{4}|\?)?\s*$`)
	htmlTagRe         = regexp.MustCompile(`<[^>]+>`)
	blockBreakTagRe   = regexp.MustCompile(`(?i)(?:</p\s*>|<br\s*/?>)`)
)

// FeedItem is a normalized browseable/searchable EPUB entry from a feed.
type FeedItem struct {
	WorkRef          string `json:"workRef"`
	Title            string `json:"title"`
	Subtitle         string `json:"subtitle,omitempty"`
	Language         string `json:"language,omitempty"`
	EditionDetail    string `json:"editionDetail,omitempty"`
	ByteSizeEstimate int    `json:"byteSizeEstimate,omitempty"`
	DirectEPUBURL    string `json:"directEpubUrl,omitempty"`
}

// BrowseNode represents a browsable group or downloadable unit emitted by a feed adapter.
type BrowseNode struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	Title            string `json:"title"`
	Subtitle         string `json:"subtitle,omitempty"`
	WorkID           string `json:"workId"`
	WorkTitle        string `json:"workTitle"`
	Language         string `json:"language,omitempty"`
	EditionDetail    string `json:"editionDetail,omitempty"`
	ContentType      string `json:"contentType,omitempty"`
	ByteSizeEstimate int    `json:"byteSizeEstimate,omitempty"`
	LibraryEntry     *bool  `json:"libraryEntry,omitempty"`
	Acquisition      string `json:"acquisition,omitempty"`
	Downloads        int    `json:"downloads,omitempty"`
}

// FacetOption describes a single selectable hypermedia filter link.
type FacetOption struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Count  *int   `json:"count,omitempty"`
	Active *bool  `json:"active,omitempty"`
}

// FacetGroup describes a facet group returned with an OPDS 2.0 browse or search page.
type FacetGroup struct {
	Title   string        `json:"title"`
	Options []FacetOption `json:"options"`
}

// NavLink maps an opaque navigation/group/facet/cursor token to its canonical URL.
type NavLink struct {
	Token        string `json:"token"`
	Kind         string `json:"kind"`
	CanonicalURL string `json:"canonicalUrl"`
}

// SearchField describes an optional field in a discovered OPDS 2.0 search template.
type SearchField struct {
	Name  string `json:"name"`
	Label string `json:"label"`
}

// SearchDescriptor holds root search template metadata extracted from an OPDS 2.0 feed.
type SearchDescriptor struct {
	RawHref              string        `json:"rawHref"`
	FinalURL             string        `json:"finalUrl"`
	CanonicalTemplateURL string        `json:"canonicalTemplateUrl"`
	QueryParam           string        `json:"queryParam"`
	Fields               []SearchField `json:"fields,omitempty"`
}

// ParsedPage represents a normalized cached feed or search page.
type ParsedPage struct {
	SchemaVersion int               `json:"schemaVersion"`
	Items         []FeedItem        `json:"items"`
	NextCursor    string            `json:"nextCursor,omitempty"`
	Nodes         []BrowseNode      `json:"nodes,omitempty"`
	InlineGroups  [][]BrowseNode    `json:"inlineGroups,omitempty"`
	Facets        []FacetGroup      `json:"facets,omitempty"`
	NavLinks      []NavLink         `json:"navLinks,omitempty"`
	CanonicalURL  string            `json:"canonicalUrl,omitempty"`
	Search        *SearchDescriptor `json:"search,omitempty"`
}

// ParseGutenbergCursor validates and decodes a Gutenberg page start_index cursor.
func ParseGutenbergCursor(cursor string) (int, error) {
	if cursor == "" {
		return 1, nil
	}
	m := gutenbergCursorRe.FindStringSubmatch(cursor)
	if m == nil {
		return 0, ErrInvalidCursor
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 2 || n > 10000 {
		return 0, ErrInvalidCursor
	}
	return n, nil
}

// ParseOffsetCursor validates and decodes an offset pagination cursor.
func ParseOffsetCursor(cursor string) (int, error) {
	if cursor == "" {
		return 0, nil
	}
	m := offsetCursorRe.FindStringSubmatch(cursor)
	if m == nil {
		return 0, ErrInvalidCursor
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 {
		return 0, ErrInvalidCursor
	}
	return n, nil
}

// BuildGutenbergPageURL returns the Gutenberg OPDS page URL for start_index >= 1.
func BuildGutenbergPageURL(baseURL string, start int) (string, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	if start > 1 {
		q.Set("start_index", strconv.Itoa(start))
	} else {
		q.Del("start_index")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// BuildGutenbergSearchURL builds the Gutenberg OPDS search URL for query and start index.
func BuildGutenbergSearchURL(query string, start int) string {
	u := url.URL{
		Scheme: "https",
		Host:   "www.gutenberg.org",
		Path:   "/ebooks/search.opds/",
	}
	q := url.Values{}
	q.Set("query", query)
	if start > 1 {
		q.Set("start_index", strconv.Itoa(start))
	}
	u.RawQuery = q.Encode()
	return u.String()
}

type xmlAtomFeed struct {
	XMLName xml.Name       `xml:"feed"`
	Base    string         `xml:"base,attr"`
	Links   []xmlAtomLink  `xml:"link"`
	Entries []xmlAtomEntry `xml:"entry"`
}

type xmlAtomLink struct {
	Rel    string `xml:"rel,attr"`
	Type   string `xml:"type,attr"`
	Href   string `xml:"href,attr"`
	Length string `xml:"length,attr"`
}

type xmlAtomContent struct {
	Text  string `xml:",chardata"`
	Inner string `xml:",innerxml"`
}

type xmlAtomEntry struct {
	Base         string            `xml:"base,attr"`
	ID           string            `xml:"id"`
	Title        string            `xml:"title"`
	Authors      []xmlAtomAuthor   `xml:"author"`
	Contributors []xmlAtomAuthor   `xml:"contributor"`
	Published    string            `xml:"published"`
	Categories   []xmlAtomCategory `xml:"category"`
	ContentXML   xmlAtomContent    `xml:"content"`
	Language     string            `xml:"language"`
	Links        []xmlAtomLink     `xml:"link"`
}

type xmlAtomCategory struct {
	Scheme string `xml:"scheme,attr"`
	Term   string `xml:"term,attr"`
}

type xmlAtomAuthor struct {
	Name string `xml:"name"`
}

type xmlRSSDoc struct {
	XMLName xml.Name      `xml:"rss"`
	Channel xmlRSSChannel `xml:"channel"`
}

type xmlRSSChannel struct {
	Items []xmlRSSItem `xml:"item"`
}

type xmlRSSItem struct {
	Title      string            `xml:"title"`
	Author     string            `xml:"author"`
	Creator    string            `xml:"creator"`
	Language   string            `xml:"language"`
	Enclosures []xmlRSSEnclosure `xml:"enclosure"`
}

type xmlRSSEnclosure struct {
	URL    string `xml:"url,attr"`
	Type   string `xml:"type,attr"`
	Length string `xml:"length,attr"`
}

// ParseGutenbergOPDS parses Project Gutenberg's Atom/OPDS search feed into canonical items.
func ParseGutenbergOPDS(xmlBytes []byte, currentStart int) (ParsedPage, error) {
	root, err := sniffRootLocalName(xmlBytes)
	if err != nil || root != "feed" {
		return ParsedPage{}, ErrInvalidFeedXML
	}
	var doc xmlAtomFeed
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		return ParsedPage{}, fmt.Errorf("%w: %w", ErrInvalidFeedXML, err)
	}

	items := make([]FeedItem, 0, min(len(doc.Entries), PageSize))
	seen := make(map[string]struct{}, len(doc.Entries))
	for _, entry := range doc.Entries {
		if len(items) >= maxParsedItems {
			break
		}
		item, ok := parseGutenbergEntry(entry, seen)
		if !ok {
			continue
		}
		seen[item.WorkRef] = struct{}{}
		items = append(items, item)
	}

	nextCursor := extractGutenbergNextCursor(doc.Links, currentStart)
	return ParsedPage{
		SchemaVersion: 1,
		Items:         items,
		NextCursor:    nextCursor,
	}, nil
}

func parseGutenbergEntry(entry xmlAtomEntry, seen map[string]struct{}) (FeedItem, bool) {
	m := gutenbergBookIDRe.FindStringSubmatch(strings.TrimSpace(entry.ID))
	if m == nil {
		return FeedItem{}, false
	}
	workRef := "gutenberg/" + m[1]
	if _, dup := seen[workRef]; dup {
		return FeedItem{}, false
	}
	title := truncateUTF8(strings.TrimSpace(entry.Title), maxFieldBytes)
	if title == "" {
		return FeedItem{}, false
	}

	subtitle := joinAuthors(entry.Authors)
	if subtitle == "" {
		content := strings.TrimSpace(entry.ContentXML.Text)
		if content != "" && !downloadsOnlyRe.MatchString(content) {
			subtitle = truncateUTF8(content, maxFieldBytes)
		}
	}

	return FeedItem{
		WorkRef:  workRef,
		Title:    title,
		Subtitle: subtitle,
		Language: normalizeBCP47(entry.Language),
	}, true
}

func extractGutenbergNextCursor(links []xmlAtomLink, currentStart int) string {
	for _, ln := range links {
		if !hasRelToken(ln.Rel, "next") {
			continue
		}
		u, err := url.Parse(strings.TrimSpace(ln.Href))
		if err != nil {
			continue
		}
		rawStart := strings.TrimSpace(u.Query().Get("start_index"))
		n, err := strconv.Atoi(rawStart)
		if err == nil && n >= 2 && n <= 10000 && n > currentStart {
			return "p" + strconv.Itoa(n)
		}
	}
	return ""
}

// ParseGenericFeed parses an Atom 1.0 or RSS 2.0 feed into normalized EPUB items.
func ParseGenericFeed(feedID, feedURL string, xmlBytes []byte, allowedHosts map[string]struct{}) ([]FeedItem, error) {
	baseFeedURL, err := url.Parse(feedURL)
	if err != nil {
		return nil, fmt.Errorf("invalid base feedURL: %w", err)
	}
	root, err := sniffRootLocalName(xmlBytes)
	if err != nil {
		return nil, ErrInvalidFeedXML
	}
	switch root {
	case "feed":
		return parseGenericAtomFeed(feedID, baseFeedURL, xmlBytes, allowedHosts)
	case "rss":
		return parseGenericRSSFeed(feedID, baseFeedURL, xmlBytes, allowedHosts)
	default:
		return nil, fmt.Errorf("%w: unsupported root <%s>", ErrInvalidFeedXML, root)
	}
}

func parseGenericAtomFeed(feedID string, baseFeedURL *url.URL, xmlBytes []byte, allowedHosts map[string]struct{}) ([]FeedItem, error) {
	var doc xmlAtomFeed
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidFeedXML, err)
	}
	feedBase := resolveXMLBase(baseFeedURL, doc.Base)
	items := make([]FeedItem, 0, min(len(doc.Entries), maxParsedItems))
	seen := make(map[string]struct{}, len(doc.Entries))

	for _, entry := range doc.Entries {
		if len(items) >= maxParsedItems {
			break
		}
		item, ok := buildGenericAtomItem(feedID, resolveXMLBase(feedBase, entry.Base), entry, allowedHosts, seen)
		if !ok {
			continue
		}
		seen[item.WorkRef] = struct{}{}
		items = append(items, item)
	}
	return items, nil
}

func buildGenericAtomItem(feedID string, entryBase *url.URL, entry xmlAtomEntry, allowedHosts map[string]struct{}, seen map[string]struct{}) (FeedItem, bool) {
	title := truncateUTF8(strings.TrimSpace(entry.Title), maxFieldBytes)
	if title == "" {
		return FeedItem{}, false
	}
	best, ok := selectBestAtomLink(entryBase, entry.Links, allowedHosts)
	if !ok {
		return FeedItem{}, false
	}
	itemKey := Sha256Hex(best.resolvedURL)[:24]
	workRef := feedID + "/" + itemKey
	if _, dup := seen[workRef]; dup {
		return FeedItem{}, false
	}
	return FeedItem{
		WorkRef:          workRef,
		Title:            title,
		Subtitle:         joinAuthors(entry.Authors),
		Language:         normalizeBCP47(entry.Language),
		ByteSizeEstimate: best.length,
		DirectEPUBURL:    best.resolvedURL,
	}, true
}

type rankedLink struct {
	tier        int
	relRank     int
	order       int
	resolvedURL string
	length      int
}

func selectBestAtomLink(base *url.URL, links []xmlAtomLink, allowedHosts map[string]struct{}) (rankedLink, bool) {
	var best rankedLink
	found := false
	for idx, ln := range links {
		if !isEPUBMIME(ln.Type) {
			continue
		}
		relRank, ok := atomLinkRelRank(ln.Rel)
		if !ok {
			continue
		}
		u, ok := resolveAllowedLink(base, ln.Href, allowedHosts)
		if !ok {
			continue
		}
		cand := rankedLink{
			tier:        epubPathTier(u.Path),
			relRank:     relRank,
			order:       idx,
			resolvedURL: u.String(),
			length:      parsePositiveLength(ln.Length),
		}
		if !found || isHigherRankedLink(cand, best) {
			best = cand
			found = true
		}
	}
	return best, found
}

func isHigherRankedLink(cand, cur rankedLink) bool {
	if cand.tier != cur.tier {
		return cand.tier < cur.tier
	}
	if cand.relRank != cur.relRank {
		return cand.relRank < cur.relRank
	}
	return cand.order < cur.order
}

func parseGenericRSSFeed(feedID string, baseFeedURL *url.URL, xmlBytes []byte, allowedHosts map[string]struct{}) ([]FeedItem, error) {
	var doc xmlRSSDoc
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidFeedXML, err)
	}
	items := make([]FeedItem, 0, min(len(doc.Channel.Items), maxParsedItems))
	seen := make(map[string]struct{}, len(doc.Channel.Items))

	for _, entry := range doc.Channel.Items {
		if len(items) >= maxParsedItems {
			break
		}
		item, ok := buildGenericRSSItem(feedID, baseFeedURL, entry, allowedHosts, seen)
		if !ok {
			continue
		}
		seen[item.WorkRef] = struct{}{}
		items = append(items, item)
	}
	return items, nil
}

func buildGenericRSSItem(feedID string, base *url.URL, entry xmlRSSItem, allowedHosts map[string]struct{}, seen map[string]struct{}) (FeedItem, bool) {
	title := truncateUTF8(strings.TrimSpace(entry.Title), maxFieldBytes)
	if title == "" {
		return FeedItem{}, false
	}
	var best rankedLink
	found := false
	for idx, enc := range entry.Enclosures {
		if !isEPUBMIME(enc.Type) {
			continue
		}
		u, ok := resolveAllowedLink(base, enc.URL, allowedHosts)
		if !ok {
			continue
		}
		cand := rankedLink{
			tier:        epubPathTier(u.Path),
			relRank:     1,
			order:       idx,
			resolvedURL: u.String(),
			length:      parsePositiveLength(enc.Length),
		}
		if !found || isHigherRankedLink(cand, best) {
			best = cand
			found = true
		}
	}
	if !found {
		return FeedItem{}, false
	}

	itemKey := Sha256Hex(best.resolvedURL)[:24]
	workRef := feedID + "/" + itemKey
	if _, dup := seen[workRef]; dup {
		return FeedItem{}, false
	}
	subtitle := truncateUTF8(firstNonEmptyString(entry.Creator, entry.Author), maxFieldBytes)
	return FeedItem{
		WorkRef:          workRef,
		Title:            title,
		Subtitle:         subtitle,
		Language:         normalizeBCP47(entry.Language),
		ByteSizeEstimate: best.length,
		DirectEPUBURL:    best.resolvedURL,
	}, true
}

// SliceGenericPage returns a deterministic PageSize slice and optional o<offset> nextCursor.
func SliceGenericPage(items []FeedItem, offset int) ([]FeedItem, string) {
	if offset < 0 || offset >= len(items) {
		return make([]FeedItem, 0), ""
	}
	end := min(offset+PageSize, len(items))
	nextCursor := ""
	if end < len(items) {
		nextCursor = "o" + strconv.Itoa(end)
	}
	return slices.Clone(items[offset:end]), nextCursor
}

func sniffRootLocalName(xmlBytes []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(xmlBytes))
	for {
		tok, err := dec.Token()
		if err != nil {
			return "", err
		}
		if se, ok := tok.(xml.StartElement); ok {
			return se.Name.Local, nil
		}
	}
}

func resolveXMLBase(parent *url.URL, rawBase string) *url.URL {
	trimmed := strings.TrimSpace(rawBase)
	if trimmed == "" {
		return parent
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return parent
	}
	return parent.ResolveReference(ref)
}

func resolveAllowedLink(base *url.URL, rawHref string, allowedHosts map[string]struct{}) (*url.URL, bool) {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" {
		return nil, false
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return nil, false
	}
	resolved := base.ResolveReference(ref)
	validated, err := upstream.ValidateAllowedHTTPSURL(resolved.String(), allowedHosts)
	if err != nil {
		return nil, false
	}
	return validated, true
}

func isEPUBMIME(rawType string) bool {
	if strings.TrimSpace(rawType) == "" {
		return false
	}
	mediaType, _, err := mime.ParseMediaType(rawType)
	if err != nil {
		return false
	}
	return strings.EqualFold(mediaType, epubMIME)
}

func atomLinkRelRank(rawRel string) (int, bool) {
	trimmed := strings.TrimSpace(rawRel)
	if trimmed == "" {
		return 3, true
	}
	if hasRelToken(trimmed, "enclosure") {
		return 1, true
	}
	if hasRelToken(trimmed, opdsAcqRel) {
		return 2, true
	}
	return 0, false
}

func hasRelToken(rawRel, target string) bool {
	for _, tok := range strings.Fields(rawRel) {
		if strings.EqualFold(tok, target) {
			return true
		}
	}
	return false
}

func epubPathTier(urlPath string) int {
	lower := strings.ToLower(urlPath)
	if strings.HasSuffix(lower, "_advanced.epub") || strings.HasSuffix(lower, ".kepub.epub") {
		return 2
	}
	return 1
}

func parsePositiveLength(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func joinAuthors(authors []xmlAtomAuthor) string {
	names := make([]string, 0, len(authors))
	for _, a := range authors {
		if n := strings.TrimSpace(a.Name); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return ""
	}
	return truncateUTF8(strings.Join(names, ", "), maxFieldBytes)
}

func normalizeBCP47(raw string) string {
	trimmed := strings.ReplaceAll(strings.TrimSpace(raw), "_", "-")
	if !bcp47Re.MatchString(trimmed) {
		return ""
	}
	return trimmed
}

func firstNonEmptyString(a, b string) string {
	if s := strings.TrimSpace(a); s != "" {
		return s
	}
	return strings.TrimSpace(b)
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut])
}

// Sha256Hex returns the lowercase hexadecimal SHA-256 digest of s.
func Sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func normalizeGroupPart(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

// ParseGutenbergGroupID validates a synthetic gutenberg-group/<id1,id2,...> node ID
// and returns the deduplicated Gutenberg numeric book IDs (2..12 IDs).
func ParseGutenbergGroupID(nodeID string) ([]string, bool) {
	m := gutenbergGroupRe.FindStringSubmatch(strings.TrimSpace(nodeID))
	if m == nil {
		return nil, false
	}
	raw := strings.Split(m[1], ",")
	seen := make(map[string]struct{}, len(raw))
	ids := make([]string, 0, len(raw))
	for _, id := range raw {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	if len(ids) < 2 {
		return nil, false
	}
	return ids, true
}

// BuildGutenbergDetailURL returns the Gutenberg OPDS entry feed URL for a single book ID.
func BuildGutenbergDetailURL(bookID string) string {
	return "https://www.gutenberg.org/ebooks/" + bookID + ".opds"
}

func collectUniqueGutenbergIDs(items []FeedItem, limit int) []string {
	ids := make([]string, 0, min(len(items), limit))
	seenID := make(map[string]struct{}, len(items))
	for _, item := range items {
		id, ok := strings.CutPrefix(item.WorkRef, "gutenberg/")
		if !ok || id == "" {
			continue
		}
		if _, dup := seenID[id]; dup {
			continue
		}
		seenID[id] = struct{}{}
		ids = append(ids, id)
		if len(ids) >= limit {
			break
		}
	}
	return ids
}

// BuildGutenbergBrowseNodes groups Gutenberg search/browse items sharing normalized
// (Title, Subtitle) into collapsible group nodes for lazy sub-feed enrichment, while
// emitting unique items directly as downloadable unit nodes.
func BuildGutenbergBrowseNodes(items []FeedItem) []BrowseNode {
	type itemGroup struct {
		items []FeedItem
	}
	var groups []*itemGroup
	byKey := make(map[string]int, len(items))
	for _, item := range items {
		k := normalizeGroupPart(item.Title) + "\x00" + normalizeGroupPart(item.Subtitle)
		if idx, ok := byKey[k]; ok {
			groups[idx].items = append(groups[idx].items, item)
			continue
		}
		byKey[k] = len(groups)
		groups = append(groups, &itemGroup{items: []FeedItem{item}})
	}

	nodes := make([]BrowseNode, 0, len(items))
	libFalse := false
	for _, g := range groups {
		ids := collectUniqueGutenbergIDs(g.items, 12)
		if len(g.items) == 1 || len(ids) < 2 {
			for _, item := range g.items {
				nodes = append(nodes, feedItemToBrowseNode(item))
			}
			continue
		}
		first := g.items[0]
		groupID := "gutenberg-group/" + strings.Join(ids, ",")
		nodes = append(nodes, BrowseNode{
			ID:            groupID,
			Kind:          "group",
			Title:         first.Title,
			Subtitle:      first.Subtitle,
			WorkID:        groupID,
			WorkTitle:     first.Title,
			Language:      first.Language,
			EditionDetail: fmt.Sprintf("%d editions — browse to compare", len(g.items)),
			LibraryEntry:  &libFalse,
		})
	}
	return nodes
}

// GutenbergBookDetail holds rich edition metadata parsed from /ebooks/<id>.opds.
type GutenbergBookDetail struct {
	BookID           string
	Title            string
	Author           string
	Illustrator      string
	Translator       string
	PublishedYear    string
	Downloads        int
	Language         string
	Category         string
	HasEPUB          bool
	ByteSizeEstimate int
	EditionNote      string
}

func extractGutenbergEPUBInfo(links []xmlAtomLink) (hasEPUB bool, byteSize int) {
	bestTier := 99
	for _, ln := range links {
		if !isEPUBMIME(ln.Type) {
			continue
		}
		if _, ok := atomLinkRelRank(ln.Rel); !ok {
			continue
		}
		hasEPUB = true
		lowerHref := strings.ToLower(ln.Href)
		tier := 3
		switch {
		case strings.Contains(lowerHref, ".epub.noimages"):
			tier = 1
		case strings.Contains(lowerHref, ".epub3.images"):
			tier = 2
		}
		sz := parsePositiveLength(ln.Length)
		if tier < bestTier || (tier == bestTier && sz > 0 && byteSize == 0) {
			bestTier = tier
			byteSize = sz
		}
	}
	return hasEPUB, byteSize
}

func extractGutenbergCategory(cats []xmlAtomCategory) string {
	for _, cat := range cats {
		if strings.Contains(strings.ToLower(cat.Scheme), "dcmitype") && strings.TrimSpace(cat.Term) != "" {
			return strings.TrimSpace(cat.Term)
		}
	}
	return ""
}

// ParseGutenbergDetailOPDS parses a Gutenberg per-book OPDS entry feed (/ebooks/<id>.opds).
func ParseGutenbergDetailOPDS(bookID string, xmlBytes []byte) (GutenbergBookDetail, error) {
	root, err := sniffRootLocalName(xmlBytes)
	if err != nil || root != "feed" {
		return GutenbergBookDetail{}, ErrInvalidFeedXML
	}
	var doc xmlAtomFeed
	if err := xml.Unmarshal(xmlBytes, &doc); err != nil {
		return GutenbergBookDetail{}, fmt.Errorf("%w: %w", ErrInvalidFeedXML, err)
	}
	if len(doc.Entries) == 0 {
		return GutenbergBookDetail{}, fmt.Errorf("%w: missing entry", ErrInvalidFeedXML)
	}
	entry := doc.Entries[0]
	hasEPUB, byteSize := extractGutenbergEPUBInfo(entry.Links)
	detail := GutenbergBookDetail{
		BookID:           bookID,
		Title:            truncateUTF8(strings.TrimSpace(entry.Title), maxFieldBytes),
		Author:           joinAuthors(entry.Authors),
		Language:         normalizeBCP47(entry.Language),
		Category:         extractGutenbergCategory(entry.Categories),
		HasEPUB:          hasEPUB,
		ByteSizeEstimate: byteSize,
	}
	parseGutenbergContentLines(entry.ContentXML, &detail)
	if detail.Illustrator == "" && len(entry.Contributors) > 0 {
		detail.Illustrator = stripLifespan(joinAuthors(entry.Contributors))
	}
	if detail.Title == "" {
		detail.Title = "Project Gutenberg #" + bookID
	}
	return detail, nil
}

func parseGutenbergContentLines(content xmlAtomContent, detail *GutenbergBookDetail) {
	raw := content.Inner
	if strings.TrimSpace(raw) == "" {
		raw = content.Text
	}
	if strings.TrimSpace(raw) == "" {
		return
	}
	withBreaks := blockBreakTagRe.ReplaceAllString(raw, "\n")
	plain := html.UnescapeString(htmlTagRe.ReplaceAllString(withBreaks, ""))
	for _, line := range strings.Split(plain, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			applyGutenbergContentLine(trimmed, detail)
		}
	}
}

func setIfEmpty(dst *string, val string) {
	if *dst == "" {
		*dst = val
	}
}

func applyGutenbergContentLine(trimmed string, detail *GutenbergBookDetail) {
	key, val, ok := strings.Cut(trimmed, ":")
	if !ok {
		return
	}
	val = strings.TrimSpace(val)
	if val == "" {
		return
	}
	switch key {
	case "Author":
		setIfEmpty(&detail.Author, stripLifespan(val))
	case "Illustrator":
		setIfEmpty(&detail.Illustrator, stripLifespan(val))
	case "Translator":
		setIfEmpty(&detail.Translator, stripLifespan(val))
	case "Published":
		setIfEmpty(&detail.PublishedYear, extractYear4(val))
	case "Downloads":
		if n, err := strconv.Atoi(strings.ReplaceAll(val, ",", "")); err == nil && n > 0 {
			detail.Downloads = n
		}
	case "Category":
		setIfEmpty(&detail.Category, val)
	case "Note":
		lowerNote := strings.ToLower(val)
		if !strings.HasPrefix(lowerNote, "wikipedia") && !strings.HasPrefix(lowerNote, "project gutenberg has several") {
			setIfEmpty(&detail.EditionNote, truncateRunes(val, 96))
		}
	}
}

func stripLifespan(name string) string {
	return strings.TrimSpace(lifespanSuffixRe.ReplaceAllString(strings.TrimSpace(name), ""))
}

func formatCommaInt(n int) string {
	s := strconv.Itoa(n)
	if len(s) <= 3 {
		return s
	}
	var b strings.Builder
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

// DetailToBrowseNode converts a parsed Gutenberg detail record into a downloadable BrowseNode,
// filtering out non-EPUB or audio ("Sound") entries.
func DetailToBrowseNode(d GutenbergBookDetail) (BrowseNode, bool) {
	if !d.HasEPUB || strings.EqualFold(d.Category, "Sound") {
		return BrowseNode{}, false
	}
	parts := []string{"PG #" + d.BookID}
	if d.Translator != "" {
		parts = append(parts, "Trans. "+d.Translator)
	}
	if d.Illustrator != "" {
		parts = append(parts, "Illus. "+d.Illustrator)
	}
	if d.PublishedYear != "" {
		parts = append(parts, d.PublishedYear)
	}
	if d.EditionNote != "" && d.Translator == "" && d.Illustrator == "" {
		parts = append(parts, d.EditionNote)
	}
	if d.Downloads > 0 {
		parts = append(parts, formatCommaInt(d.Downloads)+" downloads")
	}
	libTrue := true
	workRef := "gutenberg/" + d.BookID
	return BrowseNode{
		ID:               workRef,
		Kind:             "unit",
		Title:            d.Title,
		Subtitle:         d.Author,
		WorkID:           workRef,
		WorkTitle:        d.Title,
		Language:         d.Language,
		EditionDetail:    truncateRunes(strings.Join(parts, " · "), 256),
		ContentType:      epubMIME,
		ByteSizeEstimate: d.ByteSizeEstimate,
		LibraryEntry:     &libTrue,
		Acquisition:      "download",
		Downloads:        d.Downloads,
	}, true
}
