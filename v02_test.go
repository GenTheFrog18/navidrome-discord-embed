package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"image/color"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"
)

func previewTags(body []byte) map[string]string {
	tags := map[string]string{}
	for _, tag := range decodeTags(body) {
		tags[tag[0]] = tag[1]
	}
	return tags
}

func TestV02Config(t *testing.T) {
	for _, name := range []string{"MAX_PREVIEW_AUDIO_MIB", "MAX_AUDIO_ONLY_MIB"} {
		for _, value := range []string{"", "-1", "+1", "1.5", "8796093022208", "secret.example", "0", "8796093022207"} {
			c, err := settings(map[string]string{"NAVIDROME_URL": "https://music.example", "PUBLIC_URL": "https://embed.example", name: value})
			if value != "0" && value != "8796093022207" {
				if err == nil || !strings.HasPrefix(err.Error(), name) || strings.Contains(err.Error(), "secret.example") {
					t.Fatal("invalid config accepted or unsafe error", err)
				}
			} else if err != nil || (name == "MAX_AUDIO_ONLY_MIB" && c.maxPreview != 32<<20) ||
				(name == "MAX_PREVIEW_AUDIO_MIB" && c.maxAudioOnly != 39<<20) {
				t.Fatal("independent cap rejected", err)
			}
		}
	}
}

func TestV02Caps(t *testing.T) {
	for _, tc := range []struct {
		mode string
		cap  int64
	}{{"", 32 << 20}, {"/t", 32 << 20}, {"/a", 39 << 20}} {
		for _, wire := range []int{200, 206} {
			for _, delta := range []int64{-1, 0, 1} {
				s, f := serviceFixture(t)
				f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
					if r.URL.Path != "/share/s/fixture-2" {
						return false
					}
					f.media.Add(1)
					w.Header().Set("Content-Type", "audio/mpeg")
					if wire == 206 {
						w.Header().Set("Content-Range", fmt.Sprintf("bytes 0-0/%d", tc.cap+delta))
					} else {
						w.Header().Set("Content-Length", fmt.Sprint(tc.cap+delta))
					}
					w.WriteHeader(wire)
					fmt.Fprint(w, "a")
					return true
				}
				w := request(s, "GET", "/share/album/2"+tc.mode+"?debug", true)
				tags := previewTags(w.Body.Bytes())
				if w.Code != 200 || (tags["og:audio"] != "") != (delta <= 0) || f.media.Load() != 1 {
					t.Fatalf("mode %q wire %d delta %d status %d probes %d", tc.mode, wire, delta, w.Code, f.media.Load())
				}
				if delta > 0 {
					d := tags["og:description"]
					if !strings.Contains(d, fmt.Sprintf("/ %d MiB", tc.cap>>20)) ||
						(tc.mode == "/t" && tags["og:title"] != "曲名 2 & <夜>") ||
						(tc.mode != "/t" && !strings.Contains(d, "▸ 02.")) {
						t.Fatal("fallback metadata", tags)
					}
					s.cfg.maxPreview, s.cfg.maxAudioOnly = 0, 0
					if w := request(s, "GET", "/share/album/2"+tc.mode, true); previewTags(w.Body.Bytes())["og:audio"] == "" {
						t.Fatal("cap=0 still gated audio")
					}
				}
			}
		}
	}
}

