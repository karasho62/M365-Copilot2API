package chathub

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"
)

// imageExtPattern is compiled once: isImageURL runs for every candidate string
// in every frame, and recompiling per call dominated its cost.
var (
	imageExtPattern    = regexp.MustCompile(`\.(png|jpe?g|webp|gif)([&?]|$)`)
	nonImageExtPattern = regexp.MustCompile(`\.(xlsx|docx|pptx|pdf|csv|zip|svg|artifactvalidatepass)([&?]|$)`)
)

// imageKeyHints are the lowercase key fragments imageURLs can act on. A frame
// whose bytes contain none of them cannot yield an image URL, so it is skipped
// without a full json.Unmarshal into any.
var imageKeyHints = [...]string{"url", "src", "value", "data"}

// containsFold reports whether b contains sub, comparing ASCII letters case
// insensitively. sub must consist of lowercase ASCII letters only, which makes
// the `|0x20` fold exact (no false positives, no false negatives).
func containsFold(b []byte, sub string) bool {
	n := len(sub)
	if len(b) < n {
		return false
	}
	for i := 0; i+n <= len(b); i++ {
		j := 0
		for ; j < n; j++ {
			if b[i+j]|0x20 != sub[j] {
				break
			}
		}
		if j == n {
			return true
		}
	}
	return false
}

func mayContainImageKey(raw json.RawMessage) bool {
	for _, hint := range imageKeyHints {
		if containsFold(raw, hint) {
			return true
		}
	}
	return false
}

func imageURLs(raw []json.RawMessage) []string {
	seen := map[string]bool{}
	out := []string{}
	add := func(s string, imageHint bool) {
		if isImageURLWithHint(s, imageHint) && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	var walk func(any, bool)
	walk = func(v any, imageHint bool) {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				walk(e, imageHint)
			}
		case string:
			trimmed := strings.TrimSpace(x)
			if len(trimmed) > 2 && ((trimmed[0] == '{' && trimmed[len(trimmed)-1] == '}') || (trimmed[0] == '[' && trimmed[len(trimmed)-1] == ']')) {
				var nested any
				if json.Unmarshal([]byte(trimmed), &nested) == nil {
					walk(nested, imageHint)
				}
			}
		case map[string]any:
			localHint := imageHint || mapIndicatesImage(x)
			for k, e := range x {
				lk := strings.ToLower(k)
				if s, ok := e.(string); ok {
					if lk == "url" || lk == "imageurl" || lk == "thumbnailurl" || lk == "downloadurl" || lk == "src" || lk == "value" || lk == "data" {
						add(s, localHint || lk == "imageurl")
						continue
					}
					if lk == "text" || lk == "content" || lk == "invocation" {
						walk(s, localHint)
					}
					continue
				}
				// ImageReferenceUrls and similar fields hold image URLs as a
				// flat string array keyed by a *Urls name.
				if arr, ok := e.([]any); ok && strings.Contains(lk, "url") {
					arrHint := localHint || strings.Contains(lk, "image")
					for _, item := range arr {
						if s, ok := item.(string); ok {
							add(s, arrHint)
						}
					}
					continue
				}
				walk(e, localHint || lk == "image" || lk == "images" || lk == "contentgenerationprogresslist")
			}
		}
	}
	for _, r := range raw {
		if !mayContainImageKey(r) {
			continue
		}
		var v any
		if json.Unmarshal(r, &v) == nil {
			walk(v, false)
		}
	}
	return out
}

func mapIndicatesImage(m map[string]any) bool {
	if ct, ok := m["contentType"].(string); ok {
		lct := strings.ToLower(ct)
		if lct == "image" || lct == "graphicart" || strings.HasPrefix(lct, "image/") {
			return true
		}
	}
	if typ, ok := m["type"].(string); ok && strings.EqualFold(typ, "Image") {
		return true
	}
	if mt, ok := m["messageType"].(string); ok && strings.EqualFold(mt, "GenerateGraphicArt") {
		return true
	}
	if co, ok := m["contentOrigin"].(string); ok && strings.EqualFold(co, "ImageGeneration") {
		return true
	}
	return false
}

// isStdBase64Payload reports whether s decodes cleanly under
// base64.StdEncoding, without allocating the decoded bytes. It mirrors the
// decoder's acceptance rules: CR/LF are ignored, padding may only trail the
// data, at most two '=' are allowed, and the remaining length must be a
// multiple of four.
func isStdBase64Payload(s string) bool {
	n, pad := 0, 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '\r' || c == '\n' {
			continue
		}
		switch {
		case c == '=':
			pad++
			if pad > 2 {
				return false
			}
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9', c == '+', c == '/':
			if pad > 0 {
				return false
			}
		default:
			return false
		}
		n++
	}
	return n%4 == 0
}

func isImageURL(s string) bool {
	return isImageURLWithHint(s, false)
}

func isImageURLWithHint(s string, imageHint bool) bool {
	if strings.HasPrefix(s, "data:image/") {
		comma := strings.IndexByte(s, ',')
		if comma < 0 {
			return false
		}
		return isStdBase64Payload(s[comma+1:])
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" {
		return false
	}
	host := strings.ToLower(u.Hostname())
	// Exclude static UI icon CDN assets.
	if host == "res.cdn.office.net" || strings.HasSuffix(host, ".cdn.office.net") {
		return false
	}
	p := strings.ToLower(u.Path + "?" + u.RawQuery)
	if nonImageExtPattern.MatchString(p) {
		return false
	}
	// Teams AsyncGW object URLs are only treated as images when the URL carries
	// an explicit image extension or image context hint (never .xlsx/.pptx).
	if strings.HasSuffix(host, ".asyncgw.teams.microsoft.com") {
		return imageExtPattern.MatchString(p) || (imageHint && strings.Contains(p, "/v1/objects/"))
	}
	// Designer-hosted generation URLs carry the extension in the query
	// (?path=.../dalle-xxx.png&dcHint=...); check path and query for markers.
	if strings.Contains(p, "image") {
		return true
	}
	return imageExtPattern.MatchString(p)
}
