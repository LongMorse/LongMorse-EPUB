package opds2

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxTemplateFields     = 8
	maxTemplateLabelRunes = 64
)

var templateVarNameRe = regexp.MustCompile(`^[a-zA-Z0-9_]{1,32}$`)

// TemplateField describes an optional user-facing search parameter derived from a template.
type TemplateField struct {
	Name  string
	Label string
}

type queryParamSlot struct {
	key     string
	varName string
	static  string
}

// SearchTemplate represents a parsed query-restricted RFC 6570 URI template.
type SearchTemplate struct {
	RawHref    string
	BaseURL    string
	QueryParam string
	Variables  []string
	Fields     []TemplateField

	slots []queryParamSlot
}

// ParseSearchTemplate parses an OPDS 2.0 search href template against finalURL.
// Only query-position templates ({?a,b}, {&a,b}, and key={var}) are permitted.
func ParseSearchTemplate(rawHref, finalURL string) (SearchTemplate, error) {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" || hasControlOrSpace(trimmed) {
		return SearchTemplate{}, fmt.Errorf("%w: empty or whitespace template", ErrUnsupportedTemplate)
	}
	withoutFrag, err := stripValidateFragment(trimmed)
	if err != nil {
		return SearchTemplate{}, err
	}
	prefixRaw, queryTemplate, err := splitPrefixAndQueryTemplate(withoutFrag)
	if err != nil {
		return SearchTemplate{}, err
	}
	baseURL, err := resolveTemplateBase(prefixRaw, finalURL)
	if err != nil {
		return SearchTemplate{}, err
	}
	slots, vars, err := parseQueryTemplateExprs(queryTemplate)
	if err != nil {
		return SearchTemplate{}, err
	}
	if len(vars) == 0 {
		return SearchTemplate{}, fmt.Errorf("%w: search template defines no variables", ErrUnsupportedTemplate)
	}
	queryParam := selectQueryParam(vars)
	fields := deriveTemplateFields(vars, queryParam)

	return SearchTemplate{
		RawHref:    trimmed,
		BaseURL:    baseURL,
		QueryParam: queryParam,
		Variables:  vars,
		Fields:     fields,
		slots:      slots,
	}, nil
}

func stripValidateFragment(raw string) (string, error) {
	fragIdx := strings.IndexByte(raw, '#')
	if fragIdx < 0 {
		return raw, nil
	}
	if strings.ContainsAny(raw[fragIdx:], "{}") {
		return "", fmt.Errorf("%w: fragment expressions disallowed", ErrUnsupportedTemplate)
	}
	return raw[:fragIdx], nil
}

func splitPrefixAndQueryTemplate(raw string) (string, string, error) {
	firstBrace := strings.IndexByte(raw, '{')
	if firstBrace < 0 {
		return "", "", fmt.Errorf("%w: missing template variables", ErrUnsupportedTemplate)
	}
	if strings.Contains(raw[:firstBrace], "}") {
		return "", "", fmt.Errorf("%w: unmatched closing brace", ErrUnsupportedTemplate)
	}
	qMark := strings.IndexByte(raw[:firstBrace], '?')
	if qMark < 0 {
		if !strings.HasPrefix(raw[firstBrace:], "{?") {
			return "", "", fmt.Errorf("%w: non-query template expression", ErrUnsupportedTemplate)
		}
		return raw[:firstBrace], raw[firstBrace:], nil
	}
	return raw[:qMark], raw[qMark+1:], nil
}

func resolveTemplateBase(prefixRaw, finalURL string) (string, error) {
	base, err := url.Parse(strings.TrimSpace(finalURL))
	if err != nil || base.Scheme == "" || base.Host == "" {
		return "", fmt.Errorf("%w: invalid final URL", ErrUnsupportedTemplate)
	}
	ref, err := url.Parse(prefixRaw)
	if err != nil {
		return "", fmt.Errorf("%w: invalid base prefix: %w", ErrUnsupportedTemplate, err)
	}
	resolved := base.ResolveReference(ref)
	resolved.RawQuery = ""
	resolved.Fragment = ""
	if resolved.Scheme == "" || resolved.Host == "" {
		return "", fmt.Errorf("%w: resolved template URL missing host", ErrUnsupportedTemplate)
	}
	return resolved.String(), nil
}

