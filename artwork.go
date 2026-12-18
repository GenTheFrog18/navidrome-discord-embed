package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strings"
	"sync"
	"time"

	_ "golang.org/x/image/webp"
)

const (
	artworkBytes     = 512 << 10
	artworkPixels    = 1000000
	artworkDimension = 4096
	artworkBudget    = 750 * time.Millisecond
	playerArtworkURL = "size=500&square=true"
	colorEntries     = 256
	colorTTL         = time.Hour
)

type colorEntry struct {
	color   string
	expires time.Time
}

type colorCache struct {
	mu      sync.Mutex
	entries map[[32]byte]colorEntry
}

func (c *colorCache) get(key [32]byte, now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if !entry.expires.After(now) {
		delete(c.entries, key)
		return ""
	}
	return entry.color
}

func (c *colorCache) put(key [32]byte, value string, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= colorEntries {
		// At 256 entries a linear scan keeps eviction simple and bounded.
		var oldest [32]byte
		var expires time.Time
		for k, entry := range c.entries {
			if expires.IsZero() || entry.expires.Before(expires) {
				oldest, expires = k, entry.expires
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = colorEntry{value, now.Add(colorTTL)}
}

func imageAccent(data []byte, mime string) string {
	valid, accent := checkImage(data, mime, false, true)
	if !valid {
		return ""
	}
	return accent
}

func checkImage(data []byte, mime string, truncated, derive bool) (bool, string) {
	reader := bytes.NewReader(data)
	imageConfig, format, err := image.DecodeConfig(reader)
	if err != nil || format != map[string]string{"image/png": "png", "image/jpeg": "jpeg", "image/webp": "webp"}[mime] {
		return false, ""
	}
	width, height := imageConfig.Width, imageConfig.Height
	if width < 1 || height < 1 {
		return false, ""
	}
	if truncated || width > artworkDimension || height > artworkDimension || width*height > artworkPixels {
		return true, ""
	}
	reader.Reset(data)
	img, _, err := image.Decode(reader)
	if err != nil || img.Bounds().Dx() != width || img.Bounds().Dy() != height {
		return false, ""
	}
	if !derive {
		return true, ""
	}
	return true, dominantColor(img)
}

func dominantColor(img image.Image) string {
	bounds := img.Bounds()
	width, height := min(64, bounds.Dx()), min(64, bounds.Dy())
	var buckets [4096]uint32
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			r, g, b, a := img.At(bounds.Min.X+(2*x+1)*bounds.Dx()/(2*width),
				bounds.Min.Y+(2*y+1)*bounds.Dy()/(2*height)).RGBA()
			if a == 0 {
				continue
			}
			bin := ((r * 15 / a) << 8) | ((g * 15 / a) << 4) | (b * 15 / a)
			buckets[bin] += a
		}
	}
	best := 0
	var score uint64
	for i, weight := range buckets {
		r, g, b := i>>8, (i>>4)&15, i&15
		light := 21*r + 72*g + 7*b
		value := uint64(weight)
		if light < 240 || light > 1260 {
			value /= 4
		}
		if value > score {
			best, score = i, value
		}
	}
	if score == 0 {
		return ""
	}
	r, g, b := (best>>8)*17, ((best>>4)&15)*17, (best&15)*17
	light := (21*r + 72*g + 7*b) / 100
	if light < 65 {
		adjust := func(ch int) int { return ch + (255-ch)*(65-light)/(255-light) }
		r, g, b = adjust(r), adjust(g), adjust(b)
	} else if light > 188 {
		r, g, b = r*188/light, g*188/light, b*188/light
	}
	return fmt.Sprintf("#%02x%02x%02x", r, g, b)
}

// Supported Navidrome public players use the published, parent-bound track
// token under their public image route. Keep the path encoding, and use only
// the fixed options. The caller has already validated the share membership;
// inspectArtwork verifies that this capability actually returns an image.
func (c config) playerArtwork(share *resolved) *resource {
	stream := share.audio
	if !share.info.playerArt || stream == nil || strings.Count(stream.opaqueID, ".") != 2 {
		return nil
	}
	prefix := c.browser.Path + "/share/s/"
	part, ok := strings.CutPrefix(stream.public.EscapedPath(), prefix)
	if !ok {
		return nil
	}
	u := endpoint(c.browser, "/share/img/"+stream.opaqueID)
	u.RawPath = c.browser.Path + "/share/img/" + part
	u.RawQuery = playerArtworkURL
	art, _ := c.resource(u.String(), "/share/img/")
	return art
}

func (s *service) accent(ctx context.Context, share *resolved, cover bool) string {
	fixed := s.cfg.accent
	switch s.cfg.accent {
	case "none", "auto":
		fixed = ""
	}
	auto := s.cfg.accent == "auto"
	selected := s.cfg.playerArtwork(share)
	if selected == nil && share.artwork == nil {
		return fixed
	}
	if selected == nil && !auto && !cover {
		// Preserve the old fixed/disabled share-cover behavior.
		return fixed
	}
	deferWork := func() string {
		if cover {
			share.artwork = nil // A large cover is only useful if verified.
		}
		if auto && share.artwork != nil {
			return "#808080"
		}
		return fixed
	}
	deadline := optionalDeadline(ctx, artworkBudget)
	if ctx.Err() != nil || time.Until(deadline) <= 0 {
		return deferWork()
	}
	select {
	case s.artSlots <- struct{}{}:
		defer func() { <-s.artSlots }()
	default:
		return deferWork()
	}
	ctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	for _, candidate := range []*resource{selected, share.artwork} {
		if candidate == nil {
			continue
		}
		if ctx.Err() != nil {
			return deferWork()
		}
		// Both candidates share the same deadline and admission slot.
		// The existing share-level tag may survive a transient read timeout.
		attempt := ctx
		cancelAttempt := func() {}
		if candidate == selected && share.artwork != nil {
			// A slow candidate must leave time to verify the share cover.
			attempt, cancelAttempt = context.WithTimeout(ctx, time.Until(deadline)*2/3)
		}
		ok, color := s.inspectArtwork(attempt, candidate, auto, candidate == share.artwork && !cover)
		cancelAttempt()
		if !ok {
			continue
		}
		share.artwork = candidate
		if !auto {
			return fixed
		}
		if color == "" {
			return "#808080"
		}
		return color
	}
	share.artwork = nil
	return fixed
}

func (s *service) inspectArtwork(ctx context.Context, art *resource, auto, onTimeout bool) (ok bool, color string) {
	start := time.Now()
	defer func() { s.log.Debug("artwork", "available", ok, "derived", color != "", "elapsed", time.Since(start)) }()
	key := sha256.Sum256([]byte(art.public.String()))
	if cached := s.colors.get(key, start); cached != "" {
		if auto {
			return true, cached
		}
		return true, ""
	}
	resp, err := s.fetch(ctx, art.internal, false)
	if err != nil {
		return onTimeout && ctx.Err() != nil, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || !identityEncoding(resp) || len(resp.Header.Values("Content-Range")) != 0 {
		return false, ""
	}
	kind := mediaType(resp)
	if kind != "image/png" && kind != "image/jpeg" && kind != "image/webp" {
		return false, ""
	}
	// Keep the same read bound. Even for an oversized image, verify the
	// format from a bounded prefix; never decode its full pixels for color.
	body, err := io.ReadAll(io.LimitReader(resp.Body, artworkBytes+1))
	if err != nil || ctx.Err() != nil {
		return onTimeout && ctx.Err() != nil, ""
	}
	ok, color = checkImage(body, kind, len(body) > artworkBytes, auto)
	if color != "" {
		s.colors.put(key, color, time.Now())
	}
	return ok, color
}
