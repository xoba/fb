package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"
	"github.com/xuri/excelize/v2"
	"golang.org/x/image/tiff"
)

func TestServesMarkdownThroughPandoc(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "note.md"), []byte("# Hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	pandoc := fakePandoc(t)
	server := fileServer{fsys: os.DirFS(root), pandoc: pandoc}

	req := httptest.NewRequest(http.MethodGet, "/note.md", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	res := rec.Result()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", res.StatusCode, http.StatusOK, rec.Body.String())
	}
	if got := res.Header.Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", got)
	}
	if !strings.Contains(rec.Body.String(), "<p>rendered markdown</p>") {
		t.Fatalf("body = %q, want rendered markdown", rec.Body.String())
	}
}

// TestMarkdownWikiLinksRendered goes through the real pandoc: [[name.md]]
// must link the same way [name.md](name.md) does, and the pipe form
// [[name.md|Title]] must keep its title as the link text.
func TestMarkdownWikiLinksRendered(t *testing.T) {
	if _, err := exec.LookPath("pandoc"); err != nil {
		t.Skip("pandoc not available")
	}
	root := t.TempDir()
	src := "See [[other.md]] and [[other.md|the other note]].\n"
	if err := os.WriteFile(filepath.Join(root, "note.md"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "pandoc"}

	req := httptest.NewRequest(http.MethodGet, "/note.md", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	// pandoc wraps long lines, so attributes can straddle a newline.
	body := strings.Join(strings.Fields(rec.Body.String()), " ")
	for _, want := range []string{
		`<a href="other.md" class="wikilink">other.md</a>`,
		`<a href="other.md" class="wikilink">the other note</a>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body = %q, want %q", body, want)
		}
	}
}

func TestRepairPastedMath(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "display block with aligned mangles",
			in:   "intro\n\n[\n\\begin{aligned}\na_{n+1} &= F(s_A,a_n)\\\np^{(n)}*{\\mathrm{calc}} &= F(s*{\\mathrm{calc}},a_n).\n\\end{aligned}\n]\n",
			want: "intro\n\n\\[\n\\begin{aligned}\na_{n+1} &= F(s_A,a_n)\\\\\np^{(n)}_{\\mathrm{calc}} &= F(s_{\\mathrm{calc}},a_n).\n\\end{aligned}\n\\]\n",
		},
		{
			name: "inline math converts once a display block is present",
			in:   "[\na_1\\models s_A\n]\n\nwith (a_0) and (a_{n+1}=F(s_A,a_n)) and description (s).\n",
			want: "\\[\na_1\\models s_A\n\\]\n\nwith \\(a_0\\) and \\(a_{n+1}=F(s_A,a_n)\\) and description \\(s\\).\n",
		},
		{
			name: "inline prose parentheticals survive",
			in:   "[\nx_1 = y\n]\n\nfile (main_test.go), call F(s_A), plural word(s), (see the notes).\n",
			want: "\\[\nx_1 = y\n\\]\n\nfile (main_test.go), call F(s_A), plural word(s), (see the notes).\n",
		},
		{
			name: "no display block leaves everything alone",
			in:   "just prose with (a_0) and [\nbrackets\n] but no TeX.\n",
			want: "just prose with (a_0) and [\nbrackets\n] but no TeX.\n",
		},
		{
			name: "code fences are untouched",
			in:   "[\nx_1 = y\n]\n\n```\n[\na_b = c\n]\nand (x_i) here\n```\n",
			want: "\\[\nx_1 = y\n\\]\n\n```\n[\na_b = c\n]\nand (x_i) here\n```\n",
		},
		{
			name: "code spans are untouched",
			in:   "[\nx_1 = y\n]\n\nsee `(a_0)` in code.\n",
			want: "\\[\nx_1 = y\n\\]\n\nsee `(a_0)` in code.\n",
		},
		{
			name: "blockquoted math keeps its prefix",
			in:   "[\nx_1 = y\n]\n\n> If (a_{n+1}=F(s_A,a_n)), the bootstrap holds.\n",
			want: "\\[\nx_1 = y\n\\]\n\n> If \\(a_{n+1}=F(s_A,a_n)\\), the bootstrap holds.\n",
		},
		{
			name: "single-line display form",
			in:   "[ s = s_A. ]\n\nthen (T_i) applies.\n",
			want: "\\[ s = s_A. \\]\n\nthen \\(T_i\\) applies.\n",
		},
		{
			name: "link reference definitions survive",
			in:   "[\nx_1 = y\n]\n\n[1]: https://arxiv.org/abs/1309.5128 \"title\"\n",
			want: "\\[\nx_1 = y\n\\]\n\n[1]: https://arxiv.org/abs/1309.5128 \"title\"\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := string(repairPastedMath([]byte(tt.in))); got != tt.want {
				t.Errorf("repairPastedMath:\n got:  %q\n want: %q", got, tt.want)
			}
		})
	}
}

func TestServesNonMarkdownFilesDirectly(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("plain text\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/plain.txt", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "plain text\n" {
		t.Fatalf("body = %q, want plain text", got)
	}
}

func TestServesGoSourceHighlighted(t *testing.T) {
	root := t.TempDir()
	src := "package main\n\nfunc main() {}\n"
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "prog.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/sub/prog.go", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="L1"`) {
		t.Fatalf("body = %q, want linkable line numbers", body)
	}
	if !strings.Contains(body, "package") || !strings.Contains(body, "<span style=") {
		t.Fatalf("body = %q, want highlighted source tokens", body)
	}
	if !strings.Contains(body, `href="prog.go?raw=1"`) {
		t.Fatalf("body = %q, want raw link", body)
	}
}

func TestServesTypstHighlighted(t *testing.T) {
	root := t.TempDir()
	src := "#set page(width: 10cm)\n= Heading\nSome *bold* text.\n"
	if err := os.WriteFile(filepath.Join(root, "doc.typ"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/doc.typ", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q, want highlighted text/html", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "Heading") || !strings.Contains(body, "<span style=") {
		t.Fatalf("body = %q, want highlighted typst tokens", body)
	}
}

func TestTypstReformatted(t *testing.T) {
	if _, err := exec.LookPath("typstyle"); err != nil {
		t.Skip("typstyle not available")
	}

	root := t.TempDir()
	long := "#let xs = (111111111, 222222222, 333333333, 444444444, 555555555, 666666666, 777777777, 888888888)\n"
	if err := os.WriteFile(filepath.Join(root, "long.typ"), []byte(long), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/long.typ", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	// typstyle wraps the over-long one-line array onto ten lines.
	if body := rec.Body.String(); !strings.Contains(body, `id="L10"`) {
		t.Fatalf("body = %q, want ten reformatted lines", body)
	}
}

func TestExtensionlessNamesHighlighted(t *testing.T) {
	root := t.TempDir()
	src := "all:\n\tgo build\n"
	if err := os.WriteFile(filepath.Join(root, "Makefile"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := httptest.NewRequest(http.MethodGet, "/Makefile", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("navigation Content-Type = %q, want highlighted text/html", got)
	}

	plain := httptest.NewRequest(http.MethodGet, "/Makefile", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if got := rec.Body.String(); got != src {
		t.Fatalf("non-browser body = %q, want verbatim Makefile", got)
	}
}

func TestSourceServedVerbatimToNonBrowserClients(t *testing.T) {
	root := t.TempDir()
	src := "package main\n"
	if err := os.WriteFile(filepath.Join(root, "prog.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/prog.go", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != src {
		t.Fatalf("body = %q, want verbatim source for a request without browser headers", got)
	}
}

func TestCSSHighlightedOnlyForNavigations(t *testing.T) {
	root := t.TempDir()
	src := "body { color: red; }\n"
	if err := os.WriteFile(filepath.Join(root, "style.css"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := httptest.NewRequest(http.MethodGet, "/style.css", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	nav.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("navigation Content-Type = %q, want highlighted text/html", got)
	}

	link := httptest.NewRequest(http.MethodGet, "/style.css", nil)
	link.Header.Set("Sec-Fetch-Dest", "style")
	link.Header.Set("Accept", "text/css,*/*;q=0.1")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, link)
	if got := rec.Body.String(); got != src {
		t.Fatalf("stylesheet fetch body = %q, want verbatim css", got)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/css") {
		t.Fatalf("stylesheet fetch Content-Type = %q, want text/css", got)
	}
}

func TestIndexHTMLServedInPlace(t *testing.T) {
	root := t.TempDir()
	content := "<html><body>hello</body></html>\n"
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/index.html", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (no redirect back to the directory)", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != content {
		t.Fatalf("body = %q, want index.html contents", got)
	}
}

func TestRawQueryServesSourceVerbatim(t *testing.T) {
	root := t.TempDir()
	src := "package main\n"
	if err := os.WriteFile(filepath.Join(root, "prog.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/prog.go?raw=1", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != src {
		t.Fatalf("body = %q, want verbatim source", got)
	}
}

func TestRawMarkdownIncludesArchiveMembers(t *testing.T) {
	root := t.TempDir()
	source := []byte("# Keep the original\n\n**Markdown**, not generated HTML.\n")
	if err := os.WriteFile(filepath.Join(root, "note.md"), source, 0o644); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	member, err := zw.Create("note.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := member.Write(source); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes.zip"), archive.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "must-not-run"}
	for _, path := range []string{"/note.md?raw=1", "/notes.zip/note.md?raw=1"} {
		t.Run(path, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			req.Header.Set("Accept", "text/html")
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), source) {
				t.Fatalf("raw Markdown response: status=%d body=%q", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestServesNonMarkdownIgnoresConditionalCache(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("fresh text\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/plain.txt", nil)
	req.Header.Set("If-Modified-Since", time.Now().Add(24*time.Hour).UTC().Format(http.TimeFormat))
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Body.String(); got != "fresh text\n" {
		t.Fatalf("body = %q, want fresh text", got)
	}
}

func TestServesDirectoryFromConfiguredRoot(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "root-marker.txt"), []byte("root\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store, no-cache, must-revalidate, max-age=0" {
		t.Fatalf("Cache-Control = %q, want aggressive no-cache policy", got)
	}
	if got := rec.Header().Get("Pragma"); got != "no-cache" {
		t.Fatalf("Pragma = %q, want no-cache", got)
	}
	if got := rec.Header().Get("Expires"); got != "0" {
		t.Fatalf("Expires = %q, want 0", got)
	}
	if !strings.Contains(rec.Body.String(), "root-marker.txt") {
		t.Fatalf("directory listing = %q, want configured root contents", rec.Body.String())
	}
}

func TestTocQueryAddsTableOfContents(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "note.md"), []byte("# Hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

	for _, tc := range []struct {
		target  string
		wantTOC bool
	}{
		{target: "/note.md", wantTOC: false},
		{target: "/note.md?toc=1", wantTOC: true},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want %d; body: %s", tc.target, rec.Code, http.StatusOK, rec.Body.String())
		}
		if got := strings.Contains(rec.Body.String(), `id="TOC"`); got != tc.wantTOC {
			t.Fatalf("GET %s TOC present = %v, want %v", tc.target, got, tc.wantTOC)
		}
	}
}

func TestLocalCSSLinkedOutermostFirst(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".fb.css", "sub/.fb.css"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("body {}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "note.md"), []byte("# Hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

	req := httptest.NewRequest(http.MethodGet, "/sub/note.md", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	rootCSS := strings.Index(body, `href="/.fb.css"`)
	subCSS := strings.Index(body, `href="/sub/.fb.css"`)
	if rootCSS < 0 || subCSS < 0 {
		t.Fatalf("body = %q, want both .fb.css links", body)
	}
	if rootCSS > subCSS {
		t.Fatalf("root css at %d after sub css at %d, want outermost first", rootCSS, subCSS)
	}
}

func TestDirectoryListingGroupsAndRendersReadme(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "zdir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"a.txt":     "plain\n",
		"notes.md":  "# Notes\n",
		"README.md": "# Readme\n",
		".hidden":   "shh\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

	req := httptest.NewRequest(http.MethodGet, "/?sort=name", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()

	dir := strings.Index(body, `href="zdir/"`)
	md := strings.Index(body, `href="notes.md"`)
	txt := strings.Index(body, `href="a.txt"`)
	if dir < 0 || md < 0 || txt < 0 {
		t.Fatalf("body = %q, want links to zdir/, notes.md, a.txt", body)
	}
	if !(dir < md && md < txt) {
		t.Fatalf("listing order dir=%d md=%d txt=%d, want directories, then markdown, then others", dir, md, txt)
	}
	if !strings.Contains(body, "<p>rendered readme</p>") {
		t.Fatalf("body = %q, want inline rendered README", body)
	}
	// a.txt (6) + notes.md (8) + README.md (9) = 23 bytes; the dot-file is
	// excluded from both counts and the byte total.
	if want := `id="listsum">1 dir · 3 files · 23 B</p>`; !strings.Contains(body, want) {
		t.Fatalf("body = %q, want summary %q", body, want)
	}
}

func TestDirectoryRendersReadmeTxtFallback(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "readme.txt"), []byte("plain notes & things\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "readme.txt") {
		t.Fatalf("body = %q, want readme.txt section title", body)
	}
	if !strings.Contains(body, "plain notes &amp; things") {
		t.Fatalf("body = %q, want escaped readme.txt contents inline", body)
	}
}

func TestDirectoryShowsBlurb(t *testing.T) {
	for _, tc := range []struct {
		name     string
		content  []byte
		wantSeen bool
	}{
		{name: "small plain text", content: []byte("summary of this directory\n"), wantSeen: true},
		{name: "too large", content: []byte(strings.Repeat("x", 600)), wantSeen: false},
		{name: "binary", content: []byte{'h', 'i', 0x00, 0x01}, wantSeen: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, "blurb.txt"), tc.content, 0o644); err != nil {
				t.Fatal(err)
			}

			server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			body := rec.Body.String()
			if got := strings.Contains(body, `<p class="blurb">`); got != tc.wantSeen {
				t.Fatalf("blurb shown = %v, want %v; body: %q", got, tc.wantSeen, body)
			}
			if tc.wantSeen && !strings.Contains(body, "summary of this directory") {
				t.Fatalf("body = %q, want blurb contents", body)
			}
			if !strings.Contains(body, `href="blurb.txt"`) {
				t.Fatalf("body = %q, want blurb.txt still listed as a file", body)
			}
		})
	}
}

func TestListingShowsChildDirectoryBlurbs(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proj", "blurb.txt"), []byte("a neat project\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if !strings.Contains(rec.Body.String(), `<td class="blurb" title="a neat project">a neat project</td>`) {
		t.Fatalf("body = %q, want child directory blurb in its listing row", rec.Body.String())
	}
}

func TestDirectoryShowsAboutBeneathBlurb(t *testing.T) {
	for _, tc := range []struct {
		name  string
		blurb bool
	}{
		{name: "with blurb", blurb: true},
		{name: "without blurb", blurb: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			files := map[string]string{"About.md": "intro\n", "a.txt": "plain\n"}
			if tc.blurb {
				files["blurb.txt"] = "short summary\n"
			}
			for name, content := range files {
				if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			body := rec.Body.String()
			about := strings.Index(body, "<section class=\"about\">\n<h1 class=\"about-title\">About.md</h1>\n<div class=\"about-body\">\n<p>rendered readme</p>\n</div>\n</section>")
			listing := strings.Index(body, `<table class="listing">`)
			if about < 0 || listing < 0 || about > listing {
				t.Fatalf("body = %q, want rendered about.md above the listing", body)
			}
			if blurb := strings.Index(body, `<p class="blurb">short summary</p>`); tc.blurb && (blurb < 0 || blurb > about) {
				t.Fatalf("body = %q, want the blurb above about.md", body)
			}
			if !strings.Contains(body, `href="About.md"`) {
				t.Fatalf("body = %q, want About.md still listed as a file", body)
			}
			if strings.Contains(body, `class="readme"`) {
				t.Fatalf("body = %q, want no README section without a README", body)
			}
		})
	}
}

func TestDirectoryDescriptionNamesAreFlexible(t *testing.T) {
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  []string
		avoid []string
	}{
		{
			name:  "blurb.md in any case",
			files: map[string]string{"BLURB.MD": "markdown blurb\n"},
			want:  []string{`<p class="blurb">markdown blurb</p>`},
		},
		{
			name:  "blurb.txt preferred over blurb.md",
			files: map[string]string{"blurb.md": "from md\n", "Blurb.txt": "from txt\n"},
			want:  []string{`<p class="blurb">from txt</p>`},
			avoid: []string{`<p class="blurb">from md</p>`},
		},
		{
			name:  "about.txt keeps its name and escapes its text",
			files: map[string]string{"ABOUT.txt": "\nline one & more\nline two\n\n"},
			want: []string{
				`<h1 class="about-title">ABOUT.txt</h1>`,
				"<p class=\"about-text\">line one &amp; more\nline two</p>",
			},
		},
		{
			name:  "about.md preferred over about.txt",
			files: map[string]string{"about.txt": "plain\n", "About.MD": "intro\n"},
			want:  []string{`<h1 class="about-title">About.MD</h1>`, "<p>rendered readme</p>"},
			avoid: []string{`class="about-text"`},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			for name, content := range tc.files {
				if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
			}
			body := rec.Body.String()
			for _, want := range tc.want {
				if !strings.Contains(body, want) {
					t.Fatalf("body = %q, want %q", body, want)
				}
			}
			for _, avoid := range tc.avoid {
				if strings.Contains(body, avoid) {
					t.Fatalf("body = %q, want no %q", body, avoid)
				}
			}
		})
	}
}

func TestListingShowsChildDirectoryMarkdownBlurb(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "proj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "proj", "blurb.md"), []byte("a markdown project\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if !strings.Contains(rec.Body.String(), `<td class="blurb" title="a markdown project">a markdown project</td>`) {
		t.Fatalf("body = %q, want child directory's blurb.md in its listing row", rec.Body.String())
	}
}

func TestDotEntriesCollapsed(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".hidden.txt", "visible.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	body := rec.Body.String()
	details := strings.Index(body, "<details")
	visible := strings.Index(body, `href="visible.txt"`)
	hidden := strings.Index(body, `href=".hidden.txt"`)
	gitDir := strings.Index(body, `href=".git/"`)
	if details < 0 || visible < 0 || hidden < 0 || gitDir < 0 {
		t.Fatalf("body = %q, want details section plus all three entries", body)
	}
	if visible > details {
		t.Fatalf("visible.txt at %d after <details> at %d, want it in the main listing", visible, details)
	}
	if hidden < details || gitDir < details {
		t.Fatalf("dot entries at %d,%d before <details> at %d, want them collapsed", hidden, gitDir, details)
	}
	if !strings.Contains(body, "2 dot-files") {
		t.Fatalf("body = %q, want dot-file count in summary", body)
	}
}

func TestDirectoriesShowModTime(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	stamp := time.Date(2020, 3, 4, 5, 6, 0, 0, time.Local)
	if err := os.Chtimes(filepath.Join(root, "sub"), stamp, stamp); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if !strings.Contains(rec.Body.String(), "2020-03-04 05:06") {
		t.Fatalf("body = %q, want directory mod time in listing", rec.Body.String())
	}
}

func TestSortNewestByDefault(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-48 * time.Hour)
	for name, when := range map[string]time.Time{
		"aaa-old.txt": old,
		"zzz-new.txt": time.Now(),
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(filepath.Join(root, name), when, when); err != nil {
			t.Fatal(err)
		}
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	for _, tc := range []struct {
		target    string
		wantFirst string
	}{
		{target: "/", wantFirst: "zzz-new.txt"},
		{target: "/?sort=name", wantFirst: "aaa-old.txt"},
		{target: "/?sort=name&dir=desc", wantFirst: "zzz-new.txt"},
		{target: "/?sort=time&dir=asc", wantFirst: "aaa-old.txt"},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.target, nil)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)

		body := rec.Body.String()
		newer := strings.Index(body, `href="zzz-new.txt"`)
		older := strings.Index(body, `href="aaa-old.txt"`)
		if newer < 0 || older < 0 {
			t.Fatalf("GET %s body = %q, want both files listed", tc.target, body)
		}
		first := "zzz-new.txt"
		if older < newer {
			first = "aaa-old.txt"
		}
		if first != tc.wantFirst {
			t.Fatalf("GET %s lists %s first, want %s", tc.target, first, tc.wantFirst)
		}
	}
}

func TestZipListing(t *testing.T) {
	root := t.TempDir()
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	for name, content := range map[string]string{
		"docs/notes.txt": "some notes",
		"prog.go":        "package main",
	} {
		f, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bundle.zip"), zbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	rec := nav("/bundle.zip")
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/bundle.zip/" {
		t.Fatalf("GET /bundle.zip = %d %q, want redirect to /bundle.zip/", rec.Code, rec.Header().Get("Location"))
	}

	rec = nav("/bundle.zip/")
	if rec.Code != http.StatusOK {
		t.Fatalf("zip listing status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `href="docs/"`) || !strings.Contains(body, `href="prog.go"`) {
		t.Fatalf("body = %q, want directory-style links into the archive", body)
	}
	if !strings.Contains(body, `href="/bundle.zip?raw=1"`) {
		t.Fatalf("body = %q, want raw download link for the archive", body)
	}

	rec = nav("/bundle.zip/docs/")
	if !strings.Contains(rec.Body.String(), `href="notes.txt"`) {
		t.Fatalf("nested listing = %q, want notes.txt link", rec.Body.String())
	}

	rec = nav("/bundle.zip/prog.go")
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("member navigation Content-Type = %q, want highlighted text/html", got)
	}
	if !strings.Contains(rec.Body.String(), `id="L1"`) {
		t.Fatalf("member body = %q, want highlighted member source", rec.Body.String())
	}

	plainMember := httptest.NewRequest(http.MethodGet, "/bundle.zip/docs/notes.txt", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plainMember)
	if got := rec.Body.String(); got != "some notes" {
		t.Fatalf("member fetch body = %q, want verbatim member contents", got)
	}

	plain := httptest.NewRequest(http.MethodGet, "/bundle.zip", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if !bytes.Equal(rec.Body.Bytes(), zbuf.Bytes()) {
		t.Fatalf("non-browser fetch returned %d bytes, want verbatim %d-byte zip", rec.Body.Len(), zbuf.Len())
	}
}

func TestPandocDocumentFormats(t *testing.T) {
	for ext, wantFormat := range map[string]string{
		".ipynb": "ipynb",
		".docx":  "docx",
		".odt":   "odt",
		".rtf":   "rtf",
		".epub":  "epub",
		".rst":   "rst",
	} {
		t.Run(ext, func(t *testing.T) {
			root := t.TempDir()
			content := []byte("not really " + ext + " but the fake pandoc does not care")
			if err := os.WriteFile(filepath.Join(root, "doc"+ext), content, 0o644); err != nil {
				t.Fatal(err)
			}

			server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

			nav := httptest.NewRequest(http.MethodGet, "/doc"+ext, nil)
			nav.Header.Set("Sec-Fetch-Dest", "document")
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, nav)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `id="fmt-`+wantFormat+`"`) {
				t.Fatalf("body = %q, want pandoc invoked with -f %s", rec.Body.String(), wantFormat)
			}

			plain := httptest.NewRequest(http.MethodGet, "/doc"+ext, nil)
			rec = httptest.NewRecorder()
			server.ServeHTTP(rec, plain)
			if !bytes.Equal(rec.Body.Bytes(), content) {
				t.Fatalf("non-browser fetch = %q, want verbatim bytes", rec.Body.String())
			}
		})
	}
}

func TestLegacyDocRendered(t *testing.T) {
	if _, err := exec.LookPath("textutil"); err != nil {
		t.Skip("textutil not available")
	}

	root := t.TempDir()
	src := filepath.Join(root, "src.txt")
	if err := os.WriteFile(src, []byte("hello from a legacy word document"), 0o644); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(root, "cv.doc")
	if out, err := exec.Command("textutil", "-convert", "doc", "-output", docPath, src).CombinedOutput(); err != nil {
		t.Skipf("cannot create .doc fixture: %v: %s", err, out)
	}
	if err := os.Remove(src); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(docPath)
	if err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

	nav := httptest.NewRequest(http.MethodGet, "/cv.doc", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `id="fmt-html"`) {
		t.Fatalf("body = %q, want textutil conversion fed to pandoc as html", rec.Body.String())
	}

	plain := httptest.NewRequest(http.MethodGet, "/cv.doc", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatalf("non-browser fetch = %d bytes, want verbatim %d-byte doc", rec.Body.Len(), len(raw))
	}
}

func TestCSVQueryBox(t *testing.T) {
	root := t.TempDir()
	csvData := "city,population\nnew orleans,364136\nportland,652503\n"
	if err := os.WriteFile(filepath.Join(root, "data.csv"), []byte(csvData), 0o644); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	// The plain table page offers the query box.
	if body := nav("/data.csv").Body.String(); !strings.Contains(body, `name="q"`) {
		t.Fatalf("table page lacks query box: %.300s", body)
	}

	// Aggregates work, with numeric typing inferred for the column.
	body := nav("/data.csv?q=" + url.QueryEscape("select sum(population) as total from t")).Body.String()
	if !strings.Contains(body, "<th>total</th>") || !strings.Contains(body, "<td>1016639</td>") {
		t.Fatalf("query result missing from %q", body)
	}

	// Ordering is numeric, not lexicographic.
	body = nav("/data.csv?q=" + url.QueryEscape("select city from t order by population desc limit 1")).Body.String()
	if !strings.Contains(body, "<td>portland</td>") {
		t.Fatalf("numeric ordering failed: %q", body)
	}

	// Writes are rejected by the shared screening, and the memory database
	// is locked read-only besides.
	body = nav("/data.csv?q=" + url.QueryEscape("drop table t")).Body.String()
	if !strings.Contains(body, "only single read-only queries") {
		t.Fatalf("write not rejected: %q", body)
	}
}

func TestParquetRenderedAndQueryable(t *testing.T) {
	root := t.TempDir()
	type cityRow struct {
		City       string `parquet:"city"`
		Population int64  `parquet:"population"`
	}
	f, err := os.Create(filepath.Join(root, "cities.parquet"))
	if err != nil {
		t.Fatal(err)
	}
	pw := parquet.NewGenericWriter[cityRow](f)
	if _, err := pw.Write([]cityRow{
		{City: "new orleans", Population: 364136},
		{City: "portland", Population: 652503},
	}); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}
	nav := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	// The file renders as a table with the query box.
	body := nav("/cities.parquet").Body.String()
	for _, want := range []string{"<th>city</th>", "<td>new orleans</td>", "2 rows × 2 columns", `name="q"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("parquet table lacks %q in %.400s", want, body)
		}
	}

	// Queries run against it as table t, numerically.
	body = nav("/cities.parquet?q=" + url.QueryEscape("select sum(population) as total from t")).Body.String()
	if !strings.Contains(body, "<td>1016639</td>") {
		t.Fatalf("parquet query failed: %q", body)
	}

	// Non-navigations still get the raw bytes.
	plain := httptest.NewRequest(http.MethodGet, "/cities.parquet", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if !bytes.HasPrefix(rec.Body.Bytes(), []byte("PAR1")) {
		t.Fatalf("raw fetch not parquet bytes: %.20q", rec.Body.String())
	}
}

func TestXLSXQueryJoinsSheets(t *testing.T) {
	root := t.TempDir()
	wb := excelize.NewFile()
	if err := wb.SetSheetName("Sheet1", "cities"); err != nil {
		t.Fatal(err)
	}
	for i, row := range [][]any{
		{"city", "population"},
		{"new orleans", 364136},
		{"portland", 652503},
	} {
		if err := wb.SetSheetRow("cities", fmt.Sprintf("A%d", i+1), &row); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wb.NewSheet("Q1 Sales"); err != nil {
		t.Fatal(err)
	}
	for i, row := range [][]any{
		{"city", "sales"},
		{"new orleans", 11},
		{"portland", 22},
	} {
		if err := wb.SetSheetRow("Q1 Sales", fmt.Sprintf("A%d", i+1), &row); err != nil {
			t.Fatal(err)
		}
	}
	if err := wb.SaveAs(filepath.Join(root, "book.xlsx")); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	// The listing placeholder names the first sheet's queryable table.
	list := httptest.NewRequest(http.MethodGet, "/book.xlsx/", nil)
	list.Header.Set("Sec-Fetch-Dest", "document")
	lrec := httptest.NewRecorder()
	server.ServeHTTP(lrec, list)
	if !strings.Contains(lrec.Body.String(), "select * from cities limit 10") {
		t.Fatalf("workbook placeholder lacks first sheet's table name")
	}

	// The sheet "Q1 Sales" is queryable as Q1_Sales; joins cross sheets.
	q := url.QueryEscape("select c.city, s.sales from cities c join Q1_Sales s on s.city = c.city order by s.sales desc limit 1")
	req := httptest.NewRequest(http.MethodGet, "/book.xlsx/?q="+q, nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	body := rec.Body.String()
	for _, want := range []string{"<th>sales</th>", "<td>portland</td>", "<td>22</td>"} {
		if !strings.Contains(body, want) {
			t.Fatalf("join result lacks %q in %q", want, body)
		}
	}
}

func TestBackForwardRestoresReload(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "song.mp3"), id3v2(nil), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "clip.mp4"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}
	nav := func(target string) string {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec.Body.String()
	}

	// Listings reload when restored from the back/forward cache, so Back
	// never shows stale git annotations or file lists…
	if !strings.Contains(nav("/"), "e.persisted") {
		t.Fatal("directory listing lacks the bfcache reload script")
	}
	// …while media player pages keep bfcache, preserving playback state.
	for _, target := range []string{"/song.mp3", "/clip.mp4"} {
		if strings.Contains(nav(target), "e.persisted") {
			t.Fatalf("%s should not carry the bfcache reload script", target)
		}
	}
}

// id3v2 builds a minimal ID3v2.3 tag holding the given text frames — enough
// for the tag reader, with no audio payload behind it.
func id3v2(frames [][2]string) []byte {
	var body bytes.Buffer
	for _, f := range frames {
		payload := append([]byte{0}, []byte(f[1])...) // latin-1 marker
		body.WriteString(f[0])
		var size [4]byte
		binary.BigEndian.PutUint32(size[:], uint32(len(payload)))
		body.Write(size[:])
		body.Write([]byte{0, 0})
		body.Write(payload)
	}
	b := body.Bytes()
	head := []byte{'I', 'D', '3', 3, 0, 0,
		byte(len(b) >> 21 & 0x7f), byte(len(b) >> 14 & 0x7f), byte(len(b) >> 7 & 0x7f), byte(len(b) & 0x7f)}
	return append(head, b...)
}

func TestAudioPlayerPageWithTags(t *testing.T) {
	root := t.TempDir()
	mp3 := append(id3v2([][2]string{
		{"TIT2", "Test Song"},
		{"TPE1", "The Testers"},
		{"TALB", "Fixtures"},
	}), make([]byte, 128)...)
	if err := os.WriteFile(filepath.Join(root, "song.mp3"), mp3, 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := httptest.NewRequest(http.MethodGet, "/song.mp3", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"<audio", "Test Song", "The Testers", "Fixtures", "file size", "audio/mpeg"} {
		if !strings.Contains(body, want) {
			t.Fatalf("audio page lacks %q in %.400s", want, body)
		}
	}

	// Non-navigations get the original bytes.
	plain := httptest.NewRequest(http.MethodGet, "/song.mp3", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if !bytes.HasPrefix(rec.Body.Bytes(), []byte("ID3")) {
		t.Fatalf("raw fetch not original bytes: %.10q", rec.Body.String())
	}
}

func TestWatchBinaryDetectsReplacement(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "fb")
	if err := os.WriteFile(exe, []byte("old build"), 0o755); err != nil {
		t.Fatal(err)
	}

	done := make(chan struct{})
	if err := watchBinary(exe, 5*time.Millisecond, 0, func() { close(done) }); err != nil {
		t.Fatal(err)
	}

	// Replace atomically via rename, as brew upgrades and service.sh do.
	if err := os.WriteFile(exe+".new", []byte("new build"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(exe+".new", exe); err != nil {
		t.Fatal(err)
	}

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("binary replacement never detected")
	}
}

func TestVersionEndpointShowsTag(t *testing.T) {
	old := version
	version = "v9.9.9-test"
	defer func() { version = old }()

	rec := httptest.NewRecorder()
	serveVersion(rec)
	body := rec.Body.String()
	if !strings.Contains(body, "version: v9.9.9-test\n") {
		t.Fatalf("version output = %q", body)
	}
	if !strings.Contains(body, "uptime: ") || !strings.Contains(body, "(since 2") {
		t.Fatalf("version output lacks uptime: %q", body)
	}
}

func TestXLSXRenderedAsTables(t *testing.T) {
	root := t.TempDir()
	wb := excelize.NewFile()
	if err := wb.SetSheetName("Sheet1", "cities"); err != nil {
		t.Fatal(err)
	}
	for i, row := range [][]any{
		{"city", "population"},
		{"new orleans", 364136},
	} {
		if err := wb.SetSheetRow("cities", fmt.Sprintf("A%d", i+1), &row); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := wb.NewSheet("empty"); err != nil {
		t.Fatal(err)
	}
	// data starting below row 1, as when a chart occupies the top of a sheet
	if _, err := wb.NewSheet("offset"); err != nil {
		t.Fatal(err)
	}
	for i, row := range [][]any{
		{"metric", "value"},
		{"count", 7},
	} {
		if err := wb.SetSheetRow("offset", fmt.Sprintf("B%d", i+3), &row); err != nil {
			t.Fatal(err)
		}
	}
	xlsxPath := filepath.Join(root, "data.xlsx")
	if err := wb.SaveAs(xlsxPath); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(xlsxPath)
	if err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	rec := nav("/data.xlsx")
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/data.xlsx/" {
		t.Fatalf("GET /data.xlsx = %d %q, want redirect to /data.xlsx/", rec.Code, rec.Header().Get("Location"))
	}

	rec = nav("/data.xlsx/")
	if rec.Code != http.StatusOK {
		t.Fatalf("listing status = %d; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`href="cities"`,
		`href="empty"`,
		`href="offset"`,
		"1 row", // the cities and offset sheets have one data row each
		`id="listsum">3 sheets · 2 rows</p>`,
		`href="/data.xlsx?raw=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("listing body = %q, want %q", body, want)
		}
	}

	rec = nav("/data.xlsx/cities")
	if rec.Code != http.StatusOK {
		t.Fatalf("sheet status = %d; body: %s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	for _, want := range []string{
		"<th>city</th><th>population</th>",
		"<td>new orleans</td><td>364136</td>",
		"1 row × 2 columns",
		`href="cities?raw=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("sheet body = %q, want %q", body, want)
		}
	}

	rec = nav("/data.xlsx/offset")
	if rec.Code != http.StatusOK {
		t.Fatalf("offset sheet status = %d; body: %s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	for _, want := range []string{
		"<th></th><th>metric</th><th>value</th>", // blank rows above the data dropped
		"<td></td><td>count</td><td>7</td>",
		"1 row × 3 columns",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("offset sheet body = %q, want %q", body, want)
		}
	}

	csvReq := httptest.NewRequest(http.MethodGet, "/data.xlsx/cities?raw=1", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, csvReq)
	if got := rec.Body.String(); got != "city,population\nnew orleans,364136\n" {
		t.Fatalf("sheet csv = %q, want csv export", got)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/csv") {
		t.Fatalf("sheet csv Content-Type = %q, want text/csv", got)
	}

	csvReq = httptest.NewRequest(http.MethodGet, "/data.xlsx/offset?raw=1", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, csvReq)
	if got := rec.Body.String(); got != ",metric,value\n,count,7\n" {
		t.Fatalf("offset sheet csv = %q, want export without leading blank rows", got)
	}

	plain := httptest.NewRequest(http.MethodGet, "/data.xlsx", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatalf("non-browser fetch = %d bytes, want verbatim %d-byte xlsx", rec.Body.Len(), len(raw))
	}
}

func TestSQLiteRenderedAsTables(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "app.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE users (name TEXT, email TEXT, age INTEGER);
		INSERT INTO users VALUES ('mike', 'mike@example.com', 55), ('nobody', NULL, NULL);`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	rec := nav("/app.sqlite")
	if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != "/app.sqlite/" {
		t.Fatalf("GET /app.sqlite = %d %q, want redirect to /app.sqlite/", rec.Code, rec.Header().Get("Location"))
	}

	rec = nav("/app.sqlite/")
	if rec.Code != http.StatusOK {
		t.Fatalf("listing status = %d; body: %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`href="users"`,
		"2 rows × 3 columns", // per-table stats in the metadata column
		`id="listsum">1 table · 2 rows · 4.0 KB</p>`, // summary totals; footprint via dbstat
		`name="q"`,                     // the query form
		"select * from users limit 10", // placeholder names a real table
		`href="/app.sqlite?raw=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("listing body = %q, want %q", body, want)
		}
	}

	rec = nav("/app.sqlite/?q=" + url.QueryEscape("select name from users order by name"))
	body = rec.Body.String()
	for _, want := range []string{
		"<th>name</th>",
		"<td>mike</td>",
		"<td>nobody</td>",
		"2 rows × 1 column",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("query result body = %q, want %q", body, want)
		}
	}

	rec = nav("/app.sqlite/?q=" + url.QueryEscape("delete from users"))
	if !strings.Contains(rec.Body.String(), `class="queryerror"`) {
		t.Fatalf("write query body = %q, want a query error (read-only db)", rec.Body.String())
	}

	rec = nav("/app.sqlite/users")
	if rec.Code != http.StatusOK {
		t.Fatalf("table status = %d; body: %s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()
	for _, want := range []string{
		"2 rows × 3 columns",
		"<th>name</th><th>email</th><th>age</th>",
		"<td>mike</td><td>mike@example.com</td><td>55</td>",
		"<td>NULL</td>",
		`href="users?raw=1"`,
		`<h2 class="sheet">schema</h2>`,
		"CREATE",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("table body = %q, want %q", body, want)
		}
	}

	csvReq := httptest.NewRequest(http.MethodGet, "/app.sqlite/users?raw=1", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, csvReq)
	if got := rec.Body.String(); got != "name,email,age\nmike,mike@example.com,55\nnobody,,\n" {
		t.Fatalf("table csv = %q, want csv export with empty NULLs", got)
	}

	plain := httptest.NewRequest(http.MethodGet, "/app.sqlite", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatalf("non-browser fetch = %d bytes, want verbatim %d-byte db", rec.Body.Len(), len(raw))
	}
}

func TestCSVAndTSVRenderedAsTables(t *testing.T) {
	for _, tc := range []struct {
		file    string
		content string
	}{
		{file: "data.csv", content: "city,population\nnew orleans,364136\n"},
		{file: "data.tsv", content: "city\tpopulation\nnew orleans\t364136\n"},
	} {
		t.Run(tc.file, func(t *testing.T) {
			root := t.TempDir()
			if err := os.WriteFile(filepath.Join(root, tc.file), []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}

			server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

			nav := httptest.NewRequest(http.MethodGet, "/"+tc.file, nil)
			nav.Header.Set("Sec-Fetch-Dest", "document")
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, nav)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
			}
			if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
				t.Fatalf("Content-Type = %q, want table as text/html", got)
			}
			body := rec.Body.String()
			for _, want := range []string{
				`<th class="corner"></th><th>city</th><th>population</th>`,
				`<tr class="coords"><td class="rownum"></td><td class="colnum">1</td><td class="colnum">2</td></tr>`,
				`<td class="rownum">1</td><td>new orleans</td><td>364136</td>`,
				"1 rows × 2 columns",
				`href="` + tc.file + `?raw=1"`,
			} {
				if !strings.Contains(body, want) {
					t.Fatalf("body = %q, want %q", body, want)
				}
			}
			if strings.Index(body, `class="coords"`) > strings.Index(body, `<th class="corner">`) {
				t.Fatalf("body = %q, want column-number row above the header row", body)
			}

			plain := httptest.NewRequest(http.MethodGet, "/"+tc.file, nil)
			rec = httptest.NewRecorder()
			server.ServeHTTP(rec, plain)
			if got := rec.Body.String(); got != tc.content {
				t.Fatalf("non-browser body = %q, want verbatim file", got)
			}
		})
	}
}

func TestTruncatedCellsLinkToFullView(t *testing.T) {
	longText := strings.Repeat("lorem ipsum ", 30) // 360 chars, plain text
	binaryText := strings.Repeat("x", maxCellChars) + "\x01binary tail"

	nav := func(server fileServer, target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	t.Run("csv", func(t *testing.T) {
		root := t.TempDir()
		content := "name,comment,junk\nmike," + longText + "," + binaryText + "\n"
		if err := os.WriteFile(filepath.Join(root, "notes.csv"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

		body := nav(server, "/notes.csv").Body.String()
		if !strings.Contains(body, `<a class="more" href="?cell=1,2">`) {
			t.Fatalf("table body = %q, want a more-link on the truncated text cell", body)
		}
		if !strings.Contains(body, "scrollIntoView") {
			t.Fatalf("table body = %q, want the cell-focus script for #cell= fragments", body)
		}
		if strings.Contains(body, longText) {
			t.Fatalf("table body = %q, want the long cell truncated", body)
		}
		if strings.Contains(body, `href="?cell=1,3"`) {
			t.Fatalf("table body = %q, want no more-link on the binary cell", body)
		}

		rec := nav(server, "/notes.csv?cell=1,2")
		if rec.Code != http.StatusOK {
			t.Fatalf("cell status = %d; body: %s", rec.Code, rec.Body.String())
		}
		body = rec.Body.String()
		for _, want := range []string{
			longText,
			"row 1, column 2 (comment)",
			`href="notes.csv#cell=1,2"`,
			"back to table",
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("cell body = %q, want %q", body, want)
			}
		}

		for _, target := range []string{
			"/notes.csv?cell=1,3", // binary content
			"/notes.csv?cell=2,1", // beyond the last row
			"/notes.csv?cell=1,9", // beyond the last column
			"/notes.csv?cell=bogus",
		} {
			if rec := nav(server, target); rec.Code != http.StatusNotFound {
				t.Fatalf("GET %s = %d, want %d", target, rec.Code, http.StatusNotFound)
			}
		}
	})

	t.Run("sqlite", func(t *testing.T) {
		root := t.TempDir()
		db, err := sql.Open("sqlite", filepath.Join(root, "app.sqlite"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`CREATE TABLE notes (author TEXT, comment TEXT, data BLOB);
			INSERT INTO notes VALUES ('mike', ?, x'000102');`, longText); err != nil {
			t.Fatal(err)
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
		server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

		body := nav(server, "/app.sqlite/notes").Body.String()
		if !strings.Contains(body, `<a class="more" href="?cell=1,2">`) {
			t.Fatalf("table body = %q, want a more-link on the truncated text cell", body)
		}
		if !strings.Contains(body, "(3-byte blob)") {
			t.Fatalf("table body = %q, want the blob placeholder without a link", body)
		}

		rec := nav(server, "/app.sqlite/notes?cell=1,2")
		if rec.Code != http.StatusOK {
			t.Fatalf("cell status = %d; body: %s", rec.Code, rec.Body.String())
		}
		body = rec.Body.String()
		for _, want := range []string{longText, "row 1, column 2 (comment)", `href="notes#cell=1,2"`} {
			if !strings.Contains(body, want) {
				t.Fatalf("cell body = %q, want %q", body, want)
			}
		}

		if rec := nav(server, "/app.sqlite/notes?cell=2,1"); rec.Code != http.StatusNotFound {
			t.Fatalf("out-of-range cell = %d, want %d", rec.Code, http.StatusNotFound)
		}

		query := "select comment from notes"
		body = nav(server, "/app.sqlite/?q="+url.QueryEscape(query)).Body.String()
		if !strings.Contains(body, `class="more"`) || !strings.Contains(body, "cell=1,1") {
			t.Fatalf("query body = %q, want a more-link on the truncated result cell", body)
		}
		if !strings.Contains(body, "scrollIntoView") {
			t.Fatalf("query body = %q, want the cell-focus script for #cell= fragments", body)
		}

		rec = nav(server, "/app.sqlite/?q="+url.QueryEscape(query)+"&cell=1,1")
		if rec.Code != http.StatusOK {
			t.Fatalf("query cell status = %d; body: %s", rec.Code, rec.Body.String())
		}
		body = rec.Body.String()
		// html/template writes "+" as &#43; inside href attributes.
		backHref := strings.ReplaceAll(url.QueryEscape(query), "+", "&#43;")
		for _, want := range []string{longText, "row 1, column 1 (comment)", `href="?q=` + backHref + `#cell=1,1"`} {
			if !strings.Contains(body, want) {
				t.Fatalf("query cell body = %q, want %q", body, want)
			}
		}
	})

	t.Run("xlsx", func(t *testing.T) {
		root := t.TempDir()
		wb := excelize.NewFile()
		for i, row := range [][]any{
			{"name", "comment"},
			{"mike", longText},
		} {
			if err := wb.SetSheetRow("Sheet1", fmt.Sprintf("A%d", i+1), &row); err != nil {
				t.Fatal(err)
			}
		}
		if err := wb.SaveAs(filepath.Join(root, "data.xlsx")); err != nil {
			t.Fatal(err)
		}
		server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

		body := nav(server, "/data.xlsx/Sheet1").Body.String()
		if !strings.Contains(body, `<a class="more" href="?cell=1,2">`) {
			t.Fatalf("sheet body = %q, want a more-link on the truncated text cell", body)
		}

		rec := nav(server, "/data.xlsx/Sheet1?cell=1,2")
		if rec.Code != http.StatusOK {
			t.Fatalf("cell status = %d; body: %s", rec.Code, rec.Body.String())
		}
		body = rec.Body.String()
		for _, want := range []string{longText, "row 1, column 2 (comment)", `href="Sheet1#cell=1,2"`} {
			if !strings.Contains(body, want) {
				t.Fatalf("cell body = %q, want %q", body, want)
			}
		}
	})
}

func TestURLCellsHyperlinked(t *testing.T) {
	longURL := "https://example.com/path?id=" + strings.Repeat("x", maxCellChars)

	root := t.TempDir()
	content := "name,link\n" +
		"plain,https://example.com/a?b=1&c=2\n" +
		"spaced,https://example.com and some words\n" +
		"scheme,ftp://example.com/file\n" +
		"long," + longURL + "\n"
	if err := os.WriteFile(filepath.Join(root, "links.csv"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	body := nav("/links.csv").Body.String()
	if !strings.Contains(body, `<a href="https://example.com/a?b=1&amp;c=2" target="_blank" rel="noopener">https://example.com/a?b=1&amp;c=2</a>`) {
		t.Fatalf("table body = %q, want the URL cell hyperlinked", body)
	}
	if strings.Contains(body, `href="https://example.com and`) || strings.Contains(body, `href="ftp:`) {
		t.Fatalf("table body = %q, want no links for non-URL cells", body)
	}
	// A cut URL cell links its visible prefix to the full URL and keeps
	// its "… more" link.
	if !strings.Contains(body, `<a href="`+longURL+`" target="_blank"`) ||
		!strings.Contains(body, `<a class="more" href="?cell=4,2">`) {
		t.Fatalf("table body = %q, want the long URL cell linked and cut", body)
	}

	body = nav("/links.csv?cell=4,2").Body.String()
	if !strings.Contains(body, `<a href="`+longURL+`" target="_blank" rel="noopener">`+longURL+`</a>`) {
		t.Fatalf("cell body = %q, want the full URL hyperlinked", body)
	}
}

func TestTarBrowsing(t *testing.T) {
	makeTar := func(t *testing.T, gzipped bool) []byte {
		t.Helper()
		var buf bytes.Buffer
		var w io.Writer = &buf
		var gzw *gzip.Writer
		if gzipped {
			gzw = gzip.NewWriter(&buf)
			w = gzw
		}
		tw := tar.NewWriter(w)
		if err := tw.WriteHeader(&tar.Header{Name: "docs/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{
			"docs/notes.txt": "tar notes",
			"prog.go":        "package main",
		} {
			if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(content))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if gzw != nil {
			if err := gzw.Close(); err != nil {
				t.Fatal(err)
			}
		}
		return buf.Bytes()
	}

	for _, tc := range []struct {
		file    string
		gzipped bool
	}{
		{file: "bundle.tar", gzipped: false},
		{file: "bundle.tar.gz", gzipped: true},
	} {
		t.Run(tc.file, func(t *testing.T) {
			root := t.TempDir()
			data := makeTar(t, tc.gzipped)
			if err := os.WriteFile(filepath.Join(root, tc.file), data, 0o644); err != nil {
				t.Fatal(err)
			}

			server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

			nav := httptest.NewRequest(http.MethodGet, "/"+tc.file+"/", nil)
			nav.Header.Set("Sec-Fetch-Dest", "document")
			rec := httptest.NewRecorder()
			server.ServeHTTP(rec, nav)
			if rec.Code != http.StatusOK {
				t.Fatalf("listing status = %d; body: %s", rec.Code, rec.Body.String())
			}
			body := rec.Body.String()
			if !strings.Contains(body, `href="docs/"`) || !strings.Contains(body, `href="prog.go"`) {
				t.Fatalf("body = %q, want directory-style links into the tar", body)
			}

			member := httptest.NewRequest(http.MethodGet, "/"+tc.file+"/docs/notes.txt", nil)
			rec = httptest.NewRecorder()
			server.ServeHTTP(rec, member)
			if got := rec.Body.String(); got != "tar notes" {
				t.Fatalf("member fetch body = %q, want verbatim member contents", got)
			}

			plain := httptest.NewRequest(http.MethodGet, "/"+tc.file, nil)
			rec = httptest.NewRecorder()
			server.ServeHTTP(rec, plain)
			if !bytes.Equal(rec.Body.Bytes(), data) {
				t.Fatalf("non-browser fetch returned %d bytes, want verbatim %d-byte tar", rec.Body.Len(), len(data))
			}
		})
	}
}

func TestOversizedTarServedVerbatim(t *testing.T) {
	root := t.TempDir()
	big := make([]byte, maxTarFileBytes+1)
	if err := os.WriteFile(filepath.Join(root, "big.tar"), big, 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := httptest.NewRequest(http.MethodGet, "/big.tar/", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (fall back to raw)", rec.Code, http.StatusOK)
	}
	if rec.Body.Len() != len(big) {
		t.Fatalf("body = %d bytes, want verbatim %d-byte tar", rec.Body.Len(), len(big))
	}
}

func TestZipWithLatin1NamesBrowsable(t *testing.T) {
	root := t.TempDir()
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	for _, name := range []string{"docs/r\xe9sum\xe9.txt", "plain.txt"} {
		hdr := &zip.FileHeader{Name: name, NonUTF8: true}
		f, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.Write([]byte("contents of " + name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "legacy.zip"), zbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	rec := nav("/legacy.zip/docs/")
	if rec.Code != http.StatusOK {
		t.Fatalf("listing status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "résumé.txt") {
		t.Fatalf("listing = %q, want Latin-1 name decoded to résumé.txt", rec.Body.String())
	}

	member := httptest.NewRequest(http.MethodGet, "/legacy.zip/docs/r%C3%A9sum%C3%A9.txt", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, member)
	if got := rec.Body.String(); got != "contents of docs/r\xe9sum\xe9.txt" {
		t.Fatalf("member fetch = %q, want original contents under decoded name", got)
	}
}

func TestMarkdownInsideZipRendered(t *testing.T) {
	root := t.TempDir()
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	f, err := zw.Create("doc.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("# Hello\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "bundle.zip"), zbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

	req := httptest.NewRequest(http.MethodGet, "/bundle.zip/doc.md", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "<p>rendered markdown</p>") {
		t.Fatalf("body = %q, want markdown inside zip rendered through pandoc", rec.Body.String())
	}
}

func TestOversizedContainerDownloadsUnderOwnName(t *testing.T) {
	root := t.TempDir()
	big := make([]byte, maxXLSXBytes+1)
	if err := os.WriteFile(filepath.Join(root, "big.xlsx"), big, 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/big.xlsx", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d (raw fallback, not a redirect)", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Disposition"); !strings.Contains(got, `filename=big.xlsx`) && !strings.Contains(got, `filename="big.xlsx"`) {
		t.Fatalf("Content-Disposition = %q, want the real filename", got)
	}
	if rec.Body.Len() != len(big) {
		t.Fatalf("body = %d bytes, want verbatim %d", rec.Body.Len(), len(big))
	}
}

func TestSQLiteOpenedInPlaceWithDir(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(root, "big.sqlite")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE t (x TEXT); INSERT INTO t VALUES ('direct');`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	req := httptest.NewRequest(http.MethodGet, "/big.sqlite/t", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %.200s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "<td>direct</td>") {
		t.Fatalf("body = %q, want table contents via in-place open", rec.Body.String())
	}

	// On-disk databases list instantly: names only, stats filled in by the
	// async script against the ?stat endpoint.
	listing := httptest.NewRequest(http.MethodGet, "/big.sqlite/", nil)
	listing.Header.Set("Sec-Fetch-Dest", "document")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, listing)
	body := rec.Body.String()
	for _, want := range []string{
		`id="statprog"`,
		`data-name="t"`,
		"computing table stats",
		`id="listsum">1 table</p>`, // member counts render instantly; totals arrive with the async stats
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("listing body = %q, want async stats marker %q", body, want)
		}
	}
	if strings.Contains(body, "1 row × 1 column") {
		t.Fatalf("listing body computed stats synchronously, want async")
	}

	stat := httptest.NewRequest(http.MethodGet, "/big.sqlite/?stat=t", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, stat)
	if rec.Code != http.StatusOK {
		t.Fatalf("stat status = %d; body: %s", rec.Code, rec.Body.String())
	}
	got := rec.Body.String()
	if !strings.Contains(got, "1 row × 1 column") {
		t.Fatalf("stat body = %q, want row and column counts", got)
	}
	if !strings.Contains(got, `"rows":1`) {
		t.Fatalf("stat body = %q, want raw row count for the summary totals", got)
	}
}

func TestPrettySQL(t *testing.T) {
	in := `CREATE TABLE classifications (gmail_id TEXT PRIMARY KEY, category TEXT NOT NULL, amount DECIMAL(10,2), blurb TEXT DEFAULT '', note TEXT DEFAULT 'a,b', CHECK (category IN ('x','y'))) WITHOUT ROWID`
	want := `CREATE TABLE classifications (
  gmail_id TEXT PRIMARY KEY,
  category TEXT NOT NULL,
  amount DECIMAL(10,2),
  blurb TEXT DEFAULT '',
  note TEXT DEFAULT 'a,b',
  CHECK (category IN ('x','y'))
) WITHOUT ROWID`
	if got := prettySQL(in); got != want {
		t.Fatalf("prettySQL = %q, want %q", got, want)
	}

	for _, passthrough := range []string{
		"CREATE INDEX idx ON t (a, b)",
		"CREATE TRIGGER tr AFTER INSERT ON t BEGIN SELECT 1, 2; END",
		"CREATE TABLE already (\n  a TEXT,\n  b TEXT\n)",
		"CREATE TABLE single (a TEXT)",
	} {
		if got := prettySQL(passthrough); got != passthrough {
			t.Fatalf("prettySQL(%q) = %q, want unchanged", passthrough, got)
		}
	}
}

func TestJSONPrettyPrinted(t *testing.T) {
	root := t.TempDir()
	minified := `{"a":[1,2],"b":{"c":"d"}}`
	if err := os.WriteFile(filepath.Join(root, "data.json"), []byte(minified), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := httptest.NewRequest(http.MethodGet, "/data.json", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q, want highlighted text/html", got)
	}
	// The one-line input indents onto nine lines.
	if body := rec.Body.String(); !strings.Contains(body, `id="L9"`) {
		t.Fatalf("body = %q, want pretty-printed onto multiple lines", body)
	}

	raw := httptest.NewRequest(http.MethodGet, "/data.json", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, raw)
	if got := rec.Body.String(); got != minified {
		t.Fatalf("non-browser body = %q, want verbatim %q", got, minified)
	}
}

func TestInvalidJSONShownAsIs(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "bad.json"), []byte(`{"a":`), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/bad.json", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="L1"`) || strings.Contains(body, `id="L2"`) {
		t.Fatalf("body = %q, want the single original line untouched", body)
	}
}

func TestOversizedJSONShownAsPlainText(t *testing.T) {
	root := t.TempDir()
	big := "[" + strings.Repeat(`"x",`, maxHighlightBytes/4) + `"x"]`
	if err := os.WriteFile(filepath.Join(root, "big.json"), []byte(big), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := httptest.NewRequest(http.MethodGet, "/big.json", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)

	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/plain") {
		t.Fatalf("navigation Content-Type = %q, want text/plain", got)
	}
	if got := rec.Body.String(); got != big {
		t.Fatalf("navigation body = %d bytes, want the %d original bytes verbatim", len(got), len(big))
	}

	raw := httptest.NewRequest(http.MethodGet, "/big.json", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, raw)
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Fatalf("non-browser Content-Type = %q, want application/json", got)
	}
}

func TestNewHighlightExtensions(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		"prog.f90":        "program hello\nend program\n",
		"pkg.adb":         "procedure Hello is\nbegin\n null;\nend Hello;\n",
		"app.coffee":      "square = (x) -> x * x\n",
		"login.feature":   "Feature: login\n  Scenario: ok\n",
		"boot.s":          "mov r0, #0\n",
		"view.erb":        "<%= @name %>\n",
		"conf.properties": "key=value\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}
	for name := range files {
		req := httptest.NewRequest(http.MethodGet, "/"+name, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
			t.Errorf("%s Content-Type = %q, want highlighted text/html", name, got)
		}
	}
}

func TestJarBrowsesAsArchive(t *testing.T) {
	root := t.TempDir()
	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	f, err := zw.Create("META-INF/MANIFEST.MF")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte("Manifest-Version: 1.0\n")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "lib.jar"), zbuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/lib.jar/", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `href="META-INF/"`) {
		t.Fatalf("jar listing status = %d body = %.300q, want archive listing", rec.Code, rec.Body.String())
	}
}

func TestVideoViewerPage(t *testing.T) {
	root := t.TempDir()
	content := []byte("not really a movie")
	if err := os.WriteFile(filepath.Join(root, "clip.mov"), content, 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := httptest.NewRequest(http.MethodGet, "/clip.mov", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %.200s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{`<video class="subject" controls`, `src="clip.mov?raw=1"`, "file size", "video/quicktime"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body = %q, want %q", body, want)
		}
	}

	plain := httptest.NewRequest(http.MethodGet, "/clip.mov", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if !bytes.Equal(rec.Body.Bytes(), content) {
		t.Fatalf("non-browser fetch = %q, want verbatim bytes", rec.Body.String())
	}
}

func TestHEICViewer(t *testing.T) {
	if _, err := exec.LookPath("sips"); err != nil {
		t.Skip("sips not available")
	}

	root := t.TempDir()
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 40, 30))); err != nil {
		t.Fatal(err)
	}
	pngPath := filepath.Join(root, "src.png")
	if err := os.WriteFile(pngPath, pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	heicPath := filepath.Join(root, "photo.heic")
	if out, err := exec.Command("sips", "-s", "format", "heic", pngPath, "--out", heicPath).CombinedOutput(); err != nil {
		t.Skipf("cannot create heic fixture: %v: %s", err, out)
	}
	if err := os.Remove(pngPath); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	nav := httptest.NewRequest(http.MethodGet, "/photo.heic", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %.200s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`src="photo.heic?jpeg=1"`,
		"40 × 30",
		">image/heic<",
		"converted to JPEG with sips",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body = %q, want %q", body, want)
		}
	}

	preview := httptest.NewRequest(http.MethodGet, "/photo.heic?jpeg=1", nil)
	preview.Header.Set("Sec-Fetch-Dest", "image")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, preview)
	if rec.Code != http.StatusOK || !bytes.HasPrefix(rec.Body.Bytes(), []byte{0xFF, 0xD8}) {
		t.Fatalf("preview status = %d, want JPEG bytes", rec.Code)
	}
}

func TestBackupFilesUseBaseViewer(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"note.md~":  "# Hello\n",
		"prog.go~":  "package main\n",
		"data.csv~": "city,population\nnew orleans,364136\n",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: fakePandoc(t)}

	nav := func(target string) string {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		req.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d; body: %.200s", target, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}

	if body := nav("/note.md~"); !strings.Contains(body, "<p>rendered markdown</p>") {
		t.Fatalf("note.md~ = %q, want markdown rendering", body)
	}
	if body := nav("/prog.go~"); !strings.Contains(body, `color:#cf222e">package<`) {
		t.Fatalf("prog.go~ = %q, want go-highlighted keyword", body)
	}
	if body := nav("/data.csv~"); !strings.Contains(body, "<td>new orleans</td><td>364136</td>") {
		t.Fatalf("data.csv~ = %q, want table rendering", body)
	}

	plain := httptest.NewRequest(http.MethodGet, "/prog.go~", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if got := rec.Body.String(); got != "package main\n" {
		t.Fatalf("non-browser fetch = %q, want verbatim backup file", got)
	}
}

func TestPlistViewer(t *testing.T) {
	if _, err := exec.LookPath("plutil"); err != nil {
		t.Skip("plutil not available")
	}

	root := t.TempDir()
	xmlPath := filepath.Join(root, "prefs.plist")
	xml := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>magicSetting</key><true/></dict></plist>`
	if err := os.WriteFile(xmlPath, []byte(xml), 0o644); err != nil {
		t.Fatal(err)
	}
	// Make a genuine binary plist out of it.
	binPath := filepath.Join(root, "binary.plist")
	if out, err := exec.Command("plutil", "-convert", "binary1", "-o", binPath, xmlPath).CombinedOutput(); err != nil {
		t.Skipf("cannot create binary plist: %v: %s", err, out)
	}
	raw, err := os.ReadFile(binPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(raw, []byte("bplist")) {
		t.Fatalf("fixture is not a binary plist")
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	for _, target := range []string{"/binary.plist", "/prefs.plist"} {
		nav := httptest.NewRequest(http.MethodGet, target, nil)
		nav.Header.Set("Sec-Fetch-Dest", "document")
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, nav)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d; body: %.200s", target, rec.Code, rec.Body.String())
		}
		body := rec.Body.String()
		if !strings.Contains(body, "magicSetting") || !strings.Contains(body, `id="L1"`) {
			t.Fatalf("%s body = %q, want highlighted XML with the plist key", target, body)
		}
	}

	plain := httptest.NewRequest(http.MethodGet, "/binary.plist", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if !bytes.Equal(rec.Body.Bytes(), raw) {
		t.Fatalf("non-browser fetch = %d bytes, want verbatim %d-byte binary plist", rec.Body.Len(), len(raw))
	}
}

func TestImageViewerPage(t *testing.T) {
	root := t.TempDir()
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, image.NewRGBA(image.Rect(0, 0, 3, 2))); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "pic.png"), pngBuf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	nav := httptest.NewRequest(http.MethodGet, "/pic.png", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body: %.200s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<img class="subject" src="pic.png?raw=1"`,
		"3 × 2",
		">image/png<",
		fmt.Sprintf("%d bytes", pngBuf.Len()),
		`href="pic.png?raw=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("body = %q, want %q", body, want)
		}
	}

	// Subresource and non-browser fetches still get the raw image.
	img := httptest.NewRequest(http.MethodGet, "/pic.png", nil)
	img.Header.Set("Sec-Fetch-Dest", "image")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, img)
	if !bytes.Equal(rec.Body.Bytes(), pngBuf.Bytes()) {
		t.Fatalf("image subresource fetch = %d bytes, want verbatim %d", rec.Body.Len(), pngBuf.Len())
	}
}

func TestDragAndDropUpload(t *testing.T) {
	server := fileServer{fsys: os.DirFS(t.TempDir()), pandoc: "unused"}

	src := "package main\n"
	post := httptest.NewRequest(http.MethodPost, "/_fb/drop?name="+url.QueryEscape("../sneaky/prog.go"), strings.NewReader(src))
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, post)
	if rec.Code != http.StatusOK {
		t.Fatalf("drop status = %d; body: %s", rec.Code, rec.Body.String())
	}
	href := rec.Body.String()
	if !strings.HasPrefix(href, "/_fb/drops/") || !strings.HasSuffix(href, "/prog.go") {
		t.Fatalf("drop href = %q, want sanitized path under /_fb/drops/", href)
	}

	nav := httptest.NewRequest(http.MethodGet, href, nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `id="L1"`) {
		t.Fatalf("dropped file nav status = %d, want highlighted source; body: %.200s", rec.Code, rec.Body.String())
	}

	plain := httptest.NewRequest(http.MethodGet, href, nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, plain)
	if got := rec.Body.String(); got != src {
		t.Fatalf("dropped file raw fetch = %q, want original bytes", got)
	}

	listing := httptest.NewRequest(http.MethodGet, "/", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, listing)
	if !strings.Contains(rec.Body.String(), "/_fb/drop?name=") {
		t.Fatalf("directory listing lacks the drag-and-drop script")
	}
	if !strings.Contains(rec.Body.String(), "/_fb/favicon.png") {
		t.Fatalf("directory listing lacks the favicon link")
	}

	big := httptest.NewRequest(http.MethodPost, "/_fb/drop?name=big.tar", bytes.NewReader(make([]byte, maxDropBytes+1)))
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, big)
	if rec.Code == http.StatusOK {
		t.Fatalf("oversized drop accepted, want rejection")
	}
}

// postCd sends a cd request for a dragged-in directory and returns the
// response recorder.
func postCd(t *testing.T, server fileServer, req cdRequest) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	post := httptest.NewRequest(http.MethodPost, "/_fb/cd", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, post)
	return rec
}

func TestDirectoryDropResolvesURI(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "my photos", "trip"), 0o755); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	uri := (&url.URL{Scheme: "file", Path: filepath.Join(root, "my photos", "trip")}).String()
	rec := postCd(t, server, cdRequest{Name: "trip", URIs: []string{uri}})
	if rec.Code != http.StatusOK {
		t.Fatalf("cd status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "/my%20photos/trip/" {
		t.Fatalf("cd href = %q, want /my%%20photos/trip/", got)
	}
}

func TestDirectoryDropRejectsURIOutsideRoot(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	uri := (&url.URL{Scheme: "file", Path: outside}).String()
	rec := postCd(t, server, cdRequest{Name: filepath.Base(outside), URIs: []string{uri}})
	if rec.Code == http.StatusOK {
		t.Fatalf("cd resolved %q outside the root, want rejection; body: %s", outside, rec.Body.String())
	}
}

func TestDirectoryDropInferredFromChildren(t *testing.T) {
	// No URI, as Chrome and Firefox provide: the folder must be found by
	// name under the root (a temp dir, unindexed by Spotlight, so this
	// exercises the walk fallback) and verified by its child names.
	root := t.TempDir()
	target := filepath.Join(root, "deep", "nested", "notes")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.md", "b.md"} {
		if err := os.WriteFile(filepath.Join(target, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A decoy with the same name but different contents must not match.
	decoy := filepath.Join(root, "other", "notes")
	if err := os.MkdirAll(decoy, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(decoy, "a.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	rec := postCd(t, server, cdRequest{Name: "notes", Children: []string{"a.md", "b.md"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("cd status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "/deep/nested/notes/" {
		t.Fatalf("cd href = %q, want /deep/nested/notes/", got)
	}
}

func TestDirectoryDropAmbiguityBrokenByModTime(t *testing.T) {
	root := t.TempDir()
	old := filepath.Join(root, "one", "notes")
	fresh := filepath.Join(root, "two", "notes")
	for _, dir := range []string{old, fresh} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	when := time.Now().Add(-time.Hour)
	if err := os.Chtimes(old, when, when); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	// Identical fingerprints and no usable mtime: the drop must fail
	// loudly rather than guess between the two.
	rec := postCd(t, server, cdRequest{Name: "notes", Children: []string{"a.md"}})
	if rec.Code == http.StatusOK {
		t.Fatalf("ambiguous cd resolved to %q, want failure", rec.Body.String())
	}

	// An mtime matching exactly one candidate settles it.
	rec = postCd(t, server, cdRequest{Name: "notes", Children: []string{"a.md"}, Modified: when.UnixMilli()})
	if rec.Code != http.StatusOK {
		t.Fatalf("cd status = %d; body: %s", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "/one/notes/" {
		t.Fatalf("cd href = %q, want /one/notes/", got)
	}
}

func TestMatchingDirsPrefersPriorLocation(t *testing.T) {
	root := t.TempDir()
	desktop := filepath.Join(root, "Desktop")
	preferred := filepath.Join(desktop, "notes")
	elsewhere := filepath.Join(root, "tmp", "notes")
	for _, dir := range []string{preferred, elsewhere} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "a.md"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	req := cdRequest{Name: "notes", Children: []string{"a.md"}}
	got := matchingDirs([]string{elsewhere, preferred}, req, []string{desktop})
	if len(got) != 1 || got[0] != preferred {
		t.Fatalf("matchingDirs = %v, want just %q via the prior", got, preferred)
	}

	// A complete browser listing must match entry counts exactly: a folder
	// with extra entries is not the one that was dragged.
	if err := os.WriteFile(filepath.Join(preferred, "extra.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	got = matchingDirs([]string{elsewhere, preferred}, req, []string{desktop})
	if len(got) != 1 || got[0] != elsewhere {
		t.Fatalf("matchingDirs = %v, want just %q after count mismatch", got, elsewhere)
	}
}

func TestWalkDirsSeedsProbedTogether(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "Users", "me")
	target := filepath.Join(home, "projects", "notes")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatal(err)
	}

	// The home seed overlaps the root seed; the visited set must keep the
	// match from being reported twice.
	got := walkDirs(context.Background(), []string{home, root}, "notes", 3*time.Second)
	if len(got) != 1 || got[0] != target {
		t.Fatalf("walkDirs = %v, want just %q", got, target)
	}

	// A seed whose own basename matches is itself a find: the dragged
	// folder may be the Desktop (or the root) itself.
	got = walkDirs(context.Background(), []string{target}, "notes", 3*time.Second)
	if len(got) != 1 || got[0] != target {
		t.Fatalf("walkDirs seed self-match = %v, want just %q", got, target)
	}
}

func TestServesFavicon(t *testing.T) {
	server := fileServer{fsys: os.DirFS(t.TempDir()), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/_fb/favicon.png", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "image/png") {
		t.Fatalf("Content-Type = %q, want image/png", got)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("empty favicon")
	}
}

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=tester", "GIT_AUTHOR_EMAIL=tester@example.com",
		"GIT_COMMITTER_NAME=tester", "GIT_COMMITTER_EMAIL=tester@example.com")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestGitDirectoryShowsStats(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "remote", "add", "origin", "ssh://example.com/repo.git")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "a.txt")
	runGit(t, root, "commit", "-m", "first commit subject")
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("two"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "commit", "-am", "second commit subject")
	runGit(t, root, "tag", "v1")

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	req := httptest.NewRequest(http.MethodGet, "/.git/", nil)
	req.Header.Set("Accept", "text/html")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"git repository",
		"branch main",
		"2 commits",
		"1 branch",
		"1 tag",
		"of objects",
		"origin: ssh://example.com/repo.git",
		"first commit subject",
		"second commit subject",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("git dir listing lacks %q", want)
		}
	}

	// The worktree itself is not a git directory; its listing stays plain.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "text/html")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if strings.Contains(rec.Body.String(), "git repository") {
		t.Error("plain directory listing unexpectedly has a git section")
	}
}

func TestHealthzEndpoint(t *testing.T) {
	server := fileServer{fsys: os.DirFS(t.TempDir()), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/_fb/healthz", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != "ok" {
		t.Fatalf("body = %q, want %q", got, "ok")
	}
}

func TestVersionEndpoint(t *testing.T) {
	server := fileServer{fsys: os.DirFS(t.TempDir()), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/_fb/version", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	// Test binaries carry no VCS stamp, so the revision reads "unknown"
	// here; the fields themselves must always be present.
	for _, want := range []string{"revision: ", "vcs.time: ", "modified: ", "go: go"} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("version output %q lacks %q", rec.Body.String(), want)
		}
	}
}

func TestDirectoryWithoutTrailingSlashRedirects(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/sub", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusMovedPermanently)
	}
	if got := rec.Header().Get("Location"); got != "/sub/" {
		t.Fatalf("Location = %q, want /sub/", got)
	}
}

func TestServesEmbeddedMathJax(t *testing.T) {
	server := fileServer{fsys: os.DirFS(t.TempDir()), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/_fb/mathjax/tex-mml-chtml.js", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	if rec.Body.Len() == 0 {
		t.Fatal("empty MathJax asset")
	}
	if got := rec.Header().Get("Cache-Control"); got != "max-age=86400" {
		t.Fatalf("Cache-Control = %q, want max-age=86400", got)
	}
}

func TestParseRootArg(t *testing.T) {
	root, err := parseRootArg([]string{"/"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if root != "/" {
		t.Fatalf("parseRootArg returned %q, want /", root)
	}

	// No argument serves the home directory.
	for _, args := range [][]string{nil, {}} {
		root, err := parseRootArg(args, "")
		if err != nil {
			t.Fatal(err)
		}
		if root == "" || root != userHome() {
			t.Fatalf("parseRootArg(%q) = %q, want home directory %q", args, root, userHome())
		}
	}

	for _, args := range [][]string{
		{"/", "/tmp"},
		{"--root", "/"},
		{"-h"},
		{"--help"},
	} {
		if _, err := parseRootArg(args, ""); err == nil {
			t.Fatalf("parseRootArg(%q) succeeded, want error", args)
		}
	}
}

func TestConfigFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, "fb"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fb", "config"), []byte(`
# comment
port = 8080
root = /somewhere
bogus = ignored
malformed line
`), 0o644); err != nil {
		t.Fatal(err)
	}

	cfg := readConfig()
	if cfg.port != 8080 || cfg.root != "/somewhere" {
		t.Fatalf("readConfig = %+v, want port 8080 root /somewhere", cfg)
	}

	// The config root applies only when no path argument is given.
	if root, err := parseRootArg(nil, cfg.root); err != nil || root != "/somewhere" {
		t.Fatalf("parseRootArg(nil, cfg) = %q, %v", root, err)
	}
	if root, err := parseRootArg([]string{"/tmp"}, cfg.root); err != nil || root != "/tmp" {
		t.Fatalf("parseRootArg(arg, cfg) = %q, %v; argument must win", root, err)
	}

	// FB_PORT beats the file; the file beats the built-in default.
	t.Setenv("FB_PORT", "9090")
	if got := defaultPort(cfg.port); got != 9090 {
		t.Fatalf("defaultPort with FB_PORT = %d, want 9090", got)
	}
	t.Setenv("FB_PORT", "")
	if got := defaultPort(cfg.port); got != 8080 {
		t.Fatalf("defaultPort from config = %d, want 8080", got)
	}
	if got := defaultPort(0); got != 3030 {
		t.Fatalf("defaultPort fallback = %d, want 3030", got)
	}
}

func TestListenFreeSkipsTakenPort(t *testing.T) {
	port, listeners, err := listenFree(0x7fb0) // an arbitrary quiet port
	if err != nil {
		t.Skipf("cannot bind test port: %v", err)
	}
	defer func() {
		for _, ln := range listeners {
			ln.Close()
		}
	}()

	next, more, err := listenFree(port)
	if err != nil {
		t.Fatal(err)
	}
	for _, ln := range more {
		ln.Close()
	}
	if next != port+1 {
		t.Fatalf("listenFree(%d) with %d taken = %d, want %d", port, port, next, port+1)
	}
}

func TestResolveRootSlash(t *testing.T) {
	root, err := resolveRoot("/")
	if err != nil {
		t.Fatal(err)
	}
	if root != string(os.PathSeparator) {
		t.Fatalf("resolveRoot(\"/\") = %q, want %q", root, string(os.PathSeparator))
	}
}

func fakePandoc(t *testing.T) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "pandoc")
	script := `#!/bin/sh
set -eu

header=""
footer=""
format=""
standalone=0
toc=0
pagetitle=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    -f) shift; format="$1" ;;
    --include-in-header) shift; header="$1" ;;
    --include-after-body) shift; footer="$1" ;;
    -s) standalone=1 ;;
    --toc) toc=1 ;;
    -V)
      shift
      case "$1" in
        pagetitle=*) pagetitle="${1#pagetitle=}" ;;
      esac
      ;;
  esac
  shift
done

case "$format" in
  markdown*)
    case "$format" in
      *+gfm_auto_identifiers*) ;;
      *)
        echo "missing gfm auto identifiers" >&2
        exit 4
        ;;
    esac
    case "$format" in
      *+autolink_bare_uris*) ;;
      *)
        echo "missing autolink_bare_uris" >&2
        exit 4
        ;;
    esac
    ;;
