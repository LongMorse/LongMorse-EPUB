// Package config loads and validates runtime environment configuration for longmorse-epub.
package config

import (
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

const defaultListenAddr = ":8083"

// Config holds validated server configuration.
type Config struct {
	ListenAddr  string
	EnableFeeds bool
}

// Load reads configuration from process environment variables.
func Load() (Config, error) {
	return LoadFromLookup(os.Getenv)
}

// LoadFromLookup reads configuration using a caller-supplied env lookup function.
func LoadFromLookup(getenv func(string) string) (Config, error) {
	addr := strings.TrimSpace(getenv("EPUB_LISTEN_ADDR"))
	if addr == "" {
		addr = defaultListenAddr
	}
	if err := validateListenAddr(addr); err != nil {
		return Config{}, fmt.Errorf("invalid EPUB_LISTEN_ADDR %q: %w", addr, err)
	}

	rawFeeds := strings.TrimSpace(getenv("EPUB_ENABLE_FEEDS"))
	if rawFeeds != "" && !strings.EqualFold(rawFeeds, "false") {
		return Config{}, fmt.Errorf("EPUB_ENABLE_FEEDS=%q is not supported (feed browsing is not yet implemented; must be unset or false)", rawFeeds)
	}

	return Config{
		ListenAddr:  addr,
		EnableFeeds: false,
	}, nil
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
