// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package docsync

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text" // leadingTitle matches a page's first-line heading.
)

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

var jsxComment = regexp.MustCompile(`(?s)\{/\*.*?\*/\}`)

type edit struct {
	start, stop int
	text        string
}

// MDXSafe makes CommonMark prose valid MDX, which treats braces and angle brackets as
// code. In prose, outside code spans and blocks, it escapes braces and "<", escapes
// inline tags that are not common HTML, and self-closes void elements. It turns
// <details> blocks into Fern accordions. Other block HTML and code are kept exactly.
func MDXSafe(data []byte) []byte {
	comments := jsxComment.FindAllIndex(data, -1)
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
				inComment := false
				for _, span := range comments {
					if i >= span[0] && i < span[1] {
						inComment = true
						break
					}
				}
				if inComment {
					continue
				}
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
