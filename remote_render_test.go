//go:build fbmac

package main

import (
	"net/url"
	"os/exec"
	"strings"
	"testing"
)

func TestRenderRemoteMarkdown(t *testing.T) {
	pandoc, err := exec.LookPath("pandoc")
	if err != nil {
		t.Skip("pandoc not available")
	}
	base, err := url.Parse("https://docs.example.org/v2/guide/%3Cscript%3E.md?view=md")
	if err != nil {
		t.Fatal(err)
	}
	const source = `# Start Here

` + "```python title=\"Python\"\n# Example\nurl = \"https://example.org/inert\"\n```\n" + `

[Next](next.md?one=a&two=b#heading)
[Other](../other%20notes.md)
[Root](/permissions#agent-verification)
[Query](?lang=fr)
[CDN](//cdn.example.org/page.md)
[Outside](https://other.example.org/path/doc.md)
[Jump](#start-here)
[Contact](mailto:hello@example.org)
![Logo](./logo.png)
![Icon](/assets/icon.svg)

<script>alert(1)</script>
<base href="https://bad.example.org/">
<a href="fb://local/secret">local</a>
<a href="file:///etc/passwd">file</a>
<a href="javascript:alert(1)">script</a>
<a href="https://user@example.org/auth.md">userinfo</a>
<img src="fb://local/image.png" onerror="alert(1)">
`
	out, err := renderRemoteMarkdown(t.Context(), pandoc, base, []byte(source))
	if err != nil {
		t.Fatal(err)
	}
	page := strings.Join(strings.Fields(string(out)), " ")
	for _, want := range []string{
		`<title>&lt;script&gt;.md</title>`, `max-width: 42em`, `color-scheme: light;`,
		`id="start-here"`, `href="#start-here"`,
		`<code class="sourceCode python">`, `https://example.org/inert`,
		`href="https://docs.example.org/v2/guide/next.md?one=a&amp;two=b#heading"`,
		`href="https://docs.example.org/v2/other%20notes.md"`,
		`href="https://docs.example.org/permissions#agent-verification"`,
		`href="https://docs.example.org/v2/guide/%3Cscript%3E.md?lang=fr"`,
		`href="https://cdn.example.org/page.md"`, `href="https://other.example.org/path/doc.md"`,
		`href="mailto:hello@example.org"`,
		`src="https://docs.example.org/v2/guide/logo.png"`, `src="https://docs.example.org/assets/icon.svg"`,
	} {
		if !strings.Contains(page, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, banned := range []string{"<script", "<base", "fb:", "file:", "javascript:", "onerror", "user@", "/_fb/",
		"```", `id="example"`, `href="https://example.org/inert"`} {
		if strings.Contains(page, banned) {
			t.Errorf("unexpected %s in remote page", banned)
		}
	}
	if t.Failed() {
		t.Log(page)
	}
}
