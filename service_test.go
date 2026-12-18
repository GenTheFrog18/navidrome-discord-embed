// service_test.go is the automated test suite for the musicembed service.
//
// It uses fake Navidrome HTTP servers and synthetic data to check routing,
// share resolution, track selection, embed generation, artwork handling,
// authorization boundaries, limits, timeouts and failure cases. It is test
// code only; the running service does not read this file.
//
// Passing these tests does not prove that every Discord client, a real
// Navidrome instance, or a production deployment will behave correctly.
// Those require separate live verification.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

func settings(values map[string]string) (config, error) {
	return readConfig(func(k string) (string, bool) { v, ok := values[k]; return v, ok })
}

func ptrFloat(value float64) *float64 { return &value }

func atoi(value string) int {
	n, _ := strconv.Atoi(value)
	return n
}

func testConfig(t testing.TB, upstream string) config {
	t.Helper()
	c, err := settings(map[string]string{"NAVIDROME_URL": upstream, "NAVIDROME_BROWSER_URL": "https://music.example", "PUBLIC_URL": "https://embed.example"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestConfig(t *testing.T) {
	minimal := map[string]string{"NAVIDROME_URL": "http://192.0.2.10:4533/music/", "PUBLIC_URL": "https://embed.example/preview/"}
	c, err := settings(minimal)
	if err != nil || c.internal.Path != "/music" || c.public.Path != "/preview" || c.listen != "127.0.0.1:8080" ||
		c.provider != "Navidrome" || c.providerURL != "" || c.accent != "auto" || c.timeout != 5*time.Second || c.level != slog.LevelInfo {
		t.Fatal("minimal configuration differs from contract")
	}
	for _, entry := range [][2]string{
		{"PUBLIC_URL", ""}, {"NAVIDROME_URL", ""}, {"PUBLIC_URL", "https://user:secret@example.org"},
		{"PUBLIC_URL", "https://example.org?"}, {"PUBLIC_URL", "https://example.org#"}, {"PUBLIC_URL", "file:///etc"},
		{"PUBLIC_URL", "https://example.org:0"}, {"PUBLIC_URL", "https://example.org:99999"}, {"PUBLIC_URL", "https://example.org/a%2Fb"},
		{"PUBLIC_URL", "https://example.org/a/../b"}, {"PUBLIC_URL", "https://example.org//a"}, {"PUBLIC_URL", "https://example.org/%"},
		{"PUBLIC_URL", "https://example.org/\\"}, {"PUBLIC_URL", "https://example.org\n"},
		{"PROVIDER_URL", "javascript:fixture"}, {"PROVIDER_NAME", "x\ny"}, {"PROVIDER_NAME", strings.Repeat("曲", 44)},
		{"ACCENT_COLOR", "#abc"}, {"ACCENT_COLOR", ""}, {"LISTEN_ADDR", "no-port"}, {"LISTEN_ADDR", "127.0.0.1:00000"},
		{"LOG_LEVEL", "verbose"}, {"RESOLVE_TIMEOUT", "499ms"}, {"RESOLVE_TIMEOUT", "31s"},
	} {
		v := map[string]string{}
		for k, x := range minimal {
			v[k] = x
		}
		v[entry[0]] = entry[1]
		_, err := settings(v)
		if err == nil || !strings.HasPrefix(err.Error(), entry[0]+" ") || strings.Contains(err.Error(), "secret") {
			t.Errorf("%s accepted invalid configuration or leaked it", entry[0])
		}
	}
	for _, flag := range []string{"--help", "--version", "--check-config", "--secret-fixture"} {
		var out, diagnostics bytes.Buffer
		code := run([]string{flag}, func(k string) (string, bool) { v, ok := minimal[k]; return v, ok }, &out, &diagnostics)
		if (code == 0) != (flag != "--secret-fixture") || strings.Contains(diagnostics.String(), "secret-fixture") {
			t.Fatal("CLI response")
		}
	}
}

func TestImplicitBrowserOriginWarning(t *testing.T) {
	for _, tc := range []struct {
		name, navidrome, browser string
		warn                     bool
	}{
		{"rfc1918", "http://10.0.0.7:4533", "", true},
		{"ula", "http://[fd00::7]:4533", "", true},
		{"loopback", "http://127.0.0.1:4533", "", true},
		{"mapped-loopback", "http://[::ffff:127.0.0.1]:4533", "", true},
		{"link-local", "http://169.254.10.2:4533", "", true},
		{"localhost", "http://localhost:4533", "", true},
		{"localhost-subdomain", "http://music.localhost", "", true},
		{"single-label", "http://fixture-nav", "", true},
		{"local", "http://music.LoCaL", "", true},
		{"lan", "http://music.lan", "", true},
		{"internal", "http://music.internal", "", true},
		{"home-arpa", "http://music.home.arpa", "", true},
		{"cgnat-first", "http://100.64.0.0", "", true},
		{"cgnat-last", "http://100.127.255.255", "", true},
		{"cgnat-mapped", "http://[::ffff:100.64.0.5]", "", true},
		{"below-cgnat", "http://100.63.255.255", "", false},
		{"above-cgnat", "http://100.128.0.0", "", false},
		{"public-suffix-lookalike", "https://notlocal.example", "", false},
		{"public-literal", "http://198.51.100.7:4533", "", false},
		{"public-host", "https://music.example", "", false},
		{"explicit-browser", "http://10.0.0.7:4533", "https://music.example", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{"NAVIDROME_URL": tc.navidrome, "PUBLIC_URL": "https://embed.example"}
			if tc.browser != "" {
				values["NAVIDROME_BROWSER_URL"] = tc.browser
			}
			c, err := settings(values)
			if err != nil {
				t.Fatal(err)
			}
			if c.browserImplicit == (tc.browser != "") || (c.browserImplicit && browserOriginNeedsWarning(c)) != tc.warn {
				t.Fatalf("implicit=%v warning=%v", c.browserImplicit, browserOriginNeedsWarning(c))
			}
		})
	}
	// Exercise root-dot normalization in the warning independently of URL validation.
	for host, want := range map[string]bool{"FIXTURE.": true, "music.InTeRnAl.": true, "music.home.arpa.": true, "music.example.": false} {
		if got := browserOriginNeedsWarning(config{internal: &url.URL{Host: host}}); got != want {
			t.Errorf("warning for %q = %v, want %v", host, got, want)
		}
	}
	values := map[string]string{"NAVIDROME_URL": "http://fixture-nav.internal:4533", "PUBLIC_URL": "https://embed.example"}
	var out, diagnostics bytes.Buffer
	if code := run([]string{"--check-config"}, func(k string) (string, bool) {
		v, ok := values[k]
		return v, ok
	}, &out, &diagnostics); code != 0 || !strings.Contains(diagnostics.String(), "NAVIDROME_BROWSER_URL") || strings.Contains(diagnostics.String(), "fixture-nav.internal") {
		t.Fatalf("sanitized check-config warning: code=%d diagnostics=%q", code, diagnostics.String())
	}
	values["NAVIDROME_BROWSER_URL"] = "https://music.example"
	diagnostics.Reset()
	if code := run([]string{"--check-config"}, func(k string) (string, bool) {
		v, ok := values[k]
		return v, ok
	}, &out, &diagnostics); code != 0 || strings.Contains(diagnostics.String(), "NAVIDROME_BROWSER_URL") {
		t.Fatalf("explicit browser origin warning: code=%d diagnostics=%q", code, diagnostics.String())
	}
}

func pngFixture(t testing.TB, paint color.Color) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 12, 12))
	for y := 0; y < 12; y++ {
		for x := 0; x < 12; x++ {
			img.Set(x, y, paint)
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func referenceShare(id string) shareInfo {
	count := map[string]int{"single": 1, "album": 3, "playlist": 24}[id]
	info := shareInfo{Title: "Collection", Tracks: make([]track, count)}
	for i := range info.Tracks {
		d := 61.7 + float64(i)
		artist := "Artist A"
		if id == "playlist" && i%2 != 0 {
			artist = "Artist B"
		}
		info.Tracks[i] = track{fmt.Sprintf("fixture-%d", i+1), fmt.Sprintf("曲名 %d & <夜>", i+1), artist, "Album", &d}
	}
	return info
}

func shareMarkup(info shareInfo, art string, encoded bool) string {
	data, _ := json.Marshal(info)
	if encoded {
		data, _ = json.Marshal(string(data))
	}
	return fmt.Sprintf("<!doctype html><head><meta property=\"og:image\" content=\"%s\"><script>window.__SHARE_INFO__ = %s;</script></head>", art, data)
}

type fakeNav struct {
	art    []byte
	media  atomic.Int32
	images atomic.Int32
	deny   atomic.Int32
	mu     sync.Mutex
	mutate func(*http.Request, http.ResponseWriter) bool
}

func (f *fakeNav) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	change := f.mutate
	f.mu.Unlock()
	if change != nil && change(r, w) {
		return
	}
	if status := f.deny.Load(); status != 0 {
		w.WriteHeader(int(status))
		return
	}
	if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
		w.WriteHeader(400)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/music")
	switch {
	case strings.HasPrefix(path, "/share/s/"):
		f.media.Add(1)
		if r.Header.Get("Range") != "bytes=0-0" {
			w.WriteHeader(400)
			return
		}
		if strings.HasSuffix(path, "-2") {
			// Simulate a Navidrome transcode with no range support or length.
			w.Header().Set("Content-Type", "audio/mpeg")
			w.(http.Flusher).Flush()
		} else {
			w.Header().Set("Content-Type", "audio/flac")
			w.Header().Set("Content-Range", "bytes 0-0/1000000")
			w.WriteHeader(206)
		}
		fmt.Fprint(w, "a")
	case path == "/share/img/fixture-cover":
		f.images.Add(1)
		w.Header().Set("Content-Type", "image/png")
		w.Write(f.art)
	default:
		id := strings.TrimPrefix(path, "/share/")
		id, m3u := strings.CutSuffix(id, "/m3u")
		info := referenceShare(id)
		if len(info.Tracks) == 0 {
			w.WriteHeader(404)
			return
		}
		base := "https://music.example"
		if strings.HasPrefix(r.URL.Path, "/music/") {
			base += "/public-music"
		}
		if m3u {
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			fmt.Fprint(w, "\ufeff#EXTM3U\r\n\r\n")
			for _, t := range info.Tracks {
				fmt.Fprintf(w, "#EXTINF:61,Song\r\n%s/share/s/%s\r\n", base, t.ID)
			}
		} else {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, shareMarkup(info, base+"/share/img/fixture-cover", id == "single"))
		}
	}
}

