// `task new` writes a ticket's text as well as its frontmatter. The text arrives
// from standard input when standard input is not a terminal, or from a file named
// with -body, and from nowhere at all when the line was typed at a keyboard - which
// is the case that must not change shape, because it is the case every draft written
// before this existed was written in.
//
// The unit-level tests here hand the reading function a reader, a terminal flag and
// a writer for the warning, which is what it asks about; the command-level ones run
// the whole line in a child copy of this binary with standard input attached, because
// `task new` ends with os.Exit and because whether its input is a terminal is a fact
// about a real file descriptor and not about a test's argument.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// unitBody is the text a unit test hands over, with the ticket's own shape: a title,
// a description, and nothing else - no Plan section, since half of what is under test
// is the command adding one.
const unitBody = "# fix the backup rotation\n\n## Description\n\ncron runs it twice.\n\n## Acceptance criteria\n\n- one run per night\n"

// TestTicketBodyTextFromStdin is the pipe: the text on a non-terminal standard input
// is the ticket's text, and the same text on a terminal is nothing at all, because
// reading a keyboard waits for a person who is not typing.
func TestTicketBodyTextFromStdin(t *testing.T) {
	var warn bytes.Buffer

	got, err := ticketBodyText("", strings.NewReader(unitBody), false, &warn)
	if err != nil {
		t.Fatalf("a piped body: %v", err)
	}
	if string(got) != unitBody {
		t.Errorf("the piped text was changed:\ngot  %q\nwant %q", got, unitBody)
	}
	if warn.Len() != 0 {
		t.Errorf("nothing to warn about, said: %s", warn.String())
	}

	// The same bytes on a terminal: today's template, which the caller asks for by
	// handing over no text, and the input is not read at all.
	got, err = ticketBodyText("", strings.NewReader(unitBody), true, &warn)
	if err != nil {
		t.Fatalf("a terminal with no body: %v", err)
	}
	if got != nil {
		t.Errorf("a terminal was read as a body: %q", got)
	}
}

// TestTicketBodyTextFromBodyFile is -body: the file's text on a terminal, which is
// how the flag is used from a keyboard, and from a pipe besides.
func TestTicketBodyTextFromBodyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ticket.md")
	if err := os.WriteFile(path, []byte(unitBody), 0o644); err != nil {
		t.Fatalf("write the body file: %v", err)
	}

	for _, tty := range []bool{true, false} {
		var warn bytes.Buffer
		got, err := ticketBodyText(path, strings.NewReader(""), tty, &warn)
		if err != nil {
			t.Fatalf("-body %s with tty=%v: %v", path, tty, err)
		}
		if string(got) != unitBody {
			t.Errorf("-body with tty=%v read %q, want the file verbatim", tty, got)
		}
	}

	// A file that is not there is a wrong command line, said with the flag that named
	// it, and not a draft written empty.
	var warn bytes.Buffer
	if _, err := ticketBodyText(filepath.Join(t.TempDir(), "absent.md"), nil, true, &warn); err == nil {
		t.Error("a -body file that does not exist was accepted")
	} else if !strings.Contains(err.Error(), "-body") || !strings.Contains(err.Error(), "absent.md") {
		t.Errorf("err = %v, want it to name -body and the file", err)
	}
}

