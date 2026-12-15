// Package samples loads and parses embedded public-domain sample EPUBs.
package samples

import (
	"archive/zip"
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
)

const (
	maxSampleBytes       = 52_428_800 // 50 MiB
	maxContainerXMLBytes = 65_536     // 64 KiB
	maxOPFXMLBytes       = 4_194_304  // 4 MiB
	dcNamespace          = "http://purl.org/dc/elements/1.1/"
)

var (
	sampleFilenameRe = regexp.MustCompile(`^([a-z0-9][a-z0-9_-]*)\.epub$`)
	bcp47Re          = regexp.MustCompile(`^[a-zA-Z]{2,3}(?:-[a-zA-Z0-9]{2,8})*$`)
)

// Entry represents a validated embedded sample EPUB archive and its OPF metadata.
type Entry struct {
	Slug             string
	ID               string
	Title            string
	Subtitle         string
	Language         string
	ByteSizeEstimate int
	ArchiveBytes     []byte
}

// Load discovers, validates, and parses all embedded `.epub` files in fsys.
func Load(fsys fs.FS) ([]Entry, error) {
	dirEntries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("read embedded samples directory: %w", err)
	}

	seenSlugs := make(map[string]struct{})
	out := make([]Entry, 0, len(dirEntries))

	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(strings.ToLower(de.Name()), ".epub") {
			continue
		}
		m := sampleFilenameRe.FindStringSubmatch(de.Name())
		if m == nil {
			return nil, fmt.Errorf("invalid sample filename %q: must match ^[a-z0-9][a-z0-9_-]*\\.epub$", de.Name())
		}
		slug := m[1]
		if _, exists := seenSlugs[slug]; exists {
			return nil, fmt.Errorf("duplicate sample slug %q", slug)
		}
		seenSlugs[slug] = struct{}{}

		entry, loadErr := loadSingleSample(fsys, de.Name(), slug)
		if loadErr != nil {
			return nil, fmt.Errorf("sample %q: %w", de.Name(), loadErr)
		}
		out = append(out, entry)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Title != out[j].Title {
			return out[i].Title < out[j].Title
		}
		return out[i].Slug < out[j].Slug
	})

	return out, nil
}

func loadSingleSample(fsys fs.FS, name, slug string) (Entry, error) {
	f, err := fsys.Open(name)
	if err != nil {
		return Entry{}, fmt.Errorf("open sample: %w", err)
	}
	defer f.Close() //nolint:errcheck // read-only embedded FS file

	rawBytes, err := io.ReadAll(io.LimitReader(f, maxSampleBytes+1))
	if err != nil {
		return Entry{}, fmt.Errorf("read sample: %w", err)
	}
	if len(rawBytes) > maxSampleBytes {
		return Entry{}, fmt.Errorf("exceeds %d byte sample size limit", maxSampleBytes)
	}

	zr, err := zip.NewReader(bytes.NewReader(rawBytes), int64(len(rawBytes)))
	if err != nil {
		return Entry{}, fmt.Errorf("invalid ZIP archive: %w", err)
	}

	fileMap := make(map[string]*zip.File, len(zr.File))
	for _, zf := range zr.File {
		fileMap[zf.Name] = zf
	}

	containerData, err := readZipEntryBounded(fileMap, "META-INF/container.xml", maxContainerXMLBytes)
	if err != nil {
		return Entry{}, err
	}
	opfPath, err := parseContainerOPFPath(containerData)
	if err != nil {
		return Entry{}, err
	}

	opfData, err := readZipEntryBounded(fileMap, opfPath, maxOPFXMLBytes)
	if err != nil {
		return Entry{}, err
	}
	meta, err := parseOPFMetadata(opfData)
	if err != nil {
		return Entry{}, err
	}

	return Entry{
		Slug:             slug,
		ID:               "samples/" + slug,
		Title:            meta.title,
		Subtitle:         meta.creators,
		Language:         meta.language,
		ByteSizeEstimate: len(rawBytes),
		ArchiveBytes:     rawBytes,
	}, nil
}

func readZipEntryBounded(files map[string]*zip.File, entryPath string, limit int64) ([]byte, error) {
	zf, ok := files[entryPath]
	if !ok {
		return nil, fmt.Errorf("missing ZIP entry %q", entryPath)
	}
	rc, err := zf.Open()
	if err != nil {
		return nil, fmt.Errorf("open ZIP entry %q: %w", entryPath, err)
	}
	defer rc.Close() //nolint:errcheck // zip reader close

	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read ZIP entry %q: %w", entryPath, err)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("ZIP entry %q exceeds %d byte XML limit", entryPath, limit)
	}
	return data, nil
}

func parseContainerOPFPath(data []byte) (string, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	var firstPath string
	var preferredPath string

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", fmt.Errorf("parse container.xml: %w", err)
		}
		fullPath, mediaType, ok := rootfileFromToken(tok)
		if !ok {
			continue
		}
		if firstPath == "" {
			firstPath = fullPath
		}
		if strings.EqualFold(mediaType, "application/oebps-package+xml") && preferredPath == "" {
			preferredPath = fullPath
		}
	}

	chosen := preferredPath
	if chosen == "" {
		chosen = firstPath
	}
	return cleanArchivePath(chosen)
}