func serviceFixture(t testing.TB) (*service, *fakeNav) {
	t.Helper()
	f := &fakeNav{art: pngFixture(t, color.NRGBA{R: 187, G: 68, B: 51, A: 255})}
	origin := httptest.NewServer(f)
	t.Cleanup(origin.Close)
	s := newService(testConfig(t, origin.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(s.client.CloseIdleConnections)
	return s, f
}

func request(s *service, method, path string, crawler bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, nil)
	if crawler {
		r.Header.Set("User-Agent", "Mozilla/5.0 (compatible; Discordbot/2.0; +https://discordapp.com)")
	}
	r.Host = "untrusted.example"
	r.Header.Set("X-Forwarded-Host", "untrusted.example")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type countingReader struct {
	data []byte
	read int
}

func (r *countingReader) Read(p []byte) (int, error) {
	if r.read == len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.read:])
	r.read += n
	return n, nil
}

func decodeTags(body []byte) [][2]string {
	z := html.NewTokenizer(bytes.NewReader(body))
	var tags [][2]string
	for {
		token := z.Next()
		if token == html.ErrorToken {
			return tags
		}
		if token != html.StartTagToken {
			continue
		}
		t := z.Token()
		values := make(map[string]string)
		for _, a := range t.Attr {
			values[a.Key] = a.Val
		}
		if t.Data == "meta" && values["content"] != "" {
			key := values["property"]
			if key == "" {
				key = values["name"]
			}
			tags = append(tags, [2]string{key, values["content"]})
		}
		if t.Data == "link" {
			tags = append(tags, [2]string{"oembed", values["href"]})
		}
	}
}

