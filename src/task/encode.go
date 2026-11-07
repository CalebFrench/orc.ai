package task

import (
	"bytes"
	"fmt"

	"go.yaml.in/yaml/v4"
)

// Parse reads a task file into its header and body. A file with no frontmatter
// gives a zero Header and the whole file as the body, so a plain note is a valid
// task waiting for an id and an agent. Frontmatter that opens but never closes is
// an error.
func Parse(data []byte) (Header, []byte, error) {
	h := Header{}
	body, err := ParseFrontmatter(data, &h)
	if err != nil {
		return Header{}, nil, err
	}
	return h, body, nil
}

// Encode writes a task file: a frontmatter block, then the body verbatim. The
// body is not quoted, escaped, or reflowed, so Parse(Encode(h, body)) returns
// that same body and header.
func Encode(h Header, body []byte) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString("---\n")

	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2) // "history:\n  - ..." rather than v4's 4-space default
	if err := enc.Encode(h); err != nil {
		enc.Close()
		return nil, fmt.Errorf("task: encode %s: %w", h.ID, err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("task: encode %s: %w", h.ID, err)
	}

	if last := out.Bytes(); len(last) == 0 || last[len(last)-1] != '\n' {
		out.WriteByte('\n')
	}
	out.WriteString("---\n")
	out.Write(body)
	return out.Bytes(), nil
}