esac

if [ "$standalone" -eq 0 ]; then
  printf '<p>rendered readme</p>'
  exit 0
fi

if [ -z "$header" ]; then
  echo "missing --include-in-header" >&2
  exit 2
fi

if [ -z "$pagetitle" ]; then
  echo "missing -V pagetitle" >&2
  exit 5
fi

case "$format" in
  markdown*)
    if [ -n "$footer" ]; then
      echo "unexpected --include-after-body for markdown" >&2
      exit 6
    fi
    ;;
esac

if ! grep -q "color-scheme: light" "$header"; then
  echo "missing readability CSS" >&2
  exit 3
fi

printf '<!doctype html><html><head>'
cat "$header"
printf '</head><body>'
if [ "$toc" -eq 1 ]; then
  printf '<nav id="TOC"></nav>'
fi
printf '<p>rendered markdown</p><div id="fmt-%s"></div>' "$format"
if [ -n "$footer" ]; then
  cat "$footer"
fi
printf '</body></html>'
`
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestErrorTokensNotRedBoxed(t *testing.T) {
	// plan9-style assembly confuses every assembler lexer; the error tokens
	// must render as plain text, not the github style's red boxes.
	out, err := highlightSource("x.s", "DATA ·AVX2_iv0<>+0x00(SB)/8, $0x6a09e667f3bcc908\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), "#82071e") {
		t.Fatalf("output = %q, want no error-token background", out)
	}
}

func TestTIFFPreviewConverted(t *testing.T) {
	if _, err := exec.LookPath("sips"); err != nil {
		t.Skip("sips not available")
	}

	root := t.TempDir()
	var buf bytes.Buffer
	if err := tiff.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 20, 10)), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "scan.tiff"), buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	nav := httptest.NewRequest(http.MethodGet, "/scan.tiff", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	body := rec.Body.String()
	for _, want := range []string{`src="scan.tiff?jpeg=1"`, "20 × 10", ">image/tiff<", "converted to JPEG with sips"} {
		if !strings.Contains(body, want) {
			t.Fatalf("body = %q, want %q", body, want)
		}
	}

	preview := httptest.NewRequest(http.MethodGet, "/scan.tiff?jpeg=1", nil)
	preview.Header.Set("Sec-Fetch-Dest", "image")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, preview)
	if rec.Code != http.StatusOK || !bytes.HasPrefix(rec.Body.Bytes(), []byte{0xFF, 0xD8}) {
		t.Fatalf("preview status = %d, want JPEG bytes", rec.Code)
	}
}

func TestManifestHighlighted(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "MANIFEST.MF"),
		[]byte("Manifest-Version: 1.0\nMain-Class: org.example.App\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/MANIFEST.MF", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q, want highlighted text/html", got)
	}
	if !strings.Contains(rec.Body.String(), "Manifest-Version") {
		t.Fatalf("body lacks manifest content")
	}
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
}

// listingRow fetches a directory listing and returns the <tr> line for one
// entry name, failing if it is absent.
func listingRow(t *testing.T, server fileServer, dir, name string) string {
	t.Helper()
	body := fetchListing(t, server, dir)
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, `data-name="`+name+`"`) {
			return line
		}
	}
	t.Fatalf("listing %s has no row for %q:\n%s", dir, name, body)
	return ""
}

func fetchListing(t *testing.T, server fileServer, dir string) string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, dir, nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200", dir, rec.Code)
	}
	return rec.Body.String()
}

func TestGitWorktreeAnnotations(t *testing.T) {
	requireGit(t)
	root := t.TempDir()
	writeAll := func(files map[string]string) {
		t.Helper()
		for name, content := range files {
			p := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	writeAll(map[string]string{
		".gitignore":    "ignored.txt\nbuild/\n",
		"tracked.txt":   "one\n",
		"sub/insub.txt": "one\n",
	})
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	writeAll(map[string]string{
		"tracked.txt":   "changed\n", // modified, not staged
		"staged.txt":    "new\n",     // staged below
		"loose.txt":     "loose\n",   // untracked
		"ignored.txt":   "art\n",     // gitignored file
		"build/out.bin": "obj\n",     // gitignored directory
		"sub/insub.txt": "changed\n", // modified inside tracked subdir
		"untr/a.txt":    "a\n",       // wholly untracked directory
	})
	runGit(t, root, "add", "staged.txt")

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	body := fetchListing(t, server, "/")
	for _, want := range []string{
		"branch main", "no upstream",
		`<span class="bad">2 modified</span>`,
		`<span class="bad">1 staged</span>`,
		`<span class="bad">2 untracked</span>`, // loose.txt and untr/
	} {
		if !strings.Contains(body, want) {
			t.Errorf("root listing lacks %q", want)
		}
	}

	for name, want := range map[string][]string{
		"tracked.txt": {`class="gitb modified"`, `>M</span>`, `title="modified — not staged"`},
		"staged.txt":  {`class="gitb staged"`, `>A</span>`, `title="new file — staged for commit"`},
		"loose.txt":   {`class="gitb untracked"`, `>?</span>`},
		"ignored.txt": {`class="gitb ignored"`, `>i</span>`, `title="gitignored"`},
		"build/":      {`class="gitb ignored"`, `>i</span>`, `title="gitignored"`},
		"untr/":       {`class="gitb untracked"`, `>?</span>`},
		"sub/":        {`class="gitb modified"`, `>●</span>`, `title="1 modified within"`},
	} {
		row := listingRow(t, server, "/", name)
		for _, w := range want {
			if !strings.Contains(row, w) {
				t.Errorf("row for %s = %s, want %q", name, row, w)
			}
		}
	}
	// A clean tracked file carries no annotation at all.
	runGit(t, root, "checkout", "--", "tracked.txt")
	if row := listingRow(t, server, "/", "tracked.txt"); strings.Contains(row, "gitb") {
		t.Errorf("clean file should be unannotated: %s", row)
	}

	// Inside a wholly untracked directory every entry is untracked.
	if row := listingRow(t, server, "/untr/", "a.txt"); !strings.Contains(row, `class="gitb untracked"`) {
		t.Errorf("file in untracked dir should be marked untracked: %s", row)
	}
	// Inside a gitignored directory every entry is badged ignored.
	if row := listingRow(t, server, "/build/", "out.bin"); !strings.Contains(row, `class="gitb ignored"`) {
		t.Errorf("file in ignored dir should be marked ignored: %s", row)
	}
	// Inside .git itself, no worktree annotations (the repository section
	// already covers it).
	if body := fetchListing(t, server, "/.git/"); strings.Contains(body, `<p class="gitline">`) || strings.Contains(body, `<span class="gitb`) {
		t.Errorf(".git listing should have no worktree annotations")
	}
}

