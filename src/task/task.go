package task

import (
	"strconv"
	"time"

	"go.yaml.in/yaml/v4"
)

// Header is the frontmatter of a task file: the routing and history that travel
// with a work item as one agent hands it to the next.
//
// Status is deliberately not a field; it is where the file lives. The three
// directories are config (mailbox.blocked, .active, .complete): blocked is parked
// for a person, active is the watched directory holding queued work, the .wip
// suffix on a file there means an agent is running it, and complete is finished.
type Header struct {
	// ID is the work item's identity, minted once by task new and never changed, so
	// it says the same thing in the frontmatter and in the file name. Nothing reads it
	// to decide where work goes - the file name is what the pipeline resolves, claims
	// and logs against, and an agent identifies itself with a run header rather than
	// with anything in a tool call - but it is what a person reading the file, or a
	// log line quoted back at them, recognizes. task send settles it: taken from the
	// name when absent, and refused when it disagrees with the name.
	ID string `yaml:"id"`

	// Agent names who runs this file next. Whoever re-drops the file into the
	// mailbox sets it, and it keys into the per-agent config (provider, model,
	// max).
	Agent string `yaml:"agent"`

	// Priority orders the queue: lower runs first, ties broken oldest-first.
	// Authors set it, and it can be edited while a file is still queued.
	Priority int `yaml:"priority"`

	// DependsOn names what this ticket builds on: a list of task references,
	// each one a full id or a pattern with *, resolved the same way every
	// command resolves a reference - in this project's mailbox, and in that
	// mailbox only. A dependency never carries a `<project>:` on the front of
	// it the way a command line's reference may: a task id holds no colon, so
	// one that does matches no ticket here, and "matches nothing" is the
	// poller's answer for "waits on nobody" - so the gate refuses it instead,
	// and the ticket goes back to blocked with the reason rather than running
	// early as though it had no dependency at all. See impossibleDependency
	// in mailbox.go.
	//
	// The mailbox holds the ticket until every task a reference matches is
	// finished, and a reference that matches nothing holds it to no one, so a
	// ticket may name work that is not written yet. Written by hand, like the
	// rest of the header: task new takes no flag for it.
	DependsOn []string `yaml:"depends-on,omitempty"`

	// Decisions counts how many times this ticket's next stage was picked by the
	// decision model: one for every multi-candidate hand-off that asked and got an
	// answer it acted on, and nothing else. A ticket a person sent, approved or
	// cancelled, a run that timed out, a run that ended without submitting and a
	// hand-off with a single candidate - which no model was asked about - all leave
	// it as it was, so it counts the workflow's own decisions rather than the runs
	// this ticket has been through. agent.maxHops is compared against it; see
	// workflow.go.
	//
	// It is written by the server where the decision is made, before the ticket is
	// published for the run that follows, so a server that stops in between reads
	// back the same number. A ticket written by hand, or by a server that predates
	// the field, has no count and is a ticket no model has decided anything about:
	// zero. Nothing but a decision moves it, and a person's hands are not one -
	// `task send` and `task approve` leave it as they found it - so the way to let a
	// ticket parked at the cap circulate again is to edit `decisions:` out of the
	// frontmatter.
	Decisions int `yaml:"decisions,omitempty"`

	// History holds one entry per attempt, oldest first, and is written by the
	// server rather than by an agent. It is also the only retry counter: an
	// agent's attempt count is how often it appears here, and its last entry
	// decides whether a retry is due.
	History []HistoryEntry `yaml:"history,omitempty"`
}

