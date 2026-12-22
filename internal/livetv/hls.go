package livetv

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// MaxManifestBytes bounds an HLS manifest. A live window is a few KB.
const MaxManifestBytes = 4 << 20

// ErrUnsupportedManifest means the manifest uses a feature that cannot be relayed without
// risking a direct fetch, so it is refused rather than passed through.
var ErrUnsupportedManifest = errors.New("this channel uses a stream format JellyFreedom cannot relay")

var uriAttrRe = regexp.MustCompile(`(^|[:,\s])URI="([^"]*)"`)

// manifestTags carry a URI that points at another manifest rather than at media.
var manifestTags = []string{"#EXT-X-MEDIA:", "#EXT-X-I-FRAME-STREAM-INF:", "#EXT-X-RENDITION-REPORT:"}

// IsManifest reports whether data is an HLS manifest, as opposed to a list of channels.
// Both start with #EXTM3U.
func IsManifest(data []byte) bool {
	return bytes.Contains(data, []byte("#EXT-X-TARGETDURATION")) ||
		bytes.Contains(data, []byte("#EXT-X-STREAM-INF"))
}

// Rewrite returns the manifest with every address replaced by what link returns for it.
// manifest tells link whether the address is another manifest or media.
//
// The guarantee: nothing in the output names an address other than one link produced. A
// player follows whatever it finds in a manifest, so an address left alone is a request
// made from the home connection. Anything not understood is therefore dropped or refused.
func Rewrite(data []byte, base *url.URL, link func(abs string, manifest bool) string) ([]byte, error) {
	if len(data) > MaxManifestBytes {
		return nil, ErrUnsupportedManifest
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))
	if !bytes.HasPrefix(bytes.TrimSpace(data), []byte("#EXTM3U")) {
		return nil, ErrUnsupportedManifest
	}

	resolve := func(raw string, manifest bool) (string, error) {
		u, err := base.Parse(strings.TrimSpace(raw))
		if err != nil || !isHTTP(u) {
			return "", fmt.Errorf("%w: address in the manifest is not http", ErrUnsupportedManifest)
		}
		return link(u.String(), manifest), nil
	}

	var out bytes.Buffer
	nextIsManifest := false
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		switch {
		case line == "":
			continue

		case !strings.HasPrefix(line, "#"):
			s, err := resolve(line, nextIsManifest)
			if err != nil {
				return nil, err
			}
			nextIsManifest = false
			out.WriteString(s + "\n")

		// Plain comments mean nothing to a player.
		case !strings.HasPrefix(line, "#EXT"):
			continue

		// Variables can assemble an address out of pieces, so what a URI says is not what
		// the player would fetch.
		case strings.HasPrefix(line, "#EXT-X-DEFINE"):
			return nil, fmt.Errorf("%w: variable substitution", ErrUnsupportedManifest)

		// Optional features that make a player contact another server: ad interstitials
		// (X-ASSET-URI) and CDN steering (SERVER-URI).
		case strings.HasPrefix(line, "#EXT-X-DATERANGE"), strings.HasPrefix(line, "#EXT-X-CONTENT-STEERING"):
			continue

		// The title is free text and is not needed for playback; the duration is.
		case strings.HasPrefix(line, "#EXTINF:"):
			dur, _, _ := strings.Cut(line, ",")
			out.WriteString(dur + ",\n")

		default:
			if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
				nextIsManifest = true
			}
			s, err := rewriteTag(line, resolve)
			if err != nil {
				return nil, err
			}
			if s != "" {
				out.WriteString(s + "\n")
			}
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnsupportedManifest, err)
	}
	return out.Bytes(), nil
}

// rewriteTag replaces the URI attribute of a tag. It returns "" when the tag still names
// some other address afterwards and has to be dropped.
func rewriteTag(line string, resolve func(string, bool) (string, error)) (string, error) {
	manifest := false
	for _, t := range manifestTags {
		if strings.HasPrefix(line, t) {
			manifest = true
			break
		}
	}
	var out, rest strings.Builder
	last := 0
	for _, m := range uriAttrRe.FindAllStringSubmatchIndex(line, -1) {
		raw := line[m[4]:m[5]]
		out.WriteString(line[last:m[4]])
		rest.WriteString(line[last:m[4]])
		if strings.HasPrefix(strings.ToLower(raw), "data:") {
			out.WriteString(raw) // inline content, nothing is fetched
		} else {
			s, err := resolve(raw, manifest)
			if err != nil {
				return "", err
			}
			out.WriteString(s)
		}
		last = m[5]
	}
	out.WriteString(line[last:])
	rest.WriteString(line[last:])
	if strings.Contains(rest.String(), "//") {
		return "", nil
	}
	return out.String(), nil
}