type slotCollector struct {
	slots    []queryParamSlot
	vars     []string
	seenVars map[string]struct{}
}

func (sc *slotCollector) addVar(key, varName string) error {
	if !templateVarNameRe.MatchString(varName) {
		return fmt.Errorf("%w: invalid variable name %q", ErrUnsupportedTemplate, varName)
	}
	sc.slots = append(sc.slots, queryParamSlot{key: key, varName: varName})
	if _, exists := sc.seenVars[varName]; !exists {
		sc.seenVars[varName] = struct{}{}
		sc.vars = append(sc.vars, varName)
	}
	return nil
}

func (sc *slotCollector) addStatic(key, val string) {
	sc.slots = append(sc.slots, queryParamSlot{key: key, static: val})
}

func parseQueryTemplateExprs(rawQuery string) ([]queryParamSlot, []string, error) {
	sc := &slotCollector{seenVars: make(map[string]struct{})}
	pos := 0
	for pos < len(rawQuery) {
		if rawQuery[pos] == '&' {
			pos++
			continue
		}
		if rawQuery[pos] == '{' {
			endRel := strings.IndexByte(rawQuery[pos:], '}')
			if endRel < 0 {
				return nil, nil, fmt.Errorf("%w: unclosed template expression", ErrUnsupportedTemplate)
			}
			if err := parseBracedQueryList(rawQuery[pos+1:pos+endRel], pos == 0, sc.addVar); err != nil {
				return nil, nil, err
			}
			pos += endRel + 1
			continue
		}
		segEnd := nextQuerySegmentEnd(rawQuery, pos)
		if err := parseInlineQuerySegment(rawQuery[pos:segEnd], sc); err != nil {
			return nil, nil, err
		}
		pos = segEnd
	}
	return sc.slots, sc.vars, nil
}

func nextQuerySegmentEnd(rawQuery string, pos int) int {
	segEnd := len(rawQuery)
	if idx := strings.IndexByte(rawQuery[pos:], '&'); idx >= 0 {
		segEnd = min(segEnd, pos+idx)
	}
	if idx := strings.Index(rawQuery[pos:], "{&"); idx >= 0 {
		segEnd = min(segEnd, pos+idx)
	}
	return segEnd
}

func parseBracedQueryList(expr string, allowQuestion bool, onVar func(key, varName string) error) error {
	if expr == "" {
		return fmt.Errorf("%w: empty template expression", ErrUnsupportedTemplate)
	}
	op := expr[0]
	switch op {
	case '?':
		if !allowQuestion {
			return fmt.Errorf("%w: misplaced {?...} expression", ErrUnsupportedTemplate)
		}
	case '&':
	case '+', '#', '/', '.', ';':
		return fmt.Errorf("%w: unsupported RFC 6570 operator %q", ErrUnsupportedTemplate, op)
	default:
		return fmt.Errorf("%w: bare braced expression disallowed", ErrUnsupportedTemplate)
	}

	varList := expr[1:]
	if varList == "" || strings.ContainsAny(varList, "{}") {
		return fmt.Errorf("%w: malformed query variable list", ErrUnsupportedTemplate)
	}
	for _, rawName := range strings.Split(varList, ",") {
		if strings.ContainsAny(rawName, ":*") {
			return fmt.Errorf("%w: RFC 6570 modifiers unsupported", ErrUnsupportedTemplate)
		}
		if err := onVar(rawName, rawName); err != nil {
			return err
		}
	}
	return nil
}

func parseInlineQuerySegment(seg string, sc *slotCollector) error {
	if strings.ContainsAny(seg, "{}") {
		return parseInlineTemplatedParam(seg, sc)
	}
	return parseInlineStaticParam(seg, sc)
}

