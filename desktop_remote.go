//go:build fbmac

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

// The remote origin is separate from fb://local and never reaches the file
// server. Only the native main-frame navigation and Save a Copy use it.
func validRemoteURL(u *url.URL) bool {
	return (u.Scheme == "https" || u.Scheme == "http") && u.Hostname() != "" && u.User == nil
}

var remoteClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || !validRemoteURL(req.URL) ||
			(via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https") {
			return http.ErrUseLastResponse
		}
		req.Header.Del("Referer")
		return nil
	},
}

func remoteMarkdownType(response *http.Response, original *url.URL) bool {
	kind, _, _ := mime.ParseMediaType(response.Header.Get("Content-Type"))
	switch kind {
	case "text/markdown", "text/x-markdown":
		return true
	case "text/plain", "application/octet-stream", "":
		// Raw file hosts often serve Markdown as plain text. A normal web
		// page (including a login page at a .md address) is never rendered.
		for _, u := range []*url.URL{original, response.Request.URL} {
			switch strings.ToLower(path.Ext(u.Path)) {
			case ".md", ".markdown":
				return true
			}
		}
	}
	return false
}

func serveRemoteMarkdown(ctx context.Context, w http.ResponseWriter, pandoc string, resource *url.URL, document bool) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; img-src https: data:; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	source, err := url.Parse(resource.Query().Get("url"))
	if err != nil || resource.Path != "/" || !validRemoteURL(source) {
		http.Error(w, "Invalid Markdown URL.", http.StatusBadRequest)
		return
	}
	// Start a fresh request. WebKit's headers, cookies and local paths must
	// never be forwarded to the remote site.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, source.String(), nil)
	if err != nil {
		http.Error(w, "Invalid Markdown URL.", http.StatusBadRequest)
		return
	}
	req.Header.Set("Accept", "text/markdown, text/x-markdown, text/plain;q=0.8, */*;q=0.1")
	response, err := remoteClient.Do(req)
	if err != nil {
		http.Error(w, "Could not load the remote document. Check the address and your connection, then reload.", http.StatusBadGateway)
		return
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		http.Error(w, fmt.Sprintf("Could not load the remote document (HTTP %d).", response.StatusCode), http.StatusBadGateway)
		return
	}
	if !remoteMarkdownType(response, source) {
		// The navigation delegate can send an ordinary web link to the
		// default browser without replacing the current document.
		http.Error(w, "This address did not return Markdown.", http.StatusUnsupportedMediaType)
		return
	}
	release, ok := acquireHeavy(ctx)
	if !ok {
		return
	}
	defer release()
	content, err := io.ReadAll(io.LimitReader(response.Body, maxDocumentBytes+1))
	if err != nil {
		http.Error(w, "Could not read the remote document. Reload to try again.", http.StatusBadGateway)
		return
	}
	if len(content) > maxDocumentBytes {
		http.Error(w, "This remote document exceeds the 32 MB limit.", http.StatusRequestEntityTooLarge)
		return
	}
	if !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0 {
		http.Error(w, "This document is not UTF-8 Markdown.", http.StatusUnprocessableEntity)
		return
	}
	if !document {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(content)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	page, err := renderRemoteMarkdown(ctx, pandoc, response.Request.URL, content)
	if err != nil {
		http.Error(w, "Could not render this Markdown document.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(page)
}
