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
