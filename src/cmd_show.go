// This file is `task show`: the ticket a reference names, printed whole - the
// frontmatter that matters, the body, and every submission the runs appended.
//
// The command reads and writes nothing. It is the reading half the mailbox
// never had: a person with a reference in hand and a ticket in some state -
// a draft, a queued file, a .wip a run is holding - wants the ticket and what
// has come back to it without catting a file and working out where the ticket
// stops and the reports start, and wants it without a line that could freeze
// an editable file or count as a write racing a claim. `approve`, `complete`
// and `watch` all have `task show` to be run against before they are trusted
// to be run; that is the reason it reads the in-flight .wip name too, which is
// the state a person most asks about and the name nobody would type.
//
// A submission is what appendResults wrote, and it is read back by the shape
// that writer promised - a `---` line, a blank line, and a heading naming the
// stage and the run. Nothing in the body is treated as a submission unless its
// heading parses as one, because a ticket's own prose is allowed a `---` line
// (a horizontal rule, a fenced diff) and treating one as a submission would
// cut the ticket's text at the wrong place and print the rest of it as a
// report no run wrote.
//
// The time a submission carries is the end of its run as the ticket's history
// records it: a submission is placed when the run that wrote it ends, and the
// history is the only thing on the file that says when that was. A submission
// whose run the history does not carry prints with no time rather than a
// guess, and -json gives it a null, so the absence is readable as itself.
//
// -json is this program's first machine-readable output, so the shape here is
// the shape the next one follows: one object, keys in snake_case, arrays for
// dependencies and submissions even when empty so a caller never has to tell
// "none" from "field missing", and a null for the one value that can genuinely
// be absent. Prose stays the default: it is what a person at a terminal reads,
// and a caller that wants bytes to parse says so with the flag.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/CalebFrench/task"
)

// taskShow is `orc.ai task show`: resolve one reference the way every other
// task command resolves it, read the ticket, print it. The exit code is 0 when
// a ticket was printed; 1 when the reference matched nothing or more than one
// task, the ticket could not be read, or the print could not be written out,
// with the reason named on stderr; 2 for a usage error, which is what the flag
// set and the missing argument give.
func taskShow(args []string) {
	if len(args) > 0 && args[0] == "help" {
		fmt.Print(taskUsage)
		return
	}

	fs := flag.NewFlagSet("orc.ai task show", flag.ExitOnError)
	machineFile, projectDir := projectFlags(fs)
	asJSON := fs.Bool("json", false, "print the ticket as one machine-readable JSON object instead of prose")
	fs.Usage = func() { fmt.Fprint(os.Stderr, taskUsage) }
	fs.Parse(args)

	if fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "orc.ai task show: needs a task reference")
		fs.Usage()
		os.Exit(2)
	}

	sel, err := selectProject(*machineFile, *projectDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task show: %v\n", err)
		os.Exit(2)
	}
	proj, ref, err := sel.refProject(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task show: %v\n", err)
		os.Exit(2)
	}

	code, err := showTask(proj.cfg, ref, *asJSON, os.Stdout)
	if err != nil {
		fmt.Fprintf(os.Stderr, "orc.ai task show: %v\n", err)
		os.Exit(code)
	}
}

// showTask is the command's work apart from the process: read the one task the
// reference names, from any state it is in, and print it to out.
//
// The code is 0 only when the whole ticket reached out. A ticket that could not
// be read and a print that stopped half-way out are both 1 with the reason: a
// caller over a network decides from the code, and 0 beside half an object
// tells it the ticket arrived when the bytes say it did not.
//
// The directories are the three a ticket can sit in, in the order `task remove`
// reads them: a draft and a claimed .wip are in blocked and active, and a
// ticket somebody wants to re-read after it landed is in complete. resolveOne
// does the matching, so a reference that hits nothing names the directories it
// searched and a pattern that hits several is refused with the full id of each.
func showTask(cfg *OrcAiConfig, ref string, asJSON bool, out io.Writer) (int, error) {
	m, err := resolveOne([]string{cfg.Mailbox.Blocked, cfg.Mailbox.Active, cfg.Mailbox.Complete},
		ref, cfg.Mailbox.TaskExt)
	if err != nil {
		return 1, err
	}

	t, err := loadTicket(cfg, m)
	if err != nil {
		return 1, err
	}

	if asJSON {
		if err := t.writeJSON(out); err != nil {
			return 1, fmt.Errorf("cannot print %s as JSON: %w", t.id, err)
		}
		return 0, nil
	}
	if err := t.writeProse(out); err != nil {
		return 1, fmt.Errorf("cannot print %s: %w", t.id, err)
	}
	return 0, nil
}

