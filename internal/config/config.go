// Package config loads and validates runtime environment and static feed
// configuration for longmorse-epub.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/LongMorse/LongMorse-EPUB/internal/upstream"
)

const (
	defaultListenAddr             = ":8083"
	defaultCacheDir               = "/cache"
	defaultFeedFreshTTL           = time.Hour
	defaultFeedMinRefreshInterval = 60 * time.Second
	defaultCacheMaxBytes          = int64(512 * 1024 * 1024)
	defaultFeedUpstreamTimeout    = 7 * time.Second
	defaultContentUpstreamTimeout = 20 * time.Second

	maxFeedsFileBytes  = 1 << 20
	maxConfiguredFeeds = 32
	minCacheCapBytes   = 1 << 20

	gutenbergHost = "www.gutenberg.org"
)

// FeedFormat identifies how a configured feed is parsed and paginated.
type FeedFormat string

const (
	// FormatGutenbergOPDS parses Project Gutenberg's OPDS/Atom search feeds.
	FormatGutenbergOPDS FeedFormat = "gutenberg-opds"
	// FormatAtomRSS parses generic Atom 1.0 or RSS 2.0 ebook feeds.
	FormatAtomRSS FeedFormat = "atom-rss"
	// FormatOPDS2 parses generic OPDS 2.0 JSON catalog/navigation/search feeds.
	FormatOPDS2 FeedFormat = "opds2"
)

var (
	feedIDRe  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
	dnsHostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
)

// FeedConfig describes a single static operator-allowlisted public ebook feed.
type FeedConfig struct {
	ID             string              `json:"id"`
	Title          string              `json:"title"`
	Format         FeedFormat          `json:"format"`
	FeedURL        string              `json:"feedUrl"`
	AllowedHosts   []string            `json:"allowedHosts"`
	AllowedHostSet map[string]struct{} `json:"-"`
}

// Config holds validated runtime configuration for longmorse-epub.
type Config struct {
	ListenAddr              string
	EnableFeeds             bool
	FeedsFile               string
	Feeds                   []FeedConfig
	HasGutenbergSearch      bool
	CacheDir                string
	FeedFreshTTL            time.Duration
	FeedMinRefreshInterval  time.Duration
	CacheMaxBytes           int64
	CacheInactiveTTL        time.Duration
	FeedUpstreamTimeout     time.Duration
	ContentUpstreamTimeout  time.Duration
	FeedGlobalRatePerMin    float64
	FeedGlobalRateBurst     int
	FeedGlobalMaxHour       int
	ContentGlobalRatePerMin float64
	ContentGlobalRateBurst  int
	ContentGlobalMaxHour    int
	UserRatePerMin          float64
	UserRateBurst           int
	AnonRatePerMin          float64
	AnonRateBurst           int
	AnonMaxHour             int
	FeedMaxConcurrency      int
	ContentMaxConcurrency   int
}

// DefaultFeeds returns the built-in Project Gutenberg public feed defaults.
func DefaultFeeds() []FeedConfig {
	raw := []FeedConfig{
		{
			ID:           "gutenberg-popular",
			Title:        "Project Gutenberg — Popular",
			Format:       FormatGutenbergOPDS,
			FeedURL:      "https://www.gutenberg.org/ebooks/search.opds/?sort_order=downloads",
			AllowedHosts: []string{gutenbergHost},
		},
		{
			ID:           "gutenberg-latest",
			Title:        "Project Gutenberg — Latest",
			Format:       FormatGutenbergOPDS,
			FeedURL:      "https://www.gutenberg.org/ebooks/search.opds/?sort_order=release_date",
			AllowedHosts: []string{gutenbergHost},
		},
	}
	for i := range raw {
		raw[i].AllowedHostSet = map[string]struct{}{gutenbergHost: {}}
	}
	return raw
}

// Load reads configuration from process environment variables.
func Load() (Config, error) {
	return LoadFromLookup(os.Getenv)
}

