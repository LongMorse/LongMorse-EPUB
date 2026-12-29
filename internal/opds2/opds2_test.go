package opds2

import (
	"errors"
	"strings"
	"testing"
)

func TestParseFeedPolymorphicFieldsAndSearchSelection(t *testing.T) {
	raw := []byte(`{
		"metadata": {
			"title": {"fr": "Catalogue", "en": "Catalog Root", "und": "Fallback"},
			"author": "Ignored Root",
			"language": "en"
		},
		"links": [
			{"rel": "self", "href": "/opds/root.json", "type": "application/opds+json"},
			{"rel": "search", "href": "/opensearch.xml", "type": "application/opensearchdescription+xml", "templated": true},
			{"rel": ["search", "alternate"], "href": "search{?query,author_name,language}", "type": "application/opds+json", "templated": true}
		],
		"publications": [
			{
				"metadata": {
					"title": {"es": "Libro", "und": "Fallback Title"},
					"author": [
						"Author One",
						{"name": {"en": "Author Two", "de": "Autor Zwei"}},
						{"name": ""}
					],
					"language": ["en", "fr"]
				},
				"links": [
					{
						"rel": "http://opds-spec.org/acquisition/open-access",
						"href": "/books/1.epub",
						"type": "application/epub+zip"
					}
				]
			}
		],
		"facets": [
			{
				"metadata": {"title": "Language", "numberOfItems": 2},
				"links": [
					{"rel": "self", "href": "/opds/root.json?lang=en", "title": "English", "properties": {"numberOfItems": 12, "active": true}}
				]
			}
		]
	}`)

	feed, err := ParseFeed(raw)
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}
	if got := feed.Metadata.Title.String(); got != "Catalog Root" {
		t.Fatalf("root title = %q, want Catalog Root", got)
	}
	if len(feed.Publications) != 1 {
		t.Fatalf("publications len = %d", len(feed.Publications))
	}
	pub := feed.Publications[0]
	if got := pub.Metadata.Title.String(); got != "Fallback Title" {
		t.Fatalf("pub title = %q, want Fallback Title", got)
	}
	if got := pub.Metadata.Author.Format(); got != "Author One, Author Two" {
		t.Fatalf("pub authors = %q", got)
	}
	if got := pub.Metadata.Language.First(); got != "en" {
		t.Fatalf("pub language = %q", got)
	}
	if !pub.Links[0].Rel.ContainsFold("http://opds-spec.org/acquisition/open-access") {
		t.Fatalf("unexpected rel: %+v", pub.Links[0].Rel)
	}

	// Search selection must skip XML opensearch link and choose OPDS JSON search link.
	searchLink, ok := FindSearchLink(feed)
	if !ok || searchLink.Href != "search{?query,author_name,language}" {
		t.Fatalf("FindSearchLink = (%+v, %v)", searchLink, ok)
	}
}

func TestLocalizedTextLexicographicFallback(t *testing.T) {
	raw := []byte(`{"metadata":{"title":{"zz":"Zulu","aa":"Alpha","bb":"   "}}}`)
	feed, err := ParseFeed(raw)
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}
	if got := feed.Metadata.Title.String(); got != "Alpha" {
		t.Fatalf("LocalizedText fallback = %q, want Alpha", got)
	}
}

func TestParseFeedRejectsInvalidInputs(t *testing.T) {
	cases := []string{
		``,
		`[]`,
		`null`,
		`{"metadata":{"title":"ok"}}{"trailing":1}`,
		`{bad json`,
	}
	for i, c := range cases {
		if _, err := ParseFeed([]byte(c)); !errors.Is(err, ErrInvalidFeed) {
			t.Fatalf("case %d (%q): expected ErrInvalidFeed, got %v", i, c, err)
		}
	}
}