// showTicket is a ticket read for printing, one derivation for both the prose
// and the JSON: the prose is this struct laid out, not a second reading of the
// file, so the two renderings cannot disagree about what the ticket says.
type showTicket struct {
	id       string // the frontmatter's id, or the name's stem when it has none
	state    string // draft, frozen, in-flight, blocked, queued, complete
	run      string // the run a .wip is claimed under; empty for every other name
	file     string // the path the ticket was read from, as the mailbox spells it
	agent    string
	priority int // as the watcher reads it, so a blank priority prints 5
	// dependsOn is one entry per reference in the frontmatter, in order kept.
	dependsOn []showDep
	// body is the ticket's own text: everything before the first submission.
	body string
	// submissions is every report appended, in the order appended.
	submissions []showSubmission
}

// showDep is one depends-on reference and what it resolved to. ids is in id
// order and empty when the reference matches no ticket - which the ticket's
// author wrote on purpose, and which is printed rather than skipped.
type showDep struct {
	ref string
	ids []showDepID
}

type showDepID struct {
	id  string
	met bool // what `finished` says: the ticket is in the complete directory
}

// showSubmission is one appended report, attributed to the stage and the run
// the heading names. time is that run's end as the ticket's history records
// it, formatted, and empty when the history does not carry the run; text is
// the results exactly as they stand between this heading and the next.
type showSubmission struct {
	stage            string
	run              string
	time             string
	goalNotCompleted bool
	text             string
}

// loadTicket reads the matched file and turns it into a showTicket. A file
// whose frontmatter cannot be parsed is a refusal that names the file: show
// reads what is there and does not guess past a half-written header.
func loadTicket(cfg *OrcAiConfig, m task.Match) (showTicket, error) {
	data, err := os.ReadFile(m.Path)
	if err != nil {
		return showTicket{}, fmt.Errorf("cannot read %s: %w", m.Path, err)
	}
	header, body, err := task.Parse(data)
	if err != nil {
		return showTicket{}, fmt.Errorf("cannot read %s: %w", m.Path, err)
	}

	t := showTicket{
		id:       strings.TrimSpace(header.ID),
		file:     m.Path,
		agent:    strings.TrimSpace(header.Agent),
		priority: settledPriority(header.Priority),
	}
	if t.id == "" {
		t.id = m.ID
	}
	t.state, t.run = ticketState(cfg, m)
	t.dependsOn = showDependencies(cfg, header.DependsOn)
	t.body, t.submissions = splitSubmissions(string(body))

	// The attribution's time is looked up once per submission from the history
	// the file carries, matched on the run id the heading names.
	for i := range t.submissions {
		if end, ok := historyEnd(header.History, t.submissions[i].run); ok {
			t.submissions[i].time = end
		}
	}
	return t, nil
}

