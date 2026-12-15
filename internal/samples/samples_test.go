package samples

import (
	"archive/zip"
	"bytes"
	"testing"
	"testing/fstest"

	samplesembed "github.com/LongMorse/LongMorse-EPUB/samples"
)

func buildTestEPUB(t *testing.T, opfPath, opfXML string) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	add := func(name, content string) {
		t.Helper()
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create %s: %v", name, err)
		}
		if _, err := w.Write([]byte(content)); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	add("META-INF/container.xml", `<?xml version="1.0"?><container version="1.0" xmlns="urn:oasis:names:tc:opendocument:xmlns:container"><rootfiles><rootfile full-path="`+opfPath+`" media-type="application/oebps-package+xml"/></rootfiles></container>`)
	add(opfPath, opfXML)
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

func TestLoadEmbeddedSamples(t *testing.T) {
	entries, err := Load(samplesembed.FS)
	if err != nil {
		t.Fatalf("Load(samplesembed.FS) failed: %v", err)
	}
	if len(entries) < 2 {
		t.Fatalf("expected at least 2 embedded samples, got %d", len(entries))
	}
	for _, e := range entries {
		if e.Title == "" || e.ID == "" || len(e.ArchiveBytes) == 0 {
			t.Fatalf("incomplete sample entry: %+v", e)
		}
	}
}

func TestLoadOPFRefinementsAndValidation(t *testing.T) {
	opf := `<?xml version="1.0" encoding="utf-8"?>
<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/" version="3.0">
  <metadata>
    <dc:title id="full">Full Composite Title</dc:title>
    <dc:title id="main">Main Work Title</dc:title>
    <meta refines="#main" property="title-type">main</meta>
    <dc:creator>Author One</dc:creator>
    <dc:creator>Author Two</dc:creator>
    <dc:language>en_GB</dc:language>
  </metadata>
</package>`
	epubBytes := buildTestEPUB(t, "EPUB/content.opf", opf)

	fsys := fstest.MapFS{
		".gitkeep":     {Data: []byte{}},
		"demo_1.epub":  {Data: epubBytes},
		"invalid.epub": {Data: []byte("not a zip")},
	}
	if _, err := Load(fsys); err == nil {
		t.Fatal("expected error for corrupt invalid.epub")
	}

	validFS := fstest.MapFS{
		".gitkeep":    {Data: []byte{}},
		"demo_1.epub": {Data: epubBytes},
	}
	entries, err := Load(validFS)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 entry, got %d", len(entries))
	}
	if entries[0].Title != "Main Work Title" {
		t.Fatalf("got title %q, want Main Work Title", entries[0].Title)
	}
	if entries[0].Subtitle != "Author One, Author Two" {
		t.Fatalf("got subtitle %q", entries[0].Subtitle)
	}
	if entries[0].Language != "en-GB" {
		t.Fatalf("got language %q, want en-GB", entries[0].Language)
	}
}

func TestLoadRejectsInvalidMetadataOrSlug(t *testing.T) {
	t.Run("bad slug", func(t *testing.T) {
		if _, err := Load(fstest.MapFS{"Bad Slug.epub": {Data: []byte("x")}}); err == nil {
			t.Fatal("expected bad slug error")
		}
	})

	t.Run("empty dc:title", func(t *testing.T) {
		opf := `<package xmlns="http://www.idpf.org/2007/opf" xmlns:dc="http://purl.org/dc/elements/1.1/"><metadata><dc:title>   </dc:title></metadata></package>`
		epubBytes := buildTestEPUB(t, "content.opf", opf)
		if _, err := Load(fstest.MapFS{"empty-title.epub": {Data: epubBytes}}); err == nil {
			t.Fatal("expected empty title error")
		}
	})

	t.Run("path traversal rootfile", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		w, err := zw.Create("META-INF/container.xml")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(`<container><rootfiles><rootfile full-path="../secret.opf" media-type="application/oebps-package+xml"/></rootfiles></container>`)); err != nil {
			t.Fatal(err)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(fstest.MapFS{"escape.epub": {Data: buf.Bytes()}}); err == nil {
			t.Fatal("expected path traversal rejection")
		}
	})
}