// TestTicketBodyTextRefusesTwoSources is the stated rule: text from both -body and a
// pipe is refused, naming both, rather than one of them winning. One source is what a
// reader of the refusal has to be able to get to - so the message says which two.
//
// What is not two sources is what the rule is finished with: a -body whose file holds
// nothing says nothing, and so does an empty pipe, and either alone is one text.
func TestTicketBodyTextRefusesTwoSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ticket.md")
	if err := os.WriteFile(path, []byte(unitBody), 0o644); err != nil {
		t.Fatalf("write the body file: %v", err)
	}

	_, err := ticketBodyText(path, strings.NewReader("text from the pipe\n"), false, io.Discard)
	if err == nil {
		t.Fatal("-body and a pipe full of text were both read")
	}
	for _, want := range []string{"-body", path, "standard input"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to name %q", err, want)
		}
	}

	// One of the two empty is the other one, and no refusal.
	empty := filepath.Join(t.TempDir(), "empty.md")
	if err := os.WriteFile(empty, []byte("   \n"), 0o644); err != nil {
		t.Fatalf("write the empty body file: %v", err)
	}
	got, err := ticketBodyText(empty, strings.NewReader("from the pipe\n"), false, io.Discard)
	if err != nil {
		t.Fatalf("-body holding nothing beside a pipe: %v", err)
	}
	if string(got) != "from the pipe\n" {
		t.Errorf("got %q, want the pipe's text", got)
	}

	got, err = ticketBodyText(path, strings.NewReader("  \n\t\n"), false, io.Discard)
	if err != nil {
		t.Fatalf("a pipe holding nothing beside -body: %v", err)
	}
	if string(got) != unitBody {
		t.Errorf("got %q, want the file's text", got)
	}
}

// TestTicketBodyTextWithoutTextIsNoBody is the template's route: an empty input, or
// whitespace, is a caller that said nothing rather than a caller that said nothing in
// 37 kilobytes of space, and the draft it gets is today's.
func TestTicketBodyTextWithoutTextIsNoBody(t *testing.T) {
	for _, in := range []string{"", "\n", "   \n\n\t\n"} {
		got, err := ticketBodyText("", strings.NewReader(in), false, io.Discard)
		if err != nil {
			t.Fatalf("stdin %q: %v", in, err)
		}
		if got != nil {
			t.Errorf("stdin %q gave a body %q, want none", in, got)
		}
	}
}

// TestTicketBodyTextRefusesADashDashOpening is the frontmatter rule: a text whose
// first line is the delimiter would sit under the header this command writes as a
// second delimiter line, and the draft's shape would then be settled by whichever
// reader came to it. This program's own reader is not the one that trips - it
// closes the header at the header's own delimiter, which is what
// TestParseClosesTheHeaderAtItsOwnLine pins - so what is refused here is the
// ambiguity a draft would hand to everything else, not a mis-read that happens
// today. The refusal, and why it is a refusal rather than an escape, is
// ticketBodyText's.
//
// The exact line is what is refused, CR allowed for, because that is exactly what
// ParseFrontmatter reads as a delimiter: a rule wider than the parser would refuse a
// horizontal rule, and one narrower would let through the shape being refused.
func TestTicketBodyTextRefusesADashDashOpening(t *testing.T) {
	// The lone --- with no newline is refused for the reason in opensOnFrontmatter:
	// the Plan section goes under the text, so that line would have a newline after it
	// by the time anybody read the file.
	for _, text := range []string{"---\nid: coder\n", "---\r\nid: coder\r\n", "---\n", "---"} {
		for _, src := range []string{"stdin", "file"} {
			var path string
			in := io.Reader(strings.NewReader(text))
			if src == "file" {
				path = filepath.Join(t.TempDir(), "dash.md")
				if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
					t.Fatalf("write the body file: %v", err)
				}
				// A file source on a terminal, which is how -body is typed, so the
				// refusal can only have come from the file.
				in = strings.NewReader("")
			}
			_, err := ticketBodyText(path, in, path != "", io.Discard)
			if err == nil {
				t.Errorf("a %s opening %q was accepted", src, text)
				continue
			}
			for _, want := range []string{"---", "frontmatter"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("a %s opening %q: err = %v, want it to name %q", src, text, err, want)
				}
			}
		}
	}

	// Four dashes is a rule, a heading that mentions the delimiter is a heading, and
	// a text that merely has --- further down keeps its whole self: the first line is
	// the only one that could be mistaken for the file's own opener.
	for _, text := range []string{"----\n", "-- - x\n", "# --- the delimiter\n", "text\n---\nmore\n"} {
		got, err := ticketBodyText("", strings.NewReader(text), false, io.Discard)
		if err != nil {
			t.Errorf("a body opening %q was refused: %v", text, err)
			continue
		}
		if string(got) != text {
			t.Errorf("a body opening %q came back %q", text, got)
		}
	}
}

