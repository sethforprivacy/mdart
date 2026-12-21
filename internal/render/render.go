// Package render turns markdown source into safe HTML for the reader page.
//
// Goldmark's default HTML renderer escapes raw HTML embedded in the markdown
// and drops dangerous URL schemes (javascript:, vbscript:, non-image data:),
// so published documents cannot inject scripts; only genuine markdown syntax
// becomes HTML. GitHub-Flavored Markdown extensions (tables, strikethrough,
// autolinks, task lists) and automatic heading IDs are enabled.
package render

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	east "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
)

var md = goldmark.New(
	goldmark.WithExtensions(extension.GFM),
	goldmark.WithParserOptions(parser.WithAutoHeadingID()),
)

// ToHTML renders markdown source to an HTML fragment (the reader page wraps it).
func ToHTML(src string) (string, error) {
	var buf bytes.Buffer
	if err := md.Convert([]byte(src), &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}

// ExtractTitle returns the text of a leading "# Heading" line if the markdown
// starts with one (ignoring leading blank lines), or "" otherwise.
func ExtractTitle(src string) string {
	title, _ := leadingH1(src)
	return title
}

// StripMatchingLeadingH1 removes a leading "# Heading" line when its text
// matches title (case-insensitively), preventing a duplicate H1 below the
// reader's document title header while leaving raw markdown untouched.
func StripMatchingLeadingH1(src, title string) string {
	title = strings.TrimSpace(title)
	if title == "" {
		return src
	}
	h1, rest := leadingH1(src)
	if h1 != "" && strings.EqualFold(h1, title) {
		return rest
	}
	return src
}

func leadingH1(src string) (heading, rest string) {
	s := strings.TrimPrefix(src, "\ufeff")
	pos := 0
	for pos < len(s) {
		nl := strings.IndexByte(s[pos:], '\n')
		var line string
		var next int
		if nl < 0 {
			line = s[pos:]
			next = len(s)
		} else {
			line = s[pos : pos+nl]
			next = pos + nl + 1
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			pos = next
			continue
		}
		if strings.HasPrefix(trimmed, "# ") || strings.HasPrefix(trimmed, "#\t") {
			h := strings.TrimSpace(trimmed[2:])
			h = strings.TrimSpace(strings.TrimRight(h, "#"))
			return h, strings.TrimLeft(s[next:], "\r\n")
		}
		return "", src
	}
	return "", src
}

// ToText renders markdown as readable plain text. It walks the goldmark AST
// rather than the HTML so raw HTML is dropped and links/images stay mentionable.
func ToText(src string) (string, error) {
	source := []byte(src)
	doc := md.Parser().Parse(text.NewReader(source))
	var b strings.Builder
	writeBlocks(&b, doc, source, "")
	return normalizeText(b.String()), nil
}

func normalizeText(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	blank := false
	for _, line := range lines {
		line = strings.TrimRight(line, " \t")
		if strings.TrimSpace(line) == "" {
			if len(out) == 0 || blank {
				continue
			}
			blank = true
			out = append(out, "")
			continue
		}
		blank = false
		out = append(out, line)
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	if len(out) == 0 {
		return ""
	}
	return strings.Join(out, "\n") + "\n"
}

func writeBlocks(b *strings.Builder, parent ast.Node, src []byte, indent string) {
	for n := parent.FirstChild(); n != nil; n = n.NextSibling() {
		writeBlock(b, n, src, indent)
	}
}

func writeBlock(b *strings.Builder, n ast.Node, src []byte, indent string) {
	switch node := n.(type) {
	case *ast.Heading:
		b.WriteString(indent)
		writeInlines(b, node, src)
		b.WriteString("\n\n")
	case *ast.Paragraph, *ast.TextBlock:
		b.WriteString(indent)
		writeInlines(b, node, src)
		b.WriteString("\n\n")
	case *ast.ThematicBreak:
		b.WriteString(indent + "----\n\n")
	case *ast.FencedCodeBlock:
		writeCodeBlock(b, node.Lines(), src)
	case *ast.CodeBlock:
		writeCodeBlock(b, node.Lines(), src)
	case *ast.Blockquote:
		var inner strings.Builder
		writeBlocks(&inner, node, src, "")
		for _, line := range strings.Split(strings.TrimRight(inner.String(), "\n"), "\n") {
			if line == "" {
				b.WriteString(">\n")
			} else {
				b.WriteString("> " + line + "\n")
			}
		}
		b.WriteString("\n")
	case *ast.List:
		writeList(b, node, src, indent)
	case *ast.HTMLBlock:
		// Raw HTML is not rendered as text.
	case *east.Table:
		writeTable(b, node, src, indent)
	default:
		writeBlocks(b, n, src, indent)
	}
}

func writeCodeBlock(b *strings.Builder, lines *text.Segments, src []byte) {
	for i := 0; i < lines.Len(); i++ {
		seg := lines.At(i)
		b.Write(seg.Value(src))
	}
	b.WriteString("\n")
}

func writeList(b *strings.Builder, list *ast.List, src []byte, indent string) {
	ordered := list.IsOrdered()
	num := list.Start
	if num == 0 {
		num = 1
	}
	for item := list.FirstChild(); item != nil; item = item.NextSibling() {
		marker := "- "
		if ordered {
			marker = strconv.Itoa(num) + ". "
			num++
		}
		writeListItem(b, item, src, indent, marker)
	}
	b.WriteString("\n")
}

func writeListItem(b *strings.Builder, item ast.Node, src []byte, indent, marker string) {
	first := true
	for child := item.FirstChild(); child != nil; child = child.NextSibling() {
		switch c := child.(type) {
		case *ast.Paragraph, *ast.TextBlock:
			var inner strings.Builder
			writeInlines(&inner, c, src)
			lines := strings.Split(strings.TrimSpace(inner.String()), "\n")
			if first {
				b.WriteString(indent + marker + lines[0] + "\n")
				for _, l := range lines[1:] {
					b.WriteString(indent + strings.Repeat(" ", len(marker)) + l + "\n")
				}
				first = false
			} else {
				for _, l := range lines {
					b.WriteString(indent + "  " + l + "\n")
				}
			}
		case *ast.List:
			writeList(b, c, src, indent+"  ")
			first = false
		default:
			var inner strings.Builder
			writeBlock(&inner, c, src, "")
			for _, l := range strings.Split(strings.TrimRight(inner.String(), "\n"), "\n") {
				if l == "" {
					b.WriteString("\n")
					continue
				}
				if first {
					b.WriteString(indent + marker + l + "\n")
					first = false
				} else {
					b.WriteString(indent + "  " + l + "\n")
				}
			}
		}
	}
}

func writeTable(b *strings.Builder, table ast.Node, src []byte, indent string) {
	for row := table.FirstChild(); row != nil; row = row.NextSibling() {
		var cells []string
		for cell := row.FirstChild(); cell != nil; cell = cell.NextSibling() {
			var cb strings.Builder
			writeInlines(&cb, cell, src)
			cells = append(cells, strings.TrimSpace(cb.String()))
		}
		b.WriteString(indent + strings.Join(cells, " | ") + "\n")
	}
	b.WriteString("\n")
}

func writeInlines(b *strings.Builder, parent ast.Node, src []byte) {
	for n := parent.FirstChild(); n != nil; n = n.NextSibling() {
		switch node := n.(type) {
		case *ast.Text:
			b.Write(node.Text(src))
			if node.SoftLineBreak() {
				b.WriteByte(' ')
			}
			if node.HardLineBreak() {
				b.WriteByte('\n')
			}
		case *ast.String:
			b.Write(node.Value)
		case *ast.CodeSpan:
			writeInlines(b, node, src)
		case *ast.Link:
			var label strings.Builder
			writeInlines(&label, node, src)
			b.WriteString(label.String())
			dest := string(node.Destination)
			if dest != "" && dest != label.String() {
				b.WriteString(" (" + dest + ")")
			}
		case *ast.AutoLink:
			if node.AutoLinkType == ast.AutoLinkEmail {
				b.Write(node.Label(src))
			} else {
				b.Write(node.URL(src))
			}
		case *ast.Image:
			var alt strings.Builder
			writeInlines(&alt, node, src)
			if alt.Len() > 0 {
				b.WriteString(alt.String())
			}
			if dest := string(node.Destination); dest != "" {
				b.WriteString(" (" + dest + ")")
			}
		case *east.TaskCheckBox:
			if node.IsChecked {
				b.WriteString("[x] ")
			} else {
				b.WriteString("[ ] ")
			}
		case *ast.RawHTML:
			// Raw HTML is not rendered as text.
		default:
			writeInlines(b, node, src)
		}
	}
}