// HistoryEntry records one agent's attempt at a work item.
//
// The run id is what joins an attempt to everything else it left behind: the
// results under their heading in the body, the log at
// agent.logDir/<task id>/<agent>-<run id>.log, and the container's ai.orc.run
// label. Nothing else records which attempt produced what.
type HistoryEntry struct {
	// Run is the attempt's unique id, the same string the task file was named
	// with while it ran and the container was labeled with. A run id written by an
	// older version, or by hand, is not required to be there.
	Run string `yaml:"run,omitempty"`

	// Agent is who ran it; Attempts() and retry rules count on this.
	Agent string `yaml:"agent"`

	// Start is when the container was started, not when the file was claimed, so
	// time spent queued behind an agent's max shows up as a gap between entries.
	Start time.Time `yaml:"start"`

	// End is when the container exited. It is always written, including when the
	// run was killed, so an entry is never half-recorded. Elapsed time is
	// End.Sub(Start).
	End time.Time `yaml:"end"`

	// Exit is the container's exit code; 0 is success. A run killed at shutdown
	// lands here as a failed attempt.
	Exit int `yaml:"exit"`

	// Timeout is the deadline the run was stopped by, set only when it was killed
	// for outliving agents.<name>.timeout: zero is a run that ended on its own,
	// however it ended. With it set, the exit is the kill's rather than an answer,
	// and the body's entry under the run's heading explains why.
	Timeout time.Duration `yaml:"timeout,omitempty"`

	// Cancelled is set when the run was stopped from outside it - a task cancel
	// on its container, SIGTERM and, still running, a kill - rather than ending
	// on its own, timing out, or being nudged to a stop. With it set, the exit
	// is the stop's rather than an answer, and the body's entry under the run's
	// heading says it was a cancel.
	Cancelled bool `yaml:"cancelled,omitempty"`

	// Late is set when the run's submission arrived after the deadline that stopped it,
	// which is to say it was handed in inside the window agent.gracePeriod gives a run
	// for submitting what it has. It only ever travels with Timeout: the run ran out of
	// time and the work came anyway.
	//
	// The two together describe a different run from one that timed out with nothing to
	// show. This one has an entry of its own on the ticket, written by the run, and what
	// happened next was decided by what that entry said; the other has only the
	// supervisor's timeout entry. Reading the timeout alone would say the work was lost.
	Late bool `yaml:"late,omitempty"`

	// GoalCompleted is false when the run handed its results in and said the work was
	// incomplete: out of time, blocked, or a piece left out on purpose. It is what the
	// run claimed about its own work, in its submission's goal_completed argument, and
	// it is the history side of the " (goal not completed)" the submission's heading in
	// the body carries - so "was this stage handed in incomplete" is answerable without
	// reading the body.
	//
	// Only false is written. A run that finished, a run that never submitted, and a run
	// this server has no record of a claim from - one that submitted before a restart,
	// whose claim lives only in its heading - all leave it nil, and the entry says
	// nothing new, so every ticket written before the field existed reads as finished.
	GoalCompleted *bool `yaml:"goal_completed,omitempty"`
}

// MarshalYAML writes an attempt in flow style, so history is one entry per
// attempt instead of a five line block each:
//
//	history:
//	  - {run: 9f2c1a7b3d4e, agent: planner, start: "2026-11-06T00:14:03Z", end: "2026-11-06T00:16:52Z", exit: 0}
//
// Times are UTC, so the offset is always the single letter Z rather than the
// local zone the run happened to be in. Dropping even the Z would save one more
// column, but yaml.v4 reads a time.Time with strict RFC3339 and refuses a bare
// timestamp, so it has to stay.
//
// Two timestamps still push a real entry past the encoder's 80 column limit, so it
// usually folds "exit" onto a second line. That is presentation only: the break is
// inside a flow mapping, the entry still parses back whole, and grepping for
// {agent: finds it either way.
//
// An entry with no run id leaves the key out rather than writing run: ”, so a
// hand written entry stays as compact as a real one.
//
// Only the style is custom; decoding uses the struct tags, so these entries
// read back the same however they were written.
func (e HistoryEntry) MarshalYAML() (any, error) {
	node := func(value, tag string) *yaml.Node {
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value}
	}

	content := []*yaml.Node{
		node("agent", ""), node(e.Agent, ""),
		node("start", "!!str"), node(e.Start.UTC().Format(time.RFC3339Nano), "!!str"),
		node("end", "!!str"), node(e.End.UTC().Format(time.RFC3339Nano), "!!str"),
		node("exit", ""), node(strconv.Itoa(e.Exit), "!!int"),
	}
	if e.Timeout > 0 {
		content = append(content, node("timeout", "!!str"), node(e.Timeout.String(), "!!str"))
	}
	if e.Cancelled {
		content = append(content, node("cancelled", ""), node("true", "!!bool"))
	}
	if e.Timeout > 0 && e.Late {
		content = append(content, node("late", ""), node("true", "!!bool"))
	}
	if e.GoalCompleted != nil && !*e.GoalCompleted {
		content = append(content, node("goal_completed", ""), node("false", "!!bool"))
	}
	if e.Run != "" {
		content = append([]*yaml.Node{node("run", ""), node(e.Run, "")}, content...)
	}

	return yaml.Node{
		Kind:    yaml.MappingNode,
		Style:   yaml.FlowStyle,
		Content: content,
	}, nil
}
