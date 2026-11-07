// Package task deals with task files: the markdown that lands in the mailbox,
// its frontmatter, and the state a task moves through.
package task

import (
	"errors"
	"fmt"
	"strings"

	"go.yaml.in/yaml/v4"
)

// ParseFrontmatter splits YAML frontmatter off the top of a task file and
// decodes it into out, returning the remaining body. A file with no leading
// "---" line has no frontmatter: out is left untouched and data is returned
// unchanged. A file that opens frontmatter but never closes it is an error.
func ParseFrontmatter(data []byte, out any) (body []byte, err error) {
	const delim = "---"
	s := string(data)

	// must start with "---" on the first line
	if !strings.HasPrefix(s, delim+"\n") && !strings.HasPrefix(s, delim+"\r\n") {
		return data, nil // no frontmatter
	}
	rest := s[strings.IndexByte(s, '\n')+1:]

	// find the closing "---" on its own line
	end := -1
	for i := 0; i < len(rest); {
		j := strings.IndexByte(rest[i:], '\n')
		line := rest[i:]
		if j >= 0 {
			line = rest[i : i+j]
		}
		if strings.TrimRight(line, "\r") == delim {
			end = i
			if j >= 0 {
				body = []byte(rest[i+j+1:])
			}
			break
		}
		if j < 0 {
			break
		}
		i += j + 1
	}
	if end < 0 {
		return nil, errors.New("frontmatter: missing closing ---")
	}

	if err := yaml.Unmarshal([]byte(rest[:end]), out); err != nil {
		return nil, fmt.Errorf("frontmatter: %w", err)
	}
	return body, nil
}
