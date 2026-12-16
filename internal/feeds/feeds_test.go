package feeds

import (
	"errors"
	"fmt"
	"testing"
)

func TestCursorsAndGutenbergURLBuilders(t *testing.T) {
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