func TestGitRootLineSyncWithOrigin(t *testing.T) {
	requireGit(t)
	origin := t.TempDir()
	runGit(t, origin, "init", "--bare")
	root := t.TempDir()
	runGit(t, root, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, root, "add", "f.txt")
	runGit(t, root, "commit", "-m", "one")
	runGit(t, root, "remote", "add", "origin", origin)
	runGit(t, root, "push", "-q", "-u", "origin", "main")

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	body := fetchListing(t, server, "/")
	for _, want := range []string{"in sync with origin/main", "clean"} {
		if !strings.Contains(body, want) {
			t.Errorf("clean synced root lacks %q; body: %s", want, body)
		}
	}

	runGit(t, root, "commit", "--allow-empty", "-m", "two")
	if body := fetchListing(t, server, "/"); !strings.Contains(body, `<span class="bad">ahead 1 of origin/main</span>`) {
		t.Errorf("root line lacks ahead marker; body: %s", body)
	}
}

func TestNonRepoListingHasNoGitLine(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}
	if body := fetchListing(t, server, "/"); strings.Contains(body, `<p class="gitline">`) || strings.Contains(body, `<span class="gitb`) {
		t.Errorf("non-repo listing should have no git annotations")
	}
}

func TestGitDeletedFilesGetGhostRowsAndSubdirHeaders(t *testing.T) {
	requireGit(t)
	root := t.TempDir()
	for name, content := range map[string]string{
		"sub/keep.txt":  "keep\n",
		"sub/gone.txt":  "bye\n",
		"gonedir/a.txt": "a\n",
		"gonedir/b.txt": "b\n",
		"staged.txt":    "s\n",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, root, "init", "-b", "main")
	runGit(t, root, "add", ".")
	runGit(t, root, "commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(root, "sub/keep.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "sub/gone.txt")); err != nil { // unstaged deletion
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(root, "gonedir")); err != nil { // whole tracked dir gone
		t.Fatal(err)
	}
	runGit(t, root, "rm", "-q", "staged.txt") // staged deletion

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	// The subdirectory gets its own scoped header and a ghost row for the
	// deleted file.
	body := fetchListing(t, server, "/sub/")
	for _, want := range []string{
		`<p class="gitline">git: <span class="bad">1 modified</span><span class="sep"> &middot; </span><span class="bad">1 deleted</span></p>`,
		`<span class="gitghost" title="gone.txt — deleted — not staged">gone.txt</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("sub listing lacks %q; body: %s", want, body)
		}
	}

	// The root counts everything below, ghosts the staged deletion, and
	// ghosts the vanished directory with its counts on hover.
	body = fetchListing(t, server, "/")
	for _, want := range []string{
		"1 modified", "3 deleted", "branch main",
		`<span class="gitghost" title="staged.txt — deleted — staged for commit">staged.txt</span>`,
		`<span class="gitghost" title="gonedir/ — 2 deleted within">gonedir/</span>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("root listing lacks %q; body: %s", want, body)
		}
	}
	if strings.Contains(body, `data-name="gone.txt"`) {
		t.Errorf("sub/gone.txt should not appear at the root, only in sub/")
	}

	// A clean subtree stays headerless: revert everything and check.
	runGit(t, root, "checkout", "--", ".")
	runGit(t, root, "reset", "-q", "--hard", "HEAD")
	if body := fetchListing(t, server, "/sub/"); strings.Contains(body, `<p class="gitline">`) {
		t.Errorf("clean subdir should have no git line")
	}
	if body := fetchListing(t, server, "/"); !strings.Contains(body, "clean") {
		t.Errorf("clean root should say clean")
	}
}