// TestTicketBodyTextWarnsOnALongBody is the length rule: a text past what a ticket
// sensibly runs to is written whole and complained about, on the warning writer and
// nowhere in the draft.
func TestTicketBodyTextWarnsOnALongBody(t *testing.T) {
	long := []byte(strings.Repeat("a line of a very long ticket\n", maxSaneTicketBytes/20+1))

	var warn bytes.Buffer
	got, err := ticketBodyText("", bytes.NewReader(long), false, &warn)
	if err != nil {
		t.Fatalf("a long body: %v", err)
	}
	if !bytes.Equal(got, long) {
		t.Errorf("the body was truncated: %d bytes back, %d given", len(got), len(long))
	}
	msg := warn.String()
	if !strings.Contains(msg, "warning") {
		t.Errorf("no warning on stderr:\n%s", msg)
	}
	for _, want := range []string{"standard input", fmt.Sprint(len(long)), fmt.Sprint(maxSaneTicketBytes)} {
		if !strings.Contains(msg, want) {
			t.Errorf("warning = %q, want it to name %q", msg, want)
		}
	}

	// The line itself is not past it: a body of exactly maxSaneTicketBytes, and one
	// byte under it, say nothing at all.
	for _, size := range []int{maxSaneTicketBytes - 1, maxSaneTicketBytes} {
		warn.Reset()
		if _, err := ticketBodyText("", bytes.NewReader(make([]byte, size)), false, &warn); err != nil {
			t.Fatalf("a body of %d bytes: %v", size, err)
		}
		if warn.Len() != 0 {
			t.Errorf("a body of %d bytes warned: %s", size, warn.String())
		}
	}
}

// TestStdinIsTerminal is the check that decides whether reading standard input waits
// for a person: a pipe and a regular file are not one, /dev/null is treated as one
// for the reason in the function, and a file that cannot be asked about is one too
// rather than an error.
func TestStdinIsTerminal(t *testing.T) {
	dir := t.TempDir()

	regular := filepath.Join(dir, "file")
	if err := os.WriteFile(regular, []byte("text\n"), 0o644); err != nil {
		t.Fatalf("write a regular file: %v", err)
	}
	f, err := os.Open(regular)
	if err != nil {
		t.Fatalf("open the regular file: %v", err)
	}
	defer f.Close()
	if stdinIsTerminal(f) {
		t.Error("a regular file is not a terminal")
	}

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer pr.Close()
	defer pw.Close()
	if stdinIsTerminal(pr) {
		t.Error("a pipe is not a terminal")
	}

	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatalf("open %s: %v", os.DevNull, err)
	}
	defer null.Close()
	if !stdinIsTerminal(null) {
		t.Errorf("%s read as not a terminal: the caller with no stdin at all is the one "+
			"that asked for the template, and reading it is not on offer", os.DevNull)
	}

	// An input that cannot be asked about is answered the same way: the alternative is
	// a command that fails on the question rather than writing the draft it was asked
	// for, and nothing was ever going to be read from it.
	gone, err := os.Open(regular)
	if err != nil {
		t.Fatalf("open the regular file again: %v", err)
	}
	if err := gone.Close(); err != nil {
		t.Fatalf("close it: %v", err)
	}
	if !stdinIsTerminal(gone) {
		t.Error("a descriptor that cannot be asked about read as one that can be read")
	}
}

