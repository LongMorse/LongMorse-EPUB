// Package opds2 implements standalone OPDS 2.0 JSON feed decoding and
// query-restricted RFC 6570 search template parsing and expansion.
package opds2

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"slices"
	"strings"
)

var (
	// ErrInvalidFeed indicates the payload is not a valid OPDS 2.0 JSON object.
	ErrInvalidFeed = errors.New("invalid OPDS 2.0 feed JSON")
	// ErrUnsupportedTemplate indicates an invalid or non-query RFC 6570 search template.
	ErrUnsupportedTemplate = errors.New("unsupported or invalid OPDS 2.0 search template")
)

// StringOrSlice decodes a JSON string or array of strings into trimmed non-empty values.
type StringOrSlice []string

// UnmarshalJSON implements json.Unmarshaler for polymorphic string or []string fields.
func (s *StringOrSlice) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = nil
		return nil
	}
	if trimmed[0] == '"' {
		var single string
		if err := json.Unmarshal(trimmed, &single); err != nil {
			return err
		}
		if v := strings.TrimSpace(single); v != "" {
			*s = StringOrSlice{v}
		} else {
			*s = nil
		}
		return nil
	}
	var many []string
	if err := json.Unmarshal(trimmed, &many); err != nil {
		return err
	}
	out := make([]string, 0, len(many))
	for _, item := range many {
		if v := strings.TrimSpace(item); v != "" {
			out = append(out, v)
		}
	}
	*s = out
	return nil
}

// ContainsFold reports whether any item matches target case-insensitively.
func (s StringOrSlice) ContainsFold(target string) bool {
	for _, item := range s {
		if strings.EqualFold(item, target) {
			return true
		}
	}
	return false
}

// First returns the first non-empty entry or "".
func (s StringOrSlice) First() string {
	if len(s) == 0 {
		return ""
	}
	return s[0]
}

// LocalizedText decodes an OPDS 2.0 string or language-keyed map ({"en": "..."}).
type LocalizedText struct {
	single string
	byLang map[string]string
}

// UnmarshalJSON implements json.Unmarshaler for string or map[string]string.
func (t *LocalizedText) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*t = LocalizedText{}
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*t = LocalizedText{single: strings.TrimSpace(s)}
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(trimmed, &m); err != nil {
		return err
	}
	*t = LocalizedText{byLang: m}
	return nil
}

// String resolves localized text using priority: "en" -> "und" -> lexicographically first key.
func (t LocalizedText) String() string {
	if t.single != "" {
		return t.single
	}
	if len(t.byLang) == 0 {
		return ""
	}
	if v := strings.TrimSpace(t.byLang["en"]); v != "" {
		return v
	}
	if v := strings.TrimSpace(t.byLang["und"]); v != "" {
		return v
	}
	keys := make([]string, 0, len(t.byLang))
	for k := range t.byLang {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if v := strings.TrimSpace(t.byLang[k]); v != "" {
			return v
		}
	}
	return ""
}

// Contributor models an OPDS 2.0 author/contributor entry.
type Contributor struct {
	Name   LocalizedText `json:"name"`
	SortAs string        `json:"sortAs,omitempty"`
}

// Contributors decodes a single contributor string, contributor object, or mixed array.
type Contributors []Contributor

// UnmarshalJSON implements json.Unmarshaler for polymorphic contributor values.
func (c *Contributors) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*c = nil
		return nil
	}
	if trimmed[0] == '[' {
		return c.unmarshalArray(trimmed)
	}
	one, ok, err := decodeSingleContributor(trimmed)
	if err != nil {
		return err
	}
	if !ok {
		*c = nil
		return nil
	}
	*c = []Contributor{one}
	return nil
}

func (c *Contributors) unmarshalArray(trimmed []byte) error {
	var rawItems []json.RawMessage
	if err := json.Unmarshal(trimmed, &rawItems); err != nil {
		return err
	}
	out := make([]Contributor, 0, len(rawItems))
	for _, raw := range rawItems {
		one, ok, err := decodeSingleContributor(raw)
		if err != nil {
			return err
		}
		if ok {
			out = append(out, one)
		}
	}
	*c = out
	return nil
}

func decodeSingleContributor(raw []byte) (Contributor, bool, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return Contributor{}, false, nil
	}
	if trimmed[0] == '"' {
		var name string
		if err := json.Unmarshal(trimmed, &name); err != nil {
			return Contributor{}, false, err
		}
		name = strings.TrimSpace(name)
		if name == "" {
			return Contributor{}, false, nil
		}
		return Contributor{Name: LocalizedText{single: name}}, true, nil
	}
	var obj Contributor
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return Contributor{}, false, err
	}
	if obj.Name.String() == "" {
		return Contributor{}, false, nil
	}
	return obj, true, nil
}

