package mailbox

import (
	"strings"
	"testing"
)

func TestSanitizeMailHTMLAttackSamples(t *testing.T) {
	raw := `<html><head><title>x</title><script>alert(1)</script></head><body>
<p onclick="alert(1)">你好 <b>世界</b></p>
<img src="https://tracker.example/pixel.gif" onerror="alert(1)" alt="追踪">
<a href="javascript:alert(1)">点我</a>
<a href="https://bank.example.com/login">银行</a>
<iframe src="https://evil.example"></iframe>
<form action="https://evil.example"><input name="pw"></form>
<div style="color:red;background:url(https://tracker.example/x);position:fixed;top:0">样式</div>
<svg><script>alert(1)</script></svg>
<img src="cid:inline1" alt="内联图">
<a href="java&#9;script:alert(1)">变形</a>
</body></html>`
	out := SanitizeMailHTML(raw, false)
	for _, bad := range []string{
		"<script", "alert(1)", "onclick", "onerror", "javascript:",
		"<iframe", "<form", "<input", "tracker.example", "<svg",
		"position:fixed", "url(",
	} {
		if strings.Contains(strings.ToLower(out), bad) {
			t.Errorf("sanitized output still contains %q:\n%s", bad, out)
		}
	}
	for _, want := range []string{"你好", "<b>世界</b>", "远程图片已拦截",
		`href="https://bank.example.com/login"`, `title="bank.example.com"`,
		"内联图", "color:red"} {
		if !strings.Contains(out, want) {
			t.Errorf("sanitized output missing %q:\n%s", want, out)
		}
	}
	// Allowed images load; scripts still never do.
	out = SanitizeMailHTML(raw, true)
	if !strings.Contains(out, `src="https://tracker.example/pixel.gif"`) {
		t.Errorf("allowed remote image not rendered:\n%s", out)
	}
	if strings.Contains(out, "onerror") || strings.Contains(out, "<script") {
		t.Errorf("allowed-images output still dangerous:\n%s", out)
	}
}

func TestRenderMailDocumentCSP(t *testing.T) {
	doc := RenderMailDocument(`<p>hi</p><script>alert(1)</script>`, "", false, false)
	if !strings.Contains(doc, "default-src 'none'") ||
		!strings.Contains(doc, "img-src data:;") ||
		strings.Contains(doc, "<script") {
		t.Errorf("document CSP/sanitize wrong:\n%s", doc)
	}
	doc = RenderMailDocument("", "纯文本 <b>不是标签</b>", false, true)
	if !strings.Contains(doc, "&lt;b&gt;") || !strings.Contains(doc, "#2b221a") {
		t.Errorf("plain text document wrong:\n%s", doc)
	}
	doc = RenderMailDocument(`<img src="https://x.example/a.png">`, "", true, false)
	if !strings.Contains(doc, "img-src data: https: http:") {
		t.Errorf("allowed images CSP wrong:\n%s", doc)
	}
}