func TestV02Modes(t *testing.T) {
	s, f := serviceFixture(t)
	s.cfg.providerURL = "https://brand.example/"
	for _, mode := range []string{"", "/a", "/n", "/c", "/t"} {
		for _, selection := range []string{"", "/002"} {
			path := "/share/album" + selection + mode
			old := f.media.Load()
			browser := request(s, "GET", path+"?debug", false)
			if browser.Code != 302 || browser.Header().Get("Location") != "https://music.example/share/album" || f.media.Load() != old {
				t.Fatal("browser changed", path)
			}
			w := request(s, "GET", path+"?debug", true)
			tags := previewTags(w.Body.Bytes())
			audio := mode != "/n" && mode != "/c"
			if w.Code != 200 || (tags["og:audio"] != "") != audio || (!audio && f.media.Load() != old) {
				t.Fatal("mode result", path, w.Code)
			}
			if mode == "/a" {
				if len(tags) != 3 || strings.Contains(w.Body.String(), "<title>") {
					t.Fatal("nonminimal audio path", tags)
				}
			} else if !strings.HasSuffix(tags["og:url"], "?debug") || strings.Contains(tags["og:description"], "Debug:") || !strings.Contains(tags["og:description"], "Audio ") {
				t.Fatal("debug identity", tags)
			}
			if mode == "/c" && (tags["twitter:card"] != "summary_large_image" || tags["og:title"] != "Album" || tags["theme-color"] == "") {
				t.Fatal("cover card", tags)
			}
			if mode == "/t" && (!strings.HasPrefix(tags["og:description"], "Album\nArtist A") || strings.Contains(tags["og:description"], " tracks")) {
				t.Fatal("track card", tags)
			}
		}
	}
	for _, q := range []string{"?debug=private-marker", "?debug&debug=", "?debug=&x=%"} {
		if w := request(s, "GET", "/share/album/2/n"+q, true); w.Code != 200 || strings.Contains(w.Body.String(), "Debug:") || strings.Contains(w.Body.String(), "private-marker") {
			t.Fatal("invalid debug leaked")
		}
	}
	if w := request(s, "GET", "/share/album/2/n?debug=", true); !strings.Contains(w.Body.String(), "Audio not requested.") || strings.Contains(w.Body.String(), "Debug:") {
		t.Fatal("empty value flag")
	}
	for _, p := range []string{"/x", "/T", "/a/2", "/2/n/t", "/2/n/", "/3/4/c", "/4/a", "/%61", "/0/n", "/10001/n"} {
		if w := request(s, "GET", "/share/album"+p+"?debug", true); w.Code != 404 {
			t.Fatal("ambiguous route", p, w.Code)
		}
	}
	f.deny.Store(410)
	for _, mode := range []string{"", "/a", "/n", "/c", "/t"} {
		w := request(s, "GET", "/share/album/2"+mode+"?debug", true)
		if w.Code != 404 || len(previewTags(w.Body.Bytes())) != 0 {
			t.Fatal("invalidated share exposed metadata")
		}
	}
}