// ticketState reads the state off the name and the directory, which is the
// whole of it: the suffix says draft, frozen or in flight, and a plain file's
// directory says blocked, queued or complete. The suffix is asked first
// because it outranks the directory: a claim moves a .wip, a freeze does not
// move a plain file, and neither is visible from the directory alone.
//
// The last case is unreachable through showTask, which only ever resolves
// inside the three directories, but a state is never printed as empty.
func ticketState(cfg *OrcAiConfig, m task.Match) (state, run string) {
	switch {
	case strings.HasSuffix(m.Path, task.DraftSuffix):
		return "draft", ""
	case strings.HasSuffix(m.Path, task.WIPSuffix):
		return "in-flight", task.RunFromName(m.Path, cfg.Mailbox.TaskExt)
	case strings.HasSuffix(m.Path, task.FrozenSuffix):
		return "frozen", ""
	}

	switch filepath.Clean(m.Dir) {
	case filepath.Clean(cfg.Mailbox.Blocked):
		return "blocked", ""
	case filepath.Clean(cfg.Mailbox.Active):
		return "queued", ""
	case filepath.Clean(cfg.Mailbox.Complete):
		return "complete", ""
	}
	return "unrecognised", ""
}

// showDependencies resolves each depends-on reference across the mailbox the
// way dependencyMatches does - same directories, same extension list, a
// reference that resolves to nothing matching nobody rather than failing - and
// keeps the references apart, because `show` says whether each dependency is
// met and a merged map could not say which reference an id came from.
func showDependencies(cfg *OrcAiConfig, refs []string) []showDep {
	var deps []showDep
	for _, ref := range refs {
		d := showDep{ref: ref}
		matches, err := task.Resolve(mailboxDirs(cfg), ref, cfg.Mailbox.TaskExt)
		if err == nil {
			per := map[string]bool{}
			for _, m := range matches {
				per[m.ID] = per[m.ID] || finished(m, cfg.Mailbox.Complete)
			}
			for id, met := range per {
				d.ids = append(d.ids, showDepID{id: id, met: met})
			}
			sort.Slice(d.ids, func(i, j int) bool { return d.ids[i].id < d.ids[j].id })
		}
		deps = append(deps, d)
	}
	return deps
}

// verdict is one reference's standing in prose: met, not met with the waiting
// ids named, or a reference nothing matches, which waits for nobody and is
// said rather than left out - a pattern written before its dependency was
// drafted is a thing a person reading the ticket wants to know.
//
// A reference with another project's name on the front of it gets a sentence of
// its own rather than that same "matches nothing". It does match nothing here,
// but it does not wait for nobody either: a dependency reaches no other
// project, so the gate refuses the ticket rather than start it as though it
// waited on nobody - which is what impossibleDependency is for. Show calling
// that one "waits for nobody" would reassure someone about a ticket the next
// poll hands back to blocked. The JSON needs no field for the difference: the
// colon is in the ref, and ids is empty either way.
func (d showDep) verdict() string {
	if strings.Contains(d.ref, refProjectSep) {
		return "names a project, and a dependency reaches no other project: the watcher refuses this ticket rather than run it as though it waited on nobody"
	}
	if len(d.ids) == 0 {
		return "matches no ticket, so it waits for nobody"
	}
	var unmet []string
	for _, id := range d.ids {
		if !id.met {
			unmet = append(unmet, id.id)
		}
	}
	if len(unmet) == 0 {
		if len(d.ids) == 1 {
			return "met"
		}
		return fmt.Sprintf("met, all %d of them", len(d.ids))
	}
	return "not met: " + strings.Join(unmet, ", ")
}

// historyEnd finds the run's end in the ticket's history, formatted the one
// way both renderings print it. A run that appears twice (a retry under one
// id, were that ever to happen) is read at its last entry, which is the one
// that ended the run; a run the history does not carry has no time.
func historyEnd(history []task.HistoryEntry, run string) (string, bool) {
	if run == "" {
		return "", false
	}
	end, found := "", false
	for _, e := range history {
		if e.Run == run {
			end, found = e.End.UTC().Format(time.RFC3339), true
		}
	}
	return end, found
}

// submissionSep is the shape appendResults gives an appended report: a `---`
// line, a blank line, and a `# ` heading. Requiring all three is what keeps a
// ticket's own `---` - a rule, a diff fence's edge, a CRLF body's line ending
// that leaves the `---` off no `\r` - from being read as a submission, and it
// is deliberately the writer's exact bytes rather than a looser pattern: a
// heading is the one part of the shape that names the attribution, so a
// `---` with no heading under it is the ticket's text, printed as text.
const submissionSep = "\n---\n\n# "

