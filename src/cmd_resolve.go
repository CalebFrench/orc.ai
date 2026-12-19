// This file is the one step between a task reference and a task file. Every
// command that names a task resolves its reference here and nowhere else, so
// every command accepts the same references - a full id, or a pattern with * -
// and says the same thing when a reference does not name exactly one task.
//
// The directories handed in are always one project's. A command has picked its project
// and split off any `<project>:` prefix before it gets here - see selectProject and
// project.refProject - so what reaches resolveOne is a bare reference and the mailbox of
// the project it belongs to, and "the same id is in two projects" is not a case this
// resolver can see, never mind report. The paths it prints in a refusal are absolute, so
// a refusal says which project was searched without needing a column for it.
package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/CalebFrench/task"
)

// resolveOne resolves ref against the given directories and hands back the one
// task it names, or the refusal. Zero matches and more than one are both
// "the reference did not name a task", and the message says which:
//
//   - zero says where the resolver looked, and when wrapping the ref in * -
//     *<ref>* - would have found exactly one task, it says that, so the next
//     attempt can type a reference that works;
//   - more than one lists every full id it matched, one per line, so the next
//     attempt can copy one of them.
//
// Neither case picks a winner; the list is the answer.
func resolveOne(directories []string, ref string, exts []string) (task.Match, error) {
	matches, err := task.Resolve(directories, ref, exts)
	if err != nil {
		return task.Match{}, err
	}
	looked := strings.Join(directories, ", ")
	switch len(matches) {
	case 0:
		msg := fmt.Sprintf("no task matches %q in %s", ref, looked)
		if m, pattern, ok := task.Suggest(directories, ref, exts); ok {
			msg += fmt.Sprintf("\n  %s matches %s", pattern, m.ID)
		}
		return task.Match{}, errors.New(msg)
	case 1:
		return matches[0], nil
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "multiple tasks match %q in %s:\n", ref, looked)
		for _, m := range matches {
			b.WriteString("  " + m.ID + "\n")
		}
		return task.Match{}, errors.New(strings.TrimRight(b.String(), "\n"))
	}
}

// stateRefusal is a command's answer to a task file in a state no command may
// act on: a draft is still being written by a person, a wip is running in a
// container, and a frozen is being edited this very moment. The states never
// stack, so one file wears at most one of them.
func stateRefusal(path string, exts []string) error {
	switch {
	case strings.HasSuffix(path, task.DraftSuffix):
		return fmt.Errorf("%s is still a draft", task.Stem(path, exts))
	case strings.HasSuffix(path, task.WIPSuffix):
		return fmt.Errorf("%s is running; stop the run first", task.Stem(path, exts))
	case strings.HasSuffix(path, task.FrozenSuffix):
		return fmt.Errorf("%s is being edited; try again", task.Stem(path, exts))
	}
	return nil
}