func TestSanitizeRenderedFragment(t *testing.T) {
	in := `<h1 id="title">Hi</h1>` +
		`<p onclick="alert(1)" class="x">text</p>` +
		`<script>alert(1)</script>` +
		`<style>body{display:none}</style>` +
		`<a href="javascript:alert(1)">bad</a>` +
		`<a href="#fn1">anchor</a>` +
		`<a href="sibling.md">sibling</a>` +
		`<a href="https://example.com/">ext</a>` +
		`<img src="data:image/png;base64,AAAA" alt="dot">` +
		`<img src="pic.png" onerror="alert(1)">` +
		`<input type="checkbox" disabled checked>` +
		`<li id="fn1"><a href="#fnref1" class="footnote-back">back</a></li>`
	out := string(sanitizeRendered([]byte(in), false))

	for _, want := range []string{
		`<h1 id="title">Hi</h1>`,
		`<p class="x">text</p>`,
		`</p>bad`, // javascript: link loses its <a> wrapper, keeps its text
		`href="#fn1"`, `href="sibling.md"`, `href="https://example.com/"`,
		`src="data:image/png;base64,AAAA"`, `src="pic.png"`,
		`type="checkbox"`, `disabled`, `checked`,
		`id="fn1"`, `class="footnote-back"`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("sanitized fragment lacks %q; out: %s", want, out)
		}
	}
	for _, banned := range []string{"<script", "<style", "onclick", "onerror", "javascript:"} {
		if strings.Contains(out, banned) {
			t.Errorf("sanitized fragment still contains %q; out: %s", banned, out)
		}
	}
}

