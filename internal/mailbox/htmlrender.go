package mailbox

import (
	"html"
	"net/url"
	"strings"

	xhtml "golang.org/x/net/html"
)

// Mail HTML is an attack surface: it renders in a WebView only after
// this allowlist sanitizer, inside a document whose CSP forbids
// scripts and (unless the user allowed images for this message) all
// remote loads. The page itself is also Untrusted in mygo terms, so
// it cannot call Go methods even if something slips through.

// allowedTags render as-is; dropTags vanish with their content; every
// other tag is unwrapped (children kept, tag dropped).
var allowedTags = map[string]bool{
	"a": true, "abbr": true, "b": true, "blockquote": true, "br": true,
	"caption": true, "center": true, "cite": true, "code": true,
	"col": true, "colgroup": true, "dd": true, "del": true, "div": true,
	"dl": true, "dt": true, "em": true, "font": true, "h1": true,
	"h2": true, "h3": true, "h4": true, "h5": true, "h6": true,
	"hr": true, "i": true, "img": true, "ins": true, "li": true,
	"ol": true, "p": true, "pre": true, "q": true, "s": true,
	"small": true, "span": true, "strong": true, "sub": true,
	"sup": true, "table": true, "tbody": true, "td": true,
	"tfoot": true, "th": true, "thead": true, "tr": true, "u": true,
	"ul": true,
}

var dropTags = map[string]bool{
	"script": true, "style": true, "iframe": true, "frame": true,
	"frameset": true, "form": true, "input": true, "button": true,
	"select": true, "textarea": true, "object": true, "embed": true,
	"applet": true, "link": true, "meta": true, "base": true,
	"title": true, "head": true, "noscript": true, "template": true,
	"svg": true, "math": true, "video": true, "audio": true,
	"source": true, "track": true, "canvas": true, "map": true,
	"area": true, "details": true, "dialog": true, "menu": true,
}

// allowedAttrs per tag ("*" = every allowed tag). Event handlers,
// style expressions and anything URL-bearing outside a/img never pass.
var allowedAttrs = map[string]map[string]bool{
	"*":     {"align": true, "valign": true, "dir": true, "lang": true, "title": true, "class": true, "id": true},
	"a":     {"href": true, "name": true},
	"img":   {"src": true, "alt": true, "width": true, "height": true, "border": true},
	"table": {"border": true, "cellpadding": true, "cellspacing": true, "width": true, "bgcolor": true},
	"td":    {"colspan": true, "rowspan": true, "width": true, "height": true, "bgcolor": true, "nowrap": true},
	"th":    {"colspan": true, "rowspan": true, "width": true, "bgcolor": true},
	"col":   {"span": true, "width": true},
	"font":  {"color": true, "face": true, "size": true},
	"ol":    {"start": true, "type": true},
	"li":    {"value": true},
	"hr":    {"width": true, "size": true, "color": true},
	"div":   {"style": true},
	"span":  {"style": true},
	"p":     {"style": true},
	"td2":   {},
}

// SanitizeMailHTML rewrites untrusted mail HTML to the allowlist.
// Remote images (http/https/protocol-relative) are replaced with a
// placeholder unless allowImages; cid: inline images always become
// placeholders (bytes are not embedded). Links keep only
// http/https/mailto hrefs and gain a title with the real domain.
func SanitizeMailHTML(raw string, allowImages bool) string {
	doc, err := xhtml.Parse(strings.NewReader(raw))
	if err != nil {
		return "<pre>" + html.EscapeString(raw) + "</pre>"
	}
	var body *xhtml.Node
	var find func(n *xhtml.Node)
	find = func(n *xhtml.Node) {
		if n.Type == xhtml.ElementNode && n.Data == "body" {
			body = n
			return
		}
		for c := n.FirstChild; c != nil && body == nil; c = c.NextSibling {
			find(c)
		}
	}
	find(doc)
	if body == nil {
		return ""
	}
	var b strings.Builder
	for c := body.FirstChild; c != nil; c = c.NextSibling {
		renderNode(&b, c, allowImages)
	}
	return b.String()
}