// LoadFromLookup reads and validates configuration using a caller-supplied env lookup.
func LoadFromLookup(getenv func(string) string) (Config, error) {
	cfg := defaultBaseConfig()

	if err := loadServerAndPathSettings(&cfg, getenv); err != nil {
		return Config{}, err
	}
	if err := loadCacheAndTimeoutSettings(&cfg, getenv); err != nil {
		return Config{}, err
	}
	if err := loadRateLimitSettings(&cfg, getenv); err != nil {
		return Config{}, err
	}

	feeds, err := loadConfiguredFeeds(cfg.FeedsFile)
	if err != nil {
		return Config{}, err
	}
	cfg.Feeds = feeds
	for _, f := range feeds {
		if f.Format == FormatGutenbergOPDS {
			cfg.HasGutenbergSearch = true
			break
		}
	}
	return cfg, nil
}

func defaultBaseConfig() Config {
	return Config{
		ListenAddr:              defaultListenAddr,
		CacheDir:                defaultCacheDir,
		FeedFreshTTL:            defaultFeedFreshTTL,
		FeedMinRefreshInterval:  defaultFeedMinRefreshInterval,
		CacheMaxBytes:           defaultCacheMaxBytes,
		FeedUpstreamTimeout:     defaultFeedUpstreamTimeout,
		ContentUpstreamTimeout:  defaultContentUpstreamTimeout,
		FeedGlobalRatePerMin:    30,
		FeedGlobalRateBurst:     15,
		FeedGlobalMaxHour:       300,
		ContentGlobalRatePerMin: 6,
		ContentGlobalRateBurst:  10,
		ContentGlobalMaxHour:    60,
		UserRatePerMin:          6,
		UserRateBurst:           8,
		AnonRatePerMin:          6,
		AnonRateBurst:           6,
		AnonMaxHour:             60,
		FeedMaxConcurrency:      2,
		ContentMaxConcurrency:   1,
	}
}

func loadServerAndPathSettings(cfg *Config, getenv func(string) string) error {
	if addr := strings.TrimSpace(getenv("EPUB_LISTEN_ADDR")); addr != "" {
		if err := validateListenAddr(addr); err != nil {
			return fmt.Errorf("invalid EPUB_LISTEN_ADDR %q: %w", addr, err)
		}
		cfg.ListenAddr = addr
	}

	enableFeeds, err := parseStrictBool(getenv("EPUB_ENABLE_FEEDS"))
	if err != nil {
		return fmt.Errorf("invalid EPUB_ENABLE_FEEDS: %w", err)
	}
	cfg.EnableFeeds = enableFeeds

	if rawPath := strings.TrimSpace(getenv("EPUB_FEEDS_FILE")); rawPath != "" {
		if err := validateCleanPath(rawPath); err != nil {
			return fmt.Errorf("invalid EPUB_FEEDS_FILE %q: %w", rawPath, err)
		}
		cfg.FeedsFile = filepath.Clean(rawPath)
	}

	if rawCacheDir := strings.TrimSpace(getenv("EPUB_CACHE_DIR")); rawCacheDir != "" {
		if err := validateCleanPath(rawCacheDir); err != nil {
			return fmt.Errorf("invalid EPUB_CACHE_DIR %q: %w", rawCacheDir, err)
		}
		cfg.CacheDir = filepath.Clean(rawCacheDir)
	}
	return nil
}

func loadCacheAndTimeoutSettings(cfg *Config, getenv func(string) string) error {
	var err error
	if cfg.FeedFreshTTL, err = parseBoundedDuration(getenv("EPUB_FEED_FRESH_TTL"), defaultFeedFreshTTL, time.Minute, 24*time.Hour, true); err != nil {
		return fmt.Errorf("invalid EPUB_FEED_FRESH_TTL: %w", err)
	}
	if cfg.FeedMinRefreshInterval, err = parseBoundedDuration(getenv("EPUB_FEED_MIN_REFRESH_INTERVAL"), defaultFeedMinRefreshInterval, 10*time.Second, time.Hour, true); err != nil {
		return fmt.Errorf("invalid EPUB_FEED_MIN_REFRESH_INTERVAL: %w", err)
	}
	if cfg.CacheMaxBytes, err = parseCacheMaxBytes(getenv("EPUB_CACHE_MAX_BYTES"), defaultCacheMaxBytes); err != nil {
		return fmt.Errorf("invalid EPUB_CACHE_MAX_BYTES: %w", err)
	}
	if cfg.CacheInactiveTTL, err = parseOptionalDayDuration(getenv("EPUB_CACHE_INACTIVE_TTL"), 0); err != nil {
		return fmt.Errorf("invalid EPUB_CACHE_INACTIVE_TTL: %w", err)
	}
	if cfg.FeedUpstreamTimeout, err = parseBoundedDuration(getenv("EPUB_FEED_UPSTREAM_TIMEOUT"), defaultFeedUpstreamTimeout, time.Second, 10*time.Second, false); err != nil {
		return fmt.Errorf("invalid EPUB_FEED_UPSTREAM_TIMEOUT: %w", err)
	}
	if cfg.ContentUpstreamTimeout, err = parseBoundedDuration(getenv("EPUB_CONTENT_UPSTREAM_TIMEOUT"), defaultContentUpstreamTimeout, time.Second, 30*time.Second, false); err != nil {
		return fmt.Errorf("invalid EPUB_CONTENT_UPSTREAM_TIMEOUT: %w", err)
	}
	return nil
}

