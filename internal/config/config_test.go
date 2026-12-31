package config

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func assertDefaultConfig(t *testing.T) {
	t.Helper()
	cfg, err := LoadFromLookup(func(string) string { return "" })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if cfg.ListenAddr != ":8083" || cfg.EnableFeeds || cfg.HasGutenbergSearch ||
		cfg.CacheDir != "/cache" || cfg.FeedFreshTTL != time.Hour ||
		cfg.FeedMinRefreshInterval != 60*time.Second ||
		cfg.CacheMaxBytes != 512*1024*1024 || cfg.FeedUpstreamTimeout != 7*time.Second ||
		cfg.ContentUpstreamTimeout != 20*time.Second || len(cfg.Feeds) != 1 ||
		cfg.Feeds[0].ID != "gutenberg-opds2" || cfg.Feeds[0].Format != FormatOPDS2 ||
		cfg.Feeds[0].FeedURL != "https://www.gutenberg.org/opds/" ||
		cfg.FeedMaxConcurrency != 2 || cfg.FeedGlobalMaxHour != 300 ||
		cfg.FeedGlobalRatePerMin != 30 || cfg.FeedGlobalRateBurst != 15 ||
		cfg.UserRatePerMin != 6 || cfg.UserRateBurst != 8 ||
		cfg.AnonMaxHour != 60 || cfg.AnonRatePerMin != 6 || cfg.AnonRateBurst != 6 {
		t.Fatalf("unexpected default config: %+v", cfg)
	}
}

