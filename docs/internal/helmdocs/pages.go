// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package helmdocs

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// Document maps a canonical Helm manual to a generated site page.
type Document struct {
	Source string `json:"source"`
	Page   string `json:"page"`
	Title  string `json:"title"`
}

// pageIdentifier constrains page identifiers, which become file paths, front-matter slugs and site routes:
// one or more slash-separated kebab-case segments, so no identifier is empty, absolute or traversing.
var pageIdentifier = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*(/[a-z0-9]+(-[a-z0-9]+)*)*$`)

// NavFile is the navigation fragment written beside the pages. Its paths are relative to
// the documentation root, below NavRoot.
const (
	NavFile = "nav.yml"
	NavRoot = "deployment/helm"
)

// categories are the page directories the Helm navigation shows as sections, with their
// labels. A section for any other directory takes its label from the directory name.
var categories = [...]struct{ dir, label string }{
	{"quick-start", "Quick Start"},
	{"configuration", "Configuration"},
	{"operations", "Operations"},
	{"reference", "Reference"},
}

// Load validates the shared site and generator inventory before any output is written.
func Load(data []byte) ([]Document, error) {
	var docs []Document
	if err := json.Unmarshal(data, &docs); err != nil {
		return nil, err
	}
	sources, pages := map[string]bool{}, map[string]bool{}
	for _, doc := range docs {
		if !validPath(doc.Source) || !strings.HasSuffix(doc.Source, ".md") || !pageIdentifier.MatchString(doc.Page) || doc.Title == "" || sources[doc.Source] || pages[doc.Page] {
			return nil, fmt.Errorf("invalid or duplicate Helm document mapping: %+v", doc)
		}
		sources[doc.Source], pages[doc.Page] = true, true
	}
	if len(docs) == 0 {
		return nil, fmt.Errorf("empty Helm document inventory")
	}
	return docs, nil
}

func validPath(value string) bool {
	return value != "" && !strings.ContainsAny(value, "\\\x00") && !path.IsAbs(value) && path.Clean(value) == value && value != ".." && !strings.HasPrefix(value, "../")
}

// destination maps a link in a Helm source to its published form. Inventory sources are
// relative to the Helm module, which lives at helm/ in the application repository, so a
// relative link resolves against the application root: inventoried Helm sources become
// links to their pages, application guides under docs/docs/ links to their files, and any
// other application file its GitHub source. Page and guide links are relative to the
// page that holds them, which lets the documentation build resolve them as files.
func destination(raw, source string, docs []Document) (string, error) {
	u, err := url.Parse(string(util.URLEscape([]byte(raw), true)))
	if err != nil {
		return "", err
	}
	if u.IsAbs() || u.Host != "" || u.Path == "" || strings.HasPrefix(raw, "/") {
		return raw, nil
	}
	// Check forbidden bytes before Join cleans away the segment that holds them.
	target := path.Join("helm", path.Dir(source), u.Path)
	if strings.ContainsAny(u.Path, "\\\x00") || !validPath(target) {
		return "", fmt.Errorf("link %q in %s is not a safe path inside the application repository", raw, source)
	}
	fromDir := path.Join(NavRoot, path.Dir(pageOf(source, docs)))
	if helm, ok := strings.CutPrefix(target, "helm/"); ok {
		for _, doc := range docs {
			if helm == doc.Source {
				u.Path = relativeLink(fromDir, path.Join(NavRoot, doc.Page)+".md")
				return markdownURLReplacer.Replace(u.String()), nil
			}
		}
	}
	if guide, ok := strings.CutPrefix(target, "docs/docs/"); ok && (strings.HasSuffix(guide, ".md") || strings.HasSuffix(guide, ".mdx")) {
		u.Path = relativeLink(fromDir, guide)
		return markdownURLReplacer.Replace(u.String()), nil
	}
	u.Path = "/dsx-ai-factory/remediation-orchestrator/blob/main/" + target
	u.Scheme = "https"
	u.Host = "github.com"
	return markdownURLReplacer.Replace(u.String()), nil
}

// pageOf returns the page route of an inventoried source, or "" for any other file.
func pageOf(source string, docs []Document) string {
	for _, doc := range docs {
		if doc.Source == source {
			return doc.Page
		}
	}
	return ""
}

// relativeLink returns the link from a page in fromDir to the file target, both relative
// to the documentation root.
func relativeLink(fromDir, target string) string {
	rel, err := filepath.Rel(filepath.FromSlash(fromDir), filepath.FromSlash(target))
	if err != nil {
		return "/" + target
	}
	rel = filepath.ToSlash(rel)
	if !strings.HasPrefix(rel, ".") {
		rel = "./" + rel
	}
	return rel
}

var markdownURLReplacer = strings.NewReplacer("(", "%28", ")", "%29", "&", "&amp;")

// destinationSpan locates the raw destination of the link whose syntax starts at the
// reader's current position, after the opening "(" or the definition's ":". Goldmark keeps
// the raw destination bytes, so their length bounds the source span exactly; the reader
// skips whitespace, line breaks and container prefixes the same way the parser did.
// Nothing after the destination, such as an optional title, is ever scanned.
func destinationSpan(data []byte, block text.Reader, raw []byte) (start, stop int, err error) {
	block.SkipSpaces()
	if block.Peek() == '<' {
		block.Advance(1)
	}
	_, position := block.Position()
	start, stop = position.Start, position.Start+len(raw)
	if position.Padding != 0 || stop > len(data) || !bytes.Equal(data[start:stop], raw) {
		return 0, 0, fmt.Errorf("cannot locate link destination %q in its source", raw)
	}
	return start, stop, nil
}

// inlineLinks wraps Goldmark's link parser to record where each inline link or image's
// destination starts. The parser is entered at the label's closing "]"; only a link it
// accepts with a "(" destination, rather than a reference, is recorded.
type inlineLinks struct {
	parser.InlineParser
	data  []byte
	spans map[ast.Node][2]int
	err   error
}

func (p *inlineLinks) Parse(parent ast.Node, block text.Reader, pc parser.Context) ast.Node {
	line, entry := block.Position()
	node := p.InlineParser.Parse(parent, block, pc)
	var raw []byte
	switch n := node.(type) {
	case *ast.Link:
		if n.Reference == nil {
			raw = n.Destination
		}
	case *ast.Image:
		if n.Reference == nil {
			raw = n.Destination
		}
	}
	if len(raw) == 0 || p.err != nil {
		return node
	}
	endLine, end := block.Position()
	block.SetPosition(line, entry)
	block.Advance(2) // "]("
	start, stop, err := destinationSpan(p.data, block, raw)
	block.SetPosition(endLine, end)
	if err != nil {
		p.err = err
		return node
	}
	p.spans[node] = [2]int{start, stop}
	return node
}

func (p *inlineLinks) CloseBlock(parent ast.Node, block text.Reader, pc parser.Context) {
	p.InlineParser.(parser.CloseBlocker).CloseBlock(parent, block, pc)
}

// definitionSpan locates a link reference definition's destination within the source
// lines Goldmark assigned to the definition, which exclude block quote and list prefixes.
func definitionSpan(data []byte, definition *ast.LinkReferenceDefinition) (start, stop int, err error) {
	block := text.NewBlockReader(data, definition.Lines())
	block.SkipSpaces()
	block.Advance(1) // "["
	if _, found := block.FindClosure('[', ']', text.FindClosureOptions{Newline: true, Advance: true}); !found || block.Peek() != ':' {
		return 0, 0, fmt.Errorf("cannot locate link reference definition %q in its source", definition.Label)
	}
	block.Advance(1)
	return destinationSpan(data, block, definition.Destination)
}

// Rewrite preserves the original Markdown bytes except link destinations. Goldmark's
// parser decides what is a link: inline links and images report their destination
// position through a wrapper around its link parser, and reference definitions through
// their parsed source lines. Code, HTML, escaped prose and link titles never become
// destinations, so they remain literal, wherever they occur in block quotes or lists.
func Rewrite(data []byte, source string, docs []Document) ([]byte, error) {
	links := &inlineLinks{InlineParser: parser.NewLinkParser(), data: data, spans: map[ast.Node][2]int{}}
	inlines := parser.DefaultInlineParsers()
	for i, inline := range inlines {
		if inline.Value == parser.NewLinkParser() {
			inlines[i].Value = links
		}
	}
	tree := parser.NewParser(
		parser.WithBlockParsers(parser.DefaultBlockParsers()...),
		parser.WithInlineParsers(inlines...),
		parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
	).Parse(text.NewReader(data))
	if links.err != nil {
		return nil, links.err
	}

	var spans [][2]int
	err := ast.Walk(tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if span, ok := links.spans[n]; ok && entering {
			spans = append(spans, span)
		}
		if definition, ok := n.(*ast.LinkReferenceDefinition); ok && entering && len(definition.Destination) != 0 {
			start, stop, err := definitionSpan(data, definition)
			if err != nil {
				return ast.WalkStop, err
			}
			spans = append(spans, [2]int{start, stop})
		}
		return ast.WalkContinue, nil
	})
	if err != nil {
		return nil, err
	}
	// An image inside link text precedes the enclosing link's destination in the source.
	slices.SortFunc(spans, func(a, b [2]int) int { return a[0] - b[0] })
	var out bytes.Buffer
	previous := 0
	for _, span := range spans {
		value, err := destination(string(data[span[0]:span[1]]), source, docs)
		if err != nil {
			return nil, err
		}
		out.Write(data[previous:span[0]])
		out.WriteString(value)
		previous = span[1]
	}
	out.Write(data[previous:])
	return out.Bytes(), nil
}

// leadingTitle matches a page's first-line heading.
var leadingTitle = regexp.MustCompile(`\A# [^\n]*\n+`)

