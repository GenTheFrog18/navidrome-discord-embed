package main

import (
	"fmt"
	"html/template"
	"io"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	descriptionBytes = 350
	descriptionLines = 20
)

var previewTemplate = template.Must(template.New("preview").Parse(`<!doctype html><html><head><meta charset="utf-8"><title>{{.Title}}</title>{{range .Tags}}{{if .Name}}<meta name="{{.Key}}" content="{{.Value}}">{{else}}<meta property="{{.Key}}" content="{{.Value}}">{{end}}{{end}}{{if .Discovery}}<link rel="alternate" type="application/json+oembed" href="{{.Discovery}}">{{end}}</head><body><p><a href="{{.Original}}">Open in Navidrome</a></p></body></html>`))

type tag struct {
	Key, Value string
	Name       bool
}

func trimBytes(text string, size int) string {
	if len(text) <= size {
		return text
	}
	if size < len("…") {
		return ""
	}
	n := size - len("…")
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return strings.TrimRightFunc(text[:n], unicode.IsSpace) + "…"
}

func displayText(text string) string {
	// Bound work even if an upstream field uses most of the allowed body.
	var out strings.Builder
	previousSpace := false
	for _, r := range text {
		if unicode.IsControl(r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			if previousSpace {
				continue
			}
			r = ' '
		}
		previousSpace = unicode.IsSpace(r)
		out.WriteRune(r)
		if out.Len() > 2000 {
			break
		}
	}
	return trimBytes(strings.TrimSpace(out.String()), 2000)
}

func trackTitle(t track) string {
	if title := displayText(t.Title); title != "" {
		return title
	}
	return "Shared track"
}

func collectionTitle(info shareInfo) string {
	if len(info.Tracks) == 1 {
		return trackTitle(info.Tracks[0])
	}
	if title := displayText(info.Title); title != "" {
		return title
	}
	album := displayText(info.Tracks[0].Album)
	if album != "" {
		for _, t := range info.Tracks[1:] {
			if displayText(t.Album) != album {
				return "Navidrome share"
			}
		}
		return album
	}
	return "Navidrome share"
}

func trackDuration(d *float64) (float64, bool) {
	// A share can contain up to maxTracks entries. Keep the total representable.
	if d == nil || math.IsNaN(*d) || *d < 0 || *d >= float64(math.MaxInt64)/maxTracks {
		return 0, false
	}
	return *d, true
}

func duration(seconds float64) string {
	n := int64(seconds)
	return fmt.Sprintf("%d:%02d", n/60, n%60)
}

func fitsDescription(text string) bool {
	return len(text) <= descriptionBytes && strings.Count(text, "\n") < descriptionLines
}

