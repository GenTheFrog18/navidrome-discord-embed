package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/html"
)

const (
	maxMetadata  = 2 << 20
	maxTracks    = 10000
	stageTimeout = 2 * time.Second
)

var (
	resourceID   = regexp.MustCompile(`^[A-Za-z0-9._~:-]+$`)
	audioMIME    = regexp.MustCompile(`^audio/[a-z0-9][a-z0-9.+_-]{0,79}$`)
	oneByteRange = regexp.MustCompile(`^bytes 0-0/([1-9][0-9]*|\*)$`)
)

func validResourceID(id string) bool {
	return len(id) <= 2048 && id != "." && id != ".." && resourceID.MatchString(id)
}

type track struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Artist   string   `json:"artist"`
	Album    string   `json:"album"`
	Duration *float64 `json:"duration"`
}

type shareInfo struct {
	ID          string  `json:"id,omitempty"`
	Title       string  `json:"description"`
	Artist      string  `json:"artist"`
	AlbumArtist string  `json:"albumArtist"`
	Tracks      []track `json:"tracks"`
	playerArt   bool
}

// selectedArtworkSupported reports the first Navidrome release whose public
// share stream capabilities carry the parent share ID needed for safe
// per-track artwork lookup. The route and token are still verified by the
// actual artwork request; this version check only avoids constructing the
// newer capability URL for older public-share implementations.
//
// Source compatibility was checked against Navidrome v0.62.0, v0.63.2,
// v0.64.2 and v0.65.0. Versions before v0.62.0 did not include the parent
// share claim in the generated media capability. Newer versions are accepted
// provisionally and fall back to share artwork if the capability is rejected
// or returns an invalid image.
func selectedArtworkSupported(version string) bool {
	version = strings.TrimSpace(strings.TrimPrefix(version, "v"))
	fields := strings.Fields(version)
	if len(fields) == 0 {
		return false
	}
	version = fields[0]
	parts := strings.Split(version, ".")
	if len(parts) != 3 {
		return false
	}
	major, errMajor := strconv.Atoi(parts[0])
	minor, errMinor := strconv.Atoi(parts[1])
	patch, errPatch := strconv.Atoi(parts[2])
	if errMajor != nil || errMinor != nil || errPatch != nil || major < 0 || minor < 0 || patch < 0 {
		return false
	}
	return major > 0 || major == 0 && minor >= 62
}

// Navidrome's JWT-shaped stream capabilities carry the parent share ID.
// Compare that hint in addition to the full ordered tokens. Navidrome still
// verifies the signature and serves or denies the media probe.
func tokenMatchesShare(token, shareID string) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return true // Older opaque identifiers still need exact ordered equality.
	}
	if parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return false
	}
	var claims struct {
		Share string `json:"sid"`
	}
	return json.Unmarshal(payload, &claims) == nil && claims.Share == shareID
}

type resource struct {
	internal, public url.URL
	opaqueID         string
}

type resolved struct {
	info           shareInfo
	index          int
	audio, artwork *resource
	mime           string
}

type audioReason string

const (
	audioNotRequested audioReason = "audio_not_requested"
	audioEligible     audioReason = "audio_eligible"
	unknownSize       audioReason = "unknown_size"
	sizeLimit         audioReason = "size_limit"
	probeTimeout      audioReason = "probe_timeout"
	audioUnavailable  audioReason = "audio_unavailable"
	unsupportedFormat audioReason = "unsupported_format"
)

type mediaProbe struct {
	mime   string
	size   int64 // -1 means the representation length is unknown.
	reason audioReason
	status int
}

// Bound optional work before the resolution deadline to leave room to render.
const renderReserve = 100 * time.Millisecond