// dropTitle removes the heading that opens a manual. The site shows the page title
// from the front matter, so the heading would appear twice.
func dropTitle(body []byte) []byte {
	return leadingTitle.ReplaceAll(body, nil)
}

// htmlTags are the inline HTML tags that remain valid in MDX. Any other tag-shaped text,
// such as a <placeholder> in prose, would parse as an unclosed JSX element.
var htmlTags = map[string]bool{
	"a": true, "b": true, "br": true, "code": true, "details": true, "em": true, "i": true,
	"img": true, "kbd": true, "p": true, "pre": true, "span": true, "strong": true,
	"sub": true, "summary": true, "sup": true,
}

var voidTags = map[string]bool{"br": true, "img": true}

// detailsOpen matches the start of a collapsible section: <details> followed by its
// <summary>. Fern renders these as accordions.
var (
	detailsOpen  = regexp.MustCompile(`(?s)\A<details>\s*<summary>(.*?)</summary>`)
	detailsClose = regexp.MustCompile(`\A</details>\s*\z`)
	anyTag       = regexp.MustCompile(`</?[A-Za-z][^>]*>`)
)

var tagEscaper = strings.NewReplacer("<", "&lt;", ">", "&gt;", "{", "\\{", "}", "\\}")

var tagName = regexp.MustCompile(`^<(/?)([A-Za-z][A-Za-z0-9-]*)`)

