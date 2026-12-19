package feeds

import (
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/LongMorse/LongMorse-EPUB/internal/opds2"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

const (
	opds2MaxListNodes     = 200
	opds2MaxPageNodes     = 400
	opds2MaxFacetGroups   = 10
	opds2MaxFacetOptions  = 50
	opds2MaxGroupTitle    = 64
	opds2MaxFacetTitle    = 128
	opds2MaxEditionDetail = 256

	opds2OpenAccessRel = "http://opds-spec.org/acquisition/open-access"
)

type opds2Builder struct {
	feedID       string
	baseURL      *url.URL
	allowedHosts map[string]struct{}
	droppedHosts map[string]int
	navLinks     []NavLink
	seenTokens   map[string]struct{}
	items        []FeedItem
	seenWorkRefs map[string]struct{}
}

// ParseOPDS2Page converts an OPDS 2.0 JSON feed payload into a normalized Cached/Browse ParsedPage.
// parentPageKey selects browse mode ("root" or "n_<22hex>") vs search mode ("", flattening inline groups).
func ParseOPDS2Page(
	feedID string,
	finalURL string,
	parentPageKey string,
	raw []byte,
	allowedHosts map[string]struct{},
) (ParsedPage, map[string]int, error) {
	baseU, err := upstream.ValidateAllowedHTTPSURL(finalURL, allowedHosts)
	if err != nil {
		return ParsedPage{}, nil, err
	}
	doc, err := opds2.ParseFeed(raw)
	if err != nil {
		return ParsedPage{}, nil, err
	}

	b := &opds2Builder{
		feedID:       feedID,
		baseURL:      baseU,
		allowedHosts: allowedHosts,
		droppedHosts: make(map[string]int),
		seenTokens:   make(map[string]struct{}),
		seenWorkRefs: make(map[string]struct{}),
	}

	searchDesc := b.extractSearchDescriptor(doc)
	facets := b.buildFacets(doc.Facets)
	nextCursor := b.extractNextCursor(doc.Links)

	var nodes []BrowseNode
	var inlineGroups [][]BrowseNode
	if parentPageKey == "" {
		nodes = b.buildSearchNodes(doc)
	} else {
		nodes, inlineGroups = b.buildBrowseNodes(doc, parentPageKey)
	}

	if b.items == nil {
		b.items = make([]FeedItem, 0)
	}
	if nodes == nil {
		nodes = make([]BrowseNode, 0)
	}

	return ParsedPage{
		SchemaVersion: 1,
		Items:         b.items,
		NextCursor:    nextCursor,
		Nodes:         nodes,
		InlineGroups:  inlineGroups,
		Facets:        facets,
		NavLinks:      b.navLinks,
		CanonicalURL:  baseU.String(),
		Search:        searchDesc,
	}, b.droppedHosts, nil
}

func (b *opds2Builder) extractSearchDescriptor(doc opds2.Feed) *SearchDescriptor {
	link, ok := opds2.FindSearchLink(doc)
	if !ok {
		return nil
	}
	tmpl, err := opds2.ParseSearchTemplate(link.Href, b.baseURL.String())
	if err != nil {
		return nil
	}
	if _, err := upstream.ValidateAllowedHTTPSURL(tmpl.BaseURL, b.allowedHosts); err != nil {
		b.recordBlockError(err, tmpl.BaseURL)
		return nil
	}

	fields := make([]SearchField, 0, len(tmpl.Fields))
	sortedVars := slices.Clone(tmpl.Variables)
	slices.Sort(sortedVars)
	for _, f := range tmpl.Fields {
		fields = append(fields, SearchField{
			Name:  f.Name,
			Label: truncateRunes(f.Label, opds2MaxGroupTitle),
		})
	}
	canonical := tmpl.BaseURL + "|" + strings.Join(sortedVars, ",")
	return &SearchDescriptor{
		RawHref:              tmpl.RawHref,
		FinalURL:             b.baseURL.String(),
		CanonicalTemplateURL: canonical,
		QueryParam:           tmpl.QueryParam,
		Fields:               fields,
	}
}

func (b *opds2Builder) buildBrowseNodes(doc opds2.Feed, parentPageKey string) ([]BrowseNode, [][]BrowseNode) {
	topNodes := b.buildNavNodes(doc.Navigation, opds2MaxListNodes)
	var inlineGroups [][]BrowseNode

	for _, grp := range doc.Groups {
		if len(topNodes) >= opds2MaxListNodes {
			break
		}
		if remoteNode, ok := b.tryRemoteGroupNode(grp); ok {
			topNodes = append(topNodes, remoteNode)
			continue
		}
		children := b.buildGroupChildren(grp, opds2MaxListNodes)
		if len(children) == 0 {
			continue
		}
		groupIdx := len(inlineGroups)
		inlineGroups = append(inlineGroups, children)
		title := b.groupTitle(grp, groupIdx)
		id := fmt.Sprintf("g/%s/%s/%d", b.feedID, parentPageKey, groupIdx)
		topNodes = append(topNodes, newGroupNode(id, title))
	}

	inlineGroups, usedInline := trimInlineGroupsToBudget(topNodes, inlineGroups)
	topNodes = dropOrphanInlinePointers(topNodes, len(inlineGroups))

	pubBudget := min(opds2MaxListNodes-len(topNodes), opds2MaxPageNodes-len(topNodes)-usedInline)
	topNodes = append(topNodes, b.buildPublicationNodes(doc.Publications, pubBudget)...)
	topNodes = disambiguateDuplicateOPDS2Nodes(topNodes)
	for i := range inlineGroups {
		inlineGroups[i] = disambiguateDuplicateOPDS2Nodes(inlineGroups[i])
	}
	return topNodes, inlineGroups
}

func trimInlineGroupsToBudget(topNodes []BrowseNode, inlineGroups [][]BrowseNode) ([][]BrowseNode, int) {
	remaining := opds2MaxPageNodes - len(topNodes)
	if remaining <= 0 || len(inlineGroups) == 0 {
		return nil, 0
	}
	trimmed := make([][]BrowseNode, 0, len(inlineGroups))
	used := 0
	for _, children := range inlineGroups {
		if remaining <= 0 {
			break
		}
		take := min(len(children), remaining)
		trimmed = append(trimmed, children[:take])
		used += take
		remaining -= take
	}
	return trimmed, used
}

func dropOrphanInlinePointers(topNodes []BrowseNode, keptInlineCount int) []BrowseNode {
	if keptInlineCount < 0 {
		keptInlineCount = 0
	}
	out := make([]BrowseNode, 0, len(topNodes))
	inlineSeen := 0
	for _, n := range topNodes {
		if strings.HasPrefix(n.ID, "g/") {
			if inlineSeen >= keptInlineCount {
				continue
			}
			inlineSeen++
		}
		out = append(out, n)
	}
	return out
}

func (b *opds2Builder) buildSearchNodes(doc opds2.Feed) []BrowseNode {
	nodes := b.buildNavNodes(doc.Navigation, opds2MaxListNodes)
	for _, grp := range doc.Groups {
		if len(nodes) >= opds2MaxListNodes {
			break
		}
		if remoteNode, ok := b.tryRemoteGroupNode(grp); ok {
			nodes = append(nodes, remoteNode)
			continue
		}
		children := b.buildGroupChildren(grp, opds2MaxListNodes-len(nodes))
		nodes = append(nodes, children...)
	}
	remaining := min(opds2MaxListNodes-len(nodes), opds2MaxPageNodes-len(nodes))
	nodes = append(nodes, b.buildPublicationNodes(doc.Publications, remaining)...)
	return disambiguateDuplicateOPDS2Nodes(nodes)
}

func (b *opds2Builder) buildNavNodes(links []opds2.Link, limit int) []BrowseNode {
	if limit <= 0 {
		return nil
	}
	var out []BrowseNode
	for _, ln := range links {
		if len(out) >= limit {
			break
		}
		node, ok := b.navLinkToBrowseNode(ln, "page")
		if ok {
			out = append(out, node)
		}
	}
	return out
}

func (b *opds2Builder) tryRemoteGroupNode(grp opds2.Group) (BrowseNode, bool) {
	for _, ln := range grp.Links {
		if !ln.Rel.ContainsFold("self") {
			continue
		}
		if ln.Title == "" {
			ln.Title = grp.Metadata.Title.String()
		}
		if node, ok := b.navLinkToBrowseNode(ln, "group"); ok {
			return node, true
		}
	}
	return BrowseNode{}, false
}

func (b *opds2Builder) buildGroupChildren(grp opds2.Group, limit int) []BrowseNode {
	if limit <= 0 {
		return nil
	}
	children := b.buildNavNodes(grp.Navigation, limit)
	remaining := limit - len(children)
	children = append(children, b.buildPublicationNodes(grp.Publications, remaining)...)
	return children
}

func (b *opds2Builder) navLinkToBrowseNode(ln opds2.Link, kind string) (BrowseNode, bool) {
	if !opds2.IsJSONOrOPDSMediaType(ln.Type) {
		return BrowseNode{}, false
	}
	u, ok := b.resolveAllowed(ln.Href)
	if !ok {
		return BrowseNode{}, false
	}
	title := truncateUTF8(strings.TrimSpace(ln.Title), maxFieldBytes)
	if title == "" {
		title = "Collection"
	}
	token := b.registerNavToken(u.String(), kind)
	return newGroupNode(token, title), true
}

func (b *opds2Builder) groupTitle(grp opds2.Group, idx int) string {
	title := truncateUTF8(strings.TrimSpace(grp.Metadata.Title.String()), maxFieldBytes)
	if title == "" {
		return fmt.Sprintf("Section %d", idx+1)
	}
	return title
}

func newGroupNode(id, title string) BrowseNode {
	libFalse := false
	return BrowseNode{
		ID:           id,
		Kind:         "group",
		Title:        title,
		WorkID:       id,
		WorkTitle:    title,
		LibraryEntry: &libFalse,
	}
}

func (b *opds2Builder) buildPublicationNodes(pubs []opds2.Publication, limit int) []BrowseNode {
	var out []BrowseNode
	for _, pub := range pubs {
		item, ok := b.publicationToItem(pub)
		if !ok {
			continue
		}
		b.recordFeedItem(item)
		if len(out) < limit {
			out = append(out, feedItemToBrowseNode(item))
		}
	}
	return out
}

func (b *opds2Builder) publicationToItem(pub opds2.Publication) (FeedItem, bool) {
	title := truncateUTF8(strings.TrimSpace(pub.Metadata.Title.String()), maxFieldBytes)
	if title == "" {
		return FeedItem{}, false
	}
	best, ok := b.selectBestPublicationLink(pub.Links)
	if !ok {
		return FeedItem{}, false
	}
	author := truncateUTF8(pub.Metadata.Author.Format(), maxFieldBytes)
	itemKey := Sha256Hex(best.resolvedURL)[:24]
	return FeedItem{
		WorkRef:       b.feedID + "/" + itemKey,
		Title:         title,
		Subtitle:      author,
		Language:      normalizeBCP47(pub.Metadata.Language.First()),
		EditionDetail: buildOPDS2EditionDetail(pub, title, author),
		DirectEPUBURL: best.resolvedURL,
	}, true
}

func buildOPDS2EditionDetail(pub opds2.Publication, title, author string) string {
	var parts []string
	if sub := strings.TrimSpace(pub.Metadata.Subtitle.String()); sub != "" &&
		!strings.EqualFold(sub, title) && !strings.EqualFold(sub, author) {
		parts = append(parts, sub)
	}
	if tr := strings.TrimSpace(pub.Metadata.Translator.Format()); tr != "" && !strings.EqualFold(tr, author) {
		parts = append(parts, "Trans. "+tr)
	}
	if il := strings.TrimSpace(pub.Metadata.Illustrator.Format()); il != "" && !strings.EqualFold(il, author) {
		parts = append(parts, "Illus. "+il)
	}
	if ed := strings.TrimSpace(pub.Metadata.Editor.Format()); ed != "" && !strings.EqualFold(ed, author) {
		parts = append(parts, "Ed. "+ed)
	}
	if pubName := strings.TrimSpace(pub.Metadata.Publisher.Format()); pubName != "" && !strings.EqualFold(pubName, author) {
		parts = append(parts, pubName)
	}
	if yr := extractYear4(pub.Metadata.Published); yr != "" {
		parts = append(parts, yr)
	}
	return truncateRunes(strings.Join(parts, " · "), opds2MaxEditionDetail)
}

func extractYear4(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < 4 {
		return ""
	}
	for i := 0; i+4 <= len(trimmed); i++ {
		seg := trimmed[i : i+4]
		if (seg[0] == '1' || seg[0] == '2') &&
			seg[1] >= '0' && seg[1] <= '9' &&
			seg[2] >= '0' && seg[2] <= '9' &&
			seg[3] >= '0' && seg[3] <= '9' {
			return seg
		}
	}
	return ""
}

type opds2DupKey struct {
	title  string
	sub    string
	detail string
}

func makeOPDS2DupKey(n BrowseNode) opds2DupKey {
	return opds2DupKey{
		title:  normalizeGroupPart(n.Title),
		sub:    normalizeGroupPart(n.Subtitle),
		detail: strings.ToLower(strings.TrimSpace(n.EditionDetail)),
	}
}

func opds2DisambiguationTag(n BrowseNode, titleLangs map[string]map[string]struct{}) string {
	tk := normalizeGroupPart(n.Title) + "\x00" + normalizeGroupPart(n.Subtitle)
	if len(titleLangs[tk]) > 1 && n.Language != "" {
		return n.Language
	}
	idx := strings.LastIndex(n.WorkID, "/")
	if idx < 0 || idx+1 >= len(n.WorkID) {
		return ""
	}
	suffix := n.WorkID[idx+1:]
	if len(suffix) > 8 {
		suffix = suffix[:8]
	}
	return "ed. " + suffix
}

func disambiguateDuplicateOPDS2Nodes(nodes []BrowseNode) []BrowseNode {
	if len(nodes) < 2 {
		return nodes
	}
	counts := make(map[opds2DupKey]int, len(nodes))
	titleLangs := make(map[string]map[string]struct{}, len(nodes))
	for _, n := range nodes {
		if n.Kind != "unit" {
			continue
		}
		tk := normalizeGroupPart(n.Title) + "\x00" + normalizeGroupPart(n.Subtitle)
		if titleLangs[tk] == nil {
			titleLangs[tk] = make(map[string]struct{})
		}
		titleLangs[tk][strings.ToLower(strings.TrimSpace(n.Language))] = struct{}{}
		counts[makeOPDS2DupKey(n)]++
	}
	for i := range nodes {
		n := &nodes[i]
		if n.Kind != "unit" || counts[makeOPDS2DupKey(*n)] < 2 {
			continue
		}
		tag := opds2DisambiguationTag(*n, titleLangs)
		if tag == "" {
			continue
		}
		if n.EditionDetail == "" {
			n.EditionDetail = truncateRunes(tag, opds2MaxEditionDetail)
		} else if !strings.Contains(strings.ToLower(n.EditionDetail), strings.ToLower(tag)) {
			n.EditionDetail = truncateRunes(n.EditionDetail+" · "+tag, opds2MaxEditionDetail)
		}
	}
	return nodes
}

func (b *opds2Builder) recordFeedItem(item FeedItem) {
	if len(b.items) >= maxParsedItems {
		return
	}
	if _, dup := b.seenWorkRefs[item.WorkRef]; dup {
		return
	}
	b.seenWorkRefs[item.WorkRef] = struct{}{}
	b.items = append(b.items, item)
}

func (b *opds2Builder) selectBestPublicationLink(links []opds2.Link) (rankedLink, bool) {
	var best rankedLink
	found := false
	for idx, ln := range links {
		if !isEPUBMIME(ln.Type) || !isOpenAccessProperties(ln.Properties) {
			continue
		}
		relRank, ok := opds2AcqRelRank(ln.Rel)
		if !ok {
			continue
		}
		u, ok := b.resolveAllowed(ln.Href)
		if !ok {
			continue
		}
		cand := rankedLink{
			tier:        epubPathTier(u.Path),
			relRank:     relRank,
			order:       idx,
			resolvedURL: u.String(),
		}
		if !found || isHigherRankedLink(cand, best) {
			best = cand
			found = true
		}
	}
	return best, found
}

func isOpenAccessProperties(props *opds2.LinkProperties) bool {
	if props == nil {
		return true
	}
	if len(props.IndirectAcquisition) > 0 {
		return false
	}
	price := bytes.TrimSpace(props.Price)
	if len(price) > 0 && !bytes.Equal(price, []byte("null")) {
		return false
	}
	if props.Availability != nil && strings.EqualFold(strings.TrimSpace(props.Availability.State), "unavailable") {
		return false
	}
	return true
}

func opds2AcqRelRank(rels opds2.StringOrSlice) (int, bool) {
	if len(rels) == 0 {
		return 4, true
	}
	for _, r := range rels {
		lower := strings.ToLower(r)
		if strings.Contains(lower, "borrow") || strings.Contains(lower, "buy") ||
			strings.Contains(lower, "sample") || strings.Contains(lower, "preview") ||
			strings.Contains(lower, "subscribe") {
			return 0, false
		}
	}
	if rels.ContainsFold(opds2OpenAccessRel) {
		return 1, true
	}
	if rels.ContainsFold(opdsAcqRel) {
		return 2, true
	}
	if rels.ContainsFold("enclosure") {
		return 3, true
	}
	return 0, false
}

func (b *opds2Builder) buildFacets(groups []opds2.FacetGroup) []FacetGroup {
	var out []FacetGroup
	for _, fg := range groups {
		if len(out) >= opds2MaxFacetGroups {
			break
		}
		title := truncateRunes(strings.TrimSpace(fg.Metadata.Title.String()), opds2MaxGroupTitle)
		if title == "" {
			continue
		}
		opts := b.buildFacetOptions(fg.Links)
		if len(opts) == 0 {
			continue
		}
		out = append(out, FacetGroup{Title: title, Options: opts})
	}
	return out
}

func (b *opds2Builder) buildFacetOptions(links []opds2.Link) []FacetOption {
	var opts []FacetOption
	for _, ln := range links {
		if len(opts) >= opds2MaxFacetOptions {
			break
		}
		if !opds2.IsJSONOrOPDSMediaType(ln.Type) {
			continue
		}
		u, ok := b.resolveAllowed(ln.Href)
		if !ok {
			continue
		}
		title := truncateRunes(strings.TrimSpace(ln.Title), opds2MaxFacetTitle)
		if title == "" {
			continue
		}
		resolved := u.String()
		token := b.registerNavToken(resolved, "facet")
		opt := FacetOption{ID: token, Title: title}
		if ln.Properties != nil && ln.Properties.NumberOfItems != nil && *ln.Properties.NumberOfItems >= 0 {
			c := *ln.Properties.NumberOfItems
			opt.Count = &c
		}
		if isFacetOptionActive(ln, resolved, b.baseURL.String()) {
			activeTrue := true
			opt.Active = &activeTrue
		}
		opts = append(opts, opt)
	}
	return opts
}

func isFacetOptionActive(ln opds2.Link, resolved, pageCanonical string) bool {
	if ln.Rel.ContainsFold("self") || resolved == pageCanonical {
		return true
	}
	return ln.Properties != nil && ln.Properties.Active != nil && *ln.Properties.Active
}

func (b *opds2Builder) extractNextCursor(links []opds2.Link) string {
	for _, ln := range links {
		if !ln.Rel.ContainsFold("next") || !opds2.IsJSONOrOPDSMediaType(ln.Type) {
			continue
		}
		u, ok := b.resolveAllowed(ln.Href)
		if !ok {
			continue
		}
		return b.registerNavToken(u.String(), "cursor")
	}
	return ""
}

func (b *opds2Builder) registerNavToken(canonicalURL, kind string) string {
	token := "n/" + b.feedID + "/" + Sha256Hex(canonicalURL)[:22]
	if _, dup := b.seenTokens[token]; !dup {
		b.seenTokens[token] = struct{}{}
		b.navLinks = append(b.navLinks, NavLink{
			Token:        token,
			Kind:         kind,
			CanonicalURL: canonicalURL,
		})
	}
	return token
}

func (b *opds2Builder) resolveAllowed(rawHref string) (*url.URL, bool) {
	trimmed := strings.TrimSpace(rawHref)
	if trimmed == "" {
		return nil, false
	}
	ref, err := url.Parse(trimmed)
	if err != nil {
		return nil, false
	}
	resolved := b.baseURL.ResolveReference(ref)
	validated, err := upstream.ValidateAllowedHTTPSURL(resolved.String(), b.allowedHosts)
	if err != nil {
		b.recordBlockError(err, resolved.String())
		return nil, false
	}
	return validated, true
}

func (b *opds2Builder) recordBlockError(err error, fallbackURL string) {
	var be *upstream.BlockError
	if errors.As(err, &be) && be.TargetHost != "" {
		b.droppedHosts[be.TargetHost]++
		return
	}
	if u, parseErr := url.Parse(fallbackURL); parseErr == nil && u.Hostname() != "" {
		b.droppedHosts[strings.ToLower(u.Hostname())]++
	}
}

func feedItemToBrowseNode(item FeedItem) BrowseNode {
	libTrue := true
	return BrowseNode{
		ID:               item.WorkRef,
		Kind:             "unit",
		Title:            item.Title,
		Subtitle:         item.Subtitle,
		WorkID:           item.WorkRef,
		WorkTitle:        item.Title,
		Language:         item.Language,
		EditionDetail:    item.EditionDetail,
		ContentType:      epubMIME,
		ByteSizeEstimate: item.ByteSizeEstimate,
		LibraryEntry:     &libTrue,
		Acquisition:      "download",
	}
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
