package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	maxResolutions = 8
	maxArtworkJobs = 2
	maxRequestURL  = 4096
)

type route struct {
	kind, id, mode string
	index          int
	explicit       bool
	debug          bool
}

var shareID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

func parseRoute(path string) (route, bool) {
	if path == "/healthz" {
		return route{kind: "health"}, true
	}
	kind, tail, ok := strings.Cut(strings.TrimPrefix(path, "/"), "/")
	if !ok || !strings.HasPrefix(path, "/") {
		return route{}, false
	}
	switch kind {
	case "share":
	case "oembed":
		tail, ok = strings.CutSuffix(tail, ".json")
		if !ok {
			return route{}, false
		}
	default:
		return route{}, false
	}
	id, n, explicit := strings.Cut(tail, "/")
	if !shareID.MatchString(id) {
		return route{}, false
	}
	r := route{kind: kind, id: id, explicit: explicit}
	if explicit {
		segments := strings.SplitN(n, "/", 3)
		switch last := segments[len(segments)-1]; last {
		case "a", "n", "c", "t":
			r.mode = last
			if len(segments) == 1 {
				r.explicit = false
			} else if len(segments) == 2 {
				n = segments[0]
			}
		}
	}
	if r.explicit {
		if len(n) > 9 || !digits.MatchString(n) {
			return route{}, false
		}
		pos, err := strconv.Atoi(n)
		if err != nil || pos < 1 || pos > maxTracks {
			return route{}, false
		}
		r.index = pos - 1
	}
	return r, true
}

func (r route) suffix() string {
	suffix := ""
	if r.explicit {
		suffix = "/" + strconv.Itoa(r.index+1)
	}
	if r.mode != "" {
		suffix += "/" + r.mode
	}
	return suffix
}

func (r route) sharePath() string  { return "/share/" + r.id + r.suffix() }
func (r route) oembedPath() string { return "/oembed/" + r.id + r.suffix() + ".json" }

func (r route) previewURL(c config) url.URL {
	u := endpoint(c.public, r.sharePath())
	u.ForceQuery, u.RawQuery = false, ""
	if r.debug {
		u.RawQuery = "debug"
	}
	return u
}

func debugFlag(raw string) bool {
	query, err := url.ParseQuery(raw)
	values := query["debug"]
	return err == nil && len(values) == 1 && values[0] == ""
}

type service struct {
	cfg                   config
	client                *http.Client
	log                   *slog.Logger
	resolutions, artSlots chan struct{}
	colors                colorCache
}

func newService(c config, log *slog.Logger) *service {
	return &service{
		cfg: c, client: upstreamClient(c.internal), log: log,
		resolutions: make(chan struct{}, maxResolutions), artSlots: make(chan struct{}, maxArtworkJobs),
		colors: colorCache{entries: make(map[[32]byte]colorEntry)},
	}
}

func respond(w http.ResponseWriter, req *http.Request, status int, mime string, body []byte) {
	w.Header().Set("Content-Type", mime)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	if req.Method != http.MethodHead && len(body) != 0 {
		_, _ = w.Write(body)
	}
}

func errorResponse(w http.ResponseWriter, req *http.Request, status int) {
	respond(w, req, status, "text/plain; charset=utf-8", []byte(http.StatusText(status)+"\n"))
}

func (s *service) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	start := time.Now()
	status, class := http.StatusInternalServerError, "unknown"
	defer func() {
		if recover() != nil {
			s.log.Error("request panicked", "route", class)
			// Responses are fully prepared before headers are sent.
			errorResponse(w, req, http.StatusInternalServerError)
		}
		if class != "health" {
			s.log.Info("request", "route", class, "status", status, "elapsed", time.Since(start))
		}
	}()
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Robots-Tag", "noindex, nofollow")
	fail := func(code int) { status = code; errorResponse(w, req, code) }
	if len(req.RequestURI) > maxRequestURL {
		fail(414)
		return
	}
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		fail(405)
		return
	}
	path, ok := strings.CutPrefix(req.URL.Path, s.cfg.public.Path)
	if !ok || !strings.HasPrefix(req.RequestURI, "/") || req.URL.IsAbs() ||
		req.URL.EscapedPath() != req.URL.Path {
		fail(404)
		return
	}
	r, ok := parseRoute(path)
	if !ok {
		fail(404)
		return
	}
	class = r.kind
	if class == "health" {
		status = 200
		respond(w, req, status, "text/plain; charset=utf-8", []byte("ok\n"))
		return
	}
	if class == "oembed" && s.cfg.providerURL == "" {
		fail(404)
		return
	}
	select {
	case s.resolutions <- struct{}{}:
		defer func() { <-s.resolutions }()
	default:
		fail(503)
		return
	}
	ctx, cancel := context.WithTimeout(req.Context(), s.cfg.timeout)
	defer cancel()
	isCrawler := strings.Contains(strings.ToLower(req.UserAgent()), "discordbot")
	r.debug = class == "share" && debugFlag(req.URL.RawQuery)
	data, outcome := s.resolve(ctx, r)
	if outcome != 200 {
		fail(outcome)
		return
	}
	if class == "oembed" {
		canonical := r.previewURL(s.cfg)
		body, err := json.Marshal(providerEmbed{"1.0", "link", presentationTitle(r, data), s.cfg.provider, s.cfg.providerURL, canonical.String()})
		if err != nil {
			fail(500)
			return
		}
		status = 200
		respond(w, req, status, "application/json; charset=utf-8", body)
		return
	}
	if !isCrawler {
		original := endpoint(s.cfg.browser, "/share/"+r.id)
		w.Header().Set("Location", original.String())
		status = 302
		respond(w, req, status, "text/plain; charset=utf-8", nil)
		return
	}
	probe := mediaProbe{size: -1, reason: audioNotRequested}
	capBytes := s.cfg.maxPreview
	if r.mode == "a" {
		capBytes = s.cfg.maxAudioOnly
	}
	if r.mode != "n" && r.mode != "c" {
		probe = s.probe(ctx, data.audio)
		if probe.status != 200 {
			fail(probe.status)
			return
		}
		if probe.mime != "" && capBytes != 0 && probe.size > capBytes {
			probe.mime, probe.reason = "", sizeLimit
		}
		if probe.mime == "" {
			s.log.Info("audio omitted", "reason", probe.reason)
		}
	}
	data.mime = probe.mime
	accent := ""
	if r.mode != "a" || data.mime == "" {
		accent = s.accent(ctx, &data, r.mode == "c")
	}
	if err := ctx.Err(); err != nil {
		fail(upstreamFailure(err))
		return
	}
	diagnostic := ""
	if r.debug {
		diagnostic = probe.diagnostic(capBytes)
	}
	var body bytes.Buffer
	if preview(&body, s.cfg, r, data, accent, diagnostic) != nil {
		fail(500)
		return
	}
	status = 200
	w.Header().Set("Content-Security-Policy", "default-src 'none'; base-uri 'none'; frame-ancestors 'none'")
	respond(w, req, status, "text/html; charset=utf-8", body.Bytes())
}

func (s *service) httpServer(ctx context.Context) *http.Server {
	return &http.Server{
		Addr: s.cfg.listen, Handler: s, ReadHeaderTimeout: 3 * time.Second,
		ReadTimeout: 5 * time.Second, WriteTimeout: s.cfg.timeout + 2*time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		BaseContext: func(_ net.Listener) context.Context { return ctx },
		ErrorLog:    log.New(io.Discard, "", 0),
	}
}
