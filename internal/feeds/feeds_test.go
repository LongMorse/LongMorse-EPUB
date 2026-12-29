package feeds

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

func assertGutenbergCursors(t *testing.T) {
	t.Helper()
	if n, err := ParseGutenbergCursor(""); err != nil || n != 1 {
		t.Fatalf("empty cursor = (%d, %v), want (1, nil)", n, err)
	}
	if n, err := ParseGutenbergCursor("p26"); err != nil || n != 26 {
		t.Fatalf("p26 = (%d, %v), want (26, nil)", n, err)
	}
	for _, bad := range []string{"p0", "p1", "p02", "p+2", "p10001", "26", "o25"} {
		if _, err := ParseGutenbergCursor(bad); !errors.Is(err, ErrInvalidCursor) {
			t.Fatalf("expected ErrInvalidCursor for %q, got %v", bad, err)
		}
	}
}

func assertOffsetCursors(t *testing.T) {
	t.Helper()
	if off, err := ParseOffsetCursor(""); err != nil || off != 0 {
		t.Fatalf("empty offset cursor = (%d, %v), want (0, nil)", off, err)
	}
	if off, err := ParseOffsetCursor("o25"); err != nil || off != 25 {
		t.Fatalf("o25 = (%d, %v), want (25, nil)", off, err)
	}
	for _, bad := range []string{"o0", "o01", "o+1", "p2", "o1000000"} {
		if _, err := ParseOffsetCursor(bad); !errors.Is(err, ErrInvalidCursor) {
			t.Fatalf("expected ErrInvalidCursor for %q, got %v", bad, err)
		}
	}
}

func assertGutenbergURLBuilders(t *testing.T) {
	t.Helper()
	u1, err := BuildGutenbergPageURL("https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads&start_index=26", 1)
	if err != nil || u1 != "https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads" {
		t.Fatalf("page 1 URL = %q, err=%v", u1, err)
	}
	u2, err := BuildGutenbergPageURL("https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads", 26)
	if err != nil || u2 != "https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads&start_index=26" {
		t.Fatalf("page 2 URL = %q, err=%v", u2, err)
	}
	su := BuildGutenbergSearchURL("metamorphosis", 26)
	if su != "https://www.gutenberg.org/ebooks/search.opds/?query=metamorphosis&start_index=26" {
		t.Fatalf("search URL = %q", su)
	}
}

func TestCursorsAndGutenbergURLBuilders(t *testing.T) {
	assertGutenbergCursors(t)
	assertOffsetCursors(t)
	assertGutenbergURLBuilders(t)
}