type edit struct {
	start, stop int
	text        string
}

// MDXSafe makes CommonMark prose valid MDX, which treats braces and angle brackets as
// code. In prose, outside code spans and blocks, it escapes braces and "<", escapes
// inline tags that are not common HTML, and self-closes void elements. It turns
// <details> blocks into Fern accordions. Other block HTML and code are kept exactly.
func MDXSafe(data []byte) []byte {
	tree := parser.NewParser(
		parser.WithBlockParsers(parser.DefaultBlockParsers()...),
		parser.WithInlineParsers(parser.DefaultInlineParsers()...),
		parser.WithParagraphTransformers(parser.DefaultParagraphTransformers()...),
	).Parse(text.NewReader(data))

	var edits []edit
	escape := func(start, stop int, replacer *strings.Replacer) {
		segment := data[start:stop]
		out := replacer.Replace(string(segment))
		if out != string(segment) {
			edits = append(edits, edit{start, stop, out})
		}
	}
	_ = ast.Walk(tree, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		switch n := n.(type) {
		case *ast.CodeSpan:
			return ast.WalkSkipChildren, nil
		case *ast.Text:
			// A backslash already escapes the character after it.
			for i := n.Segment.Start; i < n.Segment.Stop; i++ {
				switch data[i] {
				case '{', '}', '<':
					if i == 0 || data[i-1] != '\\' {
						replacement := "\\" + string(data[i])
						if data[i] == '<' {
							replacement = "&lt;"
						}
						edits = append(edits, edit{i, i + 1, replacement})
					}
				}
			}
		case *ast.HTMLBlock:
			if n.Lines().Len() == 0 {
				return ast.WalkContinue, nil
			}
			start, stop := n.Lines().At(0).Start, n.Lines().At(n.Lines().Len()-1).Stop
			block := data[start:stop]
			if match := detailsOpen.FindSubmatchIndex(block); match != nil {
				title := strings.TrimSpace(anyTag.ReplaceAllString(string(block[match[2]:match[3]]), ""))
				title = strings.NewReplacer("&", "&amp;", "\"", "&quot;", "{", "&#123;", "}", "&#125;").Replace(title)
				edits = append(edits, edit{start, start + match[1], fmt.Sprintf("<Accordion title=%q>", title)})
			} else if detailsClose.Match(block) {
				edits = append(edits, edit{start, start + len(bytes.TrimRight(block, " \t\r\n")), "</Accordion>"})
			}
		case *ast.RawHTML:
			for i := 0; i < n.Segments.Len(); i++ {
				segment := n.Segments.At(i)
				tag := data[segment.Start:segment.Stop]
				match := tagName.FindSubmatch(tag)
				switch {
				case match == nil || !htmlTags[strings.ToLower(string(match[2]))]:
					escape(segment.Start, segment.Stop, tagEscaper)
				case voidTags[strings.ToLower(string(match[2]))] && len(match[1]) == 0 && bytes.HasSuffix(tag, []byte(">")) && !bytes.HasSuffix(tag, []byte("/>")):
					edits = append(edits, edit{segment.Stop - 1, segment.Stop, " />"})
				}
			}
		}
		return ast.WalkContinue, nil
	})

	slices.SortFunc(edits, func(a, b edit) int { return a.start - b.start })
	var out bytes.Buffer
	previous := 0
	for _, e := range edits {
		out.Write(data[previous:e.start])
		out.WriteString(e.text)
		previous = e.stop
	}
	out.Write(data[previous:])
	return out.Bytes()
}

