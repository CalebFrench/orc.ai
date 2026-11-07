package main

import "testing"

func TestOneLine(t *testing.T) {
	cases := []struct{ in, want string }{
		{"plain", "plain"},
		{"two\nlines", `two\nlines`},
		{"tab\there", `tab\there`},
		{"cr\r\nlf", `cr\r\nlf`},
		{`back\slash`, `back\\slash`},
		{"nul\x00byte", `nul\x00byte`},
		{"del\x7fhere", `del\x7fhere`},
		{"c1\u0085next", `c1\u0085next`},
		{"unicode ✓ ok", "unicode ✓ ok"},
		{"quote \" stays", `quote " stays`},
	}
	for _, c := range cases {
		if got := oneLine(c.in); got != c.want {
			t.Errorf("oneLine(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