func TestV02ProbeFailureAndDeadline(t *testing.T) {
	s, f := serviceFixture(t)
	for _, tc := range []struct {
		status, want int
		reason       string
	}{
		{401, 404, ""}, {403, 404, ""}, {410, 404, ""}, {302, 502, ""}, {503, 200, "temporarily unavailable"}, {200, 200, "Unsupported audio type"},
	} {
		f.mu.Lock()
		f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
			if r.URL.Path != "/share/s/fixture-2" {
				return false
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(tc.status)
			fmt.Fprint(w, "x")
			return true
		}
		f.mu.Unlock()
		w := request(s, "GET", "/share/album/2/a?debug", true)
		tags := previewTags(w.Body.Bytes())
		if w.Code != tc.want || tags["og:audio"] != "" || !strings.Contains(tags["og:description"], tc.reason) || (tc.want != 200 && len(tags) > 0) {
			t.Fatal(tc, w.Code, tags)
		}
	}
	s.cfg.timeout = 550 * time.Millisecond
	var probes atomic.Int32
	f.mu.Lock()
	f.mutate = func(r *http.Request, _ http.ResponseWriter) bool {
		if r.URL.Path != "/share/s/fixture-2" {
			return false
		}
		probes.Add(1)
		<-r.Context().Done()
		return true
	}
	f.mu.Unlock()
	w := request(s, "GET", "/share/album/2/a?debug", true)
	tags := previewTags(w.Body.Bytes())
	if w.Code != 200 || probes.Load() != 1 || tags["og:audio"] != "" || !strings.Contains(tags["og:description"], "probe timed out") {
		t.Fatal("optional timeout", w.Code, tags)
	}
	f.mu.Lock()
	f.mutate = func(r *http.Request, _ http.ResponseWriter) bool {
		if !strings.HasSuffix(r.URL.Path, "/m3u") {
			return false
		}
		<-r.Context().Done()
		return true
	}
	f.mu.Unlock()
	if w := request(s, "GET", "/share/album/2/n?debug", true); w.Code != 504 || len(previewTags(w.Body.Bytes())) != 0 {
		t.Fatal("required timeout", w.Code)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", "/share/album/2?debug", nil).WithContext(ctx)
	req.Header.Set("User-Agent", "Discordbot")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code == 200 || len(previewTags(w.Body.Bytes())) != 0 {
		t.Fatal("cancelled resolution emitted preview")
	}
}

func TestV02DebugWindow(t *testing.T) {
	tracks := make([]track, 100)
	for i := range tracks {
		tracks[i] = track{Title: strings.Repeat("夜<>", 140), Artist: strings.Repeat("演者", 100)}
	}
	const diagnostic = "Audio probe timed out."
	for _, i := range []int{0, 50, 99} {
		d := collectionWindow(shareInfo{Tracks: tracks}, i, descriptionBytes-len(diagnostic)-1, descriptionLines-1) + "\n" + diagnostic
		if !utf8.ValidString(d) || !fitsDescription(d) || !strings.Contains(d, fmt.Sprintf("▸ %02d.", i+1)) {
			t.Fatal(d)
		}
	}
}

func TestV02PlayerArtwork(t *testing.T) {
	s, f := serviceFixture(t)
	info := referenceShare("album")
	appVersion := "0.65.0 (fixture)"
	for i := range info.Tracks {
		info.Tracks[i].ID = "fixture." + base64.RawURLEncoding.EncodeToString([]byte("{\"sid\":\"album\"}")) + fmt.Sprintf(".%d", i)
	}
	red := pngFixture(t, color.NRGBA{R: 180, G: 60, B: 55, A: 255})
	blue := pngFixture(t, color.NRGBA{R: 55, G: 90, B: 180, A: 255})
	f.mutate = func(r *http.Request, w http.ResponseWriter) bool {
		switch {
		case r.URL.Path == "/share/album":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, shareMarkup(info, "https://music.example/share/img/fixture-cover", false),
				"<script>window.__APP_CONFIG__ = {\"version\":\"", appVersion, "\"};</script>")
		case r.URL.Path == "/share/album/m3u":
			w.Header().Set("Content-Type", "audio/x-mpegurl")
			fmt.Fprintln(w, "#EXTM3U")
			for _, tr := range info.Tracks {
				fmt.Fprintln(w, "https://music.example/share/s/"+tr.ID+"?representation=original")
			}
		case strings.HasPrefix(r.URL.Path, "/share/img/fixture."):
			f.images.Add(1)
			if r.URL.RawQuery != "size=300&square=true" {
				t.Error("wrong player artwork query")
			}
			w.Header().Set("Content-Type", "image/png")
			switch r.URL.Path {
			case "/share/img/" + info.Tracks[0].ID:
				w.Write(red)
			case "/share/img/" + info.Tracks[1].ID:
				w.Write(blue)
			default:
				w.Write([]byte("corrupt header"))
			}
		default:
			return false
		}
		return true
	}
	for _, tc := range []struct{ path, art, accent string }{
		{"/share/album/n", info.Tracks[0].ID, "#aa3333"},
		{"/share/album/2/c", info.Tracks[1].ID, "#3355aa"},
		{"/share/album/c", info.Tracks[0].ID, "#aa3333"},
		{"/share/album/3/n", "fixture-cover", "#bb4433"},
	} {
		w := request(s, "GET", tc.path, true)
		tags := previewTags(w.Body.Bytes())
		if w.Code != 200 || !strings.HasPrefix(tags["og:image"], "https://music.example/share/img/"+tc.art) || tags["theme-color"] != tc.accent {
			t.Fatal(tc, w.Code, tags)
		}
	}
	for _, tc := range []struct {
		version string
		art     string
		accent  string
	}{
		{"0.62.0", info.Tracks[1].ID, "#3355aa"},
		{"0.66.0", info.Tracks[1].ID, "#3355aa"},
		{"0.61.2", "fixture-cover", "#bb4433"},
		{"unknown", "fixture-cover", "#bb4433"},
	} {
		appVersion = tc.version
		w := request(s, "GET", "/share/album/2/n", true)
		tags := previewTags(w.Body.Bytes())
		if w.Code != 200 || !strings.Contains(tags["og:image"], "/share/img/"+tc.art) || tags["theme-color"] != tc.accent {
			t.Fatalf("version %q selected artwork: %v", tc.version, tags)
		}
	}
	appVersion = "0.65.0 (fixture)"
	if f.images.Load() != 4 || f.media.Load() != 0 {
		t.Fatal("cache or bounded work", f.images.Load(), f.media.Load())
	}
	for _, tc := range []struct{ setting, color string }{{"#123456", "#123456"}, {"none", ""}} {
		s.cfg.accent = tc.setting
		w := request(s, "GET", "/share/album/2/n", true)
		if previewTags(w.Body.Bytes())["theme-color"] != tc.color || f.images.Load() != 4 {
			t.Fatal("fixed/none behavior")
		}
	}
}

func TestSelectedArtworkCompatibility(t *testing.T) {
	for _, tc := range []struct {
		version string
		want    bool
	}{
		{"0.61.2", false},
		{"0.62.0", true},
		{"v0.63.2", true},
		{"0.64.2 (fixture)", true},
		{"0.65.0", true},
		{"0.66.0", true},
		{"1.0.0", true},
		{"", false},
		{"0.65", false},
		{"0.65.0-beta1", false},
	} {
		if got := selectedArtworkSupported(tc.version); got != tc.want {
			t.Errorf("selectedArtworkSupported(%q)=%v, want %v", tc.version, got, tc.want)
		}
	}
}
