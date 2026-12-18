package main

import (
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

type config struct {
	internal, browser, public             *url.URL
	listen, provider, providerURL, accent string
	level                                 slog.Level
	timeout                               time.Duration
	maxPreview, maxAudioOnly              int64
	browserImplicit                       bool
}

var (
	basePath = regexp.MustCompile(`^(?:/[A-Za-z0-9._~-]+)*/*$`)
	hexColor = regexp.MustCompile(`^#[A-Fa-f0-9]{6}$`)
	dnsLabel = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]{0,61}[a-zA-Z0-9])?$`)
	digits   = regexp.MustCompile(`^[0-9]+$`)
)

func validHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Zone() == ""
	}
	if len(host) > 253 {
		return false
	}
	for _, part := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(part) {
			return false
		}
	}
	return true
}

func validPort(port string) bool {
	n, err := strconv.Atoi(port)
	return len(port) <= 5 && digits.MatchString(port) && err == nil && n > 0 && n <= 65535
}

func forbiddenText(s string) bool {
	return !utf8.ValidString(s) || strings.Contains(s, "\\") ||
		strings.ContainsFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
}

func httpURL(raw string) (*url.URL, bool) {
	if len(raw) > 4096 || forbiddenText(raw) || strings.Contains(raw, "#") {
		return nil, false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.User != nil || (u.Scheme != "https" && u.Scheme != "http") ||
		!validHost(u.Hostname()) || strings.HasSuffix(u.Host, ":") ||
		(u.Port() != "" && !validPort(u.Port())) {
		return nil, false
	}
	return u, true
}

func parseBase(raw string) (*url.URL, bool) {
	u, ok := httpURL(raw)
	if !ok || u.ForceQuery || u.RawQuery != "" || !basePath.MatchString(u.EscapedPath()) ||
		strings.Contains(u.Path, "//") {
		return nil, false
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return nil, false
		}
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	return u, true
}

func endpoint(base *url.URL, path string) url.URL {
	u := *base
	u.Path += path
	return u
}

func port(u *url.URL) string {
	if u.Port() != "" {
		n, _ := strconv.Atoi(u.Port())
		return strconv.Itoa(n)
	}
	if u.Scheme == "https" {
		return "443"
	}
	return "80"
}

func sameOrigin(a, b *url.URL) bool {
	return a.Scheme == b.Scheme && strings.EqualFold(a.Hostname(), b.Hostname()) && port(a) == port(b)
}

func readConfig(lookup func(string) (string, bool)) (config, error) {
	get := func(key, fallback string) string {
		if value, ok := lookup(key); ok {
			return value
		}
		return fallback
	}
	var c config
	var ok bool
	invalid := func(field, reason string) (config, error) {
		return config{}, fmt.Errorf("%s %s", field, reason)
	}
	const baseError = "must be an absolute HTTP(S) base URL with a safe path and no credentials, query or fragment"
	if c.internal, ok = parseBase(get("NAVIDROME_URL", "")); !ok {
		return invalid("NAVIDROME_URL", baseError)
	}
	if c.public, ok = parseBase(get("PUBLIC_URL", "")); !ok {
		return invalid("PUBLIC_URL", baseError)
	}
	browserValue, browserConfigured := lookup("NAVIDROME_BROWSER_URL")
	if !browserConfigured {
		browserValue = c.internal.String()
		c.browserImplicit = true
	}
	if c.browser, ok = parseBase(browserValue); !ok {
		return invalid("NAVIDROME_BROWSER_URL", baseError)
	}
	c.listen = get("LISTEN_ADDR", "127.0.0.1:8080")
	host, bindPort, err := net.SplitHostPort(c.listen)
	if err != nil || !validPort(bindPort) || (host != "" && !validHost(host)) {
		return invalid("LISTEN_ADDR", "must be a host:port bind address")
	}
	label := get("PROVIDER_NAME", "Navidrome")
	if len(label) > 128 || !utf8.ValidString(label) || strings.ContainsFunc(label, unicode.IsControl) {
		return invalid("PROVIDER_NAME", "must be plain text up to 128 UTF-8 bytes")
	}
	c.provider = strings.TrimSpace(label)
	if c.provider != "" {
		c.providerURL = get("PROVIDER_URL", "")
		if c.providerURL != "" {
			if _, ok := httpURL(c.providerURL); !ok {
				return invalid("PROVIDER_URL", "must be empty or an absolute HTTP(S) URL without credentials or a fragment")
			}
		}
	}
	c.accent = get("ACCENT_COLOR", "auto")
	if c.accent != "auto" && c.accent != "none" && !hexColor.MatchString(c.accent) {
		return invalid("ACCENT_COLOR", "must be auto, none or #RRGGBB")
	}
	c.accent = strings.ToLower(c.accent)
	switch get("LOG_LEVEL", "info") {
	case "debug":
		c.level = slog.LevelDebug
	case "info":
		c.level = slog.LevelInfo
	case "warn":
		c.level = slog.LevelWarn
	case "error":
		c.level = slog.LevelError
	default:
		return invalid("LOG_LEVEL", "must be debug, info, warn or error")
	}
	c.timeout, err = time.ParseDuration(get("RESOLVE_TIMEOUT", "5s"))
	if err != nil || c.timeout < 500*time.Millisecond || c.timeout > 30*time.Second {
		return invalid("RESOLVE_TIMEOUT", "must be a Go duration from 500ms to 30s")
	}
	const mib = 1 << 20
	for _, limit := range []struct {
		name, fallback string
		dest           *int64
	}{
		{"MAX_PREVIEW_AUDIO_MIB", "32", &c.maxPreview},
		{"MAX_AUDIO_ONLY_MIB", "39", &c.maxAudioOnly},
	} {
		value := get(limit.name, limit.fallback)
		n, err := strconv.ParseUint(value, 10, 43)
		if err != nil || !digits.MatchString(value) {
			return invalid(limit.name, "must be a non-negative whole MiB value representable in signed bytes")
		}
		*limit.dest = int64(n) * mib
	}
	return c, nil
}

func browserOriginNeedsWarning(c config) bool {
	host := strings.ToLower(strings.TrimSuffix(c.internal.Hostname(), "."))
	if addr, err := netip.ParseAddr(host); err == nil {
		addr = addr.Unmap()
		cgnat := netip.MustParsePrefix("100.64.0.0/10")
		return addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || cgnat.Contains(addr)
	}
	if !strings.Contains(host, ".") || host == "localhost.localdomain" || host == "home.arpa" {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".lan", ".internal", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}
