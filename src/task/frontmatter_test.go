package task

import (
	"strings"
	"testing"
)

type meta struct {
	ID   string `yaml:"id"`
	Step string `yaml:"step"`
}

func TestParseFrontmatter(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		wantBody string
		wantID   string
		wantErr  string
	}{
		{
			name:     "frontmatter and body",
			in:       "---\nid: task-7\nstep: plan\n---\nDo the thing.\n",
			wantBody: "Do the thing.\n",
			wantID:   "task-7",
		},
		{
			name:     "crlf",
			in:       "---\r\nid: task-8\r\n---\r\nbody\r\n",
			wantBody: "body\r\n",
			wantID:   "task-8",
		},
		{
			name:     "empty frontmatter",
			in:       "---\n---\nbody\n",
			wantBody: "body\n",
		},
		{
			name:     "no frontmatter",
			in:       "just a body\n---\nid: not frontmatter\n",
			wantBody: "just a body\n---\nid: not frontmatter\n",
		},
		{
			name:    "unterminated",
			in:      "---\nid: task-9\nno closing delimiter\n",
			wantErr: "missing closing ---",
		},
		{
			name:    "bad yaml",
			in:      "---\nid: [unclosed\n---\nbody\n",
			wantErr: "frontmatter:",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m meta
			body, err := ParseFrontmatter([]byte(tt.in), &m)

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want one containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if string(body) != tt.wantBody {
				t.Errorf("body = %q, want %q", body, tt.wantBody)
			}
			if m.ID != tt.wantID {
				t.Errorf("id = %q, want %q", m.ID, tt.wantID)
			}
		})
	}
}

// TestParseClosesTheHeaderAtItsOwnLine is which --- a header ends at: the first line
// after the opener, which is the header's own closing delimiter, and not one the
// body carries underneath it. A body that opens with --- therefore keeps its block,
// and the ticket is still routed by the header written above it - the fact `task
// new` leans on when it refuses such a body as an ambiguous shape rather than as a
// mis-read that happens. A --- further down a body is nothing but text, for the same
// reason.
func TestParseClosesTheHeaderAtItsOwnLine(t *testing.T) {
	header := Header{ID: "real-1a2b3c4d", Agent: "coder", Priority: 5}

	tests := []struct {
		name string
		body string
	}{
		{
			name: "a whole block posing as a header",
			body: "---\nid: spoofed-00000000\nagent: nobody\n---\n\nthe ticket\n",
		},
		{
			name: "the delimiter alone",
			body: "---\n",
		},
		{
			name: "the delimiter and prose",
			body: "---\nthe ticket\n",
		},
		{
			name: "crlf throughout",
			body: "---\r\nid: spoofed-00000000\r\nagent: nobody\r\n---\r\nthe ticket\r\n",
		},
		{
			name: "a rule further down",
			body: "the ticket\n\n---\n\nmore\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			data, err := Encode(header, []byte(tt.body))
			if err != nil {
				t.Fatalf("Encode: %v", err)
			}
			h, got, err := Parse(data)
			if err != nil {
				t.Fatalf("Parse: %v\nthe file:\n%s", err, data)
			}
			if h.ID != header.ID || h.Agent != header.Agent || h.Priority != header.Priority {
				t.Errorf("header = %+v, want the encoded one and not one the body posed as:\n%s", h, data)
			}
			if string(got) != tt.body {
				t.Errorf("body = %q, want %q", got, tt.body)
			}
		})
	}
}