// submissionHeading is the heading appendResults writes, read back: the stage
// the results came from and the run that wrote them, and the marker a run
// leaves when the ticket is not finished. The hex is required because it is
// the attribution: a `# ` line that does not end in ` - <run id>` is a markdown
// heading somebody wrote into the ticket, not a report.
var submissionHeading = regexp.MustCompile(`^(.+?) - ([0-9a-f]{12})( \(goal not completed\))?$`)

// splitSubmissions cuts a task body into the ticket's own text and every
// appended report, in the order they were appended - which is the order in the
// file, since every append adds one at the end.
//
// The whole body is scanned, not just the last separator the way splitTicket
// reads it, because show prints every report. A candidate is a separator only
// when the heading line under it parses: anything else stays part of the text
// in front of it, verbatim.
func splitSubmissions(body string) (string, []showSubmission) {
	type candidate struct {
		at     int // index of the separator's leading newline
		head   string
		textAt int // index the report's own text starts at, past the heading line and the blank
	}
	var found []candidate

	for i := 0; i < len(body); {
		j := strings.Index(body[i:], submissionSep)
		if j < 0 {
			break
		}
		at := i + j
		h0 := at + len(submissionSep)

		var line string
		var textAt int
		if nl := strings.IndexByte(body[h0:], '\n'); nl < 0 {
			line, textAt = body[h0:], len(body)
		} else {
			line, textAt = body[h0:h0+nl], h0+nl+1
		}
		if submissionHeading.MatchString(line) {
			found = append(found, candidate{at: at, head: line, textAt: textAt})
		}
		i = textAt
	}

	if len(found) == 0 {
		return body, nil
	}

	ticketText := body[:found[0].at]
	subs := make([]showSubmission, 0, len(found))
	for k, c := range found {
		end := len(body)
		if k+1 < len(found) {
			end = found[k+1].at
		}

		// The writer puts a blank line between the heading and the results and
		// ends the file's text with one newline; each is one byte of shape, and
		// taking exactly one off leaves the results' own bytes - including a
		// leading blank line the submitter's text really had. A trailing blank
		// line is not recoverable, and nothing here is losing it: appendResults
		// TrimRight's the trailing newlines off before it writes, so the file
		// never carried them.
		text := strings.TrimPrefix(strings.TrimSuffix(body[c.textAt:end], "\n"), "\n")

		h := submissionHeading.FindStringSubmatch(c.head)
		subs = append(subs, showSubmission{
			stage:            h[1],
			run:              h[2],
			goalNotCompleted: h[3] != "",
			text:             text,
		})
	}
	return ticketText, subs
}

// errWriter is a writer that remembers the first write that failed and lets
// nothing after it look like it went out. A print that stopped half-way - the
// pipe that closed, the disk that filled - is not a print, and the command has
// to be able to tell its caller that; recording the first failure rather than
// the last is what makes the reason the one the caller would have read.
//
// A broken pipe is not this writer's to report: Go raises SIGPIPE for a write
// to a closed stdout or stderr, and the process dies of it before an error
// comes back. What reaches here is the other kind of failure.
type errWriter struct {
	w   io.Writer
	err error
}

func (e *errWriter) Write(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	n, err := e.w.Write(p)
	if err != nil {
		e.err = err
	}
	return n, err
}