func rootfileFromToken(tok xml.Token) (string, string, bool) {
	se, ok := tok.(xml.StartElement)
	if !ok || strings.ToLower(se.Name.Local) != "rootfile" {
		return "", "", false
	}
	fullPath, mediaType := extractRootfileAttrs(se.Attr)
	if fullPath == "" {
		return "", "", false
	}
	return fullPath, mediaType, true
}

func extractRootfileAttrs(attrs []xml.Attr) (string, string) {
	var fullPath, mediaType string
	for _, a := range attrs {
		switch strings.ToLower(a.Name.Local) {
		case "full-path":
			fullPath = strings.TrimSpace(a.Value)
		case "media-type":
			mediaType = strings.TrimSpace(a.Value)
		}
	}
	return fullPath, mediaType
}

func cleanArchivePath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("container.xml missing rootfile full-path")
	}
	if strings.ContainsAny(raw, "\\\x00") {
		return "", fmt.Errorf("invalid characters in OPF path %q", raw)
	}
	decoded, err := url.PathUnescape(raw)
	if err != nil {
		return "", fmt.Errorf("invalid percent-encoding in OPF path %q: %w", raw, err)
	}
	if strings.HasPrefix(decoded, "/") || strings.ContainsAny(decoded, "\\\x00") {
		return "", fmt.Errorf("absolute or invalid OPF path %q", decoded)
	}
	cleaned := path.Clean(decoded)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("OPF path escapes archive root: %q", decoded)
	}
	return cleaned, nil
}

type opfMeta struct {
	title    string
	creators string
	language string
}

type opfTitleCandidate struct {
	id   string
	text string
}

type opfCollector struct {
	titles       []opfTitleCandidate
	mainTitleIDs map[string]struct{}
	creators     []string
	languages    []string
}

func parseOPFMetadata(data []byte) (opfMeta, error) {
	dec := xml.NewDecoder(bytes.NewReader(data))
	col := opfCollector{
		mainTitleIDs: make(map[string]struct{}),
	}
	inMetadata := false

	for {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return opfMeta{}, fmt.Errorf("parse OPF XML: %w", err)
		}
		var stepErr error
		inMetadata, stepErr = col.stepToken(dec, tok, inMetadata)
		if stepErr != nil {
			return opfMeta{}, stepErr
		}
	}

	title := col.resolveTitle()
	if title == "" {
		return opfMeta{}, fmt.Errorf("OPF metadata missing non-empty dc:title")
	}

	return opfMeta{
		title:    title,
		creators: strings.Join(col.creators, ", "),
		language: col.resolveLanguage(),
	}, nil
}

func (c *opfCollector) stepToken(dec *xml.Decoder, tok xml.Token, inMetadata bool) (bool, error) {
	switch t := tok.(type) {
	case xml.StartElement:
		local := strings.ToLower(t.Name.Local)
		if local == "metadata" {
			return true, nil
		}
		if !inMetadata {
			return false, nil
		}
		return true, c.handleMetadataStart(dec, t, local)
	case xml.EndElement:
		if strings.ToLower(t.Name.Local) == "metadata" {
			return false, nil
		}
	}
	return inMetadata, nil
}

func (c *opfCollector) resolveLanguage() string {
	for _, rawLang := range c.languages {
		normalized := strings.ReplaceAll(strings.TrimSpace(rawLang), "_", "-")
		if bcp47Re.MatchString(normalized) {
			return normalized
		}
	}
	return "en"
}

func (c *opfCollector) handleMetadataStart(dec *xml.Decoder, se xml.StartElement, local string) error {
	if local == "meta" {
		return c.handleMetaElement(dec, se)
	}
	if se.Name.Space != dcNamespace && se.Name.Space != "" {
		return nil
	}
	if local != "title" && local != "creator" && local != "language" {
		return nil
	}
	var text string
	if err := dec.DecodeElement(&text, &se); err != nil {
		return fmt.Errorf("decode dc:%s: %w", local, err)
	}
	clean := collapseWhitespace(text)
	if clean == "" {
		return nil
	}
	c.recordDCField(local, se.Attr, clean)
	return nil
}

func (c *opfCollector) handleMetaElement(dec *xml.Decoder, se xml.StartElement) error {
	refines := attrValue(se.Attr, "refines")
	prop := attrValue(se.Attr, "property")
	var text string
	if err := dec.DecodeElement(&text, &se); err != nil {
		return fmt.Errorf("decode OPF meta: %w", err)
	}
	if prop == "title-type" && strings.EqualFold(collapseWhitespace(text), "main") && strings.HasPrefix(refines, "#") {
		c.mainTitleIDs[strings.TrimPrefix(refines, "#")] = struct{}{}
	}
	return nil
}

func (c *opfCollector) recordDCField(local string, attrs []xml.Attr, clean string) {
	switch local {
	case "title":
		c.titles = append(c.titles, opfTitleCandidate{id: attrValue(attrs, "id"), text: clean})
	case "creator":
		c.creators = append(c.creators, clean)
	case "language":
		c.languages = append(c.languages, clean)
	}
}

func (c *opfCollector) resolveTitle() string {
	for _, cand := range c.titles {
		if cand.id != "" {
			if _, ok := c.mainTitleIDs[cand.id]; ok {
				return cand.text
			}
		}
	}
	if len(c.titles) > 0 {
		return c.titles[0].text
	}
	return ""
}

func attrValue(attrs []xml.Attr, local string) string {
	for _, a := range attrs {
		if strings.EqualFold(a.Name.Local, local) {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
