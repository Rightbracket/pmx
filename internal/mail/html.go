package mail

import (
	"strings"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// ShortLink is the length that link addresses are cut to by default. It
// keeps the host and the start of the path, which is what shows where a link
// goes; the rest of a marketing link is a tracking token that would use up
// the reader's body budget.
const ShortLink = 80

// HTMLToText renders HTML mail as plain text. Nothing is fetched: images
// become "[image: alt]" and a link shows its address next to its text, so the
// reader can see where it really goes (DESIGN.md §8). Addresses longer than
// maxLink characters are cut and end in "…"; maxLink <= 0 keeps them whole.
func HTMLToText(src string, maxLink int) string {
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return Clean(src)
	}
	c := converter{maxLink: maxLink}
	c.walk(doc)
	return Clean(c.b.String())
}

// HTMLToPreview renders HTML mail as plain text like HTMLToText, but leaves
// out link addresses and writes an image as its bare description: a preview
// is for telling what a message is about, and marketing links would use up
// most of it. `read` shows where links go.
func HTMLToPreview(src string) string {
	doc, err := html.Parse(strings.NewReader(src))
	if err != nil {
		return Clean(src)
	}
	c := converter{preview: true}
	c.walk(doc)
	return Clean(c.b.String())
}

type converter struct {
	b strings.Builder
	// pendingSpace is a collapsed run of whitespace not yet written.
	pendingSpace bool
	pre          int
	maxLink      int
	// preview writes a link's text without its address, and an image as its
	// description alone.
	preview bool
	// zeroFont is true inside an element whose inherited font size is zero.
	zeroFont bool
	lists    []int // one counter per open list; -1 for an unordered list
}

var skipped = map[atom.Atom]bool{
	atom.Script: true, atom.Style: true, atom.Head: true, atom.Title: true, atom.Noscript: true,
	atom.Template: true, atom.Iframe: true, atom.Object: true, atom.Svg: true, atom.Select: true,
}

var block = map[atom.Atom]bool{
	atom.P: true, atom.Div: true, atom.Section: true, atom.Article: true, atom.Header: true, atom.Footer: true,
	atom.Table: true, atom.Tr: true, atom.Ul: true, atom.Ol: true, atom.Blockquote: true, atom.Pre: true,
	atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true,
	atom.Address: true, atom.Figure: true, atom.Form: true, atom.Dl: true, atom.Dt: true, atom.Dd: true,
	atom.Center: true, atom.Main: true, atom.Nav: true, atom.Aside: true, atom.Hr: true,
}

func (c *converter) newline() {
	c.pendingSpace = false
	s := c.b.String()
	if s == "" || strings.HasSuffix(s, "\n") {
		return
	}
	c.b.WriteByte('\n')
}

func (c *converter) paragraph() {
	c.newline()
	if s := c.b.String(); s != "" && !strings.HasSuffix(s, "\n\n") {
		c.b.WriteByte('\n')
	}
}

func (c *converter) text(s string) {
	if c.zeroFont {
		return
	}
	if c.pre > 0 {
		c.b.WriteString(s)
		return
	}
	for _, f := range splitSpace(s) {
		if f == "" {
			c.pendingSpace = true
			continue
		}
		if c.pendingSpace {
			if t := c.b.String(); t != "" && !strings.HasSuffix(t, "\n") && !strings.HasSuffix(t, " ") {
				c.b.WriteByte(' ')
			}
			c.pendingSpace = false
		}
		c.b.WriteString(f)
	}
}

// splitSpace splits on whitespace runs, yielding "" for each run so the
// caller knows where spaces were.
func splitSpace(s string) []string {
	var out []string
	start := -1
	for i, r := range s {
		space := r == ' ' || r == '\n' || r == '\t' || r == '\r' || r == '\f' || r == 0x00A0
		if space {
			if start >= 0 {
				out = append(out, s[start:i])
				start = -1
			}
			if len(out) == 0 || out[len(out)-1] != "" {
				out = append(out, "")
			}
			continue
		}
		if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		out = append(out, s[start:])
	}
	return out
}

func attr(n *html.Node, name string) string {
	for _, a := range n.Attr {
		if a.Key == name {
			return strings.TrimSpace(a.Val)
		}
	}
	return ""
}

// styleOf returns an element's inline style declarations, lower-case and
// without spaces: {"display": "none", "font-size": "0px"}.
func styleOf(n *html.Node) map[string]string {
	out := map[string]string{}
	style := strings.ToLower(strings.Join(strings.Fields(attr(n, "style")), ""))
	for _, decl := range strings.Split(style, ";") {
		if k, v, ok := strings.Cut(decl, ":"); ok {
			out[k] = strings.TrimSuffix(v, "!important")
		}
	}
	return out
}

// hidden reports elements a mail client would not show. Hidden text is a
// common way to plant instructions for a model, so it is left out. This is a
// best effort on inline styles; the untrusted-content wrapper is the real
// defence.
func hidden(n *html.Node, style map[string]string) bool {
	for _, a := range n.Attr {
		if a.Key == "hidden" {
			return true
		}
	}
	return style["display"] == "none" || style["visibility"] == "hidden" || style["opacity"] == "0"
}

