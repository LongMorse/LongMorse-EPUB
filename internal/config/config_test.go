package config

import "testing"

func TestLoadFromLookup(t *testing.T) {
	t.Run("defaults succeed", func(t *testing.T) {
		cfg, err := LoadFromLookup(func(string) string { return "" })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ListenAddr != ":8083" || cfg.EnableFeeds {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("explicit false and custom port succeed", func(t *testing.T) {
		env := map[string]string{
			"EPUB_LISTEN_ADDR":  "127.0.0.1:18083",
			"EPUB_ENABLE_FEEDS": " FALSE ",
		}
		cfg, err := LoadFromLookup(func(k string) string { return env[k] })
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.ListenAddr != "127.0.0.1:18083" || cfg.EnableFeeds {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("rejects EPUB_ENABLE_FEEDS non-false values", func(t *testing.T) {
		for _, val := range []string{"true", "TRUE", "1", "maybe"} {
			_, err := LoadFromLookup(func(k string) string {
				if k == "EPUB_ENABLE_FEEDS" {
					return val
				}
				return ""
			})
			if err == nil {
				t.Fatalf("expected error for EPUB_ENABLE_FEEDS=%q", val)
			}
		}
	})

	t.Run("rejects invalid listen addresses", func(t *testing.T) {
		for _, val := range []string{"8083", ":0", ":65536", ":abc", "localhost:"} {
			_, err := LoadFromLookup(func(k string) string {
				if k == "EPUB_LISTEN_ADDR" {
					return val
				}
				return ""
			})
			if err == nil {
				t.Fatalf("expected error for EPUB_LISTEN_ADDR=%q", val)
			}
		}
	})
}