func TestRoutesBrandingAndMapping(t *testing.T) {
	s, f := serviceFixture(t)
	s.cfg.internal.Path = "/music"
	s.cfg.browser.Path = "/public-music"
	s.cfg.public.Path = "/embed"
	s.cfg.provider = "音楽 & <site>"
	s.cfg.providerURL = "https://brand.example/about"
	for _, v := range []struct {
		method, path string
		code         int
	}{
		{"GET", "/", 404}, {"GET", "/embedx/share/album", 404}, {"GET", "/share/album", 404},
		{"GET", "/embed/healthz", 200}, {"HEAD", "/embed/healthz", 200}, {"POST", "/embed/healthz", 405},
		{"PUT", "/embed/share/album", 405}, {"GET", "/embed/share/album/0", 404}, {"GET", "/embed/share/album/-1", 404},
		{"GET", "/embed/share/album/4", 404}, {"GET", "/embed/share/album/99999999999999999", 404},
		{"GET", "/embed/share/album/nope", 404}, {"GET", "/embed/share/album/2/1", 404},
		{"GET", "/embed/share/%61lbum", 404}, {"GET", "/embed/share/%2falbum", 404}, {"GET", "/embed/share/%252falbum", 404},
		{"GET", "/embed/share/../album", 404}, {"GET", "http://attacker.example/embed/share/album", 404},
		{"GET", "/embed/share/album?" + strings.Repeat("x", 4096), 414},
	} {
		w := request(s, v.method, v.path, true)
		if w.Code != v.code {
			t.Errorf("%s %s returned %d, want %d", v.method, v.path[:min(60, len(v.path))], w.Code, v.code)
		}
		if v.code == 405 && w.Header().Get("Allow") != "GET, HEAD" {
			t.Error("missing Allow")
		}
		if v.method == "HEAD" && w.Body.Len() != 0 {
			t.Error("HEAD body")
		}
	}
	if f.media.Load() != 0 || f.images.Load() != 0 {
		t.Fatal("unexpected media access")
	}
	head := request(s, "HEAD", "/embed/share/album/002", true)
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") == "0" {
		t.Fatal("share HEAD")
	}
	page := request(s, "GET", "/embed/share/album/002?x=never-echo", true)
	if page.Code != 200 {
		t.Fatalf("page %d", page.Code)
	}
	body := page.Body.String()
	for _, value := range []string{"https://music.example/public-music/share/s/fixture-2", "https://embed.example/embed/share/album/2", "audio/mpeg", "og:audio:alt", "theme-color", "&lt;site&gt;"} {
		if !strings.Contains(body, value) {
			t.Errorf("missing %q", value)
		}
	}
	for _, value := range []string{"127.0.0.1", "untrusted.example", "never-echo", "<script", "og:type", "twitter:card"} {
		if strings.Contains(body, value) {
			t.Errorf("unexpected %q", value)
		}
	}
	before := f.media.Load()
	embed := request(s, "GET", "/embed/oembed/album/2.json", false)
	if embed.Code != 200 || !strings.Contains(embed.Body.String(), "https://brand.example/about") {
		t.Fatal("custom provider")
	}
	if f.media.Load() != before || f.images.Load() != 1 {
		t.Fatal("oEmbed probe or repeated artwork")
	}
	s.cfg.providerURL = ""
	s.cfg.accent = "none"
	w := request(s, "GET", "/embed/share/album", true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "og:site_name") ||
		strings.Contains(w.Body.String(), "theme-color") || strings.Contains(w.Body.String(), "oembed") {
		t.Fatal("unlinked provider")
	}
	if request(s, "GET", "/embed/oembed/album.json", false).Code != 404 {
		t.Fatal("oEmbed should be disabled")
	}
	s.cfg.provider = ""
	s.cfg.accent = "#aabbcc"
	w = request(s, "GET", "/embed/share/album", true)
	if w.Code != 200 || strings.Contains(w.Body.String(), "og:site_name") || !strings.Contains(w.Body.String(), "#aabbcc") || f.images.Load() != 1 {
		t.Fatal("no branding or fixed accent")
	}
}

func TestResolverFailures(t *testing.T) {
	const token = "fixture-1"
	s, f := serviceFixture(t)
	s.cfg.accent = "none"
	denyOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect followed")
	}))
	defer denyOrigin.Close()
	for _, stage := range []string{"/share/s/" + token, "/share/single", "/share/single/m3u"} {
		for _, status := range []int{401, 403, 404, 410, 500, 302} {
			f.mu.Lock()
			f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
				if r.URL.Path != stage {
					return false
				}
				w.Header().Set("Location", denyOrigin.URL+"/fixture-private")
				w.WriteHeader(status)
				return true
			}
			f.mu.Unlock()
			page := request(s, "GET", "/share/single", true)
			want := 404
			if status == 500 || status == 302 {
				want = 502
			}
			if page.Code != want || strings.Contains(page.Body.String(), token) {
				t.Fatalf("status mapping %d -> %d at %s", status, page.Code, stage)
			}
		}
	}
	for _, m3u := range []string{
		"#EXTM3U\nhttps://music.example/share/s/fixture-2\n",
		"#EXTM3U\nhttps://music.example/share/s/fixture-2\nhttps://music.example/share/s/fixture-1\nhttps://music.example/share/s/fixture-3",
		"#EXTM3U\nhttps://evil.example/share/s/fixture-1\n",
		"#EXTM3U\nhttps://music.example/share/s/fixture-1\nhttps://music.example/share/s/fixture-2\n",
		"#EXTM3U\n#EXTINF:broken\nhttps://music.example/share/s/fixture-1\n",
	} {
		f.mu.Lock()
		f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
			if !strings.HasSuffix(r.URL.Path, "/m3u") {
				return false
			}
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			fmt.Fprint(w, m3u)
			return true
		}
		f.mu.Unlock()
		if request(s, "GET", "/share/album", true).Code != 502 {
			t.Fatal("unsafe playlist accepted")
		}
	}
}

