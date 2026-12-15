// Package server implements the Plugin Contract v1 HTTP server for LongMorse-EPUB.
package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/LongMorse/LongMorse-EPUB/internal/samples"
)

const (
	// APIVersion is the Plugin Contract v1 API version implemented by this server.
	APIVersion = 1
	// PluginID identifies the external EPUB source plugin.
	PluginID = "epub"
	// PluginVersion is the SemVer version emitted in /v1/manifest.
	PluginVersion = "0.1.0"
	// DisplayName is the user-visible plugin name emitted in /v1/manifest.
	DisplayName = "EPUB Books"
)

var (
	nodeParamRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_./-]{0,127}$`)
	workRefRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(?:/[a-z0-9][a-z0-9_-]*)*$`)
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

// BrowseNode represents a single item returned by GET /v1/browse.
type BrowseNode struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	Title            string `json:"title"`
	Subtitle         string `json:"subtitle,omitempty"`
	WorkID           string `json:"workId"`
	WorkTitle        string `json:"workTitle"`
	Language         string `json:"language,omitempty"`
	ContentType      string `json:"contentType,omitempty"`
	ByteSizeEstimate int    `json:"byteSizeEstimate,omitempty"`
	LibraryEntry     *bool  `json:"libraryEntry,omitempty"`
	Acquisition      string `json:"acquisition,omitempty"`
}

// BrowseResponse wraps GET /v1/browse nodes.
type BrowseResponse struct {
	Nodes      []BrowseNode `json:"nodes"`
	NextCursor string       `json:"nextCursor,omitempty"`
}

type errorBody struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type errorEnvelope struct {
	Error errorBody `json:"error"`
}

// Server serves Plugin Contract v1 endpoints without Go http.ServeMux redirects.
type Server struct {
	samplesByID  map[string]samples.Entry
	browseJSON   []byte
	manifestJSON []byte
	manifestETag string
	workerPath   string
	workerBytes  []byte
}

// New constructs a Server from validated embedded sample entries and worker JS bytes.
func New(sampleEntries []samples.Entry, workerJS []byte) (*Server, error) {
	if len(workerJS) == 0 {
		return nil, errors.New("embedded web worker bundle is empty")
	}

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
			Search:          false,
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
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	manifestSum := sha256.Sum256(manifestJSON)
	manifestETag := fmt.Sprintf(`"%x"`, manifestSum[:])

	libTrue := true
	nodes := make([]BrowseNode, 0, len(sampleEntries))
	byID := make(map[string]samples.Entry, len(sampleEntries))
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

	browseJSON, err := json.Marshal(BrowseResponse{Nodes: nodes})
	if err != nil {
		return nil, fmt.Errorf("marshal browse response: %w", err)
	}

	return &Server{
		samplesByID:  byID,
		browseJSON:   browseJSON,
		manifestJSON: manifestJSON,
		manifestETag: manifestETag,
		workerPath:   workerPath,
		workerBytes:  workerJS,
	}, nil
}

// ServeHTTP handles all Plugin Contract v1 routes manually with strict JSON errors.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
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

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	node, cursor, ok := parseBrowseQuery(r.URL.RawQuery)
	if !ok {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Malformed browse query parameters.")
		return
	}
	if cursor != "" {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Pagination cursor is not supported for this browse view.")
		return
	}
	if node != "" {
		if !isValidBrowseNodeID(node) {
			writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid browse node identifier.")
			return
		}
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Browse node not found.")
		return
	}

	w.Header().Set("Cache-Control", "private, max-age=300")
	writeJSONBytes(w, r, http.StatusOK, s.browseJSON)
}

func (s *Server) handleContent(w http.ResponseWriter, r *http.Request, workRef string) {
	if !workRefRe.MatchString(workRef) {
		writeJSONError(w, r, http.StatusBadRequest, "invalid_request", "Invalid content work reference.")
		return
	}
	entry, ok := s.samplesByID[workRef]
	if !ok {
		writeJSONError(w, r, http.StatusNotFound, "not_found", "Requested EPUB content was not found.")
		return
	}

	w.Header().Set("Content-Type", "application/epub+zip")
	w.Header().Set("Content-Length", strconv.Itoa(len(entry.ArchiveBytes)))
	w.Header().Set("Cache-Control", "private, max-age=86400")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(entry.ArchiveBytes) //nolint:errcheck // network response write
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
