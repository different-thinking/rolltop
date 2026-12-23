package cssref

import (
	"slices"
	"strings"
	"testing"
)

func TestEachReadsCSSAsABrowserDoes(t *testing.T) {
	const a = "https://a.test/p"
	for css, want := range map[string][]string{
		`background:url(https://a.test/p)`:                         {a},
		`background:URL( "https://a.test/p" )`:                     {a},
		`background:url(https://a.test/p`:                          {a},
		`background:url("https://a.test/p`:                         {a},
		`background:\75 rl(https://a.test/p)`:                      {a},
		`background:url(\68ttps:\2f/a.test/p)`:                     {a},
		"background:url('https://a.t\\\nest/p')":                   {a},
		`background:image-set("https://a.test/p" 1x, "q")`:         {a, "q"},
		`background:-webkit-image-set(url(q) 1x)`:                  {"q"},
		`@import "https://a.test/p" screen;`:                       {a},
		`@\69mport/**/'q';`:                                        {"q"},
		`--a:"https://a.test/p";background:image-set(var(--a) 1x)`: {a},
		`--a:"\\\\a.test/p"`:                                       {`\\a.test/p`},
		`p::before{content:image-set("q" 1x)}`:                     {"q"},
		`p::before{content:var(--a,"https://a.test/p")}`:           {a},
		// What stands in one token cannot open another.
		`--a:url(/*);background:url(https://a.test/p);--b:*/)`: {"/*", a},
		`--a:#url(');background:url(https://a.test/p);--b:')`:  {},
		`--a:1url(');background:url(https://a.test/p);--b:')`:  {},
		`<!--url(https://a.test/p)`:                            {a},
		`--a:url(a b);background:url(https://a.test/p)`:        {a},
		"--a:'\n;background:url(https://a.test/p)":             {a},
		// These load nothing.
		`/* url(https://a.test/p) */ color:red`:  {},
		`p::before{content:"https://a.test/p"}`:  {},
		`a[href^="https://a.test/p"]{color:red}`: {},
		`font-family:"Open Sans";curl(x)`:        {},
		`background:url(a"b)`:                    {},
		`\`:                                      {},
	} {
		got := []string{}
		Each(css, func(address string) { got = append(got, address) })
		if !slices.Equal(got, want) {
			t.Errorf("%s\n got %q\nwant %q", css, got, want)
		}
	}
}

func TestRewriteLeavesNothingBehind(t *testing.T) {
	for css, want := range map[string][2]string{
		`a:url("x") b`:              {`a:url(/r) b`, `a:none b`},
		`a:image-set('x' 1x)`:       {`a:image-set("/r" 1x)`, `a:image-set("" 1x)`},
		`@import 'x' screen;p{a:b}`: {`@import "/r" screen;p{a:b}`, `@import none screen;p{a:b}`},
		`a:url("x" m())`:            {`a:url("/r" m())`, `a:url("" m())`},
		`a:b`:                       {`a:b`, `a:b`},
	} {
		for i, with := range []string{"/r", ""} {
			if got := Rewrite(css, func(string) (string, bool) { return with, true }); got != want[i] {
				t.Errorf("%s with %q => %s, want %s", css, with, got, want[i])
			}
		}
	}
	// What is written in reads back as itself and ends nothing around it.
	const odd = "a)b'c\"d\\e</style>\n f"
	for _, css := range []string{`a:url(x)`, `a:image-set("x")`} {
		got := Rewrite(css, func(string) (string, bool) { return odd, true })
		Each(got, func(address string) {
			if address != odd {
				t.Errorf("%s reads back as %q", got, address)
			}
		})
		if strings.ContainsAny(got, "<\n") {
			t.Errorf("%s ends the element around it", got)
		}
	}
}

func FuzzRewrite(f *testing.F) {
	for _, seed := range []string{`a:url(x)`, `@import "x"`, `\`, `'`, `url("x" y`, `--a:1e+url(`, `a:image-set('x'`} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, css string) {
		if got := Rewrite(css, func(string) (string, bool) { return "", false }); got != css {
			t.Fatalf("%q was changed to %q", css, got)
		}
		out := Rewrite(css, func(string) (string, bool) { return "", true })
		Each(out, func(address string) {
			if address != "" {
				t.Fatalf("%q still names %q after %q", out, address, css)
			}
		})
	})
}