func TestResourceTrust(t *testing.T) {
	c := testConfig(t, "http://127.0.0.1:4533/local")
	c.browser.Path = "/visible"
	for _, address := range []string{
		"//music.example/visible/share/s/fixture", "https://music.example.bad/visible/share/s/fixture",
		"https://music.example:444/visible/share/s/fixture", "http://music.example/visible/share/s/fixture",
		"https://evil@music.example/visible/share/s/fixture", "https://music.example/visible/share/s/../fixture",
		"https://music.example/visible/share/s/%2e%2e", "https://music.example/visible/share/s/a%252fb",
		"https://music.example/visible/share/s/a%2fb", "https://music.example/visible/share/s/a%5cb",
		"https://music.example/visibleExtra/share/s/fixture", "https://music.example/visible/admin",
		"https://music.example/visible/share/s/fixture#secret", "https://music.example/visible/share/s/fixture?x=%",
		"http://169.254.169.254/share/s/fixture", "http://127.0.0.2:4533/local/share/s/fixture",
		"file:///visible/share/s/fixture", "data:fixture",
	} {
		if _, ok := c.resource(address, "/share/s/"); ok {
			t.Errorf("accepted %q", address)
		}
	}
	for _, tc := range []struct {
		ip       string
		explicit bool
		allowed  bool
	}{
		{"8.8.8.8", false, true}, {"10.0.0.1", false, true}, {"192.168.1.1", false, true},
		{"172.16.0.1", false, true}, {"fd00::1", false, true}, {"::ffff:10.0.0.1", false, true},
		{"127.0.0.1", false, false}, {"127.0.0.1", true, true}, {"::ffff:127.0.0.1", false, false},
		{"::ffff:127.0.0.1", true, true}, {"169.254.169.254", false, false}, {"fe80::1", false, false},
		{"224.0.0.1", false, false}, {"::1", false, false}, {"0.0.0.0", false, false},
		{"255.255.255.255", false, false}, {"100.100.100.200", false, false}, {"168.63.129.16", false, false},
		{"fd00:ec2::254", false, false},
	} {
		if got := allowedAddress(netip.MustParseAddr(tc.ip), tc.explicit); got != tc.allowed {
			t.Errorf("allowedAddress(%s, explicit=%v)=%v, want %v", tc.ip, tc.explicit, got, tc.allowed)
		}
	}
	transport, ok := newService(testConfig(t, "http://127.0.0.1:4533"), slog.Default()).client.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatal("upstream transport unexpectedly inherits a proxy")
	}
	got, ok := c.resource("http://127.0.0.1:4533/local/share/s/a%2Db?first=a%2Fb&second=%20", "/share/s/")
	if !ok || got.opaqueID != "a-b" || got.public.String() != "https://music.example/visible/share/s/a%2Db?first=a%2Fb&second=%20" {
		t.Fatal("signed bytes altered")
	}
}

func TestTransportIgnoresAmbientProxy(t *testing.T) {
	s, _ := serviceFixture(t)
	var proxyHits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxyHits.Add(1) }))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	if got := request(s, "GET", "/share/single", true); got.Code != 200 {
		t.Fatalf("direct request through ambient proxy setting returned %d", got.Code)
	}
	if proxyHits.Load() != 0 {
		t.Fatal("ambient proxy received an upstream request")
	}
}

func TestBoundedResponsesAndCancellation(t *testing.T) {
	s, f := serviceFixture(t)
	s.cfg.timeout = 300 * time.Millisecond
	// Signal when the handler observes cancellation, even for a 200 body.
	cancelled := make(chan struct{})
	f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
		switch r.URL.Path {
		case "/share/s/fixture-1":
			w.Header().Set("Content-Type", "audio/x-fixture")
			w.(http.Flusher).Flush()
			fmt.Fprint(w, "x")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(cancelled)
			return true
		default:
			return false
		}
	}
	s.cfg.accent = "none"
	if w := request(s, "GET", "/share/single", true); w.Code != 200 {
		t.Fatalf("ignored range response %d", w.Code)
	}
	select {
	case <-cancelled:
	case <-time.After(time.Second):
		t.Fatal("probe drained or failed to close body")
	}
	f.mu.Lock()
	f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
		<-r.Context().Done()
		return true
	}
	f.mu.Unlock()
	if w := request(s, "GET", "/share/single", true); w.Code != 504 {
		t.Fatalf("deadline %d", w.Code)
	}
	for _, compressed := range []bool{false, true} {
		f.mu.Lock()
		f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
			w.Header().Set("Content-Type", "text/html")
			if compressed {
				w.Header().Set("Content-Encoding", "gzip")
			}
			w.(http.Flusher).Flush()
			fmt.Fprint(w, strings.Repeat("x", maxMetadata+1))
			return true
		}
		f.mu.Unlock()
		if w := request(s, "GET", "/share/single", true); w.Code != 502 {
			t.Fatalf("oversize/encoding %d", w.Code)
		}
	}
}

func TestChunkedAudioLengthNormalization(t *testing.T) {
	s, f := serviceFixture(t)
	s.cfg.accent = "none"
	closed := make(chan error, 1)
	f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
		if r.URL.Path != "/share/s/fixture-1" {
			return false
		}
		f.media.Add(1)
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Error("missing one-byte Range request")
		}
		conn, wire, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return true
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(3 * time.Second))
		// Send a sample followed by an unfinished body. The client must close
		// the probe without waiting for the rest of the audio.
		fmt.Fprint(wire, "HTTP/1.1 200 OK\r\nContent-Type: audio/mpeg\r\nTransfer-Encoding: chunked\r\nContent-Length: 999999999\r\n\r\n1\r\nx\r\n")
		if err := wire.Flush(); err != nil {
			closed <- err
			return true
		}
		_, err = wire.ReadByte()
		closed <- err
		return true
	}
	transport := s.client.Transport
	s.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := transport.RoundTrip(req)
		if err == nil && req.URL.Path == "/share/s/fixture-1" &&
			(resp.ContentLength != -1 || resp.Header.Get("Content-Length") != "" ||
				len(resp.TransferEncoding) != 1 || resp.TransferEncoding[0] != "chunked") {
			t.Error("expected net/http to normalize to unknown-length chunked")
		}
		return resp, err
	})
	t.Cleanup(transport.(*http.Transport).CloseIdleConnections)
	w := request(s, "GET", "/share/single?debug", true)
	tags := previewTags(w.Body.Bytes())
	if w.Code != 200 || tags["og:audio"] == "" ||
		!strings.HasSuffix(tags["og:description"], "Audio size unknown; attempting playback.") {
		t.Fatalf("normalized audio was not eligible: status=%d tags=%v", w.Code, tags)
	}
	select {
	case err := <-closed:
		if err != io.EOF {
			t.Fatalf("expected the probe to close the unfinished body, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("probe body still open")
	}
	f.deny.Store(410)
	w = request(s, "GET", "/share/single?debug", true)
	if w.Code != 404 || len(previewTags(w.Body.Bytes())) != 0 || f.media.Load() != 1 {
		t.Fatal("fresh authorization did not deny expired share before the audio probe")
	}
}

func TestAdmissionAndRedaction(t *testing.T) {
	s, f := serviceFixture(t)
	s.cfg.providerURL = "https://music.example"
	var logs bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	started, release := make(chan struct{}, maxResolutions), make(chan struct{})
	f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
		if !strings.Contains(r.URL.Path, "CAPABILITY_SENTINEL") {
			return false
		}
		started <- struct{}{}
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "upstream-response-sentinel")
		return true
	}
	var group sync.WaitGroup
	for range maxResolutions {
		group.Go(func() {
			w := request(s, "GET", "/share/CAPABILITY_SENTINEL?secret-query", true)
			if w.Code != 502 {
				t.Errorf("invalid page got %d", w.Code)
			}
		})
	}
	for range maxResolutions {
		select {
		case <-started:
		case <-time.After(time.Second):
			close(release)
			group.Wait()
			t.Fatal("resolutions did not start")
		}
	}
	got := request(s, "GET", "/oembed/single.json", false).Code
	close(release)
	group.Wait()
	if got != 503 {
		t.Fatal("oEmbed did not share admission limit")
	}
	if request(s, "GET", "/oembed/single.json", false).Code != 200 {
		t.Fatal("admission slots not restored")
	}
	for _, sentinel := range []string{"CAPABILITY_SENTINEL", "secret-query", "upstream-response-sentinel", "fixture-1", "127.0.0.1"} {
		if strings.Contains(logs.String(), sentinel) {
			t.Fatal("secret logged")
		}
	}
}

