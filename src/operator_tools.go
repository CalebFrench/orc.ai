// The operator tools: the eleven commands a person can run away from a keyboard,
// wrapped for a model to call and a phone to read - and one read, `agents`, that has no
// command of its own.
//
// `agents` is the exception to that rule, and it earns its place by being the question a message
// has to ask and a person never does. Someone at a keyboard runs `task send` inside the project,
// with its config open in the next buffer, and gets the list inside the refusal when they guess
// wrong; a call from a phone has neither the directory nor the buffer, and finding out by being
// refused costs the round trip and reads like a mistake. It is not a second implementation either: it
// prints the same map `task_send` refuses against, so the answer and the refusal cannot drift into
// disagreeing about what a project's agents are.
//
// Each one is the real command path, not a reimplementation of it: the same resolver,
// the same refusals, the same writes. What the wrapper adds is three things a terminal
// supplies for free and a message does not.
//
// The first is the project. A command at a keyboard is run *in* a directory, which is
// why no CLI argument names one; here every tool but project_add says which project it
// means, and the answer is checked against the machine's list - so a wrong name is a
// refusal listing what is on the list, rather than a ticket written into whatever
// directory a default happened to point at.
//
// The second is the shape of the answer. stdout of the CLI is a table sized for a
// terminal and full of columns a phone wraps into confetti; what these return is short
// prose that says what happened, in the first line, and what to do next. `complete`
// puts merged, or checks failed and main rolled back, at the top for that reason: it is
// the line that decides everything the reader does next, and it is the line a summary is
// going to keep if there is one line.
//
// The third is not exiting. Half the CLI's paths end in os.Exit or log.Fatal, which in a
// server is the whole server dying on a typo in somebody's ticket reference. Where a
// command can be called without that risk its inner function is called; where it cannot,
// the work underneath it is called, and the wrapper says the same thing the command would
// have said.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// operatorTools is the operator surface pointed at one running server: the live config it
// answers its project list from, the machine's file every project is read over, and a way to
// ask that server to take a new list.
type operatorTools struct {
	side        operatorSide
	machineFile string
}

func newOperatorTools(s operatorSide, machineFile string) *operatorTools {
	return &operatorTools{side: s, machineFile: machineFile}
}

// operatorToolNames is the surface, in the order it is registered, and the whole of it: a
// test reads the port's tool list against this, so adding a tool is a deliberate act with a
// failing test in front of it rather than a thing that happens because a handler was easy to
// write.
//
// Eleven, and not the CLI's whole vocabulary: these are the commands worth running from a
// message, which leaves out the ones that need a terminal (`task rename`, `project solo`) and
// the ones nobody should run on somebody else's machine without looking at it (`project
// remove`).
var operatorToolNames = []string{
	"status",
	"task_new",
	"task_show",
	"approve",
	"task_send",
	"task_cancel",
	"complete",
	"task_remove",
	"watch",
	"project_list",
	"agents",
	"project_add",
}

// register puts the twelve on an MCP server.
func (o *operatorTools) register(srv *mcp.Server) {
	addOperatorTool(srv, "status",
		"Print one project's mailbox: every bucket with how many tickets it holds. Pass a bucket - executing, executing <agent>, queued, waiting, stuck, draft, blocked or complete - for the tickets in it, each with its agent, its run when it has one, its log and how long ago that was.",
		o.status)
	addOperatorTool(srv, "task_new",
		"Write a ticket as a draft in one project. name is one word of letters, digits, dash or underscore; body is the ticket's text and may be left out, which writes the template. A draft runs nothing until it is approved.",
		o.taskNew)
	addOperatorTool(srv, "task_show",
		"Print one ticket: its header, and its body including every result a run has filed on it.",
		o.taskShow)
	addOperatorTool(srv, "approve",
		"Take a draft out of draft, which is what lets it be sent. With an agent it also sends it, so the ticket is handed to that agent in the same call; without one it waits in blocked/ for task_send.",
		o.approve)
	addOperatorTool(srv, "task_send",
		"Send an approved ticket to an agent to be worked on. The agent has to be one the project configures, and the run starts when a slot of that agent's is free.",
		o.taskSend)
	addOperatorTool(srv, "task_cancel",
		"Stop a ticket: its runs are stopped and the ticket goes back to blocked/ unsent. It never removes anything.",
		o.taskCancel)
	addOperatorTool(srv, "complete",
		"Merge a finished ticket's branch into main and check the merged tree with the project's own check. If the check fails main goes back to where it was. The first line of the answer says which of the two happened.",
		o.complete)
	addOperatorTool(srv, "task_remove",
		"Remove a ticket and what belongs to it: the file, its worktree, its branch, its logs. ref is a full task id and never a pattern. Without force it answers with what it would take and removes nothing.",
		o.taskRemove)
	addOperatorTool(srv, "watch",
		"Follow one running ticket to its end and report it. timeout is how long to wait, written the way a Go duration reads - 90s, 10m, 1h - and it is required, because the caller is a message and a message cannot wait forever.",
		o.watch)
	addOperatorTool(srv, "project_list",
		"List the projects this machine serves, with the path each one is at and any project it cannot serve and why.",
		o.projectList)
	addOperatorTool(srv, "agents",
		"List the agents one project runs, one name per line and nothing else - what task_send and approve will accept for that project. An unknown project is refused with the names this machine serves.",
		o.agents)
	addOperatorTool(srv, "project_add",
		"Add a directory to the machine's list of projects so its mailbox starts being watched. It must stand inside one of server.projectsRoots. A directory with no config.yaml of its own takes the default mailbox under itself, and this refuses until acceptDefaultMailbox says that is what is meant.",
		o.projectAdd)
}