func TestSanitizeRenderedImageDimensions(t *testing.T) {
	for _, tc := range []struct {
		name   string
		attrs  string
		retain string
	}{
		{"width", `width="300"`, ` width="300"`},
		{"height", `height="200"`, ` height="200"`},
		{"both", `width="300" height="200"`, ` width="300" height="200"`},
		{"zero", `width="0" height="0"`, ` width="0" height="0"`},
		{"leading zeros", `width="00300"`, ` width="00300"`},
		{"mixed", `width="300" height="200px"`, ` width="300"`},
		{"negative", `width="-300" height="-200"`, ""},
		{"units", `width="300px" height="2in"`, ""},
		{"percentage", `width="50%"`, ""},
		{"fraction", `height="200.5"`, ""},
		{"exponent", `width="3e2"`, ""},
		{"plus sign", `width="+300"`, ""},
		{"empty", `width=""`, ""},
		{"non-ASCII digits", `width="٣٠٠"`, ""},
		{"CSS", `width="300;display:none" height="auto"`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := `<a href="full.png"><img src="full.png" alt="preview" ` + tc.attrs +
				` style="width:900px" onerror="alert(1)"></a>`
			want := `<a href="full.png"><img src="full.png" alt="preview"` + tc.retain + `></a>`
			for _, standalone := range []bool{false, true} {
				in, expected := input, want
				if standalone {
					in = `<html><body>` + in + `</body></html>`
					expected = `<html><body>` + expected + `</body></html>`
				}
				if got := string(sanitizeRendered([]byte(in), standalone)); got != expected {
					t.Errorf("standalone=%v: got %q, want %q", standalone, got, expected)
				}
			}
		})
	}
	if got := string(sanitizeRendered([]byte(`<div width="300" height="200">text</div>`), false)); got != `<div>text</div>` {
		t.Errorf("image dimensions allowed on another element: %q", got)
	}
}

