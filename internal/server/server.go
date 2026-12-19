// Package server implements the Plugin Contract v1 HTTP server for LongMorse-EPUB.
package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/LongMorse/LongMorse-EPUB/internal/cache"
	"github.com/LongMorse/LongMorse-EPUB/internal/config"
	"github.com/LongMorse/LongMorse-EPUB/internal/feeds"
	"github.com/LongMorse/LongMorse-EPUB/internal/limiter"
	"github.com/LongMorse/LongMorse-EPUB/internal/obs"
	"github.com/LongMorse/LongMorse-EPUB/internal/samples"
	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

const (
	// APIVersion is the Plugin Contract v1 API version implemented by this server.
	APIVersion = 1
	// PluginID identifies the external EPUB source plugin.
	PluginID = "epub"
	// PluginVersion is the SemVer version emitted in /v1/manifest and User-Agent.
	PluginVersion = "0.1.0"
	// DisplayName is the user-visible plugin name emitted in /v1/manifest.
	DisplayName = "EPUB Books"

	metadataWriteDeadline = 9 * time.Second
	streamChunkDeadline   = 25 * time.Second
)

var (
	nodeParamRe      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,127}$`)
	workRefRe        = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(?:/[a-z0-9][a-z0-9_-]*)*$`)
	gutenbergIDRe    = regexp.MustCompile(`^([1-9][0-9]{0,7})$`)
	genericItemKeyRe = regexp.MustCompile(`^[0-9a-f]{24}$`)
)

// ManifestCapabilities describes supported plugin capabilities.
type ManifestCapabilities struct {
	Browse          bool     `json:"browse"`
	Search          bool     `json:"search"`
	WorkOutline     bool     `json:"workOutline"`
	LocalExtensions []string `json:"localExtensions"`
	UserCleanup     bool     `json:"userCleanup"`
}

// ClientPlugin describes the Web Worker bundle served at /v1/client/*.
type ClientPlugin struct {
	Entry  string   `json:"entry"`
	SHA256 string   `json:"sha256"`
	Assets []string `json:"assets"`
}

// PluginManifest represents GET /v1/manifest payload conforming to PluginManifest.schema.json.
type PluginManifest struct {
	APIVersion                   int                  `json:"apiVersion"`
	ID                           string               `json:"id"`
	Version                      string               `json:"version"`
	DisplayName                  string               `json:"displayName"`
	MinCoreDocumentSchemaVersion int                  `json:"minCoreDocumentSchemaVersion"`
	MaxCoreDocumentSchemaVersion int                  `json:"maxCoreDocumentSchemaVersion"`
	RequiresAuthenticatedUser    bool                 `json:"requiresAuthenticatedUser"`
	Capabilities                 ManifestCapabilities `json:"capabilities"`
	ClientPlugin                 *ClientPlugin        `json:"clientPlugin,omitempty"`
}

// BrowseNode represents a single item returned by GET /v1/browse and GET /v1/search.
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
}

// BrowseSearchField describes an optional structured search field supported by a scope.
type BrowseSearchField struct {
	Name        string `json:"name"`
	Label       string `json:"label"`
	Placeholder string `json:"placeholder,omitempty"`
}

// BrowseSearchScope describes one selectable catalog search scope and its optional fields.
type BrowseSearchScope struct {
	ID     string              `json:"id"`
	Label  string              `json:"label"`
	Fields []BrowseSearchField `json:"fields,omitempty"`
}

// BrowseSearchCapabilities describes scoped search support for a browse or search response.
type BrowseSearchCapabilities struct {
	Supported   bool                `json:"supported"`
	ActiveScope string              `json:"activeScope,omitempty"`
	Scopes      []BrowseSearchScope `json:"scopes,omitempty"`
}

// BrowseFacetOption describes one opaque hypermedia facet filter link.
type BrowseFacetOption struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Count  *int   `json:"count,omitempty"`
	Active *bool  `json:"active,omitempty"`
}

// BrowseFacetGroup describes a collapsible facet filter group returned with browse/search results.
type BrowseFacetGroup struct {
	Title   string              `json:"title"`
	Options []BrowseFacetOption `json:"options"`
}

