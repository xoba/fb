//go:build fbmac

package main

import (
	"context"
	"html"
	"net/url"
	"path"
	"strings"
)

// Online guides often put a title after the language on a code fence.
// Pandoc's GFM reader recognizes these fences and keeps links inside inert.
// Keep metadata out of the head and use only the built-in layout and CSS.
func renderRemoteMarkdown(ctx context.Context, pandoc string, base *url.URL, content []byte) ([]byte, error) {
	title := path.Base(base.Path)
	if title == "/" || title == "." {
		title = base.Hostname()
	}
	args := []string{
		"--sandbox", "-f", "gfm-yaml_metadata_block+wikilinks_title_after_pipe+attributes",
		"-s", "--reference-location=section", "--math-method=plain",
		"-V", "pagetitle=" + html.EscapeString(title),
		"-V", "header-includes=" + pandocStyle,
	}
	out, err := runPandoc(ctx, pandoc, append(args, pandocStyleArgs...), content)
	if err != nil {
		return nil, err
	}

	// WebKit displays a private fb URL. Resolve links against the final HTTP
	// response URL instead, leaving same-page anchors for WebKit's history.
	resolve := func(attr, raw string) string {
		if attr == "href" && strings.HasPrefix(raw, "#") {
			return raw
		}
		u, err := base.Parse(raw)
		if err != nil {
			return ""
		}
		if validRemoteURL(u) {
			return u.String()
		}
		// documentPolicy only admits data URIs containing images.
		if (attr == "href" && u.Scheme == "mailto") || (attr == "src" && u.Scheme == "data") {
			return raw
		}
		return ""
	}
	return mapBody(out, true, func(body []byte) []byte {
		return rewriteDocumentLinks(documentPolicy.SanitizeBytes(body), resolve)
	}), nil
}