func TestParseGutenbergOPDS(t *testing.T) {
	xmlPayload := []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xmlns:dcterms="http://purl.org/dc/terms/">
  <link rel="next" href="/ebooks/search.opds/?sort_order=downloads&amp;start_index=26"/>
  <entry>
    <id>https://www.facebook.com/gutenberg.new</id>
    <title>Follow on Facebook</title>
    <content type="text">Promo link</content>
  </entry>
  <entry>
    <id>https://www.gutenberg.org/ebooks/subjects/search.opds/?query=x</id>
    <title>Subjects</title>
    <content type="text">Subject group</content>
  </entry>
  <entry>
    <id>https://www.gutenberg.org/ebooks/0.opds</id>
    <title>Invalid Zero ID</title>
  </entry>
  <entry>
    <id>https://www.gutenberg.org/ebooks/1342.opds</id>
    <title>  Pride and Prejudice  </title>
    <content type="text">Jane Austen</content>
    <dcterms:language>en_US</dcterms:language>
  </entry>
  <entry>
    <id>https://www.gutenberg.org/ebooks/22373.opds</id>
    <title>Russian Fairy Tales</title>
    <content type="text">1223 downloads</content>
  </entry>
</feed>`)

	page, err := ParseGutenbergOPDS(xmlPayload, 1)
	if err != nil {
		t.Fatalf("ParseGutenbergOPDS: %v", err)
	}
	if page.NextCursor != "p26" || len(page.Items) != 2 {
		t.Fatalf("unexpected parsed page: %+v", page)
	}
	if page.Items[0].WorkRef != "gutenberg/1342" || page.Items[0].Title != "Pride and Prejudice" ||
		page.Items[0].Subtitle != "Jane Austen" || page.Items[0].Language != "en-US" {
		t.Fatalf("unexpected item 0: %+v", page.Items[0])
	}
	if page.Items[1].WorkRef != "gutenberg/22373" || page.Items[1].Subtitle != "" {
		t.Fatalf("expected download count content stripped from subtitle: %+v", page.Items[1])
	}
}

func TestParseGenericAtomAndRSSAndSlice(t *testing.T) {
	allowed := map[string]struct{}{"books.example.org": {}}

	atomXML := []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom" xml:base="https://books.example.org/feeds/">
  <entry>
    <id>urn:book:1</id>
    <title>Compatible Selection</title>
    <author><name>Author One</name></author>
    <link rel="alternate" type="text/html" href="/books/1.html"/>
    <link rel="enclosure" type="application/epub+zip" href="/books/1_advanced.epub" length="900"/>
    <link rel="http://opds-spec.org/acquisition" type="application/epub+zip" href="1.epub" length="500"/>
  </entry>
  <entry>
    <id>urn:book:evil</id>
    <title>Disallowed Host</title>
    <link rel="enclosure" type="application/epub+zip" href="https://evil.example.net/book.epub"/>
  </entry>
</feed>`)

	items, err := ParseGenericFeed("custom-atom", "https://books.example.org/feed.xml", atomXML, allowed)
	if err != nil {
		t.Fatalf("ParseGenericFeed atom: %v", err)
	}
	if len(items) != 1 || items[0].DirectEPUBURL != "https://books.example.org/feeds/1.epub" ||
		items[0].ByteSizeEstimate != 500 || items[0].Subtitle != "Author One" {
		t.Fatalf("unexpected atom items: %+v", items)
	}

	rssXML := []byte(`<?xml version="1.0" encoding="utf-8"?>
<rss version="2.0" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <channel>
    <item>
      <title>RSS EPUB Book</title>
      <dc:creator>RSS Author</dc:creator>
      <enclosure url="https://books.example.org/dl/rss-book.epub" type="application/epub+zip" length="12345"/>
    </item>
  </channel>
</rss>`)

	rssItems, err := ParseGenericFeed("custom-rss", "https://books.example.org/rss.xml", rssXML, allowed)
	if err != nil || len(rssItems) != 1 || rssItems[0].Subtitle != "RSS Author" || rssItems[0].ByteSizeEstimate != 12345 {
		t.Fatalf("unexpected rss items: %+v err=%v", rssItems, err)
	}

	// Pagination slicing + shrunken feed beyond end returns empty [] cleanly.
	var many []FeedItem
	for i := range 30 {
		many = append(many, FeedItem{WorkRef: fmt.Sprintf("f/%024x", i), Title: "T"})
	}
	p1, next := SliceGenericPage(many, 0)
	if len(p1) != 25 || next != "o25" {
		t.Fatalf("slice p1 = (%d, %q), want (25, o25)", len(p1), next)
	}
	p2, next2 := SliceGenericPage(many, 25)
	if len(p2) != 5 || next2 != "" {
		t.Fatalf("slice p2 = (%d, %q), want (5, empty)", len(p2), next2)
	}
	pOOB, nextOOB := SliceGenericPage(many, 100)
	if pOOB == nil || len(pOOB) != 0 || nextOOB != "" {
		t.Fatalf("slice past end = (%#v, %q), want non-nil empty slice", pOOB, nextOOB)
	}
}