// WritePages builds MDX pages from the canonical manuals in inventory order, plus a
// navigation fragment that places each page in its category section. Pages have no
// previous and next links because they are independent tasks, connected by explicit
// links instead of a reading sequence.
func WritePages(root, output string, docs []Document) error {
	if err := os.MkdirAll(output, 0o755); err != nil {
		return err
	}
	for _, doc := range docs {
		content, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(doc.Source)))
		if err != nil {
			return fmt.Errorf("read %s: %w", doc.Source, err)
		}
		body, err := Rewrite(content, doc.Source, docs)
		if err != nil {
			return err
		}
		page := filepath.Join(output, filepath.FromSlash(doc.Page)+".md")
		if err := os.MkdirAll(filepath.Dir(page), 0o755); err != nil {
			return err
		}
		title, _ := json.Marshal(doc.Title)
		header := fmt.Sprintf("---\ntitle: %s\n---\n\n", title)
		if err := os.WriteFile(page, append([]byte(header), MDXSafe(dropTitle(body))...), 0o644); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(output, NavFile), []byte(navFragment(docs)), 0o644)
}

// navFragment lists the pages as Fern navigation items. The index page is the landing
// page of the Helm section. A page in a directory goes into a section for that
// directory, placed where its first page appears in the inventory.
func navFragment(docs []Document) string {
	type section struct {
		dir   string
		label string
		docs  []Document
	}
	var top []any // Document for a page, *section for a directory
	sections := map[string]*section{}
	for _, doc := range docs {
		if doc.Page == "index" {
			continue
		}
		dir, rest, nested := strings.Cut(doc.Page, "/")
		if !nested {
			top = append(top, doc)
			continue
		}
		s := sections[dir]
		if s == nil {
			s = &section{dir: dir, label: dir}
			for _, category := range categories {
				if category.dir == dir {
					s.label = category.label
				}
			}
			sections[dir] = s
			top = append(top, s)
		}
		s.docs = append(s.docs, Document{Source: doc.Source, Page: rest, Title: doc.Title})
	}

	var b strings.Builder
	fmt.Fprintf(&b, "- section: Helm\n  slug: helm\n  path: %s/index.md\n", NavRoot)
	if len(top) > 0 {
		b.WriteString("  contents:\n")
	}
	page := func(indent int, dir string, doc Document) {
		pad := strings.Repeat(" ", indent)
		slug := strings.ReplaceAll(doc.Page, "/", "-")
		file := path.Join(NavRoot, dir, doc.Page) + ".md"
		fmt.Fprintf(&b, "%s- page: %s\n%s  slug: %s\n%s  path: %s\n", pad, strconv.Quote(doc.Title), pad, strconv.Quote(slug), pad, file)
	}
	for _, entry := range top {
		switch entry := entry.(type) {
		case Document:
			page(4, "", entry)
		case *section:
			fmt.Fprintf(&b, "    - section: %s\n      slug: %s\n      contents:\n", strconv.Quote(entry.label), strconv.Quote(entry.dir))
			for _, doc := range entry.docs {
				page(8, entry.dir, doc)
			}
		}
	}
	return b.String()
}