func loadRateLimitSettings(cfg *Config, getenv func(string) string) error {
	intFields := []struct {
		key string
		dst *int
	}{
		{"EPUB_FEED_GLOBAL_RATE_LIMIT_BURST", &cfg.FeedGlobalRateBurst},
		{"EPUB_FEED_GLOBAL_MAX_MISSES_PER_HOUR", &cfg.FeedGlobalMaxHour},
		{"EPUB_CONTENT_GLOBAL_RATE_LIMIT_BURST", &cfg.ContentGlobalRateBurst},
		{"EPUB_CONTENT_GLOBAL_MAX_MISSES_PER_HOUR", &cfg.ContentGlobalMaxHour},
		{"EPUB_USER_RATE_LIMIT_BURST", &cfg.UserRateBurst},
		{"EPUB_ANON_RATE_LIMIT_BURST", &cfg.AnonRateBurst},
		{"EPUB_ANON_MAX_MISSES_PER_HOUR", &cfg.AnonMaxHour},
		{"EPUB_FEED_MAX_CONCURRENCY", &cfg.FeedMaxConcurrency},
		{"EPUB_CONTENT_MAX_CONCURRENCY", &cfg.ContentMaxConcurrency},
	}
	for _, f := range intFields {
		v, err := parsePositiveInt(getenv(f.key), *f.dst)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", f.key, err)
		}
		*f.dst = v
	}

	floatFields := []struct {
		key string
		dst *float64
	}{
		{"EPUB_FEED_GLOBAL_RATE_LIMIT_PER_MIN", &cfg.FeedGlobalRatePerMin},
		{"EPUB_CONTENT_GLOBAL_RATE_LIMIT_PER_MIN", &cfg.ContentGlobalRatePerMin},
		{"EPUB_USER_RATE_LIMIT_PER_MIN", &cfg.UserRatePerMin},
		{"EPUB_ANON_RATE_LIMIT_PER_MIN", &cfg.AnonRatePerMin},
	}
	for _, f := range floatFields {
		v, err := parsePositiveFloat(getenv(f.key), *f.dst)
		if err != nil {
			return fmt.Errorf("invalid %s: %w", f.key, err)
		}
		*f.dst = v
	}
	return nil
}

func loadConfiguredFeeds(path string) ([]FeedConfig, error) {
	if path == "" {
		return DefaultFeeds(), nil
	}
	return LoadFeedsFile(path)
}