func assertCustomConfig(t *testing.T) {
	t.Helper()
	env := map[string]string{
		"EPUB_LISTEN_ADDR":               "127.0.0.1:18083",
		"EPUB_ENABLE_FEEDS":              " TRUE ",
		"EPUB_CACHE_MAX_BYTES":           "1GiB",
		"EPUB_CACHE_INACTIVE_TTL":        "90d",
		"EPUB_FEED_FRESH_TTL":            "30m",
		"EPUB_FEED_MIN_REFRESH_INTERVAL": "90s",
		"EPUB_FEED_UPSTREAM_TIMEOUT":     "8s",
		"EPUB_CONTENT_UPSTREAM_TIMEOUT":  "25s",
	}
	cfg, err := LoadFromLookup(func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !cfg.EnableFeeds || cfg.CacheMaxBytes != 1024*1024*1024 ||
		cfg.CacheInactiveTTL != 90*24*time.Hour || cfg.FeedFreshTTL != 30*time.Minute {
		t.Fatalf("unexpected custom config: %+v", cfg)
	}
}

func assertOffAndZeroCacheSettings(t *testing.T) {
	t.Helper()
	env := map[string]string{
		"EPUB_CACHE_MAX_BYTES":    "off",
		"EPUB_CACHE_INACTIVE_TTL": "never",
	}
	cfg, err := LoadFromLookup(func(k string) string { return env[k] })
	if err != nil || cfg.CacheMaxBytes != 0 || cfg.CacheInactiveTTL != 0 {
		t.Fatalf("expected off/never -> 0, got %+v err=%v", cfg, err)
	}

	for _, key := range []string{"EPUB_CACHE_MAX_BYTES", "EPUB_CACHE_INACTIVE_TTL", "EPUB_FEED_FRESH_TTL"} {
		_, err := LoadFromLookup(func(k string) string {
			if k == key {
				return "0"
			}
			return ""
		})
		if err == nil {
			t.Fatalf("expected error for %s=0", key)
		}
	}
}

func assertInvalidEnvSettings(t *testing.T) {
	t.Helper()
	badCases := []struct {
		key string
		val string
	}{
		{"EPUB_ENABLE_FEEDS", "1"},
		{"EPUB_ENABLE_FEEDS", "maybe"},
		{"EPUB_LISTEN_ADDR", "8083"},
		{"EPUB_LISTEN_ADDR", ":0"},
		{"EPUB_LISTEN_ADDR", ":65536"},
		{"EPUB_FEED_UPSTREAM_TIMEOUT", "10s"},
		{"EPUB_CONTENT_UPSTREAM_TIMEOUT", "30s"},
		{"EPUB_FEED_FRESH_TTL", "off"},
		{"EPUB_FEED_FRESH_TTL", "10s"},
		{"EPUB_FEED_MIN_REFRESH_INTERVAL", "5s"},
		{"EPUB_CACHE_MAX_BYTES", "512KiB"},
		{"EPUB_USER_RATE_LIMIT_BURST", "0"},
	}
	for _, tc := range badCases {
		_, err := LoadFromLookup(func(k string) string {
			if k == tc.key {
				return tc.val
			}
			return ""
		})
		if err == nil {
			t.Fatalf("expected error for %s=%q", tc.key, tc.val)
		}
	}
}

func TestLoadFromLookup(t *testing.T) {
	t.Run("defaults succeed", assertDefaultConfig)
	t.Run("explicit true and custom sizes succeed", assertCustomConfig)
	t.Run("off cache settings supported while numeric zero rejected", assertOffAndZeroCacheSettings)
	t.Run("rejects invalid booleans, listen addresses, and timeout bounds", assertInvalidEnvSettings)
}

func TestLoadFeedsFileValidation(t *testing.T) {
	writeFile := func(t *testing.T, content string) string {
		t.Helper()
		p := filepath.Join(t.TempDir(), "feeds.json")
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatalf("write feeds file: %v", err)
		}
		return p
	}

	valid := writeFile(t, `{"feeds":[{"id":"custom_atom","title":"Custom Feed","format":"atom-rss","feedUrl":"https://books.example.org/feed.xml","allowedHosts":["books.example.org"]},{"id":"public-opds2","title":"Public OPDS2","format":"opds2","feedUrl":"https://opds.example.org/catalog.json","allowedHosts":["opds.example.org","cdn.example.org"]}]}`)
	cfg, err := LoadFromLookup(func(k string) string {
		if k == "EPUB_FEEDS_FILE" {
			return valid
		}
		return ""
	})
	if err != nil {
		t.Fatalf("valid custom feeds failed: %v", err)
	}
	if len(cfg.Feeds) != 2 || cfg.HasGutenbergSearch || cfg.Feeds[0].ID != "custom_atom" || cfg.Feeds[1].Format != FormatOPDS2 {
		t.Fatalf("unexpected custom feeds config: %+v", cfg)
	}

	// Reject > 32 feeds.
	var many []string
	for i := range 33 {
		many = append(many, fmt.Sprintf(`{"id":"feed-%d","title":"F %d","format":"opds2","feedUrl":"https://opds.example.org/%d","allowedHosts":["opds.example.org"]}`, i, i, i))
	}
	manyFile := writeFile(t, `{"feeds":[`+strings.Join(many, ",")+`]}`)
	if _, err := LoadFeedsFile(manyFile); err == nil {
		t.Fatalf("expected error for >32 feeds")
	}

	badPayloads := []string{
		`[]`,
		`{"feeds":[]}`,
		`{"feeds":[{"id":"samples","title":"X","format":"atom-rss","feedUrl":"https://a.example.org/f","allowedHosts":["a.example.org"]}]}`,
		`{"feeds":[{"id":"gutenberg","title":"X","format":"atom-rss","feedUrl":"https://a.example.org/f","allowedHosts":["a.example.org"]}]}`,
		`{"feeds":[{"id":"bad","title":"X","format":"atom-rss","feedUrl":"http://a.example.org/f","allowedHosts":["a.example.org"]}]}`,
		`{"feeds":[{"id":"bad","title":"X","format":"atom-rss","feedUrl":"https://127.0.0.1/f","allowedHosts":["127.0.0.1"]}]}`,
		`{"feeds":[{"id":"bad","title":"X","format":"atom-rss","feedUrl":"https://1.2.3.4/f","allowedHosts":["1.2.3.4"]}]}`,
		`{"feeds":[{"id":"bad","title":"X","format":"atom-rss","feedUrl":"https://a.123/f","allowedHosts":["a.123"]}]}`,
		`{"feeds":[{"id":"bad","title":"X","format":"atom-rss","feedUrl":"https://a.example.org:8443/f","allowedHosts":["a.example.org"]}]}`,
		`{"feeds":[{"id":"bad","title":"X","format":"gutenberg-opds","feedUrl":"https://evil.example.org/opds","allowedHosts":["evil.example.org"]}]}`,
		`{"feeds":[{"id":"ok","title":"X","format":"atom-rss","feedUrl":"https://a.example.org/f","allowedHosts":["a.example.org"],"extra":1}]}`,
		`{"feeds":[{"id":"ok","title":"X","format":"atom-rss","feedUrl":"https://a.example.org/f","allowedHosts":["a.example.org"]}]}{"trailing":true}`,
	}
	for i, payload := range badPayloads {
		p := writeFile(t, payload)
		if _, err := LoadFromLookup(func(k string) string {
			if k == "EPUB_FEEDS_FILE" {
				return p
			}
			return ""
		}); err == nil {
			t.Fatalf("case %d: expected validation error for %s", i, payload)
		}
	}
}

func TestExampleFeedsFileMatchesDefaults(t *testing.T) {
	examplePath := filepath.Join("..", "..", "deploy", "examples", "feeds.json")
	parsed, err := LoadFeedsFile(examplePath)
	if err != nil {
		t.Fatalf("LoadFeedsFile(%s): %v", examplePath, err)
	}
	want := DefaultFeeds()
	if !reflect.DeepEqual(parsed, want) {
		t.Fatalf("deploy/examples/feeds.json mismatch:\ngot:  %+v\nwant: %+v", parsed, want)
	}
}