func TestSanitizeRenderedStandaloneKeepsHead(t *testing.T) {
	in := `<!doctype html><html><head><script>MathJax = {};</script>` +
		`<style>body{color:#000}</style></head><body>` +
		`<p>ok</p><script>alert(1)</script></body></html>`
	out := string(sanitizeRendered([]byte(in), true))

	// The head is server-generated: its script and style must survive.
	for _, want := range []string{`<script>MathJax = {};</script>`, `<style>body{color:#000}</style>`, `<p>ok</p>`} {
		if !strings.Contains(out, want) {
			t.Errorf("sanitized standalone lacks %q; out: %s", want, out)
		}
	}
	if strings.Contains(out, "alert(1)") {
		t.Errorf("sanitized standalone still runs body script; out: %s", out)
	}
}

func TestReadOnlySQL(t *testing.T) {
	for query, want := range map[string]bool{
		"select 1":                             true,
		"  SELECT name FROM t  ":               true,
		"select 1;":                            true, // lone trailing semicolon
		"select 1; -- done":                    true,
		"with x as (select 1) select * from x": true,
		"EXPLAIN select 1":                     true,
		"-- a comment\nselect 1":               true,
		"/* c */ select 1":                     true,
		"select ';'":                           true, // semicolon inside a string
		`select ";" from t`:                    true,
		"select 1; drop table t":               false,
		"delete from users":                    false,
		"vacuum into '/tmp/x.db'":              false,
		"attach database '/tmp/x.db' as a":     false,
		"select 1; attach database '/tmp/x' as a; create table a.t(b)": false,
		"pragma query_only=off": false,
		"":                      false,
		"-- only a comment":     false,
	} {
		if got := readOnlySQL(query); got != want {
			t.Errorf("readOnlySQL(%q) = %v, want %v", query, got, want)
		}
	}
}

func TestHostGuard(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost":          true,
		"localhost:3030":     true,
		"LOCALHOST:3031":     true,
		"127.0.0.1":          true,
		"127.0.0.1:3030":     true,
		"[::1]:3030":         true,
		"::1":                true,
		"evil.com":           false,
		"evil.com:3030":      false,
		"127.0.0.1.evil.com": false,
		"":                   false,
	} {
		if got := isLoopbackHost(host); got != want {
			t.Errorf("isLoopbackHost(%q) = %v, want %v", host, got, want)
		}
	}

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") })
	guarded := hostGuard(inner)

	rec := httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://evil.com:3030/secret", nil))
	if rec.Code != http.StatusForbidden {
		t.Errorf("rebinding host status = %d, want 403", rec.Code)
	}

	rec = httptest.NewRecorder()
	guarded.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "http://localhost:3030/", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Errorf("loopback host status = %d body = %q, want 200 ok", rec.Code, rec.Body.String())
	}
}

func TestSameOriginGate(t *testing.T) {
	server := fileServer{fsys: os.DirFS(t.TempDir()), pandoc: "unused"}

	// A cross-site POST to the drop endpoint is rejected...
	post := httptest.NewRequest(http.MethodPost, "/_fb/drop?name=x.txt", strings.NewReader("x"))
	post.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, post)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-site drop status = %d, want 403", rec.Code)
	}

	// ...as is one with a foreign Origin and no fetch metadata...
	post = httptest.NewRequest(http.MethodPost, "/_fb/drop?name=x.txt", strings.NewReader("x"))
	post.Header.Set("Origin", "https://evil.com")
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, post)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("foreign-origin drop status = %d, want 403", rec.Code)
	}

	// ...while fb's own pages and non-browser clients pass.
	for _, hdr := range []http.Header{
		{"Sec-Fetch-Site": {"same-origin"}},
		{"Sec-Fetch-Site": {"same-origin"}, "Origin": {"http://localhost:3030"}},
		{}, // curl sends neither
	} {
		post = httptest.NewRequest(http.MethodPost, "/_fb/drop?name=x.txt", strings.NewReader("x"))
		post.Header = hdr
		rec = httptest.NewRecorder()
		server.ServeHTTP(rec, post)
		if rec.Code != http.StatusOK {
			t.Errorf("drop with headers %v status = %d, want 200", hdr, rec.Code)
		}
	}
}

func TestServeRawSandboxesActiveTypes(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"page.html": "<html><body>hi</body></html>",
		"logo.svg":  `<svg xmlns="http://www.w3.org/2000/svg"></svg>`,
		"payload":   "<script>alert(1)</script>", // extensionless markup
		"plain.txt": "just text",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}
	get := func(target string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, target, nil)
		rec := httptest.NewRecorder()
		server.ServeHTTP(rec, req)
		return rec
	}

	for _, name := range []string{"page.html", "logo.svg"} {
		rec := get("/" + name)
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
			t.Errorf("%s CSP = %q, want sandbox", name, csp)
		}
		if !bytes.Equal(rec.Body.Bytes(), []byte("<html><body>hi</body></html>")) && name == "page.html" {
			t.Errorf("%s body changed: %q", name, rec.Body.String())
		}
	}

	rec := get("/payload")
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("extensionless markup Content-Type = %q, want text/plain", ct)
	}

	rec = get("/plain.txt")
	if csp := rec.Header().Get("Content-Security-Policy"); strings.Contains(csp, "sandbox") {
		t.Errorf("plain.txt CSP = %q, want no sandbox", csp)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Errorf("plain.txt Content-Type = %q, want text/plain", ct)
	}
}

func TestRawBackupsDoNotBecomeActiveHTML(t *testing.T) {
	root := t.TempDir()
	source := []byte("<!doctype html><script>window.fbUnsafeScriptExecuted = true</script>")
	var archive bytes.Buffer
	zw := zip.NewWriter(&archive)
	for _, name := range []string{"payload.txt~", "payload.md~"} {
		if err := os.WriteFile(filepath.Join(root, name), source, 0600); err != nil {
			t.Fatal(err)
		}
		member, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := member.Write(source); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "backups.zip"), archive.Bytes(), 0600); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "must-not-run"}
	for _, prefix := range []string{"/", "/backups.zip/"} {
		for _, name := range []string{"payload.txt~", "payload.md~"} {
			t.Run(prefix+name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, prefix+name+"?raw=1", nil)
				req.Header.Set("Sec-Fetch-Dest", "document")
				rec := httptest.NewRecorder()
				server.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), source) {
					t.Fatalf("raw backup response: status=%d body=%q", rec.Code, rec.Body.String())
				}
				ctype := rec.Header().Get("Content-Type")
				if ctype == "" || activeContentType(ctype) {
					t.Errorf("raw backup has unsafe Content-Type %q", ctype)
				}
				if strings.HasSuffix(name, ".txt~") && !strings.HasPrefix(ctype, "text/plain") {
					t.Errorf("plain text backup Content-Type=%q, want text/plain", ctype)
				}
				_, disposition, err := mime.ParseMediaType(rec.Header().Get("Content-Disposition"))
				if err != nil || disposition["filename"] != name {
					t.Errorf("download filename changed: header=%q", rec.Header().Get("Content-Disposition"))
				}
			})
		}
	}
}