func TestParseAndRange(t *testing.T) {
	info := referenceShare("single")
	page := shareMarkup(info, "", false)
	for _, invalid := range []string{"", "<!--" + page + "-->", page + page,
		`<script>window.__SHARE_INFO__ = {"tracks":[]};</script>`,
		`<script>window.__SHARE_INFO__ = {"tracks":[{}]};</script>`,
		strings.Replace(page, ";</script>", ";anotherAssignment()</script>", 1),
	} {
		if _, _, ok := parseShare([]byte(invalid)); ok {
			t.Error("ambiguous share accepted")
		}
	}
	s, f := serviceFixture(t)
	s.cfg.accent = "none"
	for _, tc := range []struct {
		mime, rng    string
		status, want int
	}{
		{"audio/mp4", "bytes 0-0/200", 206, 200}, {"audio/aac", "bytes 0-0/200", 206, 200},
		{"audio/ogg", "bytes 0-0/200", 206, 200}, {"audio/opus", "bytes 0-0/200", 206, 200},
		{"audio/flac", "bytes 0-1/200", 206, 502}, {"audio/flac", "bytes 0-0/0", 206, 502},
		{"audio/flac", "bytes 0-0/200", 200, 502}, {"video/mp4", "", 200, 200}, {"application/json", "", 200, 502},
		{"application/octet-stream", "", 200, 200}, {"text/html", "", 200, 502}, {"audio/", "", 200, 502},
	} {
		f.mu.Lock()
		f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
			if !strings.HasPrefix(r.URL.Path, "/share/s/") {
				return false
			}
			w.Header().Set("Content-Type", tc.mime)
			if tc.rng != "" {
				w.Header().Set("Content-Range", tc.rng)
			}
			w.WriteHeader(tc.status)
			fmt.Fprint(w, "x")
			return true
		}
		f.mu.Unlock()
		w := request(s, "GET", "/share/single", true)
		wantAudio := tc.status == 206 && tc.want == 200
		if w.Code != tc.want || strings.Contains(w.Body.String(), `property="og:audio"`) != wantAudio {
			t.Errorf("%+v got %d", tc, w.Code)
		}
	}
}

func TestArtworkAndRevocation(t *testing.T) {
	s, f := serviceFixture(t)
	if got := imageAccent(f.art, "image/png"); got != "#bb4433" {
		t.Errorf("dominant color %q", got)
	}
	if imageAccent(f.art, "image/jpeg") != "" || imageAccent([]byte("bad image"), "image/png") != "" {
		t.Error("invalid image")
	}
	if imageAccent(pngFixture(t, color.NRGBA{}), "image/png") != "" {
		t.Error("transparent art")
	}
	for _, path := range []string{"/share/album", "/share/album/2", "/share/album/3"} {
		w := request(s, "GET", path, true)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "#bb4433") {
			t.Fatal("auto accent")
		}
	}
	if f.images.Load() != 1 {
		t.Fatal("missing cache reuse")
	}
	f.deny.Store(410)
	for _, path := range []string{"/share/album", "/oembed/album/2.json"} {
		w := request(s, "GET", path, true)
		if w.Code != 404 || strings.Contains(w.Body.String(), "fixture-") {
			t.Fatal("stale authorization")
		}
	}
	now := time.Now()
	cache := colorCache{entries: make(map[[32]byte]colorEntry)}
	for i := 0; i <= colorEntries; i++ {
		key := [32]byte{byte(i), byte(i >> 8)}
		cache.put(key, "#ffffff", now.Add(time.Duration(i)*time.Second))
	}
	if len(cache.entries) != colorEntries || cache.get([32]byte{}, now) != "" ||
		cache.get([32]byte{1}, now.Add(2*colorTTL)) != "" {
		t.Fatal("cache limit/expiry")
	}
}

const webpFixtureBase64 = "UklGRrIBAABXRUJQVlA4TKUBAAAvSsAYAA8w//M///MfeJAkbXvaSG7m8Q3GfYSBJekwQztm/IcZlgwnmWImn2BK7aFmBtnVir6q//8VOkFE/xm4baTIu8c48ArEo6+B3zFKYln3pqClSCKX0begFTAXFOLXHSyF8cCNcZEG4OywuA4KVVfJCiArU7GAgJI8+lJP/OKMT/fBAjevg1cYB7YVkFuWga2lyPi5I0HFy5YTpWIHg0RZpkniRVW9odHAKOwosWuOGdxIyn2OvaCDvhg/we6TwadPBPbqBV58MsLmMJ8yZnOWk8SRz4N+QoyPL+MnamzMvcE1rHNEr91F9GKZPVUcS9w7PhhH36suB9qPeYb/oLk6cuTiJ0wOK3m5h1cKjW6EVZCYMK7dxcKCBdgP9HkKr9gkAO2P8GKZGWVdIAatQa+1IDpt6qyorVwdy01xdW8Jkfk6xjEXmVQQ+HQdFr6OKhIN34dXWq0+0qr6EJSCeeVLH9+gvGTLyqM65PQ44ihzlTXxQKjKbAvshXgir7Lil9w4L2bvMycmjQcqXaMCO6BlY28i+FOLzbfI1vEqxAhotocAAA=="

