package main

import (
	"strings"
	"testing"
)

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

// With showEvents on, every record says what it is before it says anything
// else - including the ones nothing renders - so a log can be read for where a
// run was when it stopped.
func TestRenderShowsEventTypesWhenAsked(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"turn_start"}`,
		`{"type":"message_end","message":{"role":"assistant","content":[{"type":"text","text":"hello"}]}}`,
		`{"type":"agent_settled"}`,
	}, "\n") + "\n"

	var quiet strings.Builder
	if err := render(strings.NewReader(stream), &quiet, false, false, "run", nil, nil); err != nil {
		t.Fatalf("render: %v", err)
	}
	if strings.Contains(quiet.String(), "turn_start") {
		t.Errorf("without showEvents the log should not name records:\n%s", quiet.String())
	}
	if !strings.Contains(quiet.String(), "hello") {
		t.Errorf("without showEvents the text should still be there:\n%s", quiet.String())
	}

	var noisy strings.Builder
	if err := render(strings.NewReader(stream), &noisy, false, true, "run", nil, nil); err != nil {
		t.Fatalf("render: %v", err)
	}
	for _, want := range []string{"[turn_start]", "[message_end]", "[agent_settled]", "hello"} {
		if !strings.Contains(noisy.String(), want) {
			t.Errorf("with showEvents the log should carry %q:\n%s", want, noisy.String())
		}
	}
}