// zeroSize reports a font size of nothing. Layout tables set it on a
// container and their cells set a real size again, so it hides text only
// until a descendant overrides it.
func zeroSize(v string) bool {
	switch v {
	case "0", "0px", "0pt", "0em", "0rem", "0%":
		return true
	}
	return false
}

func (c *converter) children(n *html.Node) {
	for ch := n.FirstChild; ch != nil; ch = ch.NextSibling {
		c.walk(ch)
	}
}

func (c *converter) walk(n *html.Node) {
	switch n.Type {
	case html.TextNode:
		c.text(n.Data)
		return
	case html.CommentNode, html.DoctypeNode:
		return
	case html.DocumentNode:
		c.children(n)
		return
	}
	style := styleOf(n)
	if skipped[n.DataAtom] || hidden(n, style) {
		return
	}
	if size, ok := style["font-size"]; ok {
		was := c.zeroFont
		c.zeroFont = zeroSize(size)
		defer func() { c.zeroFont = was }()
	}
	switch n.DataAtom {
	case atom.Br:
		c.pendingSpace = false
		c.b.WriteByte('\n')
		return
	case atom.Hr:
		c.paragraph()
		c.b.WriteString("----")
		c.paragraph()
		return
	case atom.Img:
		switch alt := OneLine(attr(n, "alt")); {
		case alt == "":
		case c.preview:
			c.text(alt)
		default:
			c.text("[image: " + alt + "]")
		}
		return
	case atom.A:
		c.link(n)
		return
	case atom.Li:
		c.newline()
		c.b.WriteString(strings.Repeat("  ", max(len(c.lists)-1, 0)))
		if k := len(c.lists); k > 0 && c.lists[k-1] >= 0 {
			c.lists[k-1]++
			c.b.WriteString(itoa(c.lists[k-1]) + ". ")
		} else {
			c.b.WriteString("- ")
		}
		c.children(n)
		c.newline()
		return
	case atom.Td, atom.Th:
		c.children(n)
		// Cells of one row share a line, separated by a tab. Layout tables
		// with one cell per row still read as lines.
		if n.NextSibling != nil {
			c.pendingSpace = false
			if s := c.b.String(); s != "" && !strings.HasSuffix(s, "\n") {
				c.b.WriteByte('\t')
			}
		}
		return
	case atom.Ul, atom.Ol:
		start := -1
		if n.DataAtom == atom.Ol {
			start = 0
		}
		c.lists = append(c.lists, start)
		c.newline()
		c.children(n)
		c.lists = c.lists[:len(c.lists)-1]
		c.paragraph()
		return
	case atom.Pre:
		c.paragraph()
		c.pre++
		c.children(n)
		c.pre--
		c.paragraph()
		return
	case atom.Blockquote:
		c.paragraph()
		inner := converter{zeroFont: c.zeroFont, maxLink: c.maxLink}
		inner.children(n)
		for _, line := range strings.Split(Clean(inner.b.String()), "\n") {
			c.b.WriteString("> " + line + "\n")
		}
		c.paragraph()
		return
	}
	if block[n.DataAtom] {
		if isParagraph(n.DataAtom) {
			c.paragraph()
		} else {
			c.newline()
		}
		c.children(n)
		if isParagraph(n.DataAtom) {
			c.paragraph()
		} else {
			c.newline()
		}
		return
	}
	c.children(n)
}

func isParagraph(a atom.Atom) bool {
	switch a {
	case atom.P, atom.H1, atom.H2, atom.H3, atom.H4, atom.H5, atom.H6, atom.Table, atom.Dl, atom.Figure:
		return true
	}
	return false
}

// link writes "text (address)". The address is always shown unless the text
// already is the address, because link text is the sender's claim and the
// address is the fact.
func (c *converter) link(n *html.Node) {
	inner := converter{zeroFont: c.zeroFont, maxLink: c.maxLink, preview: c.preview}
	inner.children(n)
	text := OneLine(inner.b.String())
	if c.zeroFont {
		return
	}
	if c.preview {
		c.text(text)
		return
	}
	href := OneLine(attr(n, "href"))
	low := strings.ToLower(href)
	same := sameAddress(text, href)
	if c.maxLink > 0 {
		if cut, _, long := Window(href, 0, c.maxLink-1); long {
			href = cut + "…"
		}
	}
	switch {
	case href == "" || strings.HasPrefix(low, "#") || strings.HasPrefix(low, "javascript:"):
		c.text(text)
	case text == "":
		c.text("(" + href + ")")
	case same:
		c.text(href)
	default:
		c.text(text + " (" + href + ")")
	}
}

func sameAddress(text, href string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		for _, p := range []string{"mailto:", "https://", "http://", "www."} {
			s = strings.TrimPrefix(s, p)
		}
		return strings.TrimSuffix(s, "/")
	}
	return norm(text) == norm(href)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for n > 0 {
		d = append([]byte{byte('0' + n%10)}, d...)
		n /= 10
	}
	return string(d)
}