func assertRelativeSearchTemplate(t *testing.T, finalURL string) {
	t.Helper()
	tmpl, err := ParseSearchTemplate("search{?searchTerms,author_name,published_year}", finalURL)
	if err != nil {
		t.Fatalf("ParseSearchTemplate: %v", err)
	}
	if tmpl.BaseURL != "https://catalog.example/opds/v2/search" {
		t.Fatalf("BaseURL = %q", tmpl.BaseURL)
	}
	if tmpl.QueryParam != "searchTerms" {
		t.Fatalf("QueryParam = %q, want searchTerms", tmpl.QueryParam)
	}
	if len(tmpl.Fields) != 2 || tmpl.Fields[0].Label != "Author Name" || tmpl.Fields[1].Label != "Published Year" {
		t.Fatalf("Fields = %+v", tmpl.Fields)
	}

	expanded, err := tmpl.Expand("", map[string]string{"author_name": "Jane Austen"})
	if err != nil {
		t.Fatalf("Expand: %v", err)
	}
	if expanded != "https://catalog.example/opds/v2/search?author_name=Jane+Austen" {
		t.Fatalf("expanded filter-only = %q", expanded)
	}

	expanded, err = tmpl.Expand("emma", map[string]string{"author_name": "Jane Austen"})
	if err != nil {
		t.Fatalf("Expand: %v", err)
	}
	if expanded != "https://catalog.example/opds/v2/search?searchTerms=emma&author_name=Jane+Austen" {
		t.Fatalf("expanded combined = %q", expanded)
	}
}

func assertQueryParamPriority(t *testing.T, finalURL string) {
	t.Helper()
	tmpl, err := ParseSearchTemplate("/find{?title,searchTerms,query}", finalURL)
	if err != nil {
		t.Fatalf("ParseSearchTemplate: %v", err)
	}
	if tmpl.QueryParam != "query" {
		t.Fatalf("QueryParam = %q, want query", tmpl.QueryParam)
	}
	if len(tmpl.Fields) != 2 || tmpl.Fields[0].Name != "title" || tmpl.Fields[1].Name != "searchTerms" {
		t.Fatalf("Fields = %+v", tmpl.Fields)
	}

	tmplFirst, err := ParseSearchTemplate("/find{?term,author}", finalURL)
	if err != nil {
		t.Fatalf("ParseSearchTemplate: %v", err)
	}
	if tmplFirst.QueryParam != "term" {
		t.Fatalf("QueryParam = %q, want term", tmplFirst.QueryParam)
	}
}

func assertStaticAndInlineTemplates(t *testing.T, finalURL string) {
	t.Helper()
	tmplAmp, err := ParseSearchTemplate("/search?format=opds&page=1{&query,author}", finalURL)
	if err != nil {
		t.Fatalf("ParseSearchTemplate {&...}: %v", err)
	}
	gotAmp, err := tmplAmp.Expand("moby", map[string]string{"author": "Melville"})
	if err != nil {
		t.Fatalf("Expand: %v", err)
	}
	if gotAmp != "https://catalog.example/search?format=opds&page=1&query=moby&author=Melville" {
		t.Fatalf("gotAmp = %q", gotAmp)
	}

	tmplInline, err := ParseSearchTemplate("?q={query}&lang={language}", finalURL)
	if err != nil {
		t.Fatalf("ParseSearchTemplate inline: %v", err)
	}
	gotInline, err := tmplInline.Expand("whale", map[string]string{"language": "en"})
	if err != nil {
		t.Fatalf("Expand inline: %v", err)
	}
	if gotInline != "https://catalog.example/opds/v2/root.json?q=whale&lang=en" {
		t.Fatalf("gotInline = %q", gotInline)
	}
}

func assertUnsafeTemplatesRejected(t *testing.T, finalURL string) {
	t.Helper()
	badTemplates := []string{
		"",
		"https://catalog.example/search?q=1 2{&query}",
		"https://{host}/search{?query}",
		"/books/{id}{?query}",
		"/search{+query}",
		"/search{#frag}",
		"/search{/path}",
		"/search{.ext}",
		"/search{;matrix}",
		"/search{?query:10}",
		"/search{?query*}",
		"/search{?bad-name}",
		"/search{?query",
		"/search?q={query}#frag{bar}",
		"/search?{query}=1",
		"/search?q={query}/extra",
	}
	for _, bad := range badTemplates {
		if _, err := ParseSearchTemplate(bad, finalURL); !errors.Is(err, ErrUnsupportedTemplate) {
			t.Fatalf("expected ErrUnsupportedTemplate for %q, got %v", bad, err)
		}
	}

	tmpl, err := ParseSearchTemplate("/search{?query,author}", finalURL)
	if err != nil {
		t.Fatalf("ParseSearchTemplate: %v", err)
	}
	if _, err := tmpl.Expand("abc", map[string]string{"unknown": "x"}); !errors.Is(err, ErrUnsupportedTemplate) {
		t.Fatalf("expected unknown field error, got %v", err)
	}
	if _, err := tmpl.Expand("abc", map[string]string{"query": "dup"}); !errors.Is(err, ErrUnsupportedTemplate) {
		t.Fatalf("expected colliding field error, got %v", err)
	}
}