// LoadFeedsFile reads and validates a static { "feeds": [...] } JSON configuration file.
func LoadFeedsFile(path string) ([]FeedConfig, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat EPUB_FEEDS_FILE: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("EPUB_FEEDS_FILE %q must be a regular file", path)
	}
	if info.Size() > maxFeedsFileBytes {
		return nil, fmt.Errorf("EPUB_FEEDS_FILE exceeds %d byte limit", maxFeedsFileBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read EPUB_FEEDS_FILE: %w", err)
	}
	if int64(len(raw)) > maxFeedsFileBytes {
		return nil, fmt.Errorf("EPUB_FEEDS_FILE exceeds %d byte limit", maxFeedsFileBytes)
	}

	var doc struct {
		Feeds []FeedConfig `json:"feeds"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode EPUB_FEEDS_FILE: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("EPUB_FEEDS_FILE contains trailing JSON content")
	}
	if len(doc.Feeds) == 0 {
		return nil, errors.New("EPUB_FEEDS_FILE feeds array must contain at least 1 entry")
	}
	if len(doc.Feeds) > maxConfiguredFeeds {
		return nil, fmt.Errorf("EPUB_FEEDS_FILE feeds array must not exceed %d entries", maxConfiguredFeeds)
	}
	return validateFeedsList(doc.Feeds)
}

func validateFeedsList(in []FeedConfig) ([]FeedConfig, error) {
	seenIDs := make(map[string]struct{}, len(in))
	out := make([]FeedConfig, 0, len(in))
	for _, entry := range in {
		normalized, err := validateFeedEntry(entry, seenIDs)
		if err != nil {
			return nil, err
		}
		seenIDs[normalized.ID] = struct{}{}
		out = append(out, normalized)
	}
	return out, nil
}

func validateFeedEntry(entry FeedConfig, seen map[string]struct{}) (FeedConfig, error) {
	if !feedIDRe.MatchString(entry.ID) || entry.ID == "samples" || entry.ID == "gutenberg" {
		return FeedConfig{}, fmt.Errorf("invalid or reserved feed id %q", entry.ID)
	}
	if _, dup := seen[entry.ID]; dup {
		return FeedConfig{}, fmt.Errorf("duplicate feed id %q", entry.ID)
	}
	title := strings.TrimSpace(entry.Title)
	if !isPrintableRuneLength(title, 1, 200) {
		return FeedConfig{}, fmt.Errorf("feed %q has invalid title", entry.ID)
	}
	if entry.Format != FormatGutenbergOPDS && entry.Format != FormatAtomRSS && entry.Format != FormatOPDS2 {
		return FeedConfig{}, fmt.Errorf("feed %q has unsupported format %q", entry.ID, entry.Format)
	}
	hosts, hostSet, err := normalizeAllowedHosts(entry.ID, entry.AllowedHosts)
	if err != nil {
		return FeedConfig{}, err
	}
	u, err := upstream.ValidateAllowedHTTPSURL(entry.FeedURL, hostSet)
	if err != nil {
		return FeedConfig{}, fmt.Errorf("feed %q invalid feedUrl: %w", entry.ID, err)
	}
	if entry.Format == FormatGutenbergOPDS {
		if len(hosts) != 1 || hosts[0] != gutenbergHost || strings.ToLower(u.Hostname()) != gutenbergHost {
			return FeedConfig{}, fmt.Errorf("feed %q with format gutenberg-opds must restrict allowedHosts and feedUrl to %s", entry.ID, gutenbergHost)
		}
	}
	return FeedConfig{
		ID:             entry.ID,
		Title:          title,
		Format:         entry.Format,
		FeedURL:        entry.FeedURL,
		AllowedHosts:   hosts,
		AllowedHostSet: hostSet,
	}, nil
}

func normalizeAllowedHosts(feedID string, rawHosts []string) ([]string, map[string]struct{}, error) {
	if len(rawHosts) == 0 {
		return nil, nil, fmt.Errorf("feed %q allowedHosts must not be empty", feedID)
	}
	hostSet := make(map[string]struct{}, len(rawHosts))
	out := make([]string, 0, len(rawHosts))
	for _, raw := range rawHosts {
		h := strings.ToLower(strings.TrimSpace(raw))
		if err := validateHostname(h); err != nil {
			return nil, nil, fmt.Errorf("feed %q allowedHost %q invalid: %w", feedID, raw, err)
		}
		if _, dup := hostSet[h]; dup {
			continue
		}
		hostSet[h] = struct{}{}
		out = append(out, h)
	}
	return out, hostSet, nil
}

func validateHostname(host string) error {
	if host == "" || len(host) > 253 || strings.HasSuffix(host, ".") {
		return errors.New("invalid length or trailing dot")
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return errors.New("raw IP literals are disallowed")
	}
	if !dnsHostRe.MatchString(host) {
		return errors.New("invalid DNS hostname syntax")
	}
	lastDot := strings.LastIndexByte(host, '.')
	tld := host[lastDot+1:]
	for i := 0; i < len(tld); i++ {
		if tld[i] >= 'a' && tld[i] <= 'z' {
			return nil
		}
	}
	return errors.New("all-numeric TLD is disallowed")
}

func validateListenAddr(addr string) error {
	_, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return fmt.Errorf("port %q must be an integer between 1 and 65535", portStr)
	}
	return nil
}

func parseStrictBool(raw string) (bool, error) {
	val := strings.TrimSpace(raw)
	if val == "" || strings.EqualFold(val, "false") {
		return false, nil
	}
	if strings.EqualFold(val, "true") {
		return true, nil
	}
	return false, fmt.Errorf("%q must be true or false", val)
}

func validateCleanPath(p string) error {
	if p == "" || strings.ContainsRune(p, 0) {
		return errors.New("path must be non-empty without NUL bytes")
	}
	return nil
}

func parseBoundedDuration(raw string, def, minVal, maxBound time.Duration, maxInclusive bool) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return def, nil
	}
	if strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "never") || trimmed == "0" {
		return 0, errors.New("must be a positive duration (cannot be disabled)")
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, err
	}
	tooHigh := d > maxBound
	if !maxInclusive {
		tooHigh = d >= maxBound
	}
	if d < minVal || tooHigh {
		return 0, fmt.Errorf("duration %s out of range [%s, %s]", d, minVal, maxBound)
	}
	return d, nil
}

func parseOptionalDayDuration(raw string, def time.Duration) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return def, nil
	}
	if strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "never") {
		return 0, nil
	}
	if trimmed == "0" {
		return 0, errors.New(`numeric "0" rejected; use "off" or a positive duration`)
	}
	if strings.HasSuffix(trimmed, "d") || strings.HasSuffix(trimmed, "D") {
		daysStr := strings.TrimSpace(trimmed[:len(trimmed)-1])
		days, err := strconv.ParseInt(daysStr, 10, 64)
		if err != nil || days <= 0 || days > 3650 {
			return 0, fmt.Errorf("invalid day duration %q", trimmed)
		}
		return time.Duration(days) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid positive duration %q", trimmed)
	}
	return d, nil
}

func parseCacheMaxBytes(raw string, def int64) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return def, nil
	}
	if strings.EqualFold(trimmed, "off") || strings.EqualFold(trimmed, "never") {
		return 0, nil
	}
	if trimmed == "0" {
		return 0, errors.New(`numeric "0" rejected; use "off" or >= 1MiB`)
	}
	val, err := parseSizeWithUnits(trimmed)
	if err != nil {
		return 0, err
	}
	if val < minCacheCapBytes {
		return 0, fmt.Errorf("size %d must be >= %d bytes", val, minCacheCapBytes)
	}
	return val, nil
}

func parseSizeWithUnits(s string) (int64, error) {
	units := []struct {
		suffix string
		mult   int64
	}{
		{"gib", 1024 * 1024 * 1024},
		{"mib", 1024 * 1024},
		{"kib", 1024},
		{"gb", 1000 * 1000 * 1000},
		{"mb", 1000 * 1000},
		{"kb", 1000},
		{"b", 1},
	}
	lower := strings.ToLower(strings.TrimSpace(s))
	mult := int64(1)
	numPart := lower
	for _, u := range units {
		if strings.HasSuffix(lower, u.suffix) {
			mult = u.mult
			numPart = strings.TrimSpace(strings.TrimSuffix(lower, u.suffix))
			break
		}
	}
	n, err := strconv.ParseInt(numPart, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid byte size %q", s)
	}
	if n > (1<<62)/mult {
		return 0, fmt.Errorf("byte size %q overflows", s)
	}
	return n * mult, nil
}

func parsePositiveInt(raw string, def int) (int, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return def, nil
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("must be integer > 0, got %q", raw)
	}
	return n, nil
}

func parsePositiveFloat(raw string, def float64) (float64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return def, nil
	}
	f, err := strconv.ParseFloat(trimmed, 64)
	if err != nil || f <= 0 {
		return 0, fmt.Errorf("must be positive number, got %q", raw)
	}
	return f, nil
}

func isPrintableRuneLength(s string, minRunes, maxRunes int) bool {
	if !utf8.ValidString(s) {
		return false
	}
	n := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return false
		}
		n++
	}
	return n >= minRunes && n <= maxRunes
}