func optionalDeadline(ctx context.Context, budget time.Duration) time.Time {
	end := time.Now().Add(budget)
	if deadline, ok := ctx.Deadline(); ok {
		end = minTime(end, deadline.Add(-renderReserve))
	}
	return end
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func parseShare(page []byte) (shareInfo, string, bool) {
	const marker = "window.__SHARE_INFO__"
	const appMarker = "window.__APP_CONFIG__"
	z := html.NewTokenizer(bytes.NewReader(page))
	var info shareInfo
	var artwork string
	var script, found, appSeen, playerArt bool
	for {
		switch z.Next() {
		case html.ErrorToken:
			info.playerArt = playerArt
			return info, artwork, z.Err() == io.EOF && found && !script
		case html.StartTagToken, html.SelfClosingTagToken:
			t := z.Token()
			script = t.Data == "script"
			if t.Data != "meta" || artwork != "" {
				continue
			}
			var key, value string
			for _, attr := range t.Attr {
				switch attr.Key {
				case "property":
					key = attr.Val
				case "content":
					value = attr.Val
				}
			}
			if strings.EqualFold(key, "og:image") {
				artwork = value
			}
		case html.EndTagToken:
			script = false
		case html.TextToken:
			if !script {
				continue
			}
			body := bytes.TrimSpace(z.Raw())
			if bytes.HasPrefix(body, []byte(appMarker)) {
				var app struct {
					Version string `json:"version"`
				}
				playerArt = !appSeen && scriptJSON(body[len(appMarker):], &app) && selectedArtworkSupported(app.Version)
				appSeen = true
				continue
			}
			if !bytes.HasPrefix(body, []byte(marker)) {
				continue
			}
			if found {
				return info, "", false
			}
			if !scriptJSON(body[len(marker):], &info) || len(info.Tracks) == 0 || len(info.Tracks) > maxTracks {
				return info, "", false
			}
			for _, t := range info.Tracks {
				if !validResourceID(t.ID) {
					return info, "", false
				}
			}
			found = true
		}
	}
}

func scriptJSON(tail []byte, dst any) bool {
	value := bytes.TrimSpace(tail)
	if len(value) == 0 || value[0] != '=' {
		return false
	}
	value = bytes.TrimSpace(bytes.TrimSuffix(bytes.TrimSpace(value[1:]), []byte(";")))
	if len(value) > 0 && value[0] == '"' {
		var inner string
		if json.Unmarshal(value, &inner) != nil {
			return false
		}
		value = []byte(inner)
	}
	return json.Unmarshal(value, dst) == nil
}

func playlistEntries(body []byte) ([]string, bool) {
	lines := strings.Split(strings.TrimPrefix(string(body), "\ufeff"), "\n")
	if strings.TrimSpace(lines[0]) != "#EXTM3U" {
		return nil, false
	}
	var entries []string
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			if _, _, ok := strings.Cut(line, ","); !ok {
				return nil, false
			}
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if len(entries) == maxTracks {
			return nil, false
		}
		entries = append(entries, line)
	}
	return entries, len(entries) > 0
}

// Only these two path families are derived from upstream data. Transport
// requests always use the operator's internal base, including for public URLs.
func (c config) resource(raw, family string) (*resource, bool) {
	if family == "/share/img/" && strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
		raw = c.internal.Scheme + "://" + c.internal.Host + raw
	}
	u, ok := httpURL(raw)
	if !ok {
		return nil, false
	}
	query, err := url.PathUnescape(u.RawQuery)
	if err != nil || strings.ContainsAny(query, "\r\n\x00") {
		return nil, false
	}
	for _, base := range []*url.URL{c.internal, c.browser} {
		if !sameOrigin(u, base) {
			continue
		}
		suffix, ok := strings.CutPrefix(u.EscapedPath(), base.Path+family)
		if !ok {
			continue
		}
		id, err := url.PathUnescape(suffix)
		if err != nil || !validResourceID(id) {
			continue
		}
		mapTo := func(dest *url.URL) url.URL {
			out := endpoint(dest, family+id)
			out.RawPath = dest.Path + family + suffix
			out.RawQuery, out.ForceQuery = u.RawQuery, u.ForceQuery
			return out
		}
		return &resource{mapTo(c.internal), mapTo(c.browser), id}, true
	}
	return nil, false
}

func allowedAddress(ip netip.Addr, explicit bool) bool {
	// IsGlobalUnicast intentionally includes RFC1918 IPv4 and IPv6 ULA. The
	// configured origin and its trusted DNS answers define the operator boundary;
	// only link-local, non-unicast and known metadata addresses are excluded here.
	ip = ip.Unmap()
	switch ip.String() {
	case "100.100.100.200", "168.63.129.16", "fd00:ec2::254":
		return false
	}
	return ip.IsValid() && ip.IsGlobalUnicast() && !ip.IsLinkLocalUnicast() ||
		explicit && ip.IsLoopback()
}