func assertOPDS2BrowseResult(t *testing.T, page ParsedPage, dropped map[string]int) {
	t.Helper()
	if dropped["evil.example"] != 1 {
		t.Fatalf("expected evil.example dropped count=1, got %v", dropped)
	}
	if page.Search == nil || page.Search.QueryParam != "query" || len(page.Search.Fields) != 1 || page.Search.Fields[0].Name != "author" {
		t.Fatalf("unexpected Search descriptor: %+v", page.Search)
	}
	if !strings.HasPrefix(page.NextCursor, "n/cat1/") || len(page.NextCursor) != 29 {
		t.Fatalf("unexpected NextCursor %q", page.NextCursor)
	}
	if len(page.Nodes) != 4 {
		t.Fatalf("expected 4 browse nodes, got %d: %+v", len(page.Nodes), page.Nodes)
	}
	if page.Nodes[1].ID != "n/cat1/"+Sha256Hex("https://catalog.example/collections/featured.json")[:22] {
		t.Fatalf("expected remote self group precedence, got %+v", page.Nodes[1])
	}
	if page.Nodes[2].ID != "g/cat1/root/0" || len(page.InlineGroups) != 1 || len(page.InlineGroups[0]) != 2 {
		t.Fatalf("unexpected inline groups: node=%+v groups=%+v", page.Nodes[2], page.InlineGroups)
	}
	if len(page.Items) != 2 {
		t.Fatalf("expected 2 FeedItems (inline + top), got %+v", page.Items)
	}
	if page.Items[0].DirectEPUBURL != "https://cdn.example/inline.epub" || page.Items[1].DirectEPUBURL != "https://cdn.example/top.epub" {
		t.Fatalf("unexpected ranked EPUB URLs: %+v", page.Items)
	}
	if len(page.Facets) != 1 || len(page.Facets[0].Options) != 2 || *page.Facets[0].Options[0].Count != 42 || !*page.Facets[0].Options[0].Active || !*page.Facets[0].Options[1].Active {
		t.Fatalf("unexpected facets: %+v", page.Facets)
	}
}

func assertOPDS2SearchFlattenAndDisallowedHost(t *testing.T, raw []byte, allowed map[string]struct{}) {
	t.Helper()
	searchPage, _, err := ParseOPDS2Page("cat1", "https://catalog.example/search?query=test", "", raw, allowed)
	if err != nil {
		t.Fatalf("ParseOPDS2Page search: %v", err)
	}
	if len(searchPage.InlineGroups) != 0 {
		t.Fatalf("expected empty InlineGroups in search mode, got %+v", searchPage.InlineGroups)
	}
	for _, n := range searchPage.Nodes {
		if strings.HasPrefix(n.ID, "g/") {
			t.Fatalf("unexpected g/ token in search mode: %+v", n)
		}
	}
	if len(searchPage.Nodes) != 5 {
		t.Fatalf("expected 5 flattened nodes in search mode, got %d", len(searchPage.Nodes))
	}

	badSearchRaw := []byte(`{
		"metadata": {"title": "Catalog"},
		"links": [
			{"rel": "search", "href": "https://evil.example/search{?query}", "type": "application/opds+json", "templated": true},
			{"rel": "next", "href": "/next.json", "type": "application/opds+json"}
		]
	}`)
	badSearchPage, badSearchDropped, err := ParseOPDS2Page("cat1", "https://catalog.example/root", "root", badSearchRaw, allowed)
	if err != nil {
		t.Fatalf("ParseOPDS2Page disallowed search host failed page: %v", err)
	}
	if badSearchPage.Search != nil || badSearchDropped["evil.example"] != 1 || badSearchPage.NextCursor == "" {
		t.Fatalf("expected omitted Search + preserved NextCursor on empty page, got page=%+v dropped=%v", badSearchPage, badSearchDropped)
	}
}

