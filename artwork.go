package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"sync"
	"time"

	_ "golang.org/x/image/webp"
)

const (
	artworkBytes     = 512 << 10
	artworkPixels    = 1000000
	artworkDimension = 4096
	artworkBudget    = 750 * time.Millisecond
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
	reader := bytes.NewReader(data)
	imageConfig, format, err := image.DecodeConfig(reader)
	if err != nil || format != map[string]string{"image/png": "png", "image/jpeg": "jpeg", "image/webp": "webp"}[mime] {
		return ""
	}
	width, height := imageConfig.Width, imageConfig.Height
	if width < 1 || height < 1 || width > artworkDimension || height > artworkDimension ||
		width*height > artworkPixels {
		return ""
	}
	reader.Reset(data)
	img, _, err := image.Decode(reader)
	if err != nil || img.Bounds().Dx() != width || img.Bounds().Dy() != height {
		return ""
	}
	return dominantColor(img)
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

func (s *service) accent(ctx context.Context, share *resolved) string {
	switch s.cfg.accent {
	case "none":
		return ""
	case "auto":
	default:
		return s.cfg.accent
	}
	if share.artwork == nil || ctx.Err() != nil {
		return ""
	}
	start := time.Now()
	if deadline, ok := ctx.Deadline(); ok && deadline.Sub(start) < 100*time.Millisecond {
		return ""
	}
	key := sha256.Sum256([]byte(share.artwork.public.String()))
	if color := s.colors.get(key, start); color != "" {
		s.log.Debug("artwork", "result", "cache_hit")
		return color
	}
	select {
	case s.artSlots <- struct{}{}:
		defer func() { <-s.artSlots }()
	default:
		return ""
	}
	result := "unavailable"
	defer func() { s.log.Debug("artwork", "result", result, "elapsed", time.Since(start)) }()
	ctx, cancel := context.WithTimeout(ctx, artworkBudget)
	defer cancel()
	resp, err := s.fetch(ctx, share.artwork.internal, false)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		if resp.StatusCode >= 300 && resp.StatusCode < 500 {
			share.artwork = nil
		}
		return ""
	}
	kind := mediaType(resp)
	if kind != "image/png" && kind != "image/jpeg" && kind != "image/webp" {
		return ""
	}
	body, status := boundedBody(resp, artworkBytes)
	if status != 200 || ctx.Err() != nil {
		return ""
	}
	if color := imageAccent(body, kind); color != "" {
		s.colors.put(key, color, time.Now())
		result = "derived"
		return color
	}
	return ""
}