// addOperatorTool puts one prose tool on an MCP server: the handler's two return values
// become a text block and its error flag, so a refusal arrives as a tool error whose text is
// the same prose a person would read, and a client that shows both shows the same sentence.
func addOperatorTool[In any](srv *mcp.Server, name, description string, call func(context.Context, In) (string, bool)) {
	mcp.AddTool(srv, &mcp.Tool{Name: name, Description: description},
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			text, refused := call(ctx, in)
			res := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: operatorProse(text)}}}
			res.IsError = refused
			return res, nil, nil
		})
}

// operatorProse is an answer with its edges off and exactly one newline at the end, so every
// tool's reply ends the same way however the wrapped command chose to write it.
func operatorProse(text string) string {
	text = strings.TrimRight(text, " \t\n")
	if text == "" {
		return ""
	}
	return text + "\n"
}

// said is what a tool answers when it did the thing: prose, and no error flag.
func said(text string) (string, bool) { return text, false }

// refused is what a tool answers when it did not: the same prose, flagged.
func refused(text string) (string, bool) { return text, true }

// operatorRunState is the container query the watch tool asks liveness of a run. It is a
// variable for the same reason statusRunState is one: a test cannot conjure a container.
var operatorRunState runStateFunc = docker.RunState

// project resolves the `project` argument of a tool call against the machine's live list.
//
// A name is the base name of the project's directory, which is the one rule the rest of the
// program uses for the name of a directory, so what project_list prints is what this accepts.
// A path is accepted too, and has to be absolute and on the list: the list is what the server
// watches, and opening a directory that is not on it would be a tool running commands in a
// project nobody added - which is the thing project_add exists to make a deliberate act.
//
// A name two listed directories share is refused rather than resolved to the first: a report
// that guessed between them would be right often enough to be trusted and wrong often enough
// to wreck a tree.
func (o *operatorTools) project(word string) (*project, error) {
	listed := o.listed()
	w := strings.TrimSpace(word)
	if w == "" {
		return nil, unlistedProject("(nothing)", listed, "no project was named")
	}

	if strings.ContainsAny(w, `/\`) {
		w = operatorHomePath(w)
		if !filepath.IsAbs(w) {
			return nil, fmt.Errorf("%q is a relative path: name the project as project_list prints it, or write its whole path", word)
		}
		if dir, ok := matchProject(listed, w); ok {
			return o.open(dir)
		}
		return nil, unlistedProject(word, listed, "")
	}

	var found []string
	for _, dir := range listed {
		if projectName(dir) != w {
			continue
		}
		if _, dup := matchProject(found, dir); dup {
			continue // one directory listed under two spellings is one project
		}
		found = append(found, dir)
	}
	switch len(found) {
	case 0:
		return nil, unlistedProject(word, listed, "")
	case 1:
		return o.open(found[0])
	default:
		return nil, fmt.Errorf("%q is the name of %d projects on this machine: %s. Two directories with one name cannot be told apart by name: name the one you mean by its whole path",
			w, len(found), strings.Join(found, ", "))
	}
}

// operatorHomePath is the tilde this surface has to expand for itself.
//
// A command line never sees one, because the shell takes it out before the process starts;
// a caller writing a path into a tool argument has no shell, and `~/src/orc.ai` would
// otherwise be looked for under the server's working directory as a directory named `~`.
// The machine reads a leading `~` as the home directory everywhere else a person writes a
// path by hand - server.projectsRoots, a docker mount, the token file itself - so a path
// arriving over the operator's port is read the same way, and the refusal that follows names
// the directory that was actually looked at. A machine with no home to answer with keeps the
// word as written, which is refused as a relative path in the end and says so.
func operatorHomePath(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, strings.TrimPrefix(path, "~"))
}

// listed is the machine's live list of projects, every directory once.
func (o *operatorTools) listed() []string { return onceEach(o.side.current().Server.Projects) }

// open reads one listed project the way the server reads it: the machine's file, and the
// directory's own config.yaml over it.
func (o *operatorTools) open(dir string) (*project, error) {
	proj, err := openProject(o.machineFile, dir, projectConfigRequired)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", projectName(dir), err)
	}
	return proj, nil
}

// unlistedProject is the refusal of a project that is not on the machine, and it always
// carries the list that was checked. A caller working from a message has no shell to run
// `project list` in and no filesystem to look at; the checked list is the answer to the next
// call, so it goes in the refusal rather than in a hint about a command to run.
func unlistedProject(word string, listed []string, why string) error {
	var b strings.Builder
	if why != "" {
		b.WriteString(why + ". ")
	}
	if len(listed) == 0 {
		fmt.Fprintf(&b, "%q cannot be used: server.projects holds no projects, so this machine serves none. project_add opens one.", word)
		return errors.New(b.String())
	}
	fmt.Fprintf(&b, "%q is not a project this machine serves. server.projects was checked and holds %d:\n", word, len(listed))
	for _, dir := range listed {
		fmt.Fprintf(&b, "  %s  %s\n", projectName(dir), dir)
	}
	b.WriteString("Name one of those - the name, or the whole path.")
	return errors.New(strings.TrimRight(b.String(), "\n"))
}

// taskRef is a task reference read for a tool call.
//
// The `<project>:` prefix is honoured exactly as the CLI honours it, so a reference copied
// out of a report works here without being taken apart first; the project it names has to be
// one this machine serves, which is what the CLI's own lookup enforces.
func taskRef(p *project, ref string) (*project, string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil, "", errors.New("a task reference is required: status prints the ids")
	}
	proj, bare, err := p.refProject(ref)
	if err != nil {
		return nil, "", err
	}
	return proj, bare, nil
}

// heading is the line that says which project an answer came from. A reply that travels to a
// phone has no prompt to carry that, and two projects with similar ticket names is the one
// way an answer read out of context misleads.
func heading(p *project) string {
	return fmt.Sprintf("%s  %s\n", p.name(), p.dir)
}

// proseWithWarn puts a command's own output and the warnings it sent elsewhere into one
// answer. The wrapped commands write what they could not answer to a separate writer, which
// on a terminal is stderr and on a message has to be the same block of text the reader is
// looking at.
func proseWithWarn(body, warn string) string {
	if strings.TrimSpace(warn) == "" {
		return body
	}
	return strings.TrimRight(body, "\n") + "\n" + warn
}

// statusIn is the project, and the one bucket to print instead of all of them.
type statusIn struct {
	Project string `json:"project" jsonschema:"the project to look at, named as project_list prints it, or by its whole path"`
	Bucket  string `json:"bucket,omitempty" jsonschema:"one bucket instead of the whole mailbox: executing, executing <agent>, queued, waiting, stuck, draft, blocked or complete. Empty prints every bucket with its count."`
}

func (o *operatorTools) status(ctx context.Context, in statusIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}

	var body, warn strings.Builder
	if _, err := statusOne(ctx, p, strings.TrimSpace(in.Bucket), false, statusOptions{Warn: &warn}, &body); err != nil {
		return refused(proseWithWarn(heading(p)+body.String(), warn.String()) + "\n" + err.Error())
	}
	return said(proseWithWarn(heading(p)+body.String(), warn.String()))
}

// taskNewIn is a ticket: where, what it is called, what it says, and who is to work on it.
type taskNewIn struct {
	Project  string `json:"project" jsonschema:"the project to write the ticket in"`
	Name     string `json:"name" jsonschema:"one word of letters, digits, dash or underscore; the id is this plus a minted tail"`
	Body     string `json:"body,omitempty" jsonschema:"the ticket's text, with no frontmatter of its own; leave it out for the template"`
	Agent    string `json:"agent,omitempty" jsonschema:"the agent the draft starts with, human by default"`
	Priority int    `json:"priority,omitempty" jsonschema:"1 is highest, 5 is the default; 0 means the default"`
}

func (o *operatorTools) taskNew(_ context.Context, in taskNewIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		return refused("a name is required: one word of letters, digits, dash or underscore")
	}
	text := []byte(in.Body)
	if opensOnFrontmatter(text) {
		return refused("the body opens with ---, which is a task file's frontmatter delimiter: the header is written above the text, so the draft would carry a second one. Start the text with the title or the description instead.")
	}

	id, err := newTaskID(name)
	if err != nil {
		return refused(err.Error())
	}
	agent := strings.TrimSpace(in.Agent)
	if agent == "" {
		agent = defaultTaskAgent
	}
	priority := in.Priority
	if priority == 0 {
		priority = defaultTaskPrio
	}

	path, err := writeTaskDraftBody(p.cfg, id, name, agent, priority, text)
	if err != nil {
		return refused(fmt.Sprintf("%s: could not write the draft: %v", id, err))
	}

	out := fmt.Sprintf("Drafted %s in %s.\n  file     %s\n  agent    %s\n  priority %d\n", id, p.name(), path, agent, priority)
	if len(text) > maxSaneTicketBytes {
		out += fmt.Sprintf("  note     the body ran to %d bytes, past the %d a ticket sensibly runs to; all of it is written - check it is the text you meant\n",
			len(text), maxSaneTicketBytes)
	}
	if agent == defaultTaskAgent {
		return said(out + "Nothing runs yet: a draft waits for approve, and human is not a run. approve sends it to an agent when there is one to send it to.")
	}
	return said(out + "Nothing runs yet: a draft waits for approve. approve sends it to " + agent + " as it approves it.")
}

// taskShowIn is one ticket.
type taskShowIn struct {
	Project string `json:"project" jsonschema:"the project the ticket is in"`
	Ref     string `json:"ref" jsonschema:"a task id, a pattern, or <project>:<ref> for a ticket of another listed project"`
}

func (o *operatorTools) taskShow(_ context.Context, in taskShowIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}
	proj, ref, err := taskRef(p, in.Ref)
	if err != nil {
		return refused(err.Error())
	}

	var body strings.Builder
	if _, err := showTask(proj.cfg, ref, false, &body); err != nil {
		return refused(body.String() + "\n" + err.Error())
	}
	return said(heading(proj) + body.String())
}

// approveIn is a draft, and optionally the agent to hand it to.
type approveIn struct {
	Project string `json:"project" jsonschema:"the project the draft is in"`
	Ref     string `json:"ref" jsonschema:"the draft's task id, or <project>:<ref>"`
	Agent   string `json:"agent,omitempty" jsonschema:"the agent to send it to; leave it out to approve the ticket and leave it waiting for task_send"`
}

func (o *operatorTools) approve(_ context.Context, in approveIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}
	proj, ref, err := taskRef(p, in.Ref)
	if err != nil {
		return refused(err.Error())
	}

	agent := strings.TrimSpace(in.Agent)
	if agent == "" {
		// The two-word form is the one a person means when they name no agent: the ticket
		// leaves draft and waits. Saying "approved" alone would leave the reader to guess
		// whether anything is now running, which is the only question about a ticket.
		to, err := undraftTask(proj.cfg, ref)
		if err != nil {
			return refused("not approved: " + err.Error())
		}
		return said(fmt.Sprintf("Approved %s in %s.\n  file  %s\nNothing is running: it sits in blocked/ until task_send hands it to an agent.",
			filepath.Base(to), proj.name(), to))
	}

	to, err := approveTask(proj.cfg, ref, agent)
	if err != nil {
		return refused("not approved: " + err.Error())
	}
	return said(fmt.Sprintf("Approved and sent %s in %s to %s.\n  file  %s\nIt will be claimed when a %s slot is free. watch follows it.",
		filepath.Base(to), proj.name(), agent, to, agent))
}

// sendIn is a ticket and the agent to send it to.
type sendIn struct {
	Project string `json:"project" jsonschema:"the project the ticket is in"`
	Ref     string `json:"ref" jsonschema:"the ticket's task id, or <project>:<ref>"`
	Agent   string `json:"agent" jsonschema:"the agent to hand it to, one the project configures"`
}

func (o *operatorTools) taskSend(_ context.Context, in sendIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}
	proj, ref, err := taskRef(p, in.Ref)
	if err != nil {
		return refused(err.Error())
	}
	agent := strings.TrimSpace(in.Agent)
	if agent == "" {
		return refused("an agent is required: task_send hands the ticket to somebody specific")
	}
	// Checked here although `task send` at a keyboard does not check it. A person typing the
	// command has the config in front of them and the ticket under their hands; a message does
	// not, and a ticket sent to an agent the project never configured sits in active/ forever
	// with nothing wrong printed about it. `approve` has always refused this, and said what
	// there is instead.
	if _, ok := proj.cfg.Agents[agent]; !ok {
		return refused(fmt.Sprintf("%s does not have an agent %q, so nothing would ever claim it. It has: %s",
			proj.name(), agent, strings.Join(agentNames(proj.cfg), ", ")))
	}

	to, err := sendTask(proj.cfg, ref, agent)
	if err != nil {
		return refused("not sent: " + err.Error())
	}
	return said(fmt.Sprintf("Sent %s in %s to %s.\n  file  %s\nIt will be claimed when a %s slot is free. watch follows it.",
		filepath.Base(to), proj.name(), agent, to, agent))
}

// cancelIn is a ticket to stop.
type cancelIn struct {
	Project string `json:"project" jsonschema:"the project the ticket is in"`
	Ref     string `json:"ref" jsonschema:"the ticket's task id, a pattern, or <project>:<ref>"`
}

func (o *operatorTools) taskCancel(ctx context.Context, in cancelIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}
	proj, ref, err := taskRef(p, in.Ref)
	if err != nil {
		return refused(err.Error())
	}

	var body strings.Builder
	code, err := cancelTask(ctx, proj.cfg, ref, &body)
	text := heading(proj) + body.String()
	if err != nil {
		return refused(text + "\n" + err.Error())
	}
	if code != 0 {
		return refused(text)
	}
	return said(text)
}

// completeIn is a finished ticket.
type completeIn struct {
	Project string `json:"project" jsonschema:"the project the ticket is in"`
	Ref     string `json:"ref" jsonschema:"the ticket's task id, or <project>:<ref>"`
}

// complete merges and checks, and says which of the two outcomes the caller is reading in
// the first line, before any of the detail: a completion that merged and a completion that
// rolled back look identical in their middle paragraphs and ask for opposite next moves.
//
// It takes the caller's context and does not pass it on, which is the only interesting thing
// about it. A completion holds the lock on main, merges, and then runs the project's check; a
// client that gave up halfway would otherwise cancel it between the merge and the check, the
// one moment where stopping leaves main in a state somebody has to read their way out of. The
// completion runs to its own end, as it always has - the check is a container, and the only
// thing that stops one has always been the container.
func (o *operatorTools) complete(_ context.Context, in completeIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}
	proj, ref, err := taskRef(p, in.Ref)
	if err != nil {
		return refused(err.Error())
	}

	var body strings.Builder
	code, err := completeTask(proj.cfg, ref, &body)
	detail := strings.TrimSpace(body.String())

	switch {
	case err != nil && mergeWasLeftInMain(err):
		// The check refused and the reset after it did not: main is holding a merge nobody
		// checked. It gets its own first line because it asks for the opposite next move of the
		// rolled-back one - there is something to go and undo - and because "rolled back" read
		// over this is the sentence that makes a broken main look looked-after.
		head := "Checks failed, and main could not be put back: it still holds the merge."
		return refused(joinLines(head, detail, err.Error()))
	case err != nil && rolledBack(err):
		head := "Checks failed and main rolled back."
		return refused(joinLines(head, detail, err.Error()))
	case err != nil && ticketDidNotMove(err):
		// Merged, checked, and the rename refused: main holds the work and the ticket
		// sits in blocked/ with a merged branch behind it. "Not merged." over this is
		// the false sentence the marker exists to prevent - there is a merge in main to
		// go and look at, and the next move is to mend the mailbox and move the ticket,
		// not to re-run a completion that would find nothing new to merge.
		head := fmt.Sprintf("Merged, but the ticket did not move: main holds the work and %s is still in blocked/.", ref)
		return refused(joinLines(head, detail, err.Error()))
	case err != nil:
		return refused(joinLines("Not merged.", detail, err.Error()))
	case code != 0:
		// Merged, checked and moved - with something of the cleanup left undone: a
		// worktree that would not go away, worktree registrations that would not
		// prune, or a branch that would not delete. The ticket has moved by this
		// point, so the ticket that could not move is not what this branch is for -
		// that failure answers as an error above. Not a failure and not finished
		// either, and says so in the same voice the command uses.
		return refused(joinLines("Merged, with what the completion could not finish.", detail))
	case saysAlreadyInMain(detail):
		return said(joinLines("Nothing to merge: the branch is already in main.", detail))
	default:
		head := fmt.Sprintf("Merged: %s is in main, and the ticket is closed.", ref)
		return said(joinLines(head, heading(proj), detail))
	}
}

// rolledBack answers whether a completion's error is the one that merged and then undid the
// merge - which the marker type says, so that a rewording of the command's sentence cannot
// quietly move the answer this surface gives from "rolled back" to "not merged".
func rolledBack(err error) bool {
	var marker mainRolledBack
	return errors.As(err, &marker)
}

// mergeWasLeftInMain is the same question about the rarer completion: the check refused and
// the reset refused too, leaving a merge in main that nobody checked.
func mergeWasLeftInMain(err error) bool {
	var marker mergeLeftInMain
	return errors.As(err, &marker)
}

// ticketDidNotMove is the same question about the completion that succeeded into its own
// last step: main is merged and checked, and only the ticket's rename refused. Read off the
// marker and not off the wrapped sentence, because "main is merged at ..." is exactly the
// wording a rewording could move between this answer and "Not merged."
func ticketDidNotMove(err error) bool {
	var marker ticketLeftInBlocked
	return errors.As(err, &marker)
}

// saysAlreadyInMain recognises the completion that found the branch already merged, which is
// neither a merge nor a failure.
func saysAlreadyInMain(detail string) bool {
	return strings.Contains(detail, "already in main")
}

// joinLines is a prose answer assembled from parts, with the empty ones left out.
func joinLines(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if strings.TrimSpace(p) == "" {
			continue
		}
		keep = append(keep, strings.TrimRight(p, "\n"))
	}
	return strings.Join(keep, "\n")
}

// removeIn is a ticket to delete, and the assent that says it may.
type removeIn struct {
	Project string `json:"project" jsonschema:"the project the ticket is in"`
	Ref     string `json:"ref" jsonschema:"a full task id, or <project>:<id>; a pattern is refused"`
	Force   bool   `json:"force,omitempty" jsonschema:"remove it without asking, and with a dirty worktree or a completed ticket still in it"`
}

func (o *operatorTools) taskRemove(_ context.Context, in removeIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}
	proj, ref, err := taskRef(p, in.Ref)
	if err != nil {
		return refused(err.Error())
	}
	if why := notAFullID(ref); why != "" {
		return refused(fmt.Sprintf("task_remove takes a full task id, and %q is not one: %s. status prints the ids; the other removals that take a pattern are not this one, because a pattern that matches three tickets deletes three tickets.", ref, why))
	}

	var body strings.Builder
	code, err := removeTaskNoAsk(proj.cfg, ref, in.Force, &body)
	text := heading(proj) + body.String()
	if err != nil {
		return refused(text + "\n" + err.Error())
	}
	if code != 0 {
		return refused(text)
	}
	return said(text)
}

// notAFullID says why a reference is not one full task id, or "" when it is.
//
// The pattern characters are the ones the resolver itself reads as a pattern - and the
// resolver is what every other task tool goes through, so anything it accepts here would be
// a deletion of however many tickets a wildcard happened to reach. The minted tail is the
// other half: an id is a slug and eight hex digits, minted once by task_new, so a reference
// without the tail is a word somebody typed rather than a ticket.
func notAFullID(ref string) string {
	if strings.ContainsAny(ref, "*?[]") {
		return "it is a pattern"
	}
	if !mintedTail.MatchString(ref) {
		return "it does not end in the minted tail of a task id"
	}
	return ""
}

// watchIn is a running ticket and how long to wait for it.
type watchIn struct {
	Project string `json:"project" jsonschema:"the project the ticket is in"`
	Ref     string `json:"ref" jsonschema:"the ticket's task id, or <project>:<ref>"`
	Timeout string `json:"timeout" jsonschema:"how long to wait, written as a Go duration: 90s, 10m, 1h"`
}

func (o *operatorTools) watch(ctx context.Context, in watchIn) (string, bool) {
	p, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}
	proj, ref, err := taskRef(p, in.Ref)
	if err != nil {
		return refused(err.Error())
	}

	timeout := strings.TrimSpace(in.Timeout)
	if timeout == "" {
		return refused("watch needs a timeout, because a message cannot wait forever: give one like 90s, 10m or 1h. A watch that reaches it reports the ticket still running and changes nothing.")
	}
	d, err := time.ParseDuration(timeout)
	if err != nil {
		return refused(fmt.Sprintf("watch could not read the timeout %q: write it like 90s, 10m or 1h", in.Timeout))
	}
	if d <= 0 {
		return refused(fmt.Sprintf("watch needs a timeout above zero, and %s is not one", timeout))
	}

	var body strings.Builder
	code, err := watchTask(ctx, proj.cfg, ref, watchOptions{Timeout: d, RunState: operatorRunState}, &body)
	text := heading(proj) + body.String()
	if err != nil {
		return refused(text + "\n" + err.Error())
	}

	switch code {
	case watchExitOK:
		return said(joinLines("Finished.", text))
	case watchExitTimeout:
		// A timeout with the ticket still in flight is a state, not a failure: the watch
		// stopped looking, and nothing about the run changed. Flagging it as an error has a
		// model reading it as "the ticket went wrong" and going to look for a fault that is
		// not there, when the right next move is to watch it again.
		return said(joinLines(fmt.Sprintf("Still running after %s - nothing failed and nothing changed. Watch it again, or leave it.", timeout), text))
	case watchExitFailed:
		return refused(joinLines("The run ended badly.", text))
	case watchExitNotFound:
		return refused(joinLines("There is nothing to watch.", text))
	default:
		return refused(joinLines(fmt.Sprintf("The watch stopped with code %d.", code), text))
	}
}

// noIn is the argument list of a tool that takes none.
type noIn struct{}

func (o *operatorTools) projectList(_ context.Context, _ noIn) (string, bool) {
	listed := o.listed()
	if len(listed) == 0 {
		return said("This machine serves no projects: server.projects is empty. project_add opens one.")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "This machine serves %d project%s:\n", len(listed), plural(len(listed)))
	for _, r := range readListedProjects(o.machineFile, listed) {
		// The name leads the entry's line whether or not the project can be served: the
		// instruction under the list says to name a project by the first word on its
		// line, and a faulted project is still one a caller has to be able to name -
		// to read the fault of, above all. The fault itself goes on its own indented
		// line, where its length cannot crowd the path off a phone.
		fmt.Fprintf(&b, "  %s  %s\n", projectName(r.entry), r.entry)
		if r.fault != nil {
			fmt.Fprintf(&b, "      %s\n", projectFaultLine(r))
		}
	}
	b.WriteString("Name a project by the first word on its line.")
	return said(b.String())
}

// agentsIn is the project whose agents to list.
type agentsIn struct {
	Project string `json:"project" jsonschema:"the project whose agents to list, named as project_list prints it, or by its whole path"`
}

// agents names the agents one project runs - what `task send` and `approve` will take for it.
//
// The answer is one name per line with nothing else beside it, deliberately: a caller that has
// to check a name before it sends work reads these lines back as data, and a person asking what
// the agents are gets a list, which is the shape of the question. A sentence wrapped around it
// - "orc.man runs 3 agents:" - would arrive as a third agent.
//
// It is a read of the same config map `task_send` refuses against a few lines below, not a
// second opinion about what an agent is: one list, one truth, and the refusal and this answer
// cannot drift.
func (o *operatorTools) agents(_ context.Context, in agentsIn) (string, bool) {
	proj, err := o.project(in.Project)
	if err != nil {
		return refused(err.Error())
	}
	names := agentNames(proj.cfg)
	if len(names) == 0 {
		return refused(fmt.Sprintf("%s runs no agents: its config has none, so there is nothing here to send work to.", proj.name()))
	}
	return said(strings.Join(names, "\n"))
}

// addIn is a directory to open, and the assent a directory with no config of its own needs.
type addIn struct {
	Path                 string `json:"path" jsonschema:"the project directory, absolute, or ~ for the home directory"`
	AcceptDefaultMailbox bool   `json:"acceptDefaultMailbox,omitempty" jsonschema:"say yes to a directory with no config.yaml taking the default mailbox of three directories under itself"`
}

func (o *operatorTools) projectAdd(_ context.Context, in addIn) (string, bool) {
	dir := operatorHomePath(strings.TrimSpace(in.Path))
	if dir == "" {
		return refused("project_add needs a directory: an absolute path, or one starting with ~")
	}

	rules := networkedProjectAdd
	if in.AcceptDefaultMailbox {
		rules = rules.acceptingDefaultMailbox()
	}
	res, err := addProjectUnder(dir, rules)
	if err != nil {
		// The argument is named back at the caller: the refusal it is answering is the
		// machine's own words about mailboxes, and a message has no --help to read.
		if !in.AcceptDefaultMailbox && holdsNoProjectConfig(dir) {
			return refused(err.Error() + "\n\nTo add a directory whose project config is written later, send acceptDefaultMailbox: true.")
		}
		return refused("not added: " + err.Error())
	}

	var b strings.Builder
	fmt.Fprintf(&b, "Added %s to the machine's list.\n", res.Added)
	switch {
	case res.NoProjectConfig && len(res.DefaultMailbox) > 0:
		fmt.Fprintf(&b, "  It holds no %s, so it took the default mailbox, which is where its tickets will be:\n", projectConfigName)
		for _, d := range res.DefaultMailbox {
			fmt.Fprintf(&b, "    %s\n", d)
		}
	case res.NoProjectConfig:
		fmt.Fprintf(&b, "  It holds no %s, so it is running on the machine's defaults.\n", projectConfigName)
	}
	for _, d := range res.Mailbox.Created {
		fmt.Fprintf(&b, "  created %s\n", d)
	}
	if res.Mailbox.ConfigProblem != nil {
		// The add stands; the project's own file does not. Said here because the alternative
		// is a project that is listed, watched, and quietly using a mailbox nobody chose.
		fmt.Fprintf(&b, "  Its own config.yaml will not read, so this mailbox may not be the one it meant: %v\n", res.Mailbox.ConfigProblem)
	}
	for _, f := range res.Unservable {
		fmt.Fprintf(&b, "  not served: %s: %v\n", f.Project, f.Err)
	}
	b.WriteString(o.serverTookList(res.Added))
	return said(b.String())
}

// serverTookList asks the running server to re-read the machine's list and says whether it
// took the project the caller just added.
//
// Writing the file and being watched are two different things: the server reads the list when
// it reloads, and a reload can refuse - a project whose config will not read is a warning and
// not a fault in the add, and a list that changed something a running server cannot move is a
// refusal. The caller is reading a message rather than a terminal, so the answer says which
// of those it is rather than leaving "added" to mean "eventually, maybe".
func (o *operatorTools) serverTookList(dir string) string {
	// The file this server reads is not necessarily the file the add wrote: serve may have
	// been started with -config. Saying so is the only way the reader can reconcile an add
	// that worked with a server that never heard of it.
	if o.machineFile != "" {
		if def, err := globalConfigPath(); err == nil && !samePath(def, o.machineFile) {
			return fmt.Sprintf("\nThe running server reads %s, and the list was written to %s, so it will not pick this project up until that file says so.",
				o.machineFile, def)
		}
	}

	res, err := o.side.reload()
	if err != nil {
		return fmt.Sprintf("\nThe running server refused to reload, so it is not watching %s yet: %v", projectName(dir), err)
	}
	for _, f := range res.Faults {
		if sameProject(f.Project, dir) {
			return fmt.Sprintf("\nThe running server re-read its list and cannot serve %s: %v. It is listed; nothing is watching its mailbox.", projectName(dir), f.Err)
		}
	}
	for _, w := range res.Watched {
		if sameProject(w, dir) {
			return fmt.Sprintf("\nThe running server took %s on: its mailbox is being watched.", projectName(dir))
		}
	}
	if slices.ContainsFunc(o.listed(), func(entry string) bool { return sameProject(entry, dir) }) {
		return fmt.Sprintf("\nThe running server is watching %s.", projectName(dir))
	}
	return fmt.Sprintf("\nThe running server reloaded and did not say it took %s on; check project_list.", projectName(dir))
}

// samePath is two spellings of one file: both made absolute and cleaned, which is the most
// a comparison can do about a file that may not exist yet on either side of it.
func samePath(a, b string) bool {
	aa, err := filepath.Abs(a)
	if err != nil {
		aa = filepath.Clean(a)
	}
	bb, err := filepath.Abs(b)
	if err != nil {
		bb = filepath.Clean(b)
	}
	return aa == bb
}

// plural is the s of a count, for the one place an answer counts out loud.
func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