func assertOPDS2BudgetCap(t *testing.T, allowed map[string]struct{}) {
	t.Helper()
	var groupPubs []map[string]any
	for i := range 250 {
		groupPubs = append(groupPubs, map[string]any{
			"metadata": map[string]any{"title": fmt.Sprintf("Inline %d", i)},
			"links":    []map[string]any{{"rel": opds2OpenAccessRel, "href": fmt.Sprintf("/g%d.epub", i), "type": epubMIME}},
		})
	}
	var topPubs []map[string]any
	for i := range 250 {
		topPubs = append(topPubs, map[string]any{
			"metadata": map[string]any{"title": fmt.Sprintf("Top %d", i)},
			"links":    []map[string]any{{"rel": opds2OpenAccessRel, "href": fmt.Sprintf("/t%d.epub", i), "type": epubMIME}},
		})
	}
	budgetRaw, err := json.Marshal(map[string]any{
		"metadata":     map[string]any{"title": "Budget"},
		"groups":       []map[string]any{{"metadata": map[string]any{"title": "G1"}, "publications": groupPubs}},
		"publications": topPubs,
	})
	if err != nil {
		t.Fatalf("marshal budget fixture: %v", err)
	}
	budgetPage, _, err := ParseOPDS2Page("cat1", "https://catalog.example/budget", "root", budgetRaw, allowed)
	if err != nil {
		t.Fatalf("ParseOPDS2Page budget: %v", err)
	}
	// G1 takes 1 top node + 200 inline children = 201, leaving 199 for top-level publications -> 200 top Nodes, 200 inline, total=400.
	if len(budgetPage.Nodes) != 200 || len(budgetPage.InlineGroups[0]) != 200 {
		t.Fatalf("expected (top=200, inline=200), got (%d, %d)", len(budgetPage.Nodes), len(budgetPage.InlineGroups[0]))
	}
}

func TestParseOPDS2PageBrowseSearchFacetsAndBudgets(t *testing.T) {
	allowed := map[string]struct{}{
		"catalog.example": {},
		"cdn.example":     {},
	}

	raw := []byte(`{
		"metadata": {"title": "Catalog"},
		"links": [
			{"rel": "search", "href": "/search{?query,author}", "type": "application/opds+json", "templated": true},
			{"rel": "next", "href": "https://catalog.example/opds?page=2", "type": "application/opds+json"}
		],
		"navigation": [
			{"title": "Popular", "href": "/popular.json", "type": "application/opds+json"},
			{"title": "HTML Skip", "href": "/about.html", "type": "text/html"},
			{"title": "Evil Skip", "href": "https://evil.example/x.json", "type": "application/json"}
		],
		"groups": [
			{
				"metadata": {"title": "Remote Self Takes Precedence"},
				"links": [{"rel": "self", "href": "/collections/featured.json", "type": "application/opds+json"}],
				"navigation": [{"title": "Inline Ignored", "href": "/ignored.json", "type": "application/opds+json"}]
			},
			{
				"metadata": {"title": "Inline Picks"},
				"navigation": [{"title": "Sub Nav", "href": "/subnav.json", "type": "application/opds+json"}],
				"publications": [
					{
						"metadata": {"title": "Inline Book", "author": "Author A", "language": "en_US"},
						"links": [
							{"rel": "http://opds-spec.org/acquisition/borrow", "href": "https://cdn.example/borrow.epub", "type": "application/epub+zip"},
							{"rel": "http://opds-spec.org/acquisition/open-access", "href": "https://cdn.example/inline.epub", "type": "application/epub+zip"}
						]
					}
				]
			},
			{
				"metadata": {"title": "Empty Inline Omitted"},
				"publications": [
					{
						"metadata": {"title": "Paid Book"},
						"links": [
							{"rel": "http://opds-spec.org/acquisition/open-access", "href": "https://cdn.example/paid.epub", "type": "application/epub+zip", "properties": {"price": {"value": 9.99}}},
							{"rel": "http://opds-spec.org/acquisition", "href": "https://cdn.example/indirect.epub", "type": "application/epub+zip", "properties": {"indirectAcquisition": [{"type": "text/html"}]}},
							{"rel": "http://opds-spec.org/acquisition", "href": "https://cdn.example/unavail.epub", "type": "application/epub+zip", "properties": {"availability": {"state": "unavailable"}}}
						]
					}
				]
			}
		],
		"publications": [
			{
				"metadata": {"title": "Top Book", "author": ["A1", {"name": "A2"}]},
				"links": [
					{"rel": "enclosure", "href": "https://cdn.example/top_advanced.epub", "type": "application/epub+zip"},
					{"rel": "http://opds-spec.org/acquisition", "href": "https://cdn.example/top.epub", "type": "application/epub+zip"}
				]
			}
		],
		"facets": [
			{
				"metadata": {"title": "Language"},
				"links": [
					{"rel": "self", "title": "English", "href": "https://catalog.example/opds?lang=en", "type": "application/opds+json", "properties": {"numberOfItems": 42}},
					{"title": "French", "href": "https://catalog.example/opds?lang=fr", "type": "application/json", "properties": {"active": true}}
				]
			}
		]
	}`)

	page, dropped, err := ParseOPDS2Page("cat1", "https://catalog.example/opds", "root", raw, allowed)
	if err != nil {
		t.Fatalf("ParseOPDS2Page browse: %v", err)
	}
	assertOPDS2BrowseResult(t, page, dropped)
	assertOPDS2SearchFlattenAndDisallowedHost(t, raw, allowed)
	assertOPDS2BudgetCap(t, allowed)
}