// Format joins non-empty contributor names with ", ".
func (c Contributors) Format() string {
	names := make([]string, 0, len(c))
	for _, entry := range c {
		if n := entry.Name.String(); n != "" {
			names = append(names, n)
		}
	}
	return strings.Join(names, ", ")
}

// LinkAvailability represents an OPDS 2.0 availability block inside link properties.
type LinkAvailability struct {
	State string `json:"state"`
}

// LinkProperties holds optional OPDS 2.0 link metadata.
type LinkProperties struct {
	IndirectAcquisition []json.RawMessage `json:"indirectAcquisition,omitempty"`
	Price               json.RawMessage   `json:"price,omitempty"`
	Availability        *LinkAvailability `json:"availability,omitempty"`
	Active              *bool             `json:"active,omitempty"`
	NumberOfItems       *int              `json:"numberOfItems,omitempty"`
}

// Link models an OPDS 2.0 link object.
type Link struct {
	Href       string          `json:"href"`
	Type       string          `json:"type,omitempty"`
	Rel        StringOrSlice   `json:"rel,omitempty"`
	Title      string          `json:"title,omitempty"`
	Templated  bool            `json:"templated,omitempty"`
	Properties *LinkProperties `json:"properties,omitempty"`
}

// Metadata models OPDS 2.0 feed, group, publication, or facet metadata.
type Metadata struct {
	Title         LocalizedText `json:"title"`
	Subtitle      LocalizedText `json:"subtitle,omitempty"`
	Author        Contributors  `json:"author,omitempty"`
	Translator    Contributors  `json:"translator,omitempty"`
	Illustrator   Contributors  `json:"illustrator,omitempty"`
	Editor        Contributors  `json:"editor,omitempty"`
	Publisher     Contributors  `json:"publisher,omitempty"`
	Published     string        `json:"published,omitempty"`
	Identifier    string        `json:"identifier,omitempty"`
	Language      StringOrSlice `json:"language,omitempty"`
	NumberOfItems *int          `json:"numberOfItems,omitempty"`
	ItemsPerPage  *int          `json:"itemsPerPage,omitempty"`
	CurrentPage   *int          `json:"currentPage,omitempty"`
}

// Publication models an OPDS 2.0 publication entry.
type Publication struct {
	Metadata Metadata `json:"metadata"`
	Links    []Link   `json:"links,omitempty"`
}

// Group models an OPDS 2.0 group collection.
type Group struct {
	Metadata     Metadata      `json:"metadata"`
	Links        []Link        `json:"links,omitempty"`
	Navigation   []Link        `json:"navigation,omitempty"`
	Publications []Publication `json:"publications,omitempty"`
}

// FacetGroup models an OPDS 2.0 facet group.
type FacetGroup struct {
	Metadata Metadata `json:"metadata"`
	Links    []Link   `json:"links,omitempty"`
}

// Feed models a decoded OPDS 2.0 catalog, navigation, publication, or search feed.
type Feed struct {
	Metadata     Metadata      `json:"metadata"`
	Links        []Link        `json:"links,omitempty"`
	Navigation   []Link        `json:"navigation,omitempty"`
	Groups       []Group       `json:"groups,omitempty"`
	Publications []Publication `json:"publications,omitempty"`
	Facets       []FacetGroup  `json:"facets,omitempty"`
}

// ParseFeed decodes raw JSON bytes into a Feed, validating that it is a single JSON object.
func ParseFeed(raw []byte) (Feed, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return Feed{}, fmt.Errorf("%w: root must be a JSON object", ErrInvalidFeed)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	var feed Feed
	if err := dec.Decode(&feed); err != nil {
		return Feed{}, fmt.Errorf("%w: %w", ErrInvalidFeed, err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return Feed{}, fmt.Errorf("%w: trailing JSON content", ErrInvalidFeed)
	}
	return feed, nil
}

// IsJSONOrOPDSMediaType reports whether rawType is empty, application/opds+json,
// application/json, or any structured +json media type.
func IsJSONOrOPDSMediaType(rawType string) bool {
	trimmed := strings.TrimSpace(rawType)
	if trimmed == "" {
		return true
	}
	mediaType, _, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return false
	}
	lower := strings.ToLower(mediaType)
	return lower == "application/opds+json" ||
		lower == "application/json" ||
		strings.HasSuffix(lower, "+json")
}

// FindSearchLink selects the first top-level links[rel=search] entry that is
// templated and declares an OPDS/JSON (or empty) media type, skipping XML links.
func FindSearchLink(feed Feed) (Link, bool) {
	for _, ln := range feed.Links {
		if !ln.Templated || !ln.Rel.ContainsFold("search") {
			continue
		}
		if !IsJSONOrOPDSMediaType(ln.Type) {
			continue
		}
		if strings.TrimSpace(ln.Href) == "" {
			continue
		}
		return ln, true
	}
	return Link{}, false
}
