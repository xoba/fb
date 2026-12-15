//go:build fbmac

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func remoteTestURL(source string) string {
	return "fb://remote/?url=" + url.QueryEscape(source)
}

func TestRemoteMarkdownType(t *testing.T) {
	for _, test := range []struct {
		path, kind string
		want       bool
	}{
		{"/guide", "text/markdown; charset=utf-8", true},
		{"/guide", "text/plain", false},
		{"/guide.MD", "text/plain", true},
		{"/guide.markdown", "application/octet-stream", true},
		{"/readme.md", "text/html", false},
		{"/guide", "text/html", false},
	} {
		req := httptest.NewRequest("GET", "https://example.org"+test.path, nil)
		response := &http.Response{Request: req, Header: http.Header{"Content-Type": {test.kind}}}
		if remoteMarkdownType(response, req.URL) != test.want {
			t.Errorf("unexpected Markdown routing for %s served as %s", test.path, test.kind)
		}
	}
}

func TestDesktopRemoteMarkdown(t *testing.T) {
	pandoc := os.Getenv("FB_TEST_PANDOC")
	if pandoc == "" {
		var err error
		pandoc, err = exec.LookPath("pandoc")
		if err != nil {
			t.Skip("set FB_TEST_PANDOC to test the packaged converter")
		}
	}
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".fb.css"), []byte("body { color: red }"), 0600); err != nil {
		t.Fatal(err)
	}
	id, err := registerDesktopEngine(root, pandoc)
	if err != nil {
		t.Fatal(err)
	}
	defer destroyDesktopEngine(id)

	const start = "/start.md?name=one+two%2Bthree&raw=1"
	const source = "# Guide\n\n[Next](next.md?q=v#part) [Root](/other) [Local](fb://local/private)\n"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, key := range []string{"Cookie", "Authorization", "Referer", "X-Local"} {
			if r.Header.Get(key) != "" {
				t.Errorf("forwarded %s on %s", key, r.RequestURI)
			}
		}
		if !strings.Contains(r.Header.Get("Accept"), "text/markdown") {
			t.Error("request did not ask for Markdown")
		}
		switch r.RequestURI {
		case start:
			http.Redirect(w, r, "/docs/guide", http.StatusFound)
		case "/docs/guide":
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			w.Header().Set("Set-Cookie", "remote=1")
			io.WriteString(w, source)
		default:
			t.Errorf("unexpected request %s", r.RequestURI)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	input := desktopRequestInput{
		URL: remoteTestURL(server.URL+start) + "#guide", Document: true,
		Headers: map[string]string{"Cookie": "local=1", "Authorization": "test", "Referer": "fb://local/private", "X-Local": "test"},
	}
	response, body := desktopTestFetch(t, id, input)
	if response.Status != http.StatusOK || !strings.HasPrefix(response.Headers["Content-Type"], "text/html") {
		t.Fatalf("remote render response=%+v body=%.200s", response, body)
	}
	if !strings.Contains(response.Headers["Content-Security-Policy"], "default-src 'none'") ||
		response.Headers["Referrer-Policy"] != "no-referrer" || response.Headers["Set-Cookie"] != "" {
		t.Errorf("unsafe remote response headers: %v", response.Headers)
	}
	page := string(body)
	for _, want := range []string{`id="guide"`, `href="` + server.URL + `/docs/next.md?q=v#part"`, `href="` + server.URL + `/other"`} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %s after redirect", want)
		}
	}
	if strings.Contains(page, "fb://local") || strings.Contains(page, ".fb.css") {
		t.Error("remote page refers to local files")
	}
	input.Document = false // Save a Copy requests the unmodified Markdown.
	response, body = desktopTestFetch(t, id, input)
	if response.Status != http.StatusOK || string(body) != source {
		t.Errorf("remote save status=%d body=%.200s", response.Status, body)
	}
}

func TestDesktopRemoteErrors(t *testing.T) {
	id, _, root := desktopTestEngine(t)
	if err := os.WriteFile(filepath.Join(root, "private.txt"), []byte("private content"), 0600); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login.md" {
			w.Header().Set("Content-Type", "text/html")
			io.WriteString(w, "<script>bad()</script>")
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	for _, test := range []struct {
		address string
		status  int
		message string
	}{
		{remoteTestURL(server.URL + "/missing.md"), http.StatusBadGateway, "HTTP 404"},
		{remoteTestURL(server.URL + "/login.md"), http.StatusUnsupportedMediaType, "did not return Markdown"},
		{remoteTestURL("file:///private.txt"), http.StatusBadRequest, "Invalid Markdown URL"},
		{remoteTestURL("fb://local/private.txt"), http.StatusBadRequest, "Invalid Markdown URL"},
		{remoteTestURL(strings.Replace(server.URL, "://", "://user@", 1)), http.StatusBadRequest, "Invalid Markdown URL"},
		{"fb://remote/private.txt", http.StatusBadRequest, "Invalid Markdown URL"},
	} {
		response, body := desktopTestFetch(t, id, desktopRequestInput{URL: test.address, Document: true})
		if response.Status != test.status || !strings.Contains(string(body), test.message) ||
			strings.Contains(string(body), "<script>") || strings.Contains(string(body), "private content") {
			t.Errorf("%s: status=%d body=%.200s", test.address, response.Status, body)
		}
	}
}

func TestDesktopRemoteCancel(t *testing.T) {
	id, _, _ := desktopTestEngine(t)
	started, stopped := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(stopped)
	}))
	defer server.Close()
	defer server.CloseClientConnections()
	_, request := desktopTestStart(t, id, desktopRequestInput{URL: remoteTestURL(server.URL + "/slow.md"), Document: true})
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("remote fetch did not start")
	}
	request.cancel()
	waitDesktopDone(t, request)
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("remote fetch outlived its navigation")
	}
}