func renderNode(b *strings.Builder, n *xhtml.Node, allowImages bool) {
	switch n.Type {
	case xhtml.TextNode:
		b.WriteString(html.EscapeString(n.Data))
		return
	case xhtml.ElementNode:
	default:
		return // comments, doctypes: gone
	}
	tag := strings.ToLower(n.Data)
	if dropTags[tag] {
		return
	}
	if !allowedTags[tag] {
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			renderNode(b, c, allowImages)
		}
		return
	}
	if tag == "img" {
		renderImg(b, n, allowImages)
		return
	}
	b.WriteByte('<')
	b.WriteString(tag)
	writeAttrs(b, tag, n)
	b.WriteByte('>')
	if tag == "br" || tag == "hr" || tag == "col" {
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		renderNode(b, c, allowImages)
	}
	b.WriteString("</")
	b.WriteString(tag)
	b.WriteByte('>')
}

func renderImg(b *strings.Builder, n *xhtml.Node, allowImages bool) {
	src, alt := attr(n, "src"), attr(n, "alt")
	remote := isRemoteURL(src)
	if src == "" || strings.HasPrefix(strings.ToLower(src), "cid:") ||
		(remote && !allowImages) || (!remote && !strings.HasPrefix(strings.ToLower(src), "data:image/")) {
		label := alt
		if label == "" {
			label = "图片"
		}
		b.WriteString(`<span class="mp-img-blocked">[`)
		b.WriteString(html.EscapeString(label))
		if remote {
			b.WriteString(" · 远程图片已拦截")
		}
		b.WriteString(`]</span>`)
		return
	}
	b.WriteString(`<img src="`)
	b.WriteString(html.EscapeString(src))
	b.WriteString(`" alt="`)
	b.WriteString(html.EscapeString(alt))
	b.WriteString(`"`)
	for _, k := range []string{"width", "height"} {
		if v := attr(n, k); v != "" && isDimension(v) {
			b.WriteString(" " + k + `="` + html.EscapeString(v) + `"`)
		}
	}
	b.WriteString(` referrerpolicy="no-referrer">`)
}

func writeAttrs(b *strings.Builder, tag string, n *xhtml.Node) {
	allowed := allowedAttrs[tag]
	for _, a := range n.Attr {
		key := strings.ToLower(a.Key)
		if strings.HasPrefix(key, "on") || key == "srcset" || key == "background" ||
			key == "poster" || key == "formaction" || key == "xlink:href" {
			continue
		}
		if !allowedAttrs["*"][key] && !allowed[key] {
			continue
		}
		val := a.Val
		switch {
		case tag == "a" && key == "href":
			if !safeLinkHref(val) {
				continue
			}
		case key == "style":
			val = sanitizeStyle(val)
			if val == "" {
				continue
			}
		case key == "bgcolor" || key == "color":
			if !isColor(val) {
				continue
			}
		}
		b.WriteByte(' ')
		b.WriteString(key)
		b.WriteString(`="`)
		b.WriteString(html.EscapeString(val))
		b.WriteByte('"')
	}
	if tag == "a" {
		if href := attr(n, "href"); safeLinkHref(href) {
			if u, err := url.Parse(href); err == nil && u.Hostname() != "" {
				b.WriteString(` title="`)
				b.WriteString(html.EscapeString(u.Hostname()))
				b.WriteByte('"')
			}
			b.WriteString(` rel="noopener noreferrer"`)
		}
	}
}