func TestGlobalHardeningHeaders(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/plain.txt", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)

	for header, want := range map[string]string{
		"X-Content-Type-Options":       "nosniff",
		"Cross-Origin-Resource-Policy": "same-origin",
		"Content-Security-Policy":      "base-uri 'none'; object-src 'none'; form-action 'self'; frame-ancestors 'none'",
		"Referrer-Policy":              "no-referrer",
	} {
		if got := rec.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

func TestSymlinkEscapeIsConfined(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation needs privileges on windows")
	}
	root := t.TempDir()
	outside := t.TempDir()
	secret := []byte("top secret\n")
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), secret, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}

	osRoot, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: osRoot.FS(), pandoc: "unused"}

	req := httptest.NewRequest(http.MethodGet, "/link/secret.txt", nil)
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "top secret") {
		t.Fatalf("symlink escape served outside file; body: %s", rec.Body.String())
	}
}

func TestEvictDrops(t *testing.T) {
	dir := t.TempDir()
	write := func(seq, content string) {
		d := filepath.Join(dir, seq)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "f.txt"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("000001-a", strings.Repeat("x", 100))
	write("000002-b", strings.Repeat("x", 100))
	write("000003-c", strings.Repeat("x", 50))

	evictDrops(dir, 200) // 250 total: the oldest goes
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 2 || names[0] != "000002-b" || names[1] != "000003-c" {
		t.Fatalf("after eviction: %v, want [000002-b 000003-c]", names)
	}

	evictDrops(dir, 10) // everything goes
	evictDrops(dir, 10) // idempotent on an empty dir
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("after full eviction: %v, want empty", entries)
	}
}

func TestHeavyWorkSlots(t *testing.T) {
	var releases []func()
	for i := 0; i < heavyWorkSlots; i++ {
		release, ok := tryAcquireHeavy()
		if !ok {
			t.Fatalf("slot %d not acquirable", i)
		}
		releases = append(releases, release)
	}
	if _, ok := tryAcquireHeavy(); ok {
		t.Fatal("slot acquirable while all are held")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := acquireHeavy(ctx); ok {
		t.Fatal("acquireHeavy succeeded with a canceled context")
	}

	releases[0]()
	extra, ok := tryAcquireHeavy()
	if !ok {
		t.Fatal("released slot not re-acquirable")
	}
	for _, r := range append(releases[1:], extra) {
		r()
	}
}

func TestCachedMemoryDB(t *testing.T) {
	builds := 0
	build := func(ctx context.Context) (*sql.DB, error) {
		builds++
		db, _, err := loadMemoryDB(ctx, []memTable{{name: "t", header: []string{"a"}, rows: [][]string{{"1"}}}})
		return db, err
	}

	db1, rel1, err := cachedMemoryDB(context.Background(), "k1", build)
	if err != nil {
		t.Fatal(err)
	}
	db2, rel2, err := cachedMemoryDB(context.Background(), "k1", build)
	if err != nil {
		t.Fatal(err)
	}
	if builds != 1 || db1 != db2 {
		t.Fatalf("builds = %d, db1 == db2: %v; want one build, shared handle", builds, db1 == db2)
	}

	// The staged database answers queries and stays read-only.
	var n int
	if err := db1.QueryRow("select count(*) from t").Scan(&n); err != nil || n != 1 {
		t.Fatalf("query on staged db: n = %d, err = %v", n, err)
	}
	if err := db1.QueryRow("create table x (a)").Scan(&n); err == nil {
		t.Fatal("write succeeded on a staged db")
	}
	rel1()
	rel2()

	// A new key evicts; the evicted handle closes once unreferenced.
	_, rel3, err := cachedMemoryDB(context.Background(), "k2", build)
	if err != nil {
		t.Fatal(err)
	}
	defer rel3()
	if builds != 2 {
		t.Fatalf("builds = %d, want 2", builds)
	}
	if err := db1.QueryRow("select 1").Scan(&n); err == nil {
		t.Fatal("evicted db still usable after its last release")
	}
}

func TestParquetCellBytesCap(t *testing.T) {
	old := maxParquetCellBytes
	defer func() { maxParquetCellBytes = old }()
	maxParquetCellBytes = 100

	type textRow struct {
		Text string `parquet:"text"`
	}
	var buf bytes.Buffer
	pw := parquet.NewGenericWriter[textRow](&buf)
	if _, err := pw.Write([]textRow{{strings.Repeat("x", 60)}, {strings.Repeat("y", 60)}}); err != nil {
		t.Fatal(err)
	}
	if err := pw.Close(); err != nil {
		t.Fatal(err)
	}

	_, _, _, err := parquetRows(buf.Bytes())
	if err == nil || !strings.Contains(err.Error(), "decodes to over") {
		t.Fatalf("parquetRows err = %v, want the cell-byte cap", err)
	}
}

func TestXLSXQueryCellCap(t *testing.T) {
	old := maxXLSXQueryCells
	defer func() { maxXLSXQueryCells = old }()
	maxXLSXQueryCells = 2

	root := t.TempDir()
	wb := excelize.NewFile()
	for i, row := range [][]any{{"city"}, {"new orleans"}, {"portland"}} {
		if err := wb.SetSheetRow("Sheet1", fmt.Sprintf("A%d", i+1), &row); err != nil {
			t.Fatal(err)
		}
	}
	if err := wb.SaveAs(filepath.Join(root, "data.xlsx")); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}
	req := httptest.NewRequest(http.MethodGet, "/data.xlsx/?q="+url.QueryEscape("select * from Sheet1"), nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if body := rec.Body.String(); !strings.Contains(body, "too large to query") {
		t.Fatalf("over-cap workbook query = %q, want the cell cap error", body)
	}
}

func TestXLSXQueryHintSkipsDatalessSheets(t *testing.T) {
	root := t.TempDir()
	wb := excelize.NewFile()
	if err := wb.SetSheetName("Sheet1", "empty"); err != nil {
		t.Fatal(err)
	}
	if _, err := wb.NewSheet("Q1 Sales"); err != nil {
		t.Fatal(err)
	}
	row := []any{"city", "sales"}
	if err := wb.SetSheetRow("Q1 Sales", "A1", &row); err != nil {
		t.Fatal(err)
	}
	row = []any{"new orleans", 11}
	if err := wb.SetSheetRow("Q1 Sales", "A2", &row); err != nil {
		t.Fatal(err)
	}
	if err := wb.SaveAs(filepath.Join(root, "book.xlsx")); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused"}
	req := httptest.NewRequest(http.MethodGet, "/book.xlsx/", nil)
	req.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if body := rec.Body.String(); !strings.Contains(body, "select * from Q1_Sales limit 10") {
		t.Fatalf("placeholder = %q, want the first data-bearing sheet's table", body)
	}
}

func TestCdDoesNotLeakPaths(t *testing.T) {
	root := t.TempDir()
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	// A file:// URI pointing outside the serve root answers exactly like a
	// failed search: no probed path, no root.
	body := `{"name":"","uris":["file:///etc"]}`
	req := httptest.NewRequest(http.MethodPost, "/_fb/cd", strings.NewReader(body))
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", rec.Code)
	}
	if got := rec.Body.String(); strings.Contains(got, "/etc") || strings.Contains(got, root) {
		t.Fatalf("cd response leaks paths: %q", got)
	}
	if got := rec.Body.String(); !strings.Contains(got, "cannot find") {
		t.Fatalf("cd response = %q, want the uniform not-found", got)
	}

	// A fruitless search doesn't name the root either.
	body = `{"name":"no-such-folder-anywhere"}`
	req = httptest.NewRequest(http.MethodPost, "/_fb/cd", strings.NewReader(body))
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, req)
	if got := rec.Body.String(); strings.Contains(got, root) {
		t.Fatalf("cd search failure leaks the root: %q", got)
	}
}

func TestExifRowsToleratesGarbage(t *testing.T) {
	for _, data := range [][]byte{
		{},
		[]byte("not an image at all"),
		bytes.Repeat([]byte{0xff, 0xd8, 0xff, 0xe1}, 64), // jpeg-ish garbage
	} {
		// The assertion is simply not panicking.
		rows, _, _, _ := exifRows(data)
		_ = rows
	}
}