func upstreamClient(base *url.URL) *http.Client {
	dialer := &net.Dialer{Timeout: time.Second, KeepAlive: 30 * time.Second}
	transport := &http.Transport{
		// Proxy is intentionally nil: this dedicated transport does not consult
		// ambient HTTP(S)_PROXY settings for upstream requests.
		DisableCompression: true, MaxIdleConns: 8, MaxIdleConnsPerHost: 8, MaxConnsPerHost: 8,
		IdleConnTimeout: 30 * time.Second, TLSHandshakeTimeout: time.Second,
		ResponseHeaderTimeout: stageTimeout, MaxResponseHeaderBytes: 32 << 10,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, p, err := net.SplitHostPort(address)
			if err != nil || !strings.EqualFold(host, base.Hostname()) || p != port(base) {
				return nil, errors.New("unexpected upstream dial")
			}
			resolve, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			literal, err := netip.ParseAddr(host)
			addrs := []netip.Addr{literal}
			explicit := err == nil
			if !explicit {
				addrs, err = net.DefaultResolver.LookupNetIP(resolve, "ip", host)
				if err != nil {
					return nil, err
				}
			}
			for _, ip := range addrs[:min(4, len(addrs))] {
				if !allowedAddress(ip, explicit) {
					continue
				}
				if conn, err := dialer.DialContext(resolve, network, net.JoinHostPort(ip.String(), p)); err == nil {
					return conn, nil
				}
			}
			if err := resolve.Err(); err != nil {
				return nil, err
			}
			return nil, errors.New("upstream dial failed")
		},
	}
	return &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func upstreamFailure(err error) int {
	var timeout net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		return http.StatusGatewayTimeout
	}
	return http.StatusBadGateway
}

func upstreamStatus(status int) int {
	switch status {
	case 400, 401, 403, 404, 410:
		return http.StatusNotFound
	default:
		return http.StatusBadGateway
	}
}

func (s *service) fetch(ctx context.Context, u url.URL, probe bool) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "musicembed")
	req.Header.Set("Accept-Encoding", "identity")
	if probe {
		req.Header.Set("Range", "bytes=0-0")
	}
	return s.client.Do(req)
}

func mediaType(resp *http.Response) string {
	if len(resp.Header.Values("Content-Type")) != 1 {
		return ""
	}
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return ""
	}
	return kind
}

func identityEncoding(resp *http.Response) bool {
	for _, value := range resp.Header.Values("Content-Encoding") {
		if !strings.EqualFold(strings.TrimSpace(value), "identity") {
			return false
		}
	}
	return true
}

func boundedBody(resp *http.Response, maxBytes int64) ([]byte, int) {
	if resp.ContentLength > maxBytes || !identityEncoding(resp) {
		return nil, 502
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, upstreamFailure(err)
	}
	if int64(len(body)) > maxBytes {
		return nil, 502
	}
	return body, 200
}