func TestOPDS2EditionDetailAndDisambiguation(t *testing.T) {
	t.Parallel()

	allowed := map[string]struct{}{"catalog.example": {}}
	raw := []byte(`{
		"metadata": {"title": "Classics"},
		"publications": [
			{
				"metadata": {
					"title": "A Christmas Carol",
					"subtitle": "Illustrated Edition",
					"author": "Charles Dickens",
					"illustrator": ["Arthur Rackham"],
					"publisher": "Heinemann",
					"published": "1915-01-01",
					"identifier": "urn:book:carol-rackham"
				},
				"links": [{"rel": "` + opds2OpenAccessRel + `", "type": "` + epubMIME + `", "href": "https://catalog.example/carol-1.epub"}]
			},
			{
				"metadata": {
					"title": "A Christmas Carol",
					"author": "Charles Dickens",
					"identifier": "urn:book:carol-a"
				},
				"links": [{"rel": "` + opds2OpenAccessRel + `", "type": "` + epubMIME + `", "href": "https://catalog.example/carol-2.epub"}]
			},
			{
				"metadata": {
					"title": "A Christmas Carol",
					"author": "Charles Dickens",
					"identifier": "urn:book:carol-b"
				},
				"links": [{"rel": "` + opds2OpenAccessRel + `", "type": "` + epubMIME + `", "href": "https://catalog.example/carol-3.epub"}]
			}
		]
	}`)

	page, _, err := ParseOPDS2Page("cat1", "https://catalog.example/feed", "root", raw, allowed)
	if err != nil {
		t.Fatalf("ParseOPDS2Page: %v", err)
	}
	if len(page.Nodes) != 3 {
		t.Fatalf("expected 3 nodes, got %d", len(page.Nodes))
	}
	first := page.Nodes[0]
	for _, want := range []string{"Illustrated Edition", "Illus. Arthur Rackham", "Heinemann", "1915"} {
		if !strings.Contains(first.EditionDetail, want) {
			t.Fatalf("first.EditionDetail = %q, want substring %q", first.EditionDetail, want)
		}
	}
	if page.Nodes[1].EditionDetail == "" || page.Nodes[2].EditionDetail == "" {
		t.Fatalf("expected colliding duplicates to receive non-empty EditionDetail, got %q and %q", page.Nodes[1].EditionDetail, page.Nodes[2].EditionDetail)
	}
	if page.Nodes[1].EditionDetail == page.Nodes[2].EditionDetail {
		t.Fatalf("expected colliding duplicates to have distinct EditionDetail, both were %q", page.Nodes[1].EditionDetail)
	}
}