func TestGoModRendered(t *testing.T) {
	root := t.TempDir()
	src := `module example.com/app

go 1.27.1

toolchain go1.27.1

require (
	github.com/alecthomas/chroma/v2 v2.27.0
	golang.org/x/text v0.42.0 // indirect
)

replace example.com/lib => ../lib

replace example.com/abs => ` + filepath.Join(root, "other") + `

replace example.com/outside => /nowhere/else

replace golang.org/x/text => golang.org/x/text v0.41.0

exclude github.com/bad/mod v1.0.0

retract v0.1.0 // published by mistake

tool golang.org/x/tools/cmd/stringer
`
	if err := os.MkdirAll(filepath.Join(root, "app"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "app", "go.mod"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	nav := httptest.NewRequest(http.MethodGet, "/app/go.mod", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<h1>example.com/app</h1>",
		`<td class="k">go</td><td>1.27.1</td>`,
		`<td class="k">toolchain</td><td>go1.27.1</td>`,
		`Direct dependencies<span class="count">1</span>`,
		`Indirect dependencies<span class="count">1</span>`,
		`<a href="https://pkg.go.dev/github.com/alecthomas/chroma/v2@v2.27.0">github.com/alecthomas/chroma/v2</a>`,
		`<a href="https://pkg.go.dev/golang.org/x/text@v0.42.0">golang.org/x/text</a>`,
		`Replacements<span class="count">4</span>`,
		`<a href="../lib/">../lib</a>`,             // relative directory: relative link
		`<a href="/other/">` + root + `/other</a>`, // absolute, under the root: rooted link
		`<td>/nowhere/else</td>`,                   // absolute, outside the root: no link
		`<a href="https://pkg.go.dev/golang.org/x/text@v0.41.0">golang.org/x/text</a>`,
		`Exclusions<span class="count">1</span>`,
		`<a href="https://pkg.go.dev/github.com/bad/mod@v1.0.0">github.com/bad/mod</a>`,
		`<td class="ver">v0.1.0</td><td class="dim">published by mistake</td>`,
		`<a href="https://pkg.go.dev/golang.org/x/tools/cmd/stringer">golang.org/x/tools/cmd/stringer</a>`,
		"<h2>Source</h2>",
		`id="L1"`,
		`href="go.mod?raw=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Index(body, "Direct dependencies") > strings.Index(body, "Indirect dependencies") {
		t.Errorf("direct dependencies should precede indirect ones")
	}
	if t.Failed() {
		t.Logf("body:\n%s", body)
	}

	raw := httptest.NewRequest(http.MethodGet, "/app/go.mod", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, raw)
	if got := rec.Body.String(); got != src {
		t.Fatalf("non-browser body = %q, want verbatim go.mod", got)
	}
}

func TestGoWorkRendered(t *testing.T) {
	root := t.TempDir()
	src := "go 1.27\n\nuse (\n\t.\n\t./tools\n)\n"
	if err := os.WriteFile(filepath.Join(root, "go.work"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	nav := httptest.NewRequest(http.MethodGet, "/go.work", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<h1>go.work</h1>",
		`<td class="k">go</td><td>1.27</td>`,
		`Modules<span class="count">2</span>`,
		`<a href="./">.</a>`,
		`<a href="tools/">./tools</a>`,
		"<h2>Source</h2>",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if t.Failed() {
		t.Logf("body:\n%s", body)
	}
}

func TestGoSumRendered(t *testing.T) {
	root := t.TempDir()
	src := "github.com/x/y v1.2.3 h1:abc=\ngithub.com/x/y v1.2.3/go.mod h1:def=\n"
	if err := os.WriteFile(filepath.Join(root, "go.sum"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	nav := httptest.NewRequest(http.MethodGet, "/go.sum", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<h1>go.sum</h1>",
		`Checksums<span class="count">2</span>`,
		`<a href="https://pkg.go.dev/github.com/x/y@v1.2.3">github.com/x/y</a></td><td class="ver">v1.2.3</td><td class="hash">h1:abc=</td>`,
		`<a href="https://pkg.go.dev/github.com/x/y@v1.2.3">github.com/x/y</a></td><td class="ver">v1.2.3/go.mod</td><td class="hash">h1:def=</td>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Contains(body, "<h2>Source</h2>") {
		t.Errorf("go.sum should not repeat itself as source")
	}
	if t.Failed() {
		t.Logf("body:\n%s", body)
	}

	raw := httptest.NewRequest(http.MethodGet, "/go.sum", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, raw)
	if got := rec.Body.String(); got != src {
		t.Fatalf("non-browser body = %q, want verbatim go.sum", got)
	}
}

func TestMalformedGoModShownAsSource(t *testing.T) {
	root := t.TempDir()
	src := "module example.com/broken\n\nrequire github.com/x/y\n"
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	nav := httptest.NewRequest(http.MethodGet, "/go.mod", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="L3"`) || !strings.Contains(body, "example.com/broken") {
		t.Fatalf("body = %q, want the file as numbered source", body)
	}
	if strings.Contains(body, "<h1>") {
		t.Fatalf("body = %q, want no structured heading for an unparseable file", body)
	}
}

// icalCRLF joins content lines with the CRLF line endings the format
// prescribes.
func icalCRLF(lines ...string) string {
	return strings.Join(lines, "\r\n") + "\r\n"
}

func TestICalendarInviteRendered(t *testing.T) {
	root := t.TempDir()
	// A Google-style invitation, using an Outlook-style Windows TZID so the
	// times show as written whatever zone the test machine is in.
	src := icalCRLF(
		"BEGIN:VCALENDAR",
		"PRODID:-//Google Inc//Google Calendar 70.9054//EN",
		"VERSION:2.0",
		"METHOD:REQUEST",
		"BEGIN:VTIMEZONE",
		"TZID:Eastern Standard Time",
		"BEGIN:STANDARD",
		"DTSTART:16011104T020000",
		"TZOFFSETFROM:-0400",
		"TZOFFSETTO:-0500",
		"END:STANDARD",
		"END:VTIMEZONE",
		"BEGIN:VEVENT",
		"UID:abc123@example.com",
		"DTSTAMP:20260919T213000Z",
		"DTSTART;TZID=Eastern Standard Time:20260922T140000",
		"DTEND;TZID=Eastern Standard Time:20260922T150000",
		"RRULE:FREQ=WEEKLY;BYDAY=MO,WE;COUNT=10",
		"EXDATE;TZID=Eastern Standard Time:20260930T140000",
		"SUMMARY:Weekly sync\\, part 2",
		"LOCATION:Room 4 · https://meet.example.com/abc-defg",
		"DESCRIPTION:Agenda:\\n1. Review <plans>\\n2. Notes at https://docs.example.com",
		" /notes.",
		"ORGANIZER;CN=\"Alice Smith\":mailto:alice@example.com",
		"ATTENDEE;CN=Bob Jones;ROLE=REQ-PARTICIPANT;PARTSTAT=ACCEPTED:mailto:bob@example.com",
		"ATTENDEE;CN=\"Carol; Chair\";ROLE=CHAIR;PARTSTAT=DECLINED:mailto:carol@example.com",
		"ATTENDEE;ROLE=OPT-PARTICIPANT;PARTSTAT=NEEDS-ACTION;X-NUM-GUESTS=2:mailto:dave@example.com",
		"ATTENDEE;CN=Big Room;CUTYPE=ROOM;PARTSTAT=TENTATIVE:mailto:room@example.com",
		"CATEGORIES:Work,Meetings\\, weekly",
		"URL:https://example.com/event",
		"ATTACH:javascript:alert(1)",
		"SEQUENCE:3",
		"STATUS:TENTATIVE",
		"BEGIN:VALARM",
		"ACTION:DISPLAY",
		"TRIGGER:-PT15M",
		"END:VALARM",
		"BEGIN:VALARM",
		"ACTION:EMAIL",
		"TRIGGER;RELATED=END:-P1DT2H",
		"END:VALARM",
		"END:VEVENT",
		"END:VCALENDAR",
	)
	if err := os.WriteFile(filepath.Join(root, "invite.ics"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}

	nav := httptest.NewRequest(http.MethodGet, "/invite.ics", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Fatalf("Content-Type = %q, want text/html", got)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`<h1>invite.ics<span class="badge">invitation</span></h1>`,
		`<td class="k">Produced by</td><td>Google Inc · Google Calendar 70.9054</td>`,
		`<td class="k">Time zone</td><td>Eastern Standard Time</td>`,
		`Events<span class="count">1</span>`,
		`<details class="card" open>`,
		`<span class="t">Weekly sync, part 2</span><span class="badge tentative">tentative</span>`,
		`<span class="short">Sep 22, 2026, 2:00 PM</span>`,
		`<td class="k">When</td><td>Tue, Sep 22, 2026, 2:00 PM – 3:00 PM Eastern Standard Time</td>`,
		`<td class="k">Repeats</td><td>every week on Monday and Wednesday, 10 times</td>`,
		`<td class="k">Except</td><td>Sep 30, 2026, 2:00 PM</td>`,
		`<td class="k">Where</td><td>Room 4 · <a href="https://meet.example.com/abc-defg" target="_blank" rel="noopener">https://meet.example.com/abc-defg</a></td>`,
		`<td class="k">Organizer</td><td><a href="mailto:alice@example.com">Alice Smith</a> <span class="dim">alice@example.com</span></td>`,
		`<td class="mark accepted">✓</td><td><a href="mailto:bob@example.com">Bob Jones</a></td><td class="dim">bob@example.com</td><td class="dim"></td><td class="accepted">accepted</td>`,
		`<td class="mark declined">✗</td><td><a href="mailto:carol@example.com">Carol; Chair</a></td><td class="dim">carol@example.com</td><td class="dim">chair</td><td class="declined">declined</td>`,
		`<td class="mark needs">·</td><td><a href="mailto:dave@example.com">dave@example.com (&#43;2 guests)</a></td><td class="dim"></td><td class="dim">optional</td><td class="needs">awaiting reply</td>`,
		`<td class="dim">room</td><td class="tentative">tentative</td>`,
		"<div class=\"desc\">Agenda:\n1. Review &lt;plans&gt;\n2. Notes at <a href=\"https://docs.example.com/notes\" target=\"_blank\" rel=\"noopener\">https://docs.example.com/notes</a>.</div>",
		`<td class="k">Links</td><td><div><a href="https://example.com/event" target="_blank" rel="noopener">https://example.com/event</a></div></td>`,
		`<td class="k">Reminders</td><td><div>15 minutes before start</div><div>1 day 2 hours before end (email)</div></td>`,
		`<td class="k">Categories</td><td>Work, Meetings, weekly</td>`,
		`<td class="k">Revision</td><td>3</td>`,
		`<td class="k">Updated</td><td>`,
		`All properties<span class="count">19</span>`,
		`<td class="n">DTSTART</td><td class="p">TZID=Eastern Standard Time</td><td class="v">Tue, Sep 22, 2026, 2:00 PM Eastern Standard Time</td>`,
		`<td class="n">SUMMARY</td><td class="p"></td><td class="v">Weekly sync, part 2</td>`,
		fmt.Sprintf(`Source<span class="count">%d lines</span>`, strings.Count(src, "\r\n")),
		`id="L1"`,
		`href="invite.ics?raw=1"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Contains(body, `href="javascript:`) || strings.Contains(body, "ZgotmplZ") {
		t.Errorf("javascript: URI became a link")
	}
	if !strings.Contains(body, `<td class="n">ATTACH</td><td class="p"></td><td class="v">javascript:alert(1)</td>`) {
		t.Errorf("the rejected ATTACH should still show as text in the property table")
	}
	if t.Failed() {
		t.Logf("body:\n%s", body)
	}

	raw := httptest.NewRequest(http.MethodGet, "/invite.ics", nil)
	rec = httptest.NewRecorder()
	server.ServeHTTP(rec, raw)
	if got := rec.Body.String(); got != src {
		t.Fatalf("non-browser body = %q, want verbatim .ics", got)
	}
	if got := rec.Header().Get("Content-Type"); strings.HasPrefix(got, "text/html") {
		t.Fatalf("non-browser Content-Type = %q, want the file's own type", got)
	}
}

func TestICalendarFeedCollapsedAndSorted(t *testing.T) {
	root := t.TempDir()
	lines := []string{"BEGIN:VCALENDAR", "X-WR-CALNAME:Team calendar", "X-WR-TIMEZONE:Pacific/Honolulu"}
	for i := 12; i >= 1; i-- {
		lines = append(lines,
			"BEGIN:VEVENT",
			fmt.Sprintf("SUMMARY:Event %d", i),
			fmt.Sprintf("DTSTART;VALUE=DATE:202610%02d", i),
			fmt.Sprintf("DTEND;VALUE=DATE:202610%02d", i+1),
			"END:VEVENT")
	}
	lines = append(lines, "BEGIN:VTODO", "SUMMARY:Ship it", "DUE:20261101", "STATUS:COMPLETED", "END:VTODO", "END:VCALENDAR")
	src := icalCRLF(lines...)
	if err := os.WriteFile(filepath.Join(root, "feed.ics"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}

	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}
	nav := httptest.NewRequest(http.MethodGet, "/feed.ics", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d; body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{
		"<h1>Team calendar</h1>",
		`<td class="k">Time zone</td><td>Pacific/Honolulu</td>`,
		`Events<span class="count">12</span>`,
		`To-dos<span class="count">1</span>`,
		`<span class="t">Ship it</span><span class="badge done">completed</span>`,
		`<td class="k">When</td><td>due Sun, Nov 1, 2026</td>`,
		`<td class="k">When</td><td>Thu, Oct 1, 2026 · all day</td>`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Contains(body, `<details class="card" open>`) {
		t.Errorf("thirteen cards should start collapsed")
	}
	if strings.Index(body, "Event 1</span>") > strings.Index(body, "Event 12</span>") {
		t.Errorf("events should be in date order, not file order")
	}
	if t.Failed() {
		t.Logf("body:\n%s", body)
	}
}

func TestICalendarNonCalendarShownAsSource(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "odd.ics"), []byte("just some text\nno calendar here\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := fileServer{fsys: os.DirFS(root), pandoc: "unused", dir: root}
	nav := httptest.NewRequest(http.MethodGet, "/odd.ics", nil)
	nav.Header.Set("Sec-Fetch-Dest", "document")
	rec := httptest.NewRecorder()
	server.ServeHTTP(rec, nav)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="L2"`) || !strings.Contains(body, "no calendar here") {
		t.Fatalf("body = %q, want the file as numbered source", body)
	}
	if strings.Contains(body, "<h1>") {
		t.Fatalf("body = %q, want no calendar heading for a non-calendar", body)
	}
}

func TestICalendarWhen(t *testing.T) {
	local := time.FixedZone("XST", -5*3600)
	z := newICalZones(local)
	parse := func(name, value string) *icalTime {
		t.Helper()
		p, ok := parseICalendarLine(name + ":" + value)
		if !ok {
			t.Fatalf("bad line %q", name+":"+value)
		}
		it, ok := z.parseTime(&p)
		if !ok {
			t.Fatalf("cannot parse %q", value)
		}
		return &it
	}
	cases := []struct {
		name       string
		start, end *icalTime
		when, note string
	}{
		{"utc to local", parse("DTSTART", "20260922T180000Z"), parse("DTEND", "20260922T190000Z"), "Tue, Sep 22, 2026, 1:00 PM – 2:00 PM XST", ""},
		{"resolved zone differs", parse("DTSTART;TZID=Europe/London", "20260922T190000"), parse("DTEND;TZID=Europe/London", "20260922T200000"), "Tue, Sep 22, 2026, 1:00 PM – 2:00 PM XST", "In Europe/London: 7:00 PM – 8:00 PM BST"},
		{"floating has no zone", parse("DTSTART", "20260922T090000"), nil, "Tue, Sep 22, 2026, 9:00 AM", ""},
		{"unresolved zone shown as written", parse("DTSTART;TZID=Eastern Standard Time", "20260922T090000"), nil, "Tue, Sep 22, 2026, 9:00 AM Eastern Standard Time", ""},
		{"all day", parse("DTSTART;VALUE=DATE", "20260922"), parse("DTEND;VALUE=DATE", "20260923"), "Tue, Sep 22, 2026 · all day", ""},
		{"multi-day", parse("DTSTART;VALUE=DATE", "20260922"), parse("DTEND;VALUE=DATE", "20260925"), "Tue, Sep 22 – Thu, Sep 24, 2026 · all day", ""},
		{"multi-day across years", parse("DTSTART;VALUE=DATE", "20261230"), parse("DTEND;VALUE=DATE", "20270102"), "Wed, Dec 30, 2026 – Fri, Jan 1, 2027 · all day", ""},
		{"overnight", parse("DTSTART", "20260922T230000Z"), parse("DTEND", "20260923T060000Z"), "Tue, Sep 22, 2026, 6:00 PM – Wed, Sep 23, 2026, 1:00 AM XST", ""},
		{"end only", nil, parse("DTEND", "20260922T180000Z"), "ends Tue, Sep 22, 2026, 1:00 PM XST", ""},
	}
	for _, c := range cases {
		when, note := icalWhen(c.start, c.end, local)
		if when != c.when || note != c.note {
			t.Errorf("%s: got (%q, %q), want (%q, %q)", c.name, when, note, c.when, c.note)
		}
	}

	// A calendar-wide zone hint pins floating times.
	z.floating = time.FixedZone("HINT", 3*3600)
	it := parse("DTSTART", "20260922T090000")
	if when, _ := icalWhen(it, nil, local); when != "Tue, Sep 22, 2026, 1:00 AM XST" {
		t.Errorf("floating with hint: got %q", when)
	}

	// DURATION stands in for a missing DTEND.
	if d, ok := parseICalDuration("PT1H30M"); !ok || d != 90*time.Minute {
		t.Errorf("PT1H30M = %v, %v", d, ok)
	}
	for _, bad := range []string{"", "P", "PT", "1H", "P1H", "PT1D", "P-1D", "PT1X"} {
		if _, ok := parseICalDuration(bad); ok {
			t.Errorf("%q parsed as a duration", bad)
		}
	}
	for d, want := range map[string]string{"-PT15M": "15 minutes", "P1D": "1 day", "P2W": "2 weeks", "P10D": "10 days", "PT1H30M": "1 hour 30 minutes", "PT0S": "0 minutes"} {
		dur, _ := parseICalDuration(d)
		if got := humanICalDuration(dur); got != want {
			t.Errorf("%s: got %q, want %q", d, got, want)
		}
	}
}

func TestDescribeRRule(t *testing.T) {
	local := time.UTC
	start := &icalTime{Time: time.Date(2026, 9, 22, 14, 0, 0, 0, time.UTC), Exact: true} // a Tuesday
	cases := map[string]string{
		"FREQ=DAILY":                       "every day",
		"FREQ=DAILY;INTERVAL=3;COUNT=5":    "every 3 days, 5 times",
		"FREQ=WEEKLY":                      "every week on Tuesday",
		"FREQ=WEEKLY;BYDAY=MO,WE,FR":       "every week on Monday, Wednesday and Friday",
		"FREQ=WEEKLY;BYDAY=MO,TU,WE,TH,FR": "every weekday",
		"FREQ=WEEKLY;INTERVAL=2;BYDAY=TU,TH;UNTIL=20261231T045959Z": "every 2 weeks on Tuesday and Thursday, until Dec 31, 2026",
		"FREQ=MONTHLY":                                  "every month on the 22nd",
		"FREQ=MONTHLY;BYDAY=2TU":                        "every month on the second Tuesday",
		"FREQ=MONTHLY;BYDAY=-1FR":                       "every month on the last Friday",
		"FREQ=MONTHLY;BYDAY=MO,TU,WE,TH,FR;BYSETPOS=-1": "every month on the last weekday",
		"FREQ=MONTHLY;BYMONTHDAY=1,15":                  "every month on the first and 15th",
		"FREQ=MONTHLY;BYMONTHDAY=-1":                    "every month on the last day",
		"FREQ=YEARLY":                                   "every year on September 22",
		"FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=15;COUNT=1":   "every year on the 15th in March, once",
		"FREQ=HOURLY;INTERVAL=6;WKST=MO":                "every 6 hours",
		"FREQ=WEEKLY;BYDAY=SU,MO,TU,WE,TH,FR,SA":        "every day",
		"FREQ=WEEKLY;BYDAY=MO;COUNT=1":                  "every week on Monday, once",
		"FREQ=DAILY;UNTIL=20261001":                     "every day, until Oct 1, 2026",
	}
	for rule, want := range cases {
		got, ok := describeRRule(rule, start, local)
		if !ok || got != want {
			t.Errorf("%s: got (%q, %v), want %q", rule, got, ok, want)
		}
	}
	for _, rule := range []string{"FREQ=WEEKLY;BYHOUR=9", "FREQ=FORTNIGHTLY", "FREQ=DAILY;INTERVAL=0", "FREQ=WEEKLY;BYDAY=XX", "nonsense", "FREQ=MONTHLY;BYDAY=MO,TU;BYSETPOS=2"} {
		if got, ok := describeRRule(rule, start, local); ok {
			t.Errorf("%s: described as %q, want verbatim fallback", rule, got)
		}
	}
	if got, _ := describeRRule("FREQ=MONTHLY", nil, local); got != "every month" {
		t.Errorf("no start: got %q", got)
	}
}

func TestParseICalendarTolerance(t *testing.T) {
	// Folding, quoted parameters, multi-valued parameters, caret escapes,
	// bare LF endings, a BOM, junk lines, a mismatched END and a component
	// never closed: all of it yields what structure there is.
	src := "\uFEFFBEGIN:VCALENDAR\nBEGIN:VEVENT\nSUMMARY:A long\n  title\n\t continued\n" +
		"ATTENDEE;CN=\"Doe, Jane\";MEMBER=\"mailto:a@example.com\",\"mailto:b@example.com\";X-NOTE=say ^'hi^':mailto:jane@example.com\n" +
		"this line has no colon\n" +
		";:\n" +
		"BEGIN:VALARM\nTRIGGER:-PT5M\nEND:VEVENT\n"
	root := parseICalendar(src)
	if len(root.Children) != 1 || root.Children[0].Name != "VCALENDAR" {
		t.Fatalf("root children = %+v", root.Children)
	}
	cal := root.Children[0]
	if len(cal.Children) != 1 || cal.Children[0].Name != "VEVENT" {
		t.Fatalf("calendar children = %+v", cal.Children)
	}
	ev := cal.Children[0]
	if got := ev.text("SUMMARY"); got != "A long title continued" {
		t.Errorf("SUMMARY = %q", got)
	}
	att := ev.prop("ATTENDEE")
	if att == nil {
		t.Fatal("no ATTENDEE")
	}
	if got := att.param("CN"); got != "Doe, Jane" {
		t.Errorf("CN = %q", got)
	}
	if got := att.Params["MEMBER"]; len(got) != 2 || got[0] != "mailto:a@example.com" || got[1] != "mailto:b@example.com" {
		t.Errorf("MEMBER = %q", got)
	}
	if got := att.param("X-NOTE"); got != `say "hi"` {
		t.Errorf("X-NOTE = %q", got)
	}
	if got := att.Value; got != "mailto:jane@example.com" {
		t.Errorf("ATTENDEE value = %q", got)
	}
	if len(ev.Props) != 2 {
		t.Errorf("event props = %+v, want the two real ones", ev.Props)
	}
	if len(ev.Children) != 1 || ev.Children[0].Name != "VALARM" || ev.Children[0].text("TRIGGER") != "-PT5M" {
		t.Errorf("alarm = %+v", ev.Children)
	}

	if got := icalUnescape(`a\,b\;c\\d\ne\Nf\x`); got != "a,b;c\\d\ne\nf\\x" {
		t.Errorf("unescape = %q", got)
	}
	if got := icalTextList(`Work,Meetings\, weekly,,Home`); len(got) != 3 || got[1] != "Meetings, weekly" || got[2] != "Home" {
		t.Errorf("text list = %q", got)
	}
	if got := icalProducer("-//Microsoft Corporation//Outlook 16.0 MIMEDIR//EN"); got != "Microsoft Corporation · Outlook 16.0 MIMEDIR" {
		t.Errorf("producer = %q", got)
	}
	if got := string(linkifyICalText("see (https://example.com/a_(b)) & https://example.com/x, ok")); got !=
		`see (<a href="https://example.com/a_(b)" target="_blank" rel="noopener">https://example.com/a_(b)</a>) &amp; <a href="https://example.com/x" target="_blank" rel="noopener">https://example.com/x</a>, ok` {
		t.Errorf("linkify = %s", got)
	}
}