// TestWriteTaskDraftBodyKeepsTheTextByteForByte is the draft: the frontmatter above
// the text, the Plan section below it, and nothing whatever changed in between - a
// CRLF ticket and a ticket in any alphabet come back as the bytes that went in.
func TestWriteTaskDraftBodyKeepsTheTextByteForByte(t *testing.T) {
	cfg := draftConfig(t)

	text := "# title\r\n\r\n## Description\r\n\r\nnaïve café — 日本語 ✅\r\n"
	path, err := writeTaskDraftBody(cfg, "keep-bytes-1a2b3c4d", "keep bytes", "human", 5, []byte(text))
	if err != nil {
		t.Fatalf("writeTaskDraftBody: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Contains(data, []byte(text)) {
		t.Errorf("the text is not in the file verbatim:\n%s", data)
	}
	if !bytes.HasSuffix(data, []byte(task.PlanSection)) {
		t.Errorf("the draft does not end with the Plan section:\n%s", data)
	}

	header, body, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the draft does not parse: %v", err)
	}
	if header.ID != "keep-bytes-1a2b3c4d" || header.Agent != "human" || header.Priority != 5 {
		t.Errorf("header = %+v, want the id, agent and priority the draft was written with", header)
	}
	if want := text + "\n" + task.PlanSection; string(body) != want {
		t.Errorf("body = %q, want the text and then the Plan section:\n%q", body, want)
	}

	// And the mailbox holds the draft alone: a published draft takes its editing name
	// with it, or every ticket written this way would leave behind a file claiming
	// somebody is editing it.
	if names := filesIn(t, cfg.Mailbox.Blocked); len(names) != 1 || names[0] != filepath.Base(path) {
		t.Errorf("%s holds %v after one draft was written, want the draft alone", cfg.Mailbox.Blocked, names)
	}
}