func collectionDescription(info shareInfo, selected int) string {
	n := len(info.Tracks)
	common := displayText(info.Tracks[0].Artist)
	headingArtist := displayText(info.AlbumArtist)
	if headingArtist == "" {
		headingArtist = displayText(info.Artist)
	}
	total, complete := 0.0, true
	for _, t := range info.Tracks {
		if t.Artist != info.Tracks[0].Artist {
			common = ""
		}
		value, ok := trackDuration(t.Duration)
		total += value
		complete = complete && ok
	}
	if headingArtist == "" {
		headingArtist = common
	}
	summary := fmt.Sprintf("%d tracks", n)
	if complete {
		summary += " | " + duration(total)
	}

	startMin, endMax := max(0, selected-descriptionLines+1), min(n, selected+descriptionLines)
	rows := make([]string, endMax-startMin)
	var selectedTitle, selectedArtist, selectedDuration, selectedPrefix string
	for i := startMin; i < endMax; i++ {
		t := info.Tracks[i]
		prefix := fmt.Sprintf("%02d. ", i+1)
		title, artist, length := trackTitle(t), displayText(t.Artist), ""
		if common != "" && headingArtist == common {
			artist = ""
		}
		if artist != "" {
			artist = " - " + artist
		}
		if d, ok := trackDuration(t.Duration); ok {
			length = " | " + duration(d)
		}
		if i == selected {
			prefix = "▸ " + prefix
			selectedPrefix, selectedTitle, selectedArtist, selectedDuration = prefix, title, artist, length
		}
		rows[i-startMin] = prefix + title + artist + length
	}

	render := func(left, right int, artist, selection string) string {
		lines := make([]string, 0, descriptionLines+4)
		if artist != "" {
			lines = append(lines, artist)
		}
		lines = append(lines, summary, "")
		if left > 0 {
			lines = append(lines, fmt.Sprintf("… %d earlier tracks", left))
		}
		for i := left; i <= right; i++ {
			if i != selected {
				lines = append(lines, rows[i-startMin])
				continue
			}
			if lines[len(lines)-1] != "" {
				lines = append(lines, "")
			}
			lines = append(lines, selection)
			if i < n-1 {
				lines = append(lines, "")
			}
		}
		if right < n-1 {
			lines = append(lines, fmt.Sprintf("… %d more tracks", n-1-right))
		}
		return strings.Join(lines, "\n")
	}
	row := rows[selected-startMin]
	if n <= descriptionLines {
		if full := render(0, n-1, headingArtist, row); fitsDescription(full) {
			return full
		}
	}
	best, size, balance := "", 0, descriptionLines
	// Any feasible window contains at most descriptionLines track rows.
	for left := startMin; left <= selected; left++ {
		for right := selected; right < min(endMax, left+descriptionLines); right++ {
			count := right - left + 1
			diff := int(math.Abs(float64(selected - left - (right - selected))))
			if count < size || (count == size && diff >= balance) {
				continue
			}
			if candidate := render(left, right, headingArtist, row); fitsDescription(candidate) {
				best, size, balance = candidate, count, diff
			}
		}
	}
	if best != "" {
		return best
	}
	// Preserve the selected ordinal, title, and both omission counts even
	// when a single field exceeds the entire preview budget.
	if headingArtist != "" {
		headingArtist = trimBytes(headingArtist, 64)
	}
	if fitsDescription(render(selected, selected, headingArtist, row)) {
		return render(selected, selected, headingArtist, row)
	}
	base := render(selected, selected, headingArtist, selectedPrefix+selectedDuration)
	budget := descriptionBytes - len(base)
	title := trimBytes(selectedTitle, budget)
	artist := ""
	if len(selectedArtist) <= budget-len(title) {
		artist = selectedArtist
	}
	return render(selected, selected, headingArtist, selectedPrefix+title+artist+selectedDuration)
}

func preview(w io.Writer, c config, r route, data resolved, accent string) error {
	original := endpoint(c.browser, "/share/"+r.id)
	canonical := original.String()
	info := data.info
	selected := info.Tracks[data.index]
	title, description := collectionTitle(info), ""
	collection := len(info.Tracks) > 1
	if collection {
		description = collectionDescription(info, data.index)
	} else {
		album, artist := displayText(selected.Album), displayText(selected.Artist)
		description = trimBytes(strings.Trim(album+"\n"+artist, "\n"), descriptionBytes)
	}
	if collection {
		enhanced := endpoint(c.public, r.sharePath())
		canonical = enhanced.String()
	}
	tags := []tag{{"og:title", title, false}}
	if description != "" {
		tags = append(tags, tag{"og:description", description, false})
	}
	if c.provider != "" {
		tags = append(tags, tag{"og:site_name", c.provider, false})
	}
	if canonical != "" {
		tags = append(tags, tag{"og:url", canonical, false})
	}
	if accent != "" {
		tags = append(tags, tag{"theme-color", accent, true})
	}
	audio := data.audio.public
	tags = append(tags, tag{"og:audio", audio.String(), false}, tag{"og:audio:type", data.mime, false})
	if audio.Scheme == "https" {
		tags = append(tags, tag{"og:audio:secure_url", audio.String(), false})
	}
	if collection {
		tags = append(tags, tag{"og:audio:alt", "Selected: " + trackTitle(selected), false})
	}
	if data.artwork != nil {
		tags = append(tags, tag{"og:image", data.artwork.public.String(), false})
	}
	discovery := ""
	if c.providerURL != "" {
		link := endpoint(c.public, r.oembedPath())
		discovery = link.String()
	}
	return previewTemplate.Execute(w, struct {
		Title, Original, Discovery string
		Tags                       []tag
	}{title, original.String(), discovery, tags})
}

type providerEmbed struct {
	Version string `json:"version"`
	Type    string `json:"type"`
	Title   string `json:"title"`
	Name    string `json:"provider_name"`
	URL     string `json:"provider_url"`
	Share   string `json:"url"`
}