// BrowseResponse wraps GET /v1/browse and GET /v1/search nodes.
type BrowseResponse struct {
	Nodes      []BrowseNode              `json:"nodes"`
	NextCursor string                    `json:"nextCursor,omitempty"`
	Search     *BrowseSearchCapabilities `json:"search,omitempty"`
	Facets     []BrowseFacetGroup        `json:"facets,omitempty"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

type rootDescState int

const (
	rootDescUnloaded rootDescState = iota
	rootDescSearchless
	rootDescSearchable
)

type rootDescEntry struct {
	state rootDescState
	desc  *feeds.SearchDescriptor
}

// Dependencies configures a Server with optional feed/cache/rate-limit services.
type Dependencies struct {
	Samples              []samples.Entry
	WorkerJS             []byte
	Config               config.Config
	Cache                *cache.Cache
	SearchCache          *cache.SearchCache
	NegativeCache        *cache.NegativeCache
	NavTokens            *cache.NavTokenLRU
	Upstream             *upstream.Client
	UserLimiter          *limiter.UserLimiter
	AnonLimiter          *limiter.GlobalLimiter
	FeedGlobalLimiter    *limiter.GlobalLimiter
	ContentGlobalLimiter *limiter.GlobalLimiter
	FeedSem              *limiter.Semaphore
	ContentSem           *limiter.Semaphore
	Logger               *obs.Logger
	BackgroundCtx        context.Context
	Now                  func() time.Time
	BootBackoff          func(attempt int) time.Duration
}

// Server serves Plugin Contract v1 endpoints without Go http.ServeMux redirects.
type Server struct {
	cfg                  config.Config
	feedsByID            map[string]config.FeedConfig
	samplesList          []samples.Entry
	samplesByID          map[string]samples.Entry
	sampleBrowseJSON     []byte
	manifestJSON         []byte
	manifestETag         string
	workerPath           string
	workerBytes          []byte
	cache                *cache.Cache
	searchCache          *cache.SearchCache
	negativeCache        *cache.NegativeCache
	navTokens            *cache.NavTokenLRU
	passthrough          *cache.PassthroughTracker
	upstream             *upstream.Client
	userLimiter          *limiter.UserLimiter
	anonLimiter          *limiter.GlobalLimiter
	feedGlobalLimiter    *limiter.GlobalLimiter
	contentGlobalLimiter *limiter.GlobalLimiter
	feedSem              *limiter.Semaphore
	contentSem           *limiter.Semaphore
	cooldown             *hostCooldown
	logger               *obs.Logger
	rootDescsMu          sync.RWMutex
	rootDescs            map[string]rootDescEntry
	feedFlight           singleflight.Group
	contentFlight        singleflight.Group
	bootWarmOnce         sync.Once
	bootWarmDone         atomic.Bool
	bootBackoff          func(attempt int) time.Duration
	bgCtx                context.Context
	now                  func() time.Time
}

// New constructs an offline samples-only Server from embedded samples and worker JS bytes.
func New(sampleEntries []samples.Entry, workerJS []byte) (*Server, error) {
	cfg, err := config.LoadFromLookup(func(string) string { return "" })
	if err != nil {
		return nil, err
	}
	return NewWithDependencies(Dependencies{
		Samples:  sampleEntries,
		WorkerJS: workerJS,
		Config:   cfg,
	})
}

// NewWithDependencies constructs a Server with full optional feed, search, and cache support.
func NewWithDependencies(deps Dependencies) (*Server, error) {
	if len(deps.WorkerJS) == 0 {
		return nil, errors.New("embedded web worker bundle is empty")
	}
	manifestJSON, manifestETag, workerPath, err := buildManifest(deps.WorkerJS)
	if err != nil {
		return nil, err
	}

	now := deps.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	bgCtx := deps.BackgroundCtx
	if bgCtx == nil {
		bgCtx = context.Background()
	}

	feedsByID := make(map[string]config.FeedConfig, len(deps.Config.Feeds))
	for _, f := range deps.Config.Feeds {
		feedsByID[f.ID] = f
	}
	byID := make(map[string]samples.Entry, len(deps.Samples))
	sampleNodes := buildSampleBrowseNodes(deps.Samples, byID)
	sampleBrowseJSON, err := json.Marshal(BrowseResponse{Nodes: sampleNodes})
	if err != nil {
		return nil, fmt.Errorf("marshal sample browse response: %w", err)
	}

	logger := deps.Logger
	if logger == nil {
		logger = obs.NewLogger(os.Stdout).WithClock(now)
	}
	bootBackoff := deps.BootBackoff
	if bootBackoff == nil {
		bootBackoff = defaultBootBackoff
	}

	srv := &Server{
		cfg:                  deps.Config,
		feedsByID:            feedsByID,
		samplesList:          append([]samples.Entry(nil), deps.Samples...),
		samplesByID:          byID,
		sampleBrowseJSON:     sampleBrowseJSON,
		manifestJSON:         manifestJSON,
		manifestETag:         manifestETag,
		workerPath:           workerPath,
		workerBytes:          deps.WorkerJS,
		cache:                deps.Cache,
		searchCache:          deps.SearchCache,
		negativeCache:        deps.NegativeCache,
		navTokens:            deps.NavTokens,
		passthrough:          cache.NewPassthroughTracker(),
		upstream:             deps.Upstream,
		userLimiter:          deps.UserLimiter,
		anonLimiter:          deps.AnonLimiter,
		feedGlobalLimiter:    deps.FeedGlobalLimiter,
		contentGlobalLimiter: deps.ContentGlobalLimiter,
		feedSem:              deps.FeedSem,
		contentSem:           deps.ContentSem,
		cooldown:             newHostCooldown(now),
		logger:               logger,
		rootDescs:            make(map[string]rootDescEntry),
		bootBackoff:          bootBackoff,
		bgCtx:                bgCtx,
		now:                  now,
	}
	if srv.navTokens == nil {
		srv.navTokens = cache.NewNavTokenLRU()
	}
	if srv.cfg.EnableFeeds {
		if srv.searchCache == nil {
			srv.searchCache = cache.NewSearchCache(now)
		}
		if srv.negativeCache == nil {
			srv.negativeCache = cache.NewNegativeCache(now)
		}
	} else {
		srv.bootWarmDone.Store(true)
	}
	return srv, nil
}

func buildManifest(workerJS []byte) ([]byte, string, string, error) {
	workerSum := sha256.Sum256(workerJS)
	workerSHA := hex.EncodeToString(workerSum[:])
	workerPath := "/v1/client/worker." + workerSHA[:16] + ".js"

	manifest := PluginManifest{
		APIVersion:                   APIVersion,
		ID:                           PluginID,
		Version:                      PluginVersion,
		DisplayName:                  DisplayName,
		MinCoreDocumentSchemaVersion: 1,
		MaxCoreDocumentSchemaVersion: 1,
		RequiresAuthenticatedUser:    false,
		Capabilities: ManifestCapabilities{
			Browse:          true,
			Search:          true,
			WorkOutline:     false,
			LocalExtensions: []string{".epub"},
			UserCleanup:     false,
		},
		ClientPlugin: &ClientPlugin{
			Entry:  workerPath,
			SHA256: workerSHA,
			Assets: []string{workerPath},
		},
	}

	manifestJSON, err := json.Marshal(manifest)
	if err != nil {
		return nil, "", "", fmt.Errorf("marshal manifest: %w", err)
	}
	manifestSum := sha256.Sum256(manifestJSON)
	return manifestJSON, fmt.Sprintf(`"%x"`, manifestSum[:]), workerPath, nil
}

func buildSampleBrowseNodes(sampleEntries []samples.Entry, byID map[string]samples.Entry) []BrowseNode {
	libTrue := true
	nodes := make([]BrowseNode, 0, len(sampleEntries))
	for _, entry := range sampleEntries {
		byID[entry.ID] = entry
		nodes = append(nodes, BrowseNode{
			ID:               entry.ID,
			Kind:             "unit",
			Title:            entry.Title,
			Subtitle:         entry.Subtitle,
			WorkID:           entry.ID,
			WorkTitle:        entry.Title,
			Language:         entry.Language,
			ContentType:      "application/epub+zip",
			ByteSizeEstimate: entry.ByteSizeEstimate,
			LibraryEntry:     &libTrue,
			Acquisition:      "download",
		})
	}
	return nodes
}

func buildRootGroups(feedsCfg []config.FeedConfig) []BrowseNode {
	libFalse := false
	nodes := make([]BrowseNode, 0, 1+len(feedsCfg))
	nodes = append(nodes, BrowseNode{
		ID:           "samples",
		Kind:         "group",
		Title:        "Included Sample EPUBs",
		WorkID:       "samples",
		WorkTitle:    "Included Sample EPUBs",
		LibraryEntry: &libFalse,
	})
	for _, f := range feedsCfg {
		nodes = append(nodes, BrowseNode{
			ID:           f.ID,
			Kind:         "group",
			Title:        f.Title,
			WorkID:       f.ID,
			WorkTitle:    f.Title,
			LibraryEntry: &libFalse,
		})
	}
	return nodes
}

// ServeHTTP handles all Plugin Contract v1 routes manually with strict JSON errors.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if rid := strings.TrimSpace(r.Header.Get("X-Request-ID")); rid != "" {
		r = r.WithContext(obs.WithRequestID(r.Context(), rid))
	}
	if !isSafeRequestPath(r.URL.EscapedPath(), r.URL.Path) {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid request path.")
		return
	}

	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSONError(w, r, http.StatusMethodNotAllowed, "method_not_allowed", "Method not allowed.")
		return
	}

	switch p := r.URL.Path; {
	case p == "/v1/healthz":
		writeJSONBytes(w, r, http.StatusOK, []byte(`{"status":"ok"}`))
	case p == "/v1/manifest":
		s.handleManifest(w, r)
	case p == "/v1/browse":
		s.handleBrowse(w, r)
	case p == "/v1/search":
		s.handleSearch(w, r)
	case strings.HasPrefix(p, "/v1/content/"):
		s.handleContent(w, r, strings.TrimPrefix(p, "/v1/content/"))
	case strings.HasPrefix(p, "/v1/client/"):
		s.handleClient(w, r, p)
	default:
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Endpoint not found.")
	}
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("ETag", s.manifestETag)
	w.Header().Set("Cache-Control", "public, max-age=60")
	if ifNoneMatchMatches(r.Header.Get("If-None-Match"), s.manifestETag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSONBytes(w, r, http.StatusOK, s.manifestJSON)
}

func (s *Server) handleClient(w http.ResponseWriter, r *http.Request, fullPath string) {
	if fullPath != s.workerPath {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Client plugin asset not found.")
		return
	}

	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(s.workerBytes)))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(s.workerBytes) //nolint:errcheck // network response write
}

func isSafeRequestPath(escapedPath, decodedPath string) bool {
	if escapedPath == "" || !strings.HasPrefix(escapedPath, "/") {
		return false
	}
	if strings.Contains(escapedPath, "//") ||
		strings.Contains(escapedPath, "/./") ||
		strings.Contains(escapedPath, "/../") ||
		strings.HasSuffix(escapedPath, "/.") ||
		strings.HasSuffix(escapedPath, "/..") {
		return false
	}
	if containsForbiddenEscapes(escapedPath) {
		return false
	}
	for i := 0; i < len(decodedPath); i++ {
		b := decodedPath[i]
		if b == '\\' || b < 0x20 || b == 0x7f {
			return false
		}
	}
	return true
}

func containsForbiddenEscapes(escapedPath string) bool {
	lower := strings.ToLower(escapedPath)
	if strings.Contains(lower, "%2f") || strings.Contains(lower, "%5c") || strings.Contains(lower, "%7f") {
		return true
	}
	for i := 0; i+2 < len(lower); i++ {
		if lower[i] != '%' {
			continue
		}
		val, err := strconv.ParseUint(lower[i+1:i+3], 16, 8)
		if err == nil && val < 0x20 {
			return true
		}
	}
	return false
}

func parseBrowseQuery(rawQuery string) (string, string, bool) {
	if rawQuery == "" {
		return "", "", true
	}
	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", "", false
	}
	for k, vals := range values {
		if (k != "node" && k != "cursor") || len(vals) > 1 {
			return "", "", false
		}
	}
	return values.Get("node"), values.Get("cursor"), true
}

func isValidBrowseNodeID(node string) bool {
	if !nodeParamRe.MatchString(node) {
		return false
	}
	return !strings.Contains(node, "..") && !strings.Contains(node, "//")
}

func ifNoneMatchMatches(headerVal, targetETag string) bool {
	trimmed := strings.TrimSpace(headerVal)
	if trimmed == "" {
		return false
	}
	if trimmed == "*" {
		return true
	}
	targetOpaque := stripWeakPrefix(targetETag)
	for _, item := range strings.Split(trimmed, ",") {
		cand := stripWeakPrefix(strings.TrimSpace(item))
		if cand == targetOpaque || cand == "*" {
			return true
		}
	}
	return false
}

func stripWeakPrefix(etag string) string {
	if strings.HasPrefix(etag, "W/") || strings.HasPrefix(etag, "w/") {
		return strings.TrimSpace(etag[2:])
	}
	return etag
}

func setWriteDeadline(w http.ResponseWriter, d time.Duration) {
	rc := http.NewResponseController(w)
	if err := rc.SetWriteDeadline(time.Now().Add(d)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		return
	}
}

func writeJSONBytes(w http.ResponseWriter, r *http.Request, status int, body []byte) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body) //nolint:errcheck // network response write
}

func writeJSONError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	body, err := json.Marshal(errorEnvelope{
		Error: errorBody{Code: code, Message: message},
	})
	if err != nil {
		body = []byte(`{"error":{"code":"internal_error","message":"marshal error"}}`)
	}
	writeJSONBytes(w, r, status, body)
}