func TestWebPArtwork(t *testing.T) {
	data, err := base64.StdEncoding.DecodeString(webpFixtureBase64)
	if err != nil {
		t.Fatal(err)
	}
	if got := imageAccent(data, "image/webp"); got != "#bcbcbc" {
		t.Fatalf("valid WebP accent=%q, want #bcbcbc", got)
	}
	for _, bad := range [][]byte{data[:len(data)/2], []byte("RIFFnot-webp")} {
		if got := imageAccent(bad, "image/webp"); got != "" {
			t.Fatalf("malformed WebP produced %q", got)
		}
	}

	s, f := serviceFixture(t)
	route, _ := parseRoute("/share/single")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	resolved, status := s.resolve(ctx, route)
	resolved.mime = s.probe(ctx, resolved.audio).mime
	if status != 200 || resolved.mime == "" || resolved.artwork == nil || f.media.Load() != 1 {
		t.Fatalf("valid audio/artwork fixture did not resolve: status=%d media=%d", status, f.media.Load())
	}
	oversized := append(append([]byte(nil), data...), bytes.Repeat([]byte{0}, artworkBytes+1)...)
	reader := &countingReader{data: oversized}
	s.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    http.StatusOK,
			Header:        http.Header{"Content-Type": []string{"image/webp"}},
			ContentLength: -1,
			Body:          io.NopCloser(reader),
			Request:       req,
		}, nil
	})}
	accent := s.accent(ctx, &resolved, false)
	if accent != "#808080" {
		t.Fatalf("oversized verified WebP fallback accent %q", accent)
	}
	if reader.read != artworkBytes+1 {
		t.Fatalf("oversized WebP read %d bytes, want exactly body budget plus sentinel %d", reader.read, artworkBytes+1)
	}
	var body bytes.Buffer
	if err := preview(&body, s.cfg, route, resolved, accent, ""); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body.String(), "#808080") || strings.Count(body.String(), `property="og:audio"`) != 1 {
		t.Fatal("oversized optional artwork invalidated the native audio preview")
	}
}

func TestTrackDurationBoundaries(t *testing.T) {
	limit := float64(math.MaxInt64) / maxTracks
	for _, tc := range []struct {
		value *float64
		ok    bool
	}{
		{nil, false}, {ptrFloat(-1), false}, {ptrFloat(math.NaN()), false}, {ptrFloat(math.Inf(1)), false},
		{ptrFloat(math.Nextafter(limit, 0)), true}, {ptrFloat(limit), false}, {ptrFloat(math.Nextafter(limit, math.Inf(1))), false},
	} {
		if _, got := trackDuration(tc.value); got != tc.ok {
			t.Fatalf("trackDuration(%v)=%v, want %v", tc.value, got, tc.ok)
		}
	}
	accepted := math.Nextafter(limit, 0)
	info := shareInfo{Tracks: make([]track, maxTracks)}
	for i := range info.Tracks {
		info.Tracks[i] = track{Title: "x", Duration: &accepted}
	}
	description := collectionDescription(info, maxTracks-1)
	if !fitsDescription(description) || !strings.HasPrefix(description, fmt.Sprintf("%d tracks | ", maxTracks)) || strings.Contains(description, "-") {
		t.Fatalf("maximum accepted collection duration was not deterministic and nonnegative: %q", description)
	}
}

func TestDescriptionExtremes(t *testing.T) {
	for _, n := range []int{349, 350, 351} {
		if fitsDescription(strings.Repeat("a", n)) != (n <= 350) {
			t.Fatal("byte boundary")
		}
	}
	for _, n := range []int{19, 20, 21} {
		if fitsDescription(strings.Repeat("a\n", n-1)+"a") != (n <= 20) {
			t.Fatal("line boundary")
		}
	}
	info := referenceShare("playlist")
	info.AlbumArtist = strings.Repeat("合唱", 500)
	info.Tracks[12].Title = strings.Repeat("歌🎵é", 300) + "\x00\n" + string([]byte{0xff})
	info.Tracks[12].Artist = strings.Repeat("別", 800)
	info.Tracks[0].Duration = nil
	got := collectionDescription(info, 12)
	if !fitsDescription(got) || !utf8.ValidString(got) || !strings.Contains(got, "▸ 13. 歌") ||
		!strings.Contains(got, "… 12 earlier tracks") || !strings.Contains(got, "… 11 more tracks") ||
		strings.Contains(got, "24 tracks |") || strings.HasSuffix(got, "\n") {
		t.Fatalf("bad selected-only description %q", got)
	}
}

func TestWindowOptimality(t *testing.T) {
	const count = 24
	rowNumber := regexp.MustCompile(`(?m)^(?:▸ )?([0-9]+)\. `)
	for _, scale := range []int{1, 5, 16} {
		info := shareInfo{Tracks: make([]track, count)}
		for i := range info.Tracks {
			info.Tracks[i].Title = strings.Repeat("歌", 1+i%scale)
		}
		for selected := range info.Tracks {
			numbers := rowNumber.FindAllStringSubmatch(collectionDescription(info, selected), -1)
			bestSize, bestBalance, bestLeft := 0, count, 0
			for left := 0; left <= selected; left++ {
				for right := selected; right < count; right++ {
					// Independent byte/line count for header, omissions and rows.
					bytes, lines := len("24 tracks")+2, 2
					if left > 0 {
						bytes += len(fmt.Sprintf("… %d earlier tracks\n", left)) + 1
						lines += 2
					} else if left < selected {
						bytes++
						lines++
					}
					if right < count-1 {
						bytes += len(fmt.Sprintf("\n… %d more tracks", count-right-1))
						lines++
					}
					for i := left; i <= right; i++ {
						bytes += len(info.Tracks[i].Title) + len("01. ")
						lines++
						if i != left {
							bytes++
						}
					}
					bytes += len("▸ ")
					if selected < count-1 {
						bytes++
						lines++
					}
					if bytes > 350 || lines > 20 {
						continue
					}
					size := right - left + 1
					balance := max(selected-left-(right-selected), right-selected-(selected-left))
					if size > bestSize || (size == bestSize && balance < bestBalance) {
						bestSize, bestBalance, bestLeft = size, balance, left
					}
				}
			}
			if len(numbers) != bestSize {
				t.Fatalf("visible rows %d, want %d, scale %d, selection %d", len(numbers), bestSize, scale, selected)
			}
			for i, match := range numbers {
				if match[1] != fmt.Sprintf("%02d", bestLeft+i+1) {
					t.Fatal("window is not the best contiguous range")
				}
			}
		}
	}
}