func assertTemplateVarLengthAndCap(t *testing.T, finalURL string) {
	t.Helper()
	longVar := strings.Repeat("a", 33)
	if _, err := ParseSearchTemplate("/search{?query,"+longVar+"}", finalURL); !errors.Is(err, ErrUnsupportedTemplate) {
		t.Fatalf("expected >32 char variable name rejection, got %v", err)
	}
	tmpl, err := ParseSearchTemplate("/search{?query,f1,f2,f3,f4,f5,f6,f7,f8,f9}", finalURL)
	if err != nil {
		t.Fatalf("ParseSearchTemplate: %v", err)
	}
	if len(tmpl.Fields) != 8 {
		t.Fatalf("expected 8 fields max, got %d", len(tmpl.Fields))
	}
}

func TestParseAndExpandSearchTemplate(t *testing.T) {
	const finalURL = "https://catalog.example/opds/v2/root.json"

	t.Run("relative query form preserves braces and derives field labels", func(t *testing.T) {
		assertRelativeSearchTemplate(t, finalURL)
	})
	t.Run("query param priority prefers query over searchTerms over first var", func(t *testing.T) {
		assertQueryParamPriority(t, finalURL)
	})
	t.Run("static query parameters with {&...} and inline key={var}", func(t *testing.T) {
		assertStaticAndInlineTemplates(t, finalURL)
	})
	t.Run("rejects unsafe RFC 6570 expressions and unknown/colliding expand fields", func(t *testing.T) {
		assertUnsafeTemplatesRejected(t, finalURL)
	})
	t.Run("rejects long variable name > 32 chars and caps fields at 8", func(t *testing.T) {
		assertTemplateVarLengthAndCap(t, finalURL)
	})
}

func TestParseFeedExtendedMetadata(t *testing.T) {
	t.Parallel()

	raw := []byte(`{
		"metadata": {"title": "Catalog"},
		"publications": [{
			"metadata": {
				"title": "A Christmas Carol",
				"subtitle": {"en": "A Ghost Story of Christmas"},
				"author": "Charles Dickens",
				"translator": [{"name": "Jane Trans"}],
				"illustrator": ["Arthur Rackham"],
				"editor": "John Editor",
				"publisher": {"name": "Chapman & Hall"},
				"published": "1843-12-19",
				"identifier": "urn:isbn:9780141389479"
			},
			"links": [{
				"rel": "http://opds-spec.org/acquisition/open-access",
				"type": "application/epub+zip",
				"href": "https://catalog.example/books/carol.epub"
			}]
		}]
	}`)

	feed, err := ParseFeed(raw)
	if err != nil {
		t.Fatalf("ParseFeed: %v", err)
	}
	if len(feed.Publications) != 1 {
		t.Fatalf("expected 1 publication, got %d", len(feed.Publications))
	}
	meta := feed.Publications[0].Metadata
	if got := meta.Subtitle.String(); got != "A Ghost Story of Christmas" {
		t.Fatalf("Subtitle = %q, want %q", got, "A Ghost Story of Christmas")
	}
	if len(meta.Translator) != 1 || meta.Translator[0].Name.String() != "Jane Trans" {
		t.Fatalf("Translator = %+v, want Jane Trans", meta.Translator)
	}
	if len(meta.Illustrator) != 1 || meta.Illustrator[0].Name.String() != "Arthur Rackham" {
		t.Fatalf("Illustrator = %+v, want Arthur Rackham", meta.Illustrator)
	}
	if len(meta.Editor) != 1 || meta.Editor[0].Name.String() != "John Editor" {
		t.Fatalf("Editor = %+v, want John Editor", meta.Editor)
	}
	if len(meta.Publisher) != 1 || meta.Publisher[0].Name.String() != "Chapman & Hall" {
		t.Fatalf("Publisher = %+v, want Chapman & Hall", meta.Publisher)
	}
	if meta.Published != "1843-12-19" {
		t.Fatalf("Published = %q, want 1843-12-19", meta.Published)
	}
	if meta.Identifier != "urn:isbn:9780141389479" {
		t.Fatalf("Identifier = %q, want urn:isbn:9780141389479", meta.Identifier)
	}
}
