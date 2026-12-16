package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadFromLookup(t *testing.T) {
	t.Run("defaults succeed", func(t *testing.T) {
		cfg, err := LoadFromLookup(func(string) string { return "" })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ListenAddr != ":8083" || cfg.EnableFeeds || !cfg.HasGutenbergSearch ||
			cfg.CacheDir != "/cache" || cfg.FeedFreshTTL != time.Hour ||
			cfg.FeedMinRefreshInterval != 60*time.Second ||
			cfg.CacheMaxBytes != 512*1024*1024 || cfg.FeedUpstreamTimeout != 7*time.Second ||
			cfg.ContentUpstreamTimeout != 20*time.Second || len(cfg.Feeds) != 2 {
			t.Fatalf("unexpected default config: %+v", cfg)
		}
	})

	t.Run("explicit true and custom sizes succeed", func(t *testing.T) {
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
	})

	t.Run("off cache settings supported while numeric zero rejected", func(t *testing.T) {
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
	})

	t.Run("rejects invalid booleans, listen addresses, and timeout bounds", func(t *testing.T) {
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
	})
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

	valid := writeFile(t, `{"feeds":[{"id":"custom-atom","title":"Custom Feed","format":"atom-rss","feedUrl":"https://books.example.org/feed.xml","allowedHosts":["books.example.org"]}]}`)
	cfg, err := LoadFromLookup(func(k string) string {
		if k == "EPUB_FEEDS_FILE" {
			return valid
		}
		return ""
	})
	if err != nil {
		t.Fatalf("valid custom feeds failed: %v", err)
	}
	if len(cfg.Feeds) != 1 || cfg.HasGutenbergSearch || cfg.Feeds[0].ID != "custom-atom" {
		t.Fatalf("unexpected custom feeds config: %+v", cfg)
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