func TestLargeCollectionWindowProperties(t *testing.T) {
	rowNumber := regexp.MustCompile(`(?m)^(?:▸ )?([0-9]+)\. `)
	earlier := regexp.MustCompile(`… ([0-9]+) earlier tracks`)
	later := regexp.MustCompile(`… ([0-9]+) more tracks`)
	for _, count := range []int{1, 2, 20, 21, 64, 256, 1000} {
		info := shareInfo{Tracks: make([]track, count)}
		for i := range info.Tracks {
			info.Tracks[i] = track{Title: strings.Repeat("曲🎵", 1+i%7), Artist: fmt.Sprintf("Artist %d", i%3)}
		}
		for _, selected := range []int{0, count / 2, count - 1} {
			got := collectionDescription(info, selected)
			if !fitsDescription(got) || !strings.Contains(got, fmt.Sprintf("▸ %02d. ", selected+1)) || strings.Count(got, "▸ ") != 1 {
				t.Fatalf("count=%d selection=%d lost selected row: %q", count, selected, got)
			}
			matches := rowNumber.FindAllStringSubmatch(got, -1)
			if len(matches) == 0 {
				t.Fatal("no collection rows")
			}
			first, _ := strconv.Atoi(matches[0][1])
			last, _ := strconv.Atoi(matches[len(matches)-1][1])
			for i := 1; i < len(matches); i++ {
				previous := matches[i-1][1]
				current := matches[i][1]
				if current != fmt.Sprintf("%02d", atoi(previous)+1) && current != fmt.Sprintf("%d", atoi(previous)+1) {
					t.Fatalf("non-contiguous rows count=%d selection=%d: %q", count, selected, got)
				}
			}
			before, after := 0, 0
			if match := earlier.FindStringSubmatch(got); match != nil {
				before, _ = strconv.Atoi(match[1])
			}
			if match := later.FindStringSubmatch(got); match != nil {
				after, _ = strconv.Atoi(match[1])
			}
			if before != first-1 || after != count-last {
				t.Fatalf("omission bounds count=%d selection=%d: first=%d last=%d before=%d after=%d", count, selected, first, last, before, after)
			}
			if len(matches)+before+after != count {
				t.Fatalf("omission accounting count=%d selection=%d: rows=%d before=%d after=%d", count, selected, len(matches), before, after)
			}
		}
	}
}

func TestTLSVerification(t *testing.T) {
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("untrusted TLS accepted") }))
	defer upstream.Close()
	s := newService(testConfig(t, upstream.URL), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if request(s, "GET", "/share/single", true).Code != 502 {
		t.Fatal("untrusted TLS")
	}
}

func FuzzParsers(f *testing.F) {
	f.Add("/share/album/1")
	f.Add(shareMarkup(referenceShare("single"), "", true))
	f.Add("#EXTM3U\nhttps://music.example/share/s/fixture")
	f.Fuzz(func(t *testing.T, value string) {
		if len(value) > 64<<10 {
			return
		}
		parseRoute(value)
		parseShare([]byte(value))
		playlistEntries([]byte(value))
	})
}

func FuzzDescription(f *testing.F) {
	f.Add("アルバム🎵", "Artist", byte(12))
	f.Fuzz(func(t *testing.T, title, artist string, index byte) {
		if len(title)+len(artist) > 8192 {
			return
		}
		info := referenceShare("playlist")
		i := int(index) % len(info.Tracks)
		info.Tracks[i].Title = title
		info.Tracks[i].Artist = artist
		got := collectionDescription(info, i)
		if !fitsDescription(got) || !utf8.ValidString(got) || !strings.Contains(got, fmt.Sprintf("▸ %02d. ", i+1)) {
			t.Fatal("invalid window")
		}
	})
}

func BenchmarkPreview(b *testing.B) {
	s, _ := serviceFixture(b)
	for _, path := range []string{"/share/single", "/share/playlist/13"} {
		b.Run(path, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if request(s, "GET", path, true).Code != 200 {
					b.Fatal("request failed")
				}
			}
		})
	}
}

func BenchmarkArtwork(b *testing.B) {
	data := pngFixture(b, color.NRGBA{R: 201, G: 55, B: 35, A: 255})
	b.ReportAllocs()
	for b.Loop() {
		if imageAccent(data, "image/png") == "" {
			b.Fatal("artwork")
		}
	}
}

func TestOptionalArtworkDeadline(t *testing.T) {
	s, f := serviceFixture(t)
	s.cfg.timeout = 350 * time.Millisecond
	f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
		if !strings.Contains(r.URL.Path, "/img/") {
			return false
		}
		<-r.Context().Done()
		return true
	}
	w := request(s, "GET", "/share/single", true)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "#808080") || !strings.Contains(w.Body.String(), "og:audio") {
		t.Fatal("art timeout suppressed audio")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest("GET", "/share/single", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, r)
	if rec.Code != 502 {
		t.Fatalf("cancelled request returned %d", rec.Code)
	}
}

func TestOptionalArtworkSafety(t *testing.T) {
	s, f := serviceFixture(t)
	huge := append([]byte(nil), f.art...)
	binary.BigEndian.PutUint32(huge[16:20], 20000)
	binary.BigEndian.PutUint32(huge[29:33], crc32.ChecksumIEEE(huge[12:29]))
	if imageAccent(huge, "image/png") != "" {
		t.Fatal("oversized dimensions")
	}
	for _, test := range []struct {
		status    int
		url, mime string
		body      []byte
		keep      bool
	}{
		{200, "https://not-nav.example/share/img/test", "image/png", f.art, false},
		{200, "https://music.example/share/img/test", "image/png", huge, true},
		{200, "https://music.example/share/img/test", "image/png", make([]byte, artworkBytes+1), false},
		{200, "https://music.example/share/img/test", "text/html", []byte("error"), false},
		{404, "https://music.example/share/img/test", "text/plain", nil, false},
		{302, "https://music.example/share/img/test", "text/plain", nil, false},
	} {
		f.mu.Lock()
		f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
			switch r.URL.Path {
			case "/share/single":
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, shareMarkup(referenceShare("single"), test.url, false))
			case "/share/img/test":
				w.Header().Set("Content-Type", test.mime)
				w.Header().Set("Location", "http://169.254.169.254/")
				w.WriteHeader(test.status)
				w.Write(test.body)
			default:
				return false
			}
			return true
		}
		f.mu.Unlock()
		w := request(s, "GET", "/share/single", true)
		if w.Code != 200 || strings.Contains(w.Body.String(), "og:image") != test.keep ||
			strings.Contains(w.Body.String(), "#808080") != test.keep {
			t.Fatal("optional artwork response")
		}
	}
	s2, f2 := serviceFixture(t)
	for range maxArtworkJobs {
		s2.artSlots <- struct{}{}
	}
	w := request(s2, "GET", "/share/album/2", true)
	if w.Code != 200 || f2.images.Load() != 0 || !strings.Contains(w.Body.String(), "#808080") {
		t.Fatal("busy art queue")
	}
}