func parseInlineTemplatedParam(seg string, sc *slotCollector) error {
	eqIdx := strings.IndexByte(seg, '=')
	if eqIdx <= 0 {
		return fmt.Errorf("%w: query expression must be key={var}", ErrUnsupportedTemplate)
	}
	keyEncoded, valPart := seg[:eqIdx], seg[eqIdx+1:]
	if strings.ContainsAny(keyEncoded, "{}") {
		return fmt.Errorf("%w: dynamic query keys disallowed", ErrUnsupportedTemplate)
	}
	if len(valPart) < 3 || valPart[0] != '{' || valPart[len(valPart)-1] != '}' {
		return fmt.Errorf("%w: query value must be a single {var}", ErrUnsupportedTemplate)
	}
	inner := valPart[1 : len(valPart)-1]
	if strings.ContainsAny(inner, "{}+#/.;?&,*:") {
		return fmt.Errorf("%w: unsupported inline query expression %q", ErrUnsupportedTemplate, valPart)
	}
	key, err := url.QueryUnescape(keyEncoded)
	if err != nil || key == "" {
		return fmt.Errorf("%w: invalid query parameter key %q", ErrUnsupportedTemplate, keyEncoded)
	}
	return sc.addVar(key, inner)
}

func parseInlineStaticParam(seg string, sc *slotCollector) error {
	keyPart, valPart, hasEq := strings.Cut(seg, "=")
	key, err := url.QueryUnescape(keyPart)
	if err != nil || key == "" {
		return fmt.Errorf("%w: invalid static query parameter %q", ErrUnsupportedTemplate, seg)
	}
	if !hasEq {
		sc.addStatic(key, "")
		return nil
	}
	val, err := url.QueryUnescape(valPart)
	if err != nil {
		return fmt.Errorf("%w: invalid static query value %q", ErrUnsupportedTemplate, valPart)
	}
	sc.addStatic(key, val)
	return nil
}

func selectQueryParam(vars []string) string {
	for _, candidate := range []string{"query", "searchTerms"} {
		for _, v := range vars {
			if v == candidate {
				return v
			}
		}
	}
	return vars[0]
}

func deriveTemplateFields(vars []string, queryParam string) []TemplateField {
	var fields []TemplateField
	for _, v := range vars {
		if v == queryParam {
			continue
		}
		fields = append(fields, TemplateField{
			Name:  v,
			Label: deriveFieldLabel(v),
		})
		if len(fields) >= maxTemplateFields {
			break
		}
	}
	return fields
}

func deriveFieldLabel(name string) string {
	parts := strings.Fields(strings.ReplaceAll(name, "_", " "))
	for i, p := range parts {
		runes := []rune(strings.ToLower(p))
		if len(runes) > 0 {
			runes[0] = unicode.ToTitle(runes[0])
		}
		parts[i] = string(runes)
	}
	joined := strings.Join(parts, " ")
	if joined == "" {
		joined = name
	}
	return truncateRunes(joined, maxTemplateLabelRunes)
}

// Expand substitutes q and optional field values into the template while preserving static parameters.
func (t SearchTemplate) Expand(q string, fields map[string]string) (string, error) {
	if len(t.slots) == 0 || t.BaseURL == "" {
		return "", fmt.Errorf("%w: uninitialized search template", ErrUnsupportedTemplate)
	}
	if err := t.validateExpandFields(fields); err != nil {
		return "", err
	}
	var pairs []string
	for _, slot := range t.slots {
		if pair, ok := formatSlotPair(slot, t.QueryParam, q, fields); ok {
			pairs = append(pairs, pair)
		}
	}
	if len(pairs) == 0 {
		return t.BaseURL, nil
	}
	return t.BaseURL + "?" + strings.Join(pairs, "&"), nil
}

func (t SearchTemplate) validateExpandFields(fields map[string]string) error {
	allowedFields := make(map[string]struct{}, len(t.Fields))
	for _, f := range t.Fields {
		allowedFields[f.Name] = struct{}{}
	}
	for k := range fields {
		if k == t.QueryParam {
			return fmt.Errorf("%w: field %q collides with primary query parameter", ErrUnsupportedTemplate, k)
		}
		if _, ok := allowedFields[k]; !ok {
			return fmt.Errorf("%w: unknown search field %q", ErrUnsupportedTemplate, k)
		}
	}
	return nil
}

func formatSlotPair(slot queryParamSlot, queryParam, q string, fields map[string]string) (string, bool) {
	if slot.varName == "" {
		return url.QueryEscape(slot.key) + "=" + url.QueryEscape(slot.static), true
	}
	val := fields[slot.varName]
	if slot.varName == queryParam {
		val = q
	}
	if val == "" {
		return "", false
	}
	return url.QueryEscape(slot.key) + "=" + url.QueryEscape(val), true
}

func hasControlOrSpace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return strings.TrimSpace(s[:i])
		}
		count++
	}
	return s
}