func (s *service) metadata(ctx context.Context, u url.URL, stage string, types ...string) (body []byte, status int) {
	start := time.Now()
	defer func() {
		s.log.Debug("upstream", "stage", stage, "status", status, "bytes", len(body), "elapsed", time.Since(start))
	}()
	ctx, cancel := context.WithTimeout(ctx, stageTimeout)
	defer cancel()
	resp, err := s.fetch(ctx, u, false)
	if err != nil {
		return nil, upstreamFailure(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, upstreamStatus(resp.StatusCode)
	}
	kind := mediaType(resp)
	for _, accepted := range types {
		if kind == accepted {
			return boundedBody(resp, maxMetadata)
		}
	}
	return nil, 502
}

func (s *service) probe(ctx context.Context, r *resource) (result mediaProbe) {
	start := time.Now()
	read := 0
	defer func() {
		s.log.Debug("upstream", "stage", "media_probe", "status", result.status, "bytes", read, "elapsed", time.Since(start))
	}()
	result.size = -1
	fail := func(status int) mediaProbe {
		result.status = status
		return result
	}
	unavailable := func(reason audioReason) mediaProbe {
		result.reason = reason
		return fail(200)
	}
	fetchFailure := func(err error) mediaProbe {
		status := upstreamFailure(err)
		if ctx.Err() == nil && status == 504 {
			return unavailable(probeTimeout)
		}
		return fail(status)
	}
	ctxProbe, cancel := context.WithDeadline(ctx, optionalDeadline(ctx, stageTimeout))
	defer cancel()
	if ctxProbe.Err() != nil {
		return fetchFailure(ctxProbe.Err())
	}
	resp, err := s.fetch(ctxProbe, r.internal, true)
	if err != nil {
		return fetchFailure(err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case 400, 401, 403, 404, 410:
		return fail(upstreamStatus(resp.StatusCode))
	}
	// net/http handles wire framing and strips Content-Length from chunked
	// responses. A chunked 200 has unknown length at this layer.
	if !identityEncoding(resp) {
		return fail(502)
	}
	switch resp.StatusCode {
	case 206:
		rangeHeader := resp.Header.Values("Content-Range")
		if len(rangeHeader) != 1 || !oneByteRange.MatchString(rangeHeader[0]) ||
			(resp.ContentLength != -1 && resp.ContentLength != 1) {
			return fail(502)
		}
		total := strings.TrimPrefix(rangeHeader[0], "bytes 0-0/")
		if total != "*" {
			result.size, err = strconv.ParseInt(total, 10, 64)
			if err != nil {
				return fail(502)
			}
		}
	case 200:
		if len(resp.Header.Values("Content-Range")) != 0 || resp.ContentLength == 0 || resp.ContentLength < -1 {
			return fail(502)
		}
		result.size = resp.ContentLength
	case 500, 502, 503, 504:
		if resp.Header.Get("Location") == "" && len(resp.Header.Values("Content-Range")) == 0 {
			return unavailable(audioUnavailable)
		}
		return fail(502)
	default:
		return fail(upstreamStatus(resp.StatusCode))
	}
	kind := mediaType(resp)
	if len(resp.Header.Values("Content-Type")) != 0 && kind == "" ||
		kind == "text/html" || kind == "application/xhtml+xml" || kind == "application/json" {
		// A login or error document is not a clean format mismatch.
		return fail(502)
	}
	var sample [1]byte
	read, err = io.ReadFull(resp.Body, sample[:])
	if err != nil {
		return fetchFailure(err)
	}
	if resp.StatusCode == 206 && resp.ContentLength == -1 {
		n, err := io.ReadFull(resp.Body, sample[:])
		read += n
		if err != io.EOF {
			if err != nil {
				return fetchFailure(err)
			}
			return fail(502)
		}
	}
	if !audioMIME.MatchString(kind) {
		return unavailable(unsupportedFormat)
	}
	result.mime, result.reason = kind, audioEligible
	if result.size < 0 {
		result.reason = unknownSize
	}
	return fail(200)
}

func (s *service) resolve(ctx context.Context, route route) (resolved, int) {
	var result resolved
	path := "/share/" + route.id
	page, status := s.metadata(ctx, endpoint(s.cfg.internal, path), "share", "text/html", "application/xhtml+xml")
	if status != 200 {
		return result, status
	}
	info, art, ok := parseShare(page)
	if !ok || (info.ID != "" && info.ID != route.id) {
		return result, 502
	}
	if route.index >= len(info.Tracks) {
		return result, 404
	}
	m3u, status := s.metadata(ctx, endpoint(s.cfg.internal, path+"/m3u"), "playlist",
		"audio/x-mpegurl", "audio/mpegurl", "application/vnd.apple.mpegurl")
	if status != 200 {
		return result, status
	}
	entries, ok := playlistEntries(m3u)
	if !ok || len(entries) != len(info.Tracks) {
		return result, 502
	}
	for i, entry := range entries {
		stream, ok := s.cfg.resource(entry, "/share/s/")
		if !ok || stream.opaqueID != info.Tracks[i].ID || !tokenMatchesShare(stream.opaqueID, route.id) {
			return result, 502
		}
		if i == route.index {
			result.audio = stream
		}
	}
	result.info, result.index = info, route.index
	result.artwork, _ = s.cfg.resource(art, "/share/img/")
	return result, 200
}
