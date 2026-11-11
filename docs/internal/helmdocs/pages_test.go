// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmdocs

import (
	"bytes"
	"encoding/json"
	"html"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/yuin/goldmark"
)

func TestRewrite(t *testing.T) {
	docs := []Document{{Source: "README.md", Page: "index", Title: "Helm"}, {Source: "extensions/README.md", Page: "extensions", Title: "Extensions"}}
	input := "[extensions](extensions/README.md#settings)\n[asset](helmfile/state.schema.json)\n[manual][ref]\n\n[ref]: <extensions/README.md#settings> \"Title\"\n\n[web](https://example.com) [anchor](#local)\n`[literal](extensions/README.md)`\n\n```sh\n[example](extensions/README.md)\n```\n\n    [indented](extensions/README.md)\n"
	got, err := Rewrite([]byte(input), "README.md", docs)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"[extensions](./extensions.md#settings)", "[asset](https://github.com/dsx-ai-factory/remediation-orchestrator/blob/main/helm/helmfile/state.schema.json)", "[ref]: <./extensions.md#settings> \"Title\"", "`[literal](extensions/README.md)`", "```sh\n[example](extensions/README.md)\n```", "    [indented](extensions/README.md)", "[web](https://example.com) [anchor](#local)"} {
		if !strings.Contains(string(got), want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
	if _, err := Rewrite([]byte("[escape](../../secret.md)"), "README.md", docs); err == nil {
		t.Fatal("accepted source escape")
	}
}

func TestRewriteCodeSpansAndLiteralProse(t *testing.T) {
	docs := []Document{{Source: "README.md", Page: "index", Title: "Helm"}}
	for _, literal := range []string{
		"``one ` [literal](README.md)``",
		"`one `` [literal](README.md)`",
		"`unmatched ",
		"\\[literal](README.md)",
		"[literal\\](README.md)",
		"[manual][ref]\n[ref]: README.md",
		"~~~language [literal](README.md)\ncode\n~~~\n",
	} {
		input := literal + " [real](README.md#heading)"
		got, err := Rewrite([]byte(input), "README.md", docs)
		if err != nil {
			t.Fatal(err)
		}
		want := literal + " [real](./index.md#heading)"
		if string(got) != want {
			t.Errorf("Rewrite(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestRewriteLiteralHTML(t *testing.T) {
	docs := []Document{{Source: "README.md", Page: "index", Title: "Helm"}}
	cases := []struct{ input, want string }{
		{
			// The closing </pre> and --> lines are closure segments outside the block's lines.
			input: "<pre>\n[example](../example.md)\n</pre>\n\n<!--\n[hidden](../example.md) -->\n\n[real](README.md#literal-html-example)\n",
			want:  "<pre>\n[example](../example.md)\n</pre>\n\n<!--\n[hidden](../example.md) -->\n\n[real](./index.md#literal-html-example)\n",
		},
		{
			input: "Text <span title=\"[literal](../example.md)\">[real](README.md)</span>.\n",
			want:  "Text <span title=\"[literal](../example.md)\">[real](./index.md)</span>.\n",
		},
	}
	for _, tt := range cases {
		got, err := Rewrite([]byte(tt.input), "README.md", docs)
		if err != nil {
			t.Fatalf("Rewrite(%q): %v", tt.input, err)
		}
		if string(got) != tt.want {
			t.Errorf("Rewrite(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
	if _, err := Rewrite([]byte("Text <span>[escape](../../secret.md)</span>."), "README.md", docs); err == nil {
		t.Fatal("accepted a source escape between inline HTML tags")
	}
}

// TestRewriteSyntaxBoundaries checks that only destinations the CommonMark parser accepts
// change, including ones on continuation lines and inside block quotes and lists, while
// titles and malformed link-shaped text keep their exact bytes.
func TestRewriteSyntaxBoundaries(t *testing.T) {
	docs := []Document{{Source: "README.md", Page: "index", Title: "Helm"}, {Source: "quick-start/local-k8s.md", Page: "quick-start/local-k8s", Title: "Local K8s"}}
	const local, asset = "./quick-start/local-k8s.md", "https://github.com/dsx-ai-factory/remediation-orchestrator/blob/main/helm/diagram.png"
	cases := []struct{ input, want string }{
		{"[Local][local]\n\n[local]:\n  quick-start/local-k8s.md\n", "[Local][local]\n\n[local]:\n  " + local + "\n"},
		{"> [local]: quick-start/local-k8s.md\n>\n> [Local][local]\n", "> [local]: " + local + "\n>\n> [Local][local]\n"},
		{"> [local]:\n> <quick-start/local-k8s.md>\n> \"See [x](../../secret.md)\"\n>\n> [Local][local]\n", "> [local]:\n> <" + local + ">\n> \"See [x](../../secret.md)\"\n>\n> [Local][local]\n"},
		{"[local]: quick-start/local-k8s.md (See ../../secret.md)\n\n[Local][local]\n", "[local]: " + local + " (See ../../secret.md)\n\n[Local][local]\n"},
		{"- [Local][local]\n\n  [local]:\n  quick-start/local-k8s.md\n  'See [x](../../secret.md)'\n", "- [Local][local]\n\n  [local]:\n  " + local + "\n  'See [x](../../secret.md)'\n"},
		{"[a\\]b]: quick-start/local-k8s.md \"[x](../../secret.md)\"\n\n[Local][a\\]b]\n", "[a\\]b]: " + local + " \"[x](../../secret.md)\"\n\n[Local][a\\]b]\n"},
		{"[dup]: quick-start/local-k8s.md\n[dup]: diagram.png\n\n[Local][dup]\n", "[dup]: " + local + "\n[dup]: " + asset + "\n\n[Local][dup]\n"},
		{"[Local](quick-start/local-k8s.md \"See [literal](../../sample.yaml)\")\n", "[Local](" + local + " \"See [literal](../../sample.yaml)\")\n"},
		{"![Diagram](diagram.png 'See [x](../../secret.md)')\n", "![Diagram](" + asset + " 'See [x](../../secret.md)')\n"},
		{"> [Local](\n> quick-start/local-k8s.md\n> \"See [x](../../secret.md)\")\n", "> [Local](\n> " + local + "\n> \"See [x](../../secret.md)\")\n"},
		{"[Local](quick-start/local-k8s.md (See ../../secret.md))\n", "[Local](" + local + " (See ../../secret.md))\n"},
		{"[![Diagram](diagram.png)](quick-start/local-k8s.md)\n", "[![Diagram](" + asset + ")](" + local + ")\n"},
		{"- `[x](../../secret.md)` <span title=\"[x](../../secret.md)\">\\[x](../../secret.md)</span>\n", "- `[x](../../secret.md)` <span title=\"[x](../../secret.md)\">\\[x](../../secret.md)</span>\n"},
		{"[open](../../secret.md \"unterminated\n", "[open](../../secret.md \"unterminated\n"},
		{"[trailing]: ../../secret.md \"title\" text\n", "[trailing]: ../../secret.md \"title\" text\n"},
		{"[empty]() [angle](<>)\n", "[empty]() [angle](<>)\n"},
	}
	for _, tt := range cases {
		got, err := Rewrite([]byte(tt.input), "README.md", docs)
		if err != nil {
			t.Fatalf("Rewrite(%q): %v", tt.input, err)
		}
		if string(got) != tt.want {
			t.Errorf("Rewrite(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
	for _, input := range []string{
		"[escape](../../secret.md \"See [x](quick-start/local-k8s.md)\")\n",
		"> [escape]:\n> ../../secret.md\n> 'title'\n",
		"- item\n\n  [escape]: <../../secret.md>\n",
	} {
		if _, err := Rewrite([]byte(input), "README.md", docs); err == nil {
			t.Errorf("accepted unsafe destination in %q", input)
		}
	}
}

func TestRewriteEscapedDestinations(t *testing.T) {
	docs := []Document{{Source: "README.md", Page: "index", Title: "Helm"}}
	cases := []struct {
		input    string
		path     string
		query    string
		fragment string
	}{
		{input: `[asset](examples/file\)copy.yaml)`, path: "/dsx-ai-factory/remediation-orchestrator/blob/main/helm/examples/file)copy.yaml"},
		{input: `[asset](examples/file\(copy\).yaml)`, path: "/dsx-ai-factory/remediation-orchestrator/blob/main/helm/examples/file(copy).yaml"},
		{input: `[asset](examples/file&amp;copy.yaml?one=1&amp;two=2#part)`, path: "/dsx-ai-factory/remediation-orchestrator/blob/main/helm/examples/file&copy.yaml", query: "one=1&two=2", fragment: "part"},
		{input: `[asset](examples/file&amp;copy;.yaml)`, path: "/dsx-ai-factory/remediation-orchestrator/blob/main/helm/examples/file&copy;.yaml"},
		{input: `[manual](README&#46;md#heading)`, path: "./index.md", fragment: "heading"},
		{input: "[asset][file]\n\n[file]: examples/file\\(copy\\).yaml", path: "/dsx-ai-factory/remediation-orchestrator/blob/main/helm/examples/file(copy).yaml"},
		// Links leaving the Helm module resolve against the application repository.
		{input: `[guide](../docs/docs/guides/deploying-scripts.md?tab=cli#steps)`, path: "../../guides/deploying-scripts.md", query: "tab=cli", fragment: "steps"},
		{input: `[guides](../docs/docs/guides/index.md)`, path: "../../guides/index.md"},
		{input: `[start](../docs/docs/getting-started/index.mdx#install)`, path: "../../getting-started/index.mdx", fragment: "install"},
		{input: `[home](../docs/docs/index.md)`, path: "../../index.md"},
		{input: `[readme](../README.md#prerequisites)`, path: "/dsx-ai-factory/remediation-orchestrator/blob/main/README.md", fragment: "prerequisites"},
	}
	for _, tt := range cases {
		got, err := Rewrite([]byte(tt.input), "README.md", docs)
		if err != nil {
			t.Fatalf("Rewrite(%q): %v", tt.input, err)
		}
		// Render the rewritten Markdown so delimiter and entity handling are checked too.
		var rendered bytes.Buffer
		if err = goldmark.Convert(got, &rendered); err != nil {
			t.Fatal(err)
		}
		links := regexp.MustCompile(`<a href="([^"]*)"`).FindAllStringSubmatch(rendered.String(), -1)
		if len(links) != 1 {
			t.Fatalf("Rewrite(%q) rendered %d links: %s", tt.input, len(links), rendered.String())
		}
		parsed, err := url.Parse(html.UnescapeString(links[0][1]))
		if err != nil {
			t.Fatal(err)
		}
		if parsed.Path != tt.path || parsed.RawQuery != tt.query || parsed.Fragment != tt.fragment {
			t.Errorf("Rewrite(%q) = %q: unexpected URL components %+v", tt.input, got, parsed)
		}
	}
	for _, raw := range []string{`&#46;&#46;/&#46;&#46;/secret.yaml`, `\.\./\.\./secret.yaml`, `%2e%2e/%2e%2e/secret.yaml`, `examples/file%5ccopy.yaml`, `examples/file%00.yaml`, `bad%5cname/../README.md`, `bad%00name/../README.md`} {
		if _, err := destination(raw, "README.md", docs); err == nil {
			t.Errorf("accepted unsafe decoded destination %q", raw)
		}
	}
	if _, err := destination("../../../%2e%2e/secret.yaml", "docs/quick-start/local-k8s.md", docs); err == nil {
		t.Error("accepted a nested source's escape from the application repository")
	}
}

func TestInventoryValidation(t *testing.T) {
	for _, input := range []string{`[]`, `[{"source":"../README.md","page":"index","title":"Helm"}]`, `[{"source":"README.md","page":"../index","title":"Helm"}]`, `[{"source":"README.md","page":"index","title":"Helm"},{"source":"README.md","page":"other","title":"Duplicate"}]`} {
		if _, err := Load([]byte(input)); err == nil {
			t.Errorf("accepted %s", input)
		}
	}
	for _, page := range []string{"", "Index", "a b", "a:b", "a\nb", "a{b}", "-index", "index-", "a--b", "/index", "quick-start/", "quick-start//local", "./index", "quick-start/../index", "../index", "..", "a\\b", "Quick-Start/local", "quick-start/local.md"} {
		input, err := json.Marshal([]Document{{Source: "README.md", Page: page, Title: "Helm"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Load(input); err == nil {
			t.Errorf("accepted page %q", page)
		}
	}
	docs, err := Load([]byte(`[{"source":"README.md","page":"index","title":"Helm"},{"source":"charts/README.md","page":"application-chart-2","title":"Chart"},{"source":"quick-start/local-k8s.md","page":"quick-start/local-k8s","title":"Local K8s"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 3 {
		t.Fatalf("loaded %d documents, want 3", len(docs))
	}
}

func TestWriteDeterministic(t *testing.T) {
	root := t.TempDir()
	out := t.TempDir()
	docs := []Document{{Source: "README.md", Page: "index", Title: "Helm"}}
	source := []byte("# Helm\n\n<a id=\"legacy-anchor\"></a>\n\n| Key | Value |\n| --- | --- |\n| x | {literal} |\n")
	if err := os.WriteFile(filepath.Join(root, "README.md"), source, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WritePages(root, out, docs); err != nil {
		t.Fatal(err)
	}
	first, err := os.ReadFile(filepath.Join(out, "index.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(first, []byte("---\ntitle: \"Helm\"\n---\n\n<a id")) || !bytes.HasSuffix(first, []byte("| x | \\{literal\\} |\n")) {
		t.Fatalf("invalid MDX page: %s", first)
	}
	if err = WritePages(root, out, docs); err != nil {
		t.Fatal(err)
	}
	second, err := os.ReadFile(filepath.Join(out, "index.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("output is not deterministic")
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("got %d generated entries, want page and navigation", len(entries))
	}
}

func TestWriteNestedPages(t *testing.T) {
	root := t.TempDir()
	out := t.TempDir()
	docs := []Document{
		{Source: "README.md", Page: "index", Title: "Helm"},
		{Source: "docs/quick-start/local-k8s.md", Page: "quick-start/local-k8s", Title: "Local K8s"},
		{Source: "docs/quick-start/shared-k8s.md", Page: "quick-start/shared-k8s", Title: "Shared K8s"},
		{Source: "docs/configuration/environments.md", Page: "configuration/environments", Title: "Environments"},
		{Source: "docs/operations/images.md", Page: "operations/images", Title: "Images"},
		{Source: "docs/reference/tools.md", Page: "reference/tools", Title: "Tools"},
		{Source: "DESIGN.md", Page: "reference/design", Title: "Design"},
	}
	sources := map[string]string{
		"README.md":                          "# Helm\n\n[Local](docs/quick-start/local-k8s.md#steps)\n",
		"docs/quick-start/local-k8s.md":      "# Local\n\n[Overview](../../README.md#install-the-stack) [Shared](shared-k8s.md) [Cluster](../configuration/environments.md#select-the-cluster) [kind](../../kind/config.yaml) [Script](../../../docs/docs/guides/first-scripts-checklist.md#write) [Prerequisites](../../../README.md#prerequisites)\n",
		"docs/quick-start/shared-k8s.md":     "# Shared\n\n[Local](./local-k8s.md#steps)\n",
		"docs/configuration/environments.md": "# Environments\n\n[Matrix](../reference/tools.md#support-matrix) [Limits](../../DESIGN.md#known-limits)\n",
		"docs/operations/images.md":          "# Images\n\n[Build](../quick-start/local-k8s.md#build-the-nro-image)\n",
		"docs/reference/tools.md":            "# Tools\n\n[lock](../../bazel/tools.lock.json)\n",
		"DESIGN.md":                          "# Design\n\n[Toolchain](docs/operations/images.md#toolchain-and-architecture)\n",
	}
	for name, content := range sources {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := WritePages(root, out, docs); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(name)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for name, wants := range map[string][]string{
		"index.md":                      {"title: \"Helm\"\n", "[Local](./quick-start/local-k8s.md#steps)"},
		"quick-start/local-k8s.md":      {"title: \"Local K8s\"\n", "[Overview](../index.md#install-the-stack)", "[Shared](./shared-k8s.md)", "[Cluster](../configuration/environments.md#select-the-cluster)", "[kind](https://github.com/dsx-ai-factory/remediation-orchestrator/blob/main/helm/kind/config.yaml)", "[Script](../../../guides/first-scripts-checklist.md#write)", "[Prerequisites](https://github.com/dsx-ai-factory/remediation-orchestrator/blob/main/README.md#prerequisites)"},
		"quick-start/shared-k8s.md":     {"[Local](./local-k8s.md#steps)"},
		"configuration/environments.md": {"[Matrix](../reference/tools.md#support-matrix)", "[Limits](../reference/design.md#known-limits)"},
		"operations/images.md":          {"[Build](../quick-start/local-k8s.md#build-the-nro-image)"},
		"reference/tools.md":            {"[lock](https://github.com/dsx-ai-factory/remediation-orchestrator/blob/main/helm/bazel/tools.lock.json)"},
		"reference/design.md":           {"[Toolchain](../operations/images.md#toolchain-and-architecture)"},
	} {
		page := read(name)
		// The documentation build supplies navigation, so no page carries a slug or position.
		if strings.Contains(page, "\n# ") {
			t.Errorf("%s keeps its heading, which the page title already shows:\n%s", name, page)
		}
		for _, unwanted := range []string{"slug:", "sidebar_position:", "pagination_", "mdx:", "hide-title"} {
			if strings.Contains(page, unwanted) {
				t.Errorf("%s has stale Docusaurus front matter %q:\n%s", name, unwanted, page)
			}
		}
		for _, want := range wants {
			if !strings.Contains(page, want) {
				t.Errorf("%s lacks %q:\n%s", name, want, page)
			}
		}
	}

	// Each directory is a section placed at its first page, below the Helm landing page.
	wantNav := `- section: Helm
  slug: helm
  path: deployment/helm/index.md
  contents:
    - section: "Quick Start"
      slug: "quick-start"
      contents:
        - page: "Local K8s"
          slug: "local-k8s"
          path: deployment/helm/quick-start/local-k8s.md
        - page: "Shared K8s"
          slug: "shared-k8s"
          path: deployment/helm/quick-start/shared-k8s.md
    - section: "Configuration"
      slug: "configuration"
      contents:
        - page: "Environments"
          slug: "environments"
          path: deployment/helm/configuration/environments.md
    - section: "Operations"
      slug: "operations"
      contents:
        - page: "Images"
          slug: "images"
          path: deployment/helm/operations/images.md
    - section: "Reference"
      slug: "reference"
      contents:
        - page: "Tools"
          slug: "tools"
          path: deployment/helm/reference/tools.md
        - page: "Design"
          slug: "design"
          path: deployment/helm/reference/design.md
`
	if got := read(NavFile); got != wantNav {
		t.Errorf("navigation = %q, want %q", got, wantNav)
	}
	// Regenerating the same inventory writes the same navigation.
	if err := WritePages(root, out, docs); err != nil {
		t.Fatal(err)
	}
	if got := read(NavFile); got != wantNav {
		t.Errorf("navigation changed on regeneration: %q", got)
	}
}

func TestMDXSafe(t *testing.T) {
	cases := []struct{ input, want string }{
		{"Use <mode> and <ns>.\n", "Use &lt;mode&gt; and &lt;ns&gt;.\n"},
		{"A {value} and \\{kept\\} and 1 < 2.\n", "A \\{value\\} and \\{kept\\} and 1 &lt; 2.\n"},
		{"Line<br>break and <img src=\"x.png\"> and <b>bold</b>.\n", "Line<br />break and <img src=\"x.png\" /> and <b>bold</b>.\n"},
		{"`<mode> {code}`\n\n```sh\n<ns> {block}\n```\n\n    <indented> {block}\n", "`<mode> {code}`\n\n```sh\n<ns> {block}\n```\n\n    <indented> {block}\n"},
		{"<details>\n<summary>More <code>x</code></summary>\n\nBody <mode>.\n\n</details>\n", "<Accordion title=\"More x\">\n\nBody &lt;mode&gt;.\n\n</Accordion>\n"},
		{"[label {x}](./page.md)\n", "[label \\{x\\}](./page.md)\n"},
	}
	for _, tt := range cases {
		if got := string(MDXSafe([]byte(tt.input))); got != tt.want {
			t.Errorf("MDXSafe(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}