func assertGutenbergGroupIDsAndNodes(t *testing.T) {
	t.Helper()
	ids, ok := ParseGutenbergGroupID("gutenberg-group/19337,24022,30368")
	if !ok || len(ids) != 3 || ids[0] != "19337" || ids[1] != "24022" || ids[2] != "30368" {
		t.Fatalf("ParseGutenbergGroupID valid = (%v, %v), want ([19337 24022 30368], true)", ids, ok)
	}
	for _, bad := range []string{"", "gutenberg-group/", "gutenberg-group/19337", "gutenberg-group/abc,123", "other/1,2"} {
		if _, ok := ParseGutenbergGroupID(bad); ok {
			t.Fatalf("ParseGutenbergGroupID(%q) unexpectedly succeeded", bad)
		}
	}

	nodes := BuildGutenbergBrowseNodes([]FeedItem{
		{WorkRef: "gutenberg/19337", Title: "A Christmas Carol", Subtitle: "Charles Dickens"},
		{WorkRef: "gutenberg/24022", Title: "A Christmas Carol", Subtitle: "Charles Dickens"},
		{WorkRef: "gutenberg/1342", Title: "Pride and Prejudice", Subtitle: "Jane Austen"},
	})
	if len(nodes) != 2 {
		t.Fatalf("BuildGutenbergBrowseNodes len = %d, want 2: %+v", len(nodes), nodes)
	}
	if nodes[0].Kind != "group" || nodes[0].ID != "gutenberg-group/19337,24022" || !strings.Contains(nodes[0].EditionDetail, "2 editions") {
		t.Fatalf("expected grouped node first, got %+v", nodes[0])
	}
	if nodes[1].Kind != "unit" || nodes[1].ID != "gutenberg/1342" {
		t.Fatalf("expected unique unit node second, got %+v", nodes[1])
	}
}

func assertGutenbergDetailParsing(t *testing.T) {
	t.Helper()
	detailXML := []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
<entry>
  <id>https://www.gutenberg.org/ebooks/24022.opds</id>
  <title>A Christmas Carol</title>
  <author><name>Charles Dickens</name></author>
  <language>en</language>
  <content type="xhtml">
    <div xmlns="http://www.w3.org/1999/xhtml">
      <p>Illustrator: Arthur Rackham</p>
      <p>Published: 1915</p>
      <p>Downloads: 420</p>
      <p>Category: Fiction</p>
    </div>
  </content>
  <link rel="http://opds-spec.org/acquisition" type="application/epub+zip" href="/ebooks/24022.epub3.images" length="999999"/>
  <link rel="http://opds-spec.org/acquisition" type="application/epub+zip" href="/ebooks/24022.epub.noimages" length="123456"/>
</entry>
</feed>`)

	detail, err := ParseGutenbergDetailOPDS("24022", detailXML)
	if err != nil {
		t.Fatalf("ParseGutenbergDetailOPDS: %v", err)
	}
	unit, ok := DetailToBrowseNode(detail)
	if !ok {
		t.Fatalf("DetailToBrowseNode returned ok=false for valid EPUB detail: %+v", detail)
	}
	if unit.ID != "gutenberg/24022" || unit.ByteSizeEstimate != 123456 || unit.Downloads != 420 {
		t.Fatalf("unexpected unit fields: %+v", unit)
	}
	for _, want := range []string{"Illus. Arthur Rackham", "1915", "420 downloads", "PG #24022"} {
		if !strings.Contains(unit.EditionDetail, want) {
			t.Fatalf("unit.EditionDetail = %q, want substring %q", unit.EditionDetail, want)
		}
	}

	soundXML := []byte(`<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
<entry>
  <id>https://www.gutenberg.org/ebooks/19505.opds</id>
  <title>A Christmas Carol</title>
  <content type="xhtml">
    <div xmlns="http://www.w3.org/1999/xhtml">
      <p>Category: Sound</p>
    </div>
  </content>
  <link rel="http://opds-spec.org/acquisition" type="audio/mpeg" href="/files/19505/audio.mp3" length="500000"/>
</entry>
</feed>`)

	soundDetail, err := ParseGutenbergDetailOPDS("19505", soundXML)
	if err != nil {
		t.Fatalf("ParseGutenbergDetailOPDS sound: %v", err)
	}
	if _, ok := DetailToBrowseNode(soundDetail); ok {
		t.Fatalf("expected Category: Sound / non-EPUB detail to be filtered out")
	}
}

func TestGutenbergGroupAndDetailParsing(t *testing.T) {
	t.Parallel()
	assertGutenbergGroupIDsAndNodes(t)
	assertGutenbergDetailParsing(t)
}