// writeProse prints the ticket the way a person reads it: the header block,
// the body verbatim, and every submission under a line that attributes it.
// A ticket with no submissions says so out loud - the absence of a report is
// the thing a caller most needs the command to be able to say.
//
// The error is the first write that failed, and nil when every line got out.
func (t showTicket) writeProse(out io.Writer) error {
	w := &errWriter{w: out}

	// One padded column for the header keys; "depends-on:" is the longest.
	cw := len("depends-on:") + 1
	line := func(k, v string) { fmt.Fprintf(w, "%-*s%s\n", cw, k+":", v) }

	line("id", t.id)
	line("state", t.state)
	if t.run != "" {
		line("run", t.run)
	}
	line("file", t.file)
	line("agent", orDash(t.agent))
	line("priority", fmt.Sprintf("%d", t.priority))

	if len(t.dependsOn) > 0 {
		fmt.Fprintln(w, "depends-on:")
		rw := 0
		for _, d := range t.dependsOn {
			if len(d.ref) > rw {
				rw = len(d.ref)
			}
		}
		for _, d := range t.dependsOn {
			fmt.Fprintf(w, "  %-*s  %s\n", rw, d.ref, d.verdict())
		}
	}

	fmt.Fprintln(w)
	if t.body != "" {
		fmt.Fprint(w, t.body)
		if !strings.HasSuffix(t.body, "\n") {
			fmt.Fprintln(w)
		}
	}

	fmt.Fprintln(w)
	if len(t.submissions) == 0 {
		fmt.Fprintln(w, "submissions: none - no run has appended results to this ticket")
		return w.err
	}
	fmt.Fprintf(w, "submissions: %d\n", len(t.submissions))
	for i, s := range t.submissions {
		head := fmt.Sprintf("submission %d of %d: stage %s, run %s", i+1, len(t.submissions), s.stage, s.run)
		if s.time != "" {
			head += ", ended " + s.time
		}
		if s.goalNotCompleted {
			head += " (goal not completed)"
		}
		fmt.Fprintf(w, "\n%s\n\n%s\n", head, s.text)
	}
	return w.err
}

// The JSON shape. One object, snake_case keys, arrays printed as [] when empty
// so "none" is a value rather than a missing key, and a null time for the one
// field that can genuinely be unknown. The reasons are on showTicket and in
// this file's header comment; the shape is this pair of structs and nothing else.
type showTicketJSON struct {
	ID          string               `json:"id"`
	State       string               `json:"state"`
	Run         string               `json:"run,omitempty"`
	File        string               `json:"file"`
	Agent       string               `json:"agent"`
	Priority    int                  `json:"priority"`
	DependsOn   []showDepJSON        `json:"depends_on"`
	Body        string               `json:"body"`
	Submissions []showSubmissionJSON `json:"submissions"`
}

type showDepJSON struct {
	Ref string          `json:"ref"`
	IDs []showDepIDJSON `json:"ids"`
}

type showDepIDJSON struct {
	ID  string `json:"id"`
	Met bool   `json:"met"`
}

type showSubmissionJSON struct {
	Stage            string  `json:"stage"`
	Run              string  `json:"run"`
	Time             *string `json:"time"`
	GoalNotCompleted bool    `json:"goal_not_completed"`
	Text             string  `json:"text"`
}

// writeJSON prints the same ticket as one machine-readable object. The encoder
// does not escape HTML because the body and the submissions are markdown:
// escaping would turn every quote in a report into four bytes for no reader.
func (t showTicket) writeJSON(out io.Writer) error {
	j := showTicketJSON{
		ID:          t.id,
		State:       t.state,
		Run:         t.run,
		File:        t.file,
		Agent:       t.agent,
		Priority:    t.priority,
		Body:        t.body,
		DependsOn:   []showDepJSON{},
		Submissions: []showSubmissionJSON{},
	}
	for _, d := range t.dependsOn {
		dj := showDepJSON{Ref: d.ref, IDs: []showDepIDJSON{}}
		for _, id := range d.ids {
			dj.IDs = append(dj.IDs, showDepIDJSON{ID: id.id, Met: id.met})
		}
		j.DependsOn = append(j.DependsOn, dj)
	}
	for _, s := range t.submissions {
		sj := showSubmissionJSON{
			Stage:            s.stage,
			Run:              s.run,
			GoalNotCompleted: s.goalNotCompleted,
			Text:             s.text,
		}
		if s.time != "" {
			v := s.time
			sj.Time = &v
		}
		j.Submissions = append(j.Submissions, sj)
	}

	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(j)
}