// TestWriteTaskDraftBodyPlansOnce: the section goes on the end because a run appends
// its results there, so a text that already carries one keeps that one rather than
// gaining a second place to write to.
func TestWriteTaskDraftBodyPlansOnce(t *testing.T) {
	cfg := draftConfig(t)

	path, err := writeTaskDraftBody(cfg, "plans-once-1a2b3c4d", "plans once", "human", 5,
		[]byte("# already planned\n\n## Plan\n\nmine first\n"))
	if err != nil {
		t.Fatalf("writeTaskDraftBody: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if n := strings.Count(string(data), task.PlanHeading); n != 1 {
		t.Errorf("%q appears %d times, want 1:\n%s", task.PlanHeading, n, data)
	}
	if !strings.Contains(string(data), "mine first") {
		t.Errorf("the caller's own Plan section was not kept:\n%s", data)
	}

	// A text without one gains one, with exactly one blank line between the caller's
	// last word and the heading, and nothing added above it but the frontmatter.
	path, err = writeTaskDraftBody(cfg, "needs-plan-1a2b3c4d", "needs plan", "human", 5, []byte("# no plan here"))
	if err != nil {
		t.Fatalf("writeTaskDraftBody: %v", err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if want := "# no plan here\n\n" + task.PlanSection; !bytes.HasSuffix(data, []byte(want)) {
		t.Errorf("the draft does not end with the caller's text, a blank line and the Plan section:\n%s\nwant the suffix:\n%s", data, want)
	}
	if n := bytes.Count(data, []byte("---\n")); n != 2 {
		t.Errorf("the file carries %d frontmatter delimiters, want the two the header is made of:\n%s", n, data)
	}
}

// TestWriteTaskDraftBodyCarriesAgentAndPriority is the flags reaching a draft written
// from somebody's text: -agent and -priority are the frontmatter's, and the body is
// no reason to ignore them.
func TestWriteTaskDraftBodyCarriesAgentAndPriority(t *testing.T) {
	cfg := draftConfig(t)

	path, err := writeTaskDraftBody(cfg, "routed-1a2b3c4d", "routed", "coder", 2, []byte(unitBody))
	if err != nil {
		t.Fatalf("writeTaskDraftBody: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the draft does not parse: %v", err)
	}
	if header.Agent != "coder" {
		t.Errorf("agent = %q, want coder", header.Agent)
	}
	if header.Priority != 2 {
		t.Errorf("priority = %d, want 2", header.Priority)
	}
	for _, want := range []string{"agent: coder", "priority: 2"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the file should say %q:\n%s", want, data)
		}
	}
}

// TestWriteTaskDraftBodyWithoutTextIsTodaysTemplate is the empty-text half of the
// rule, at the writer: a caller that hands over nothing, or nothing but space, gets
// the draft a keyboard gets - not an empty ticket, and not a ticket whose Plan section
// is the whole of it.
func TestWriteTaskDraftBodyWithoutTextIsTodaysTemplate(t *testing.T) {
	cfg := draftConfig(t)

	for name, text := range map[string][]byte{"empty": nil, "whitespace only": []byte("\n \t\n")} {
		id, draftName := "tpl-"+strings.ReplaceAll(name, " ", "-")+"-1a2b3c4d", "template"
		path, err := writeTaskDraftBody(cfg, id, draftName, "human", 5, text)
		if err != nil {
			t.Fatalf("writeTaskDraftBody (%s): %v", name, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read back: %v", err)
		}
		_, body, err := task.Parse(data)
		if err != nil {
			t.Fatalf("the draft does not parse: %v", err)
		}

		want, err := task.NewTicketBody(task.TicketData{
			ID: id, Name: draftName, Agent: "human", Priority: 5, Now: time.Now(),
		})
		if err != nil {
			t.Fatalf("NewTicketBody: %v", err)
		}
		if string(body) != string(want) {
			t.Errorf("%s text gave a body that is not the template:\ngot:\n%s\nwant:\n%s", name, body, want)
		}
	}
}

// TestWriteTaskDraftBodyLeavesNoDraftOnARefusedPublish is the halfway failure this
// command can actually be caught in: every byte is on disk under the editing name,
// and the publish - the one rename that makes it a draft - is refused, here by a
// draft already standing at that name. What has to be left is that other draft and
// nothing else: no half-written ticket, and no `.frozen` file nobody will ever
// publish, since a frozen name says its contents are being edited and nothing is.
func TestWriteTaskDraftBodyLeavesNoDraftOnARefusedPublish(t *testing.T) {
	cfg := draftConfig(t)

	const id = "collide-1a2b3c4d"
	mine, err := writeTaskDraft(cfg, id, "already here", "human", 5)
	if err != nil {
		t.Fatalf("write the first draft: %v", err)
	}
	before, err := os.ReadFile(mine)
	if err != nil {
		t.Fatalf("read the first draft: %v", err)
	}

	if _, err := writeTaskDraftBody(cfg, id, "second try", "coder", 1, []byte(unitBody)); err == nil {
		t.Fatal("a second draft at a name already taken was written")
	}

	names := filesIn(t, cfg.Mailbox.Blocked)
	if len(names) != 1 || names[0] != filepath.Base(mine) {
		t.Fatalf("%s holds %v, want the one draft that was there", cfg.Mailbox.Blocked, names)
	}
	after, err := os.ReadFile(mine)
	if err != nil {
		t.Fatalf("read the first draft again: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("the refusal rewrote the draft that was already there:\n%s", after)
	}
}

// TestWriteTaskDraftBodyLeavesNothingWhenTheDirectoryCannotBeMade is the failure
// before that one, where not even the editing name could be opened: a mailbox path
// that is a file rather than a directory. It is refused, and the refusal writes into
// neither - the mailbox's own name is the one thing a `task new` must leave alone.
func TestWriteTaskDraftBodyLeavesNothingWhenTheDirectoryCannotBeMade(t *testing.T) {
	root := t.TempDir()
	cfg := &OrcAiConfig{}
	*cfg = *draftConfig(t)
	cfg.Mailbox.Blocked = filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(cfg.Mailbox.Blocked, []byte("a file where a mailbox should be\n"), 0o644); err != nil {
		t.Fatalf("write the file: %v", err)
	}

	if path, err := writeTaskDraftBody(cfg, "nowhere-1a2b3c4d", "nowhere", "human", 5, []byte(unitBody)); err == nil {
		t.Fatalf("a draft was written at %s, inside a file", path)
	}

	data, err := os.ReadFile(cfg.Mailbox.Blocked)
	if err != nil {
		t.Fatalf("read the file back: %v", err)
	}
	if string(data) != "a file where a mailbox should be\n" {
		t.Errorf("the refusal changed the file: %q", data)
	}
}

// draftConfig is the config the writer tests run on: the defaults, in a temporary
// directory of the test's own, the way TestWriteTaskDraft reads them.
func draftConfig(t *testing.T) *OrcAiConfig {
	t.Helper()
	t.Chdir(t.TempDir())

	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	return cfg
}

// --- the command, run in a child with standard input attached ---

// newLineMailbox is one mailbox a child `task new` writes into: a project of its own
// (so the draft lands where the project's config says, wherever the child happens to
// stand), with the machine's config naming it.
type newLineMailbox struct {
	// root is the project directory, which is also where the child is started.
	root string
	// machineFile is what the line names with -config.
	machineFile string
	// blocked is the draft directory: the project's own tickets/blocked, made by the
	// fixture rather than by the command under test, so a refusal can be judged by
	// there being nothing in it.
	blocked string
}

func newNewLineMailbox(t *testing.T) newLineMailbox {
	t.Helper()

	pair := newProjectPair(t)
	return newLineMailbox{root: pair.alpha, machineFile: pair.machineFile, blocked: blockedOf(pair.alpha)}
}

// runTaskNew is one `task new` line in a child copy of this binary, started in the
// fixture with stdin attached. A child for two reasons: the command takes its
// refusals out with os.Exit, and whether its standard input is a terminal is a fact
// about the descriptor it was given - a pipe from the parent is not one, and no
// standard input at all is /dev/null, which is.
func (m newLineMailbox) runTaskNew(t *testing.T, stdin io.Reader, args ...string) childLine {
	t.Helper()

	line, err := json.Marshal(append([]string{"task", "new", "-config", m.machineFile}, args...))
	if err != nil {
		t.Fatalf("encode the command line: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), childDeadline)
	defer cancel()

	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+usageChildTest+"$", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), usageChildArgsEnv+"="+string(line), usageChildRootEnv+"="+m.root)
	cmd.Stdin = stdin

	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err = cmd.Run()
	if ctx.Err() != nil {
		t.Fatalf("the line %v was still running after %v:\nstdout %s\nstderr %s", args, childDeadline, out.String(), errOut.String())
	}

	got := childLine{stdout: out.String(), stderr: errOut.String(), returned: true}
	if err == nil {
		return got
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		t.Fatalf("run the child on %v: %v", args, err)
	}
	got.code = exit.ExitCode()
	return got
}

// draftPath is the file one successful line printed, with what is in it: the path is
// the command's whole stdout, so a test reads the draft the caller found rather than
// guessing at the random tail of the id.
func (m newLineMailbox) draftPath(t *testing.T, got childLine) (string, []byte) {
	t.Helper()

	path := strings.TrimSpace(got.stdout)
	if !filepath.IsAbs(path) {
		t.Fatalf("stdout = %q, want the path of the draft it wrote\nstderr %s", got.stdout, got.stderr)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the draft the line printed: %v", err)
	}
	return path, data
}

// TestTaskNewFromAPipeWritesTheTicket is the network caller's line: the text on
// standard input, no terminal anywhere, and a draft on the other end that says what
// was piped.
func TestTaskNewFromAPipeWritesTheTicket(t *testing.T) {
	m := newNewLineMailbox(t)

	got := m.runTaskNew(t, strings.NewReader(unitBody), "pipe-ticket")
	if got.code != 0 {
		t.Fatalf("task new with a piped body ended %d:\nstdout %s\nstderr %s", got.code, got.stdout, got.stderr)
	}

	path, data := m.draftPath(t, got)
	if filepath.Dir(path) != m.blocked {
		t.Errorf("the draft is at %s, want the mailbox %s", path, m.blocked)
	}
	if !bytes.Contains(data, []byte(unitBody)) {
		t.Errorf("the piped text is not in the draft verbatim:\n%s", data)
	}
	if !bytes.HasSuffix(data, []byte(task.PlanSection)) {
		t.Errorf("the draft does not end with the Plan section:\n%s", data)
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the draft does not parse: %v", err)
	}
	if header.ID != strings.TrimSuffix(filepath.Base(path), ".md.draft") {
		t.Errorf("the id %q and the file %s disagree", header.ID, filepath.Base(path))
	}
}

// TestTaskNewFromBodyFileRunsTheFlags is -body with -agent and -priority: the text
// from the file and the routing from the command line, in the one draft. The line is
// typed on a terminal in the sense that matters - the child has no standard input -
// so the flag is the only source, which is how it is used from a keyboard.
func TestTaskNewFromBodyFileRunsTheFlags(t *testing.T) {
	m := newNewLineMailbox(t)

	bodyPath := filepath.Join(t.TempDir(), "body.md")
	text := "# from a file\n\n## Description\n\nthe file said so\n"
	if err := os.WriteFile(bodyPath, []byte(text), 0o644); err != nil {
		t.Fatalf("write the body file: %v", err)
	}

	got := m.runTaskNew(t, nil, "-body", bodyPath, "-agent", "coder", "-priority", "2", "file-ticket")
	if got.code != 0 {
		t.Fatalf("task new -body ended %d:\nstdout %s\nstderr %s", got.code, got.stdout, got.stderr)
	}

	_, data := m.draftPath(t, got)
	for _, want := range []string{"agent: coder", "priority: 2", "the file said so"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the draft should contain %q:\n%s", want, data)
		}
	}
	header, body, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the draft does not parse: %v", err)
	}
	if header.Agent != "coder" || header.Priority != 2 {
		t.Errorf("header = %+v, want coder and 2", header)
	}
	if !strings.HasPrefix(string(body), text) || !strings.HasSuffix(string(body), task.PlanSection) {
		t.Errorf("body = %q, want the file's text and then the Plan section", body)
	}
}

// TestTaskNewOnATerminalWritesTodaysTemplate is the habit that must not have changed:
// a line at a keyboard, no body asked for, gets the template with its two _TBD
// sections - the same bytes the template renders, which is what makes a draft written
// by hand and a draft written by a command one shape.
func TestTaskNewOnATerminalWritesTodaysTemplate(t *testing.T) {
	m := newNewLineMailbox(t)

	// No standard input at all: the child gets /dev/null, which is the terminal-shaped
	// answer, and the one a person typing has.
	got := m.runTaskNew(t, nil, "keyboard-ticket")
	if got.code != 0 {
		t.Fatalf("task new at a terminal ended %d:\nstdout %s\nstderr %s", got.code, got.stdout, got.stderr)
	}
	_, data := m.draftPath(t, got)

	id := strings.TrimSuffix(filepath.Base(strings.TrimSpace(got.stdout)), ".md.draft")
	// mintedTail's match carries its own dash, so the name is the id with the match
	// taken off the end.
	name := strings.TrimSuffix(id, mintedTail.FindString(id))
	want, err := task.NewTicketBody(task.TicketData{
		ID: id, Name: name, Agent: defaultTaskAgent, Priority: defaultTaskPrio, Now: time.Now(),
	})
	if err != nil {
		t.Fatalf("NewTicketBody: %v", err)
	}

	_, body, err := task.Parse(data)
	if err != nil {
		t.Fatalf("the draft does not parse: %v", err)
	}
	if string(body) != string(want) {
		t.Errorf("the terminal's draft is not today's template:\ngot:\n%s\nwant:\n%s", body, want)
	}
}

// TestTaskNewRefusesABodyFromBothSources is the rule at the command line: nothing is
// written, and what is said names the two places the text came from.
func TestTaskNewRefusesABodyFromBothSources(t *testing.T) {
	m := newNewLineMailbox(t)

	bodyPath := filepath.Join(t.TempDir(), "body.md")
	if err := os.WriteFile(bodyPath, []byte(unitBody), 0o644); err != nil {
		t.Fatalf("write the body file: %v", err)
	}

	got := m.runTaskNew(t, strings.NewReader("from the pipe\n"), "-body", bodyPath, "two-source-ticket")
	if got.code != 2 {
		t.Errorf("the line ended %d, want the usage code 2:\nstdout %s\nstderr %s", got.code, got.stdout, got.stderr)
	}
	for _, want := range []string{"-body", bodyPath, "standard input"} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("stderr = %q, want it to name %q", got.stderr, want)
		}
	}
	if names := filesIn(t, m.blocked); len(names) != 0 {
		t.Errorf("the refusal wrote %v into %s", names, m.blocked)
	}
}