// sanitizeStyle keeps inert declarations only: anything that can load
// a resource or run script (url(, expression(, javascript:, behavior,
// -moz-binding, position:fixed overlays) drops the declaration.
func sanitizeStyle(style string) string {
	var keep []string
	for _, decl := range strings.Split(style, ";") {
		prop, val, ok := strings.Cut(decl, ":")
		if !ok {
			continue
		}
		prop = strings.ToLower(strings.TrimSpace(prop))
		val = strings.TrimSpace(val)
		lower := strings.ToLower(val)
		if strings.Contains(lower, "url(") || strings.Contains(lower, "expression(") ||
			strings.Contains(lower, "javascript:") || strings.Contains(lower, "behavior") ||
			strings.Contains(lower, "-moz-binding") || strings.Contains(lower, "position") && strings.Contains(lower, "fixed") {
			continue
		}
		switch prop {
		case "color", "background-color", "font-size", "font-family", "font-weight",
			"font-style", "text-align", "text-decoration", "line-height",
			"margin", "margin-top", "margin-bottom", "margin-left", "margin-right",
			"padding", "padding-top", "padding-bottom", "padding-left", "padding-right",
			"border", "border-top", "border-bottom", "border-left", "border-right",
			"width", "max-width", "height", "display", "vertical-align",
			"letter-spacing", "white-space", "word-break":
			keep = append(keep, prop+":"+val)
		}
	}
	return strings.Join(keep, ";")
}

func attr(n *xhtml.Node, key string) string {
	for _, a := range n.Attr {
		if strings.EqualFold(a.Key, key) {
			return a.Val
		}
	}
	return ""
}

func isRemoteURL(src string) bool {
	s := strings.ToLower(strings.TrimSpace(src))
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") ||
		strings.HasPrefix(s, "//")
}

func safeLinkHref(href string) bool {
	s := strings.ToLower(strings.TrimSpace(href))
	// Browsers ignore embedded tabs/newlines in schemes; strip them
	// before deciding so "java\tscript:" cannot sneak through.
	s = strings.NewReplacer("\t", "", "\n", "", "\r", "", " ", "").Replace(s)
	return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") ||
		strings.HasPrefix(s, "mailto:") || strings.HasPrefix(s, "#")
}

func isDimension(v string) bool {
	for _, r := range v {
		if (r < '0' || r > '9') && r != '%' && r != '.' {
			return false
		}
	}
	return v != ""
}

func isColor(v string) bool {
	if strings.HasPrefix(v, "#") {
		if len(v) != 4 && len(v) != 7 {
			return false
		}
		for _, r := range v[1:] {
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
				return false
			}
		}
		return true
	}
	for _, r := range v {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return false
		}
	}
	return v != ""
}

// RenderMailDocument wraps sanitized mail HTML (or escaped plain
// text) in a full document for the WebView: CSP forbids scripts and,
// unless images were allowed for this message, every remote load.
func RenderMailDocument(bodyHTML, bodyText string, allowImages, dark bool) string {
	imgSrc := "data:"
	if allowImages {
		imgSrc = "data: https: http:"
	}
	bg, fg, muted, link := "#fffdf8", "#2b2118", "#8a7a68", "#c0562f"
	if dark {
		bg, fg, muted, link = "#2b221a", "#f0e6d8", "#b3a08a", "#e0784a"
	}
	var inner string
	if strings.TrimSpace(bodyHTML) != "" {
		inner = SanitizeMailHTML(bodyHTML, allowImages)
	} else {
		inner = `<pre class="mp-text">` + html.EscapeString(bodyText) + `</pre>`
	}
	return `<!doctype html><html><head><meta charset="utf-8">` +
		`<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src ` + imgSrc +
		`; style-src 'unsafe-inline'; font-src data:; base-uri 'none'; form-action 'none'">` +
		`<style>body{margin:0;padding:4px 2px;background:` + bg + `;color:` + fg +
		`;font:14px/1.75 -apple-system,"PingFang SC","Microsoft YaHei",sans-serif;word-break:break-word}` +
		`a{color:` + link + `}img{max-width:100%;height:auto}table{max-width:100%}` +
		`.mp-text{white-space:pre-wrap;font:inherit;margin:0}` +
		`.mp-img-blocked{display:inline-block;padding:2px 8px;border:1px dashed ` + muted +
		`;border-radius:6px;color:` + muted + `;font-size:12px}</style></head><body>` +
		inner + `</body></html>`
}