func TestCurrentPlaylistOrderAndParentBinding(t *testing.T) {
	s, f := serviceFixture(t)
	s.cfg.accent = "none"
	token := func(parent string) string {
		body, _ := json.Marshal(map[string]string{"sid": parent})
		return "fixture." + base64.RawURLEncoding.EncodeToString(body) + ".fake"
	}
	if !tokenMatchesShare(token("album"), "album") || tokenMatchesShare(token("elsewhere"), "album") {
		t.Fatal("parent share mismatch")
	}
	for _, tc := range []struct {
		name, value string
		want        bool
	}{
		{"matching", token("album"), true},
		{"mismatch", token("elsewhere"), false},
		{"missing-claim", "fixture." + base64.RawURLEncoding.EncodeToString([]byte(`{"x":"album"}`)) + ".fake", false},
		{"malformed-claim", "fixture.not-base64.fake", false},
		{"empty-part", "fixture..fake", false},
		{"opaque", "ordered-opaque-capability", true},
	} {
		if got := tokenMatchesShare(tc.value, "album"); got != tc.want {
			t.Errorf("%s token match=%v, want %v", tc.name, got, tc.want)
		}
	}
	for phase := 0; phase < 5; phase++ {
		info := referenceShare("album")
		info.ID = "album"
		if phase == 1 || phase == 2 {
			info.Tracks[0], info.Tracks[1] = info.Tracks[1], info.Tracks[0]
		}
		if phase == 3 {
			info.Tracks[0].ID = token("elsewhere")
		}
		if phase == 4 {
			info.Tracks[0].ID = token("album")
		}
		f.mu.Lock()
		f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
			switch r.URL.Path {
			case "/share/album":
				w.Header().Set("Content-Type", "text/html")
				fmt.Fprint(w, shareMarkup(info, "", false))
			case "/share/album/m3u":
				w.Header().Set("Content-Type", "audio/x-mpegurl")
				fmt.Fprintln(w, "#EXTM3U")
				tracks := info.Tracks
				if phase == 2 {
					tracks = referenceShare("album").Tracks
				}
				for i, tr := range tracks {
					entry := "https://music.example/share/s/" + tr.ID
					if phase == 4 && i == 0 {
						entry += "?sig=%2Fopaque%20query"
					}
					fmt.Fprintln(w, entry)
				}
			default:
				return false
			}
			return true
		}
		f.mu.Unlock()
		beforeMedia := f.media.Load()
		w := request(s, "GET", "/share/album/1", true)
		if phase < 2 {
			want := fmt.Sprintf("https://music.example/share/s/fixture-%d", phase+1)
			if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
				t.Fatal("playlist did not re-resolve")
			}
		} else if phase == 4 {
			wantAudio := "https://music.example/share/s/" + info.Tracks[0].ID + "?sig=%2Fopaque%20query"
			if w.Code != 200 || !strings.Contains(w.Body.String(), wantAudio) || f.media.Load() != beforeMedia+1 {
				t.Fatalf("matching parent-bound capability failed: status=%d media=%d body=%q", w.Code, f.media.Load(), w.Body.String())
			}
		} else if w.Code != 502 || strings.Contains(w.Body.String(), "og:audio") || f.media.Load() != beforeMedia {
			t.Fatal("mismatched playlist emitted media")
		}
	}
}

func TestWireLimits(t *testing.T) {
	s, _ := serviceFixture(t)
	server := httptest.NewUnstartedServer(s)
	server.Config = s.httpServer(context.Background())
	server.Config.ReadHeaderTimeout = 150 * time.Millisecond
	server.Start()
	defer server.Close()
	for _, tc := range []struct {
		data   string
		status int
	}{
		{"GET /share/%XX HTTP/1.1\r\nHost: fixture.example\r\nConnection: close\r\n\r\n", 400},
		{"GET /healthz HTTP/1.1\r\nHost: fixture.example\r\nX-Fill: " + strings.Repeat("x", 32<<10) + "\r\n\r\n", 431},
	} {
		conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conn.SetDeadline(time.Now().Add(time.Second))
		_, _ = io.WriteString(conn, tc.data)
		head := make([]byte, 12)
		_, err = io.ReadFull(conn, head)
		conn.Close()
		if err != nil || !strings.HasSuffix(string(head), fmt.Sprint(tc.status)) {
			t.Fatalf("wire status %q %v", head, err)
		}
	}
	conn, err := net.DialTimeout("tcp", server.Listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(time.Second))
	_, _ = io.WriteString(conn, "GET /healthz HTTP/1.1\r\nHost: fixture")
	_, err = io.ReadAll(conn)
	if err != nil {
		t.Fatalf("slow header connection held open: %v", err)
	}
}

func TestCanonicalTargets(t *testing.T) {
	s, _ := serviceFixture(t)
	r, _ := parseRoute("/share/album/2")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	data, status := s.resolve(ctx, r)
	if status != 200 {
		t.Fatal(status)
	}
	var body bytes.Buffer
	data.mime = s.probe(ctx, data.audio).mime
	if preview(&body, s.cfg, r, data, "", "") != nil {
		t.Fatal("render collection")
	}
	var got string
	for _, tag := range decodeTags(body.Bytes()) {
		if tag[0] == "og:url" {
			got = tag[1]
		}
	}
	if got != "https://embed.example/share/album/2" || strings.Count(body.String(), `property="og:audio"`) != 1 || !strings.Contains(body.String(), "og:audio:alt") {
		t.Fatalf("collection canonical or audio metadata: %q", got)
	}
	single, _ := parseRoute("/share/single")
	data, status = s.resolve(ctx, single)
	if status != 200 {
		t.Fatal(status)
	}
	body.Reset()
	data.mime = s.probe(ctx, data.audio).mime
	if preview(&body, s.cfg, single, data, "", "") != nil {
		t.Fatal("render single")
	}
	got = ""
	for _, tag := range decodeTags(body.Bytes()) {
		if tag[0] == "og:url" {
			got = tag[1]
		}
	}
	if got != "https://music.example/share/single" {
		t.Fatalf("single canonical %q", got)
	}
}