// TestTaskNewRefusesABodyOpeningOnFrontmatter is the same for the delimiter: refused
// at the line, with the reason and the remedy in what is said, and no draft to tidy
// up afterwards.
func TestTaskNewRefusesABodyOpeningOnFrontmatter(t *testing.T) {
	m := newNewLineMailbox(t)

	got := m.runTaskNew(t, strings.NewReader("---\nid: spoofed-00000000\nagent: nobody\n---\n\nthe ticket\n"), "spoof-ticket")
	if got.code != 2 {
		t.Errorf("the line ended %d, want 2:\nstdout %s\nstderr %s", got.code, got.stdout, got.stderr)
	}
	for _, want := range []string{"---", "frontmatter"} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("stderr = %q, want it to name %q", got.stderr, want)
		}
	}
	if names := filesIn(t, m.blocked); len(names) != 0 {
		t.Errorf("the refusal wrote %v into %s", names, m.blocked)
	}
}

// TestTaskNewWarnsOnABodyTooLongForATicket is the length rule end to end: the draft
// holds every byte of what was handed over, and the news that this is not a sane
// ticket is on stderr, where the caller reads it, rather than in the file.
func TestTaskNewWarnsOnABodyTooLongForATicket(t *testing.T) {
	m := newNewLineMailbox(t)

	long := strings.Repeat("one more line of an implausibly long ticket\n", maxSaneTicketBytes/44+1)
	bodyPath := filepath.Join(t.TempDir(), "long.md")
	if err := os.WriteFile(bodyPath, []byte(long), 0o644); err != nil {
		t.Fatalf("write the long body: %v", err)
	}

	got := m.runTaskNew(t, nil, "-body", bodyPath, "long-ticket")
	if got.code != 0 {
		t.Fatalf("a long body was refused (%d):\nstdout %s\nstderr %s", got.code, got.stdout, got.stderr)
	}
	if !strings.Contains(got.stderr, "warning") {
		t.Errorf("no warning on stderr:\n%s", got.stderr)
	}
	if !strings.Contains(got.stderr, fmt.Sprint(len(long))) {
		t.Errorf("the warning does not say how long the text is:\n%s", got.stderr)
	}

	_, data := m.draftPath(t, got)
	if !bytes.Contains(data, []byte(long)) {
		t.Errorf("the draft does not hold all %d bytes of the body", len(long))
	}
}

// TestTaskNewRefusesAnAbsentBodyFile keeps -body honest about the file it names: the
// ticket is not written from a path that is not there, and the failure is the flag's.
func TestTaskNewRefusesAnAbsentBodyFile(t *testing.T) {
	m := newNewLineMailbox(t)

	absent := filepath.Join(t.TempDir(), "absent.md")
	got := m.runTaskNew(t, nil, "-body", absent, "absent-ticket")
	if got.code != 2 {
		t.Errorf("the line ended %d, want 2:\nstdout %s\nstderr %s", got.code, got.stdout, got.stderr)
	}
	for _, want := range []string{"-body", absent} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("stderr = %q, want it to name %q", got.stderr, want)
		}
	}
	if names := filesIn(t, m.blocked); len(names) != 0 {
		t.Errorf("the refusal wrote %v into %s", names, m.blocked)
	}
}
