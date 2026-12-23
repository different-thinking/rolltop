// File overview: Tests for the allowlist sanitizer behind quoted mail.

package web

import (
	"strings"
	"testing"

	nethtml "golang.org/x/net/html"
)

// The property that matters is read off a second parse, the way the editor
// reads the result: whatever the input was, nothing active may be in the tree.
func TestSanitizeComposeHTMLLeavesNothingActive(t *testing.T) {
	inputs := []string{
		`<ifra<meta>me srcdoc="x"></iframe>`,
		`<scr<script></script>ipt>x</script>`,
		`<scr<!-- -->ipt>x</script>`,
		`<svg><style><img title="</style><b onclick=x>">`,
		`<math><mtext><table><mglyph><style><!--</style><img title="--&gt;&lt;b onclick=x&gt;">`,
		`<img src=x onerror=x>`,
		`<img src="x"onerror="x">`,
		`<img/src/onerror=x>`,
		`<a href="java&#10;script:x">a</a>`,
		`<a href=" JAVASCRIPT:x">a</a>`,
		`<a href="data:text/html,x">a</a>`,
		`<img src="data:image/svg+xml,x">`,
		`<form action="/api/x"><button formaction="/api/y">go</button><input autofocus onfocus=x></form>`,
		`<noscript><p title="</noscript><b onclick=x>">`,
		`<textarea><b onclick=x></textarea>`,
		`<base href="https://example.test"><link rel=stylesheet href=x><meta http-equiv=refresh content=0>`,
		strings.Repeat("<div>", 2000) + `<b onclick=x>deep</b>`,
	}
	for _, input := range inputs {
		out := sanitizeComposeHTML(input)
		nodes, err := nethtml.Parse(strings.NewReader(out))
		if err != nil {
			t.Errorf("output does not parse: %v (%.80q)", err, out)
			continue
		}
		var walk func(*nethtml.Node)
		walk = func(node *nethtml.Node) {
			if node.Type == nethtml.ElementNode {
				switch node.Data {
				case "html", "head", "body":
				default:
					if !composeAllowedElements[node.Data] {
						t.Errorf("input %.60q left <%s>: %.200q", input, node.Data, out)
					}
				}
				for _, attr := range node.Attr {
					if strings.HasPrefix(attr.Key, "on") || attr.Key == "srcdoc" || attr.Key == "formaction" {
						t.Errorf("input %.60q left attribute %s", input, attr.Key)
					}
					if attr.Key == "href" || attr.Key == "src" {
						if scheme := urlScheme(attr.Val); scheme == "javascript" || scheme == "vbscript" || scheme == "data" {
							t.Errorf("input %.60q left %s=%q", input, attr.Key, attr.Val)
						}
					}
				}
			}
			for child := node.FirstChild; child != nil; child = child.NextSibling {
				walk(child)
			}
		}
		walk(nodes)
	}
}

func TestSanitizeComposeHTMLKeepsFormatting(t *testing.T) {
	input := `<div class="x" style="color: red"><p align="center">Hi <b>there</b> &amp; <font color="#333">you</font></p>` +
		`<table cellpadding="4"><tbody><tr><td colspan="2" bgcolor="#fff">cell</td></tr></tbody></table>` +
		`<img src="cid:logo" alt="Logo" width="20"/><a href="https://example.test/?a=1&amp;b=2">link</a></div>`
	if got := sanitizeComposeHTML(input); got != input {
		t.Fatalf("formatting changed:\n got %s\nwant %s", got, input)
	}
}

func TestSanitizeComposeHTMLKeepsTextNestedPastTheParserLimit(t *testing.T) {
	got := sanitizeComposeHTML(strings.Repeat("<div>", 5000) + "still <b>readable</b><script>code</script>")
	if !strings.Contains(got, "still") || !strings.Contains(got, "readable") || strings.Contains(got, "code") {
		t.Fatalf("deeply nested text = %.200q", got)
	}
}

// What counts as leaving Rolltop is what a browser makes of the address on a
// page served over https.
func TestLinksThatWouldOpenRolltopAreTakenOut(t *testing.T) {
	for link, leads := range map[string]bool{
		"https://example.test/a": false,
		"HTTP://example.test":    false,
		`https:\\example.test`:   false,
		"//example.test/a":       false,
		"mailto:a@example.test":  false,
		"#part":                  false,
		"":                       false,
		"/settings":              true,
		"settings":               true,
		"https:/settings":        true,
		"https:settings":         true,
		`https:\settings`:        true,
		" https:\t/settings":     true,
		"https: //example.test":  true,
		"ht tps://example.test":  true,
	} {
		if got := linkLeadsIntoApp(link); got != leads {
			t.Errorf("linkLeadsIntoApp(%q) = %v", link, got)
		}
		tag := `<a href="` + link + `">x</a>`
		if blocked := strings.Contains(neutralizeAppLinks(tag), "data-rolltop-unresolved-href"); blocked != leads {
			t.Errorf("mail link %q taken out = %v", link, blocked)
		}
		if blocked := strings.Contains(sanitizeComposeHTML(tag), `href="#"`); blocked != leads {
			t.Errorf("quoted link %q taken out = %v", link, blocked)
		}
	}
}
