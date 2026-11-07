package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/CalebFrench/task"
)

// New tasks start life as drafts, which the watcher never picks up: a task only
// becomes work when `task send` moves it to the active directory.
const (
	defaultTaskAgent = "human"
	defaultTaskPrio  = 5
)

const taskUsage = `Usage:
  orc.ai task new [-config file] [-agent name] [-priority n] <name>
  orc.ai task send [-config file] <id> <agent>
  orc.ai task help

new    create <id>.md.draft in the mailbox's blocked directory and print its
       path, where <id> is the name plus 8 random hex chars
send   set the task's agent, then move it into the mailbox's active directory,
       which hands it to that agent. <id> may be the task name, its full id, or
       its filename, as long as it is unique among the blocked tasks.

Flags:
  -config path       config file, for the mailbox directories (default ./config.yaml)
  -agent string      first agent to run it (default "human")
  -priority int      priority, 1 is highest (default 5)
`

// runTask is the "task" subcommand: file-level operations on tasks.
func runTask(args []string) {
	if len(args) == 0 {
		fmt.Fprint(os.Stderr, taskUsage)
		os.Exit(2)
	}

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help":
		fmt.Print(taskUsage)
	case "new":
		taskNew(rest)
	case "send":
		taskSend(rest)
	default:
		fmt.Fprintf(os.Stderr, "orc.ai task: unknown command %q\n\n", cmd)
		fmt.Fprint(os.Stderr, taskUsage)
		os.Exit(2)
	}
}

// taskNew creates one task draft from a name.
func taskNew(args []string) {
	fs := flag.NewFlagSet("orc.ai task new", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	agent := fs.String("agent", defaultTaskAgent, "first agent to run it")
	priority := fs.Int("priority", defaultTaskPrio, "priority, 1 is highest")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	// Accept an unquoted name: `task new login crash` == `task new "login crash"`.
	name := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if name == "" {
		fmt.Fprintln(os.Stderr, "orc.ai task new: a name is required")
		fs.Usage()
		os.Exit(2)
	}

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	id, err := newTaskID(name)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task new: %v\n", err)
		os.Exit(2)
	}

	path, err := writeTaskDraft(cfg, id, name, *agent, *priority)
	if err != nil {
		log.Fatalf("orc.ai task new: %v", err)
	}
	fmt.Println(path) // stdout, so it can be used in a shell substitution
}

// taskSend hands a blocked task to an agent.
func taskSend(args []string) {
	fs := flag.NewFlagSet("orc.ai task send", flag.ExitOnError)
	cfgPath := fs.String("config", "", "config file")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	if fs.NArg() != 2 {
		fmt.Fprintln(os.Stderr, "orc.ai task send: needs a task and an agent")
		fs.Usage()
		os.Exit(2)
	}
	ref, agent := fs.Arg(0), fs.Arg(1)

	cfg, err := loadConfig(*cfgPath)
	if err != nil {
		log.Fatal(err)
	}

	from, err := task.Resolve(cfg.Mailbox.Blocked, ref)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task send: %v\n", err)
		os.Exit(2)
	}
	switch {
	case strings.HasSuffix(from, task.DraftSuffix):
		fmt.Fprintf(os.Stderr, "orc.ai task send: %s is still a draft; rename it to %s to send it\n",
			filepath.Base(from), task.Stem(from)+task.MarkdownSuffix)
		os.Exit(2)
	case strings.HasSuffix(from, task.WIPSuffix):
		fmt.Fprintf(os.Stderr, "orc.ai task send: %s is running; stop it first\n", task.Stem(from))
		os.Exit(2)
	}

	// Freeze first: the header changes on the way in, already inside the watched
	// directory, and the unfreeze is the one event that starts the run. Nothing is
	// ever rewritten while it sits where a person is working.
	frozen, err := freeze(from, cfg.Mailbox.Active, "")
	if err != nil {
		log.Fatalf("orc.ai task send: %v", err)
	}

	if err := setTaskAgent(frozen, agent); err != nil {
		log.Fatalf("orc.ai task send: %v\n%s is frozen; fix it by hand, or move it back to %s",
			err, frozen, cfg.Mailbox.Blocked)
	}

	to, err := unfreeze(frozen, plainName(frozen))
	if err != nil {
		log.Fatalf("orc.ai task send: %v\n%s is frozen; rename it to start the run", err, frozen)
	}
	fmt.Println(to)
}

// setTaskAgent rewrites a task file in place with a new agent. The body is
// copied verbatim, as is the rest of the header.
func setTaskAgent(path, agent string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	header, body, err := task.Parse(data)
	if err != nil {
		return err
	}
	header.Agent = agent

	out, err := task.Encode(header, body)
	if err != nil {
		return err
	}
	return os.WriteFile(path, out, 0o644)
}

// newTaskID is the name's slug plus 8 random hex chars. That string is both the
// task ID and the file's basename.
func newTaskID(name string) (string, error) {
	slug, err := task.Slug(name)
	if err != nil {
		return "", err
	}

	var b [4]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return slug + "-" + hex.EncodeToString(b[:]), nil
}

// writeTaskDraft writes <id>.md.draft in the configured blocked directory. It
// refuses to overwrite a file, which should only happen if the random suffix
// collides.
func writeTaskDraft(cfg *OrcAiConfig, id, name, agent string, priority int) (string, error) {
	dir := cfg.Mailbox.Blocked
	path := filepath.Join(dir, id+task.MarkdownSuffix+task.DraftSuffix)

	body, err := task.NewTicketBody(task.TicketData{
		ID:       id,
		Name:     name,
		Agent:    agent,
		Priority: priority,
		Now:      time.Now(),
	})
	if err != nil {
		return "", err
	}

	data, err := task.Encode(task.Header{ID: id, Agent: agent, Priority: priority}, body)
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return "", fmt.Errorf("%s already exists", path)
		}
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return path, nil
}
