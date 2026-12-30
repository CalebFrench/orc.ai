package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/CalebFrench/task"
	"go.yaml.in/yaml/v4"
)

// AgentSpec is one named agent: the model it runs and the instructions it is
// given. Agents live in a map keyed by name, and a task's `agent:` header is what
// selects one.
//
// Each field below says which of the three kinds it is: live, reload or restart.
// Every setting an agent carries is reload, because a run reads all of them when it
// starts and keeps them to its end. Max is the one the poll reads as well, so it is
// live. An agent appearing or going reloads too, with one proviso: removing an agent
// stops new claims at once and leaves a run already going alone, so its gate waits
// for it (see agentGateSet).
type AgentSpec struct {
	// Name is the key this agent is filed under, filled in by resolveAgent. It is
	// not written in the config file, where the key already says it - so it is none
	// of the three kinds, and the reload's list of what changed leaves it out, as it
	// leaves Instance below.
	Name     string `yaml:"-"`
	Provider string `yaml:"provider"` // reload: the catalog the containers read is rewritten with it
	Model    string `yaml:"model"`    // reload: likewise, and a run is started on it at its own beginning
	Prompt   string `yaml:"prompt"`   // reload: rendered once, when the run starts, so a change is the next run's

	// Max is how many runs of this agent may go at once.
	//
	// live: the poll applies it to the agent's gate at the top of every tick, so a
	// reload that raises it can let a queued ticket start on that tick and one that
	// lowers it stops new claims while the runs already going finish. The limit is a
	// count rather than a channel's capacity for exactly this reason; see agentGate.
	//
	// It is counted from this agent's containers on the whole machine, so what another
	// server is running for the same agent is off this number too; see capacity.go.
	// Unlike agent.max, which reads zero or less as "no cap", this one is floored at 1
	// when the config is loaded: zero here means one run of this agent, not an
	// unlimited number of them.
	Max int `yaml:"max"`

	// Nudges is how many times a run that stops without calling SubmitResults is told
	// to carry on or submit, before it is given up on. Unset, or 0, means two; a
	// negative value turns nudging off, for an agent whose runs are trusted to end
	// themselves.
	//
	// reload: counted out when the run starts its nudging, so a change is the next
	// run's; a run mid-nudge keeps the count it began with.
	Nudges int `yaml:"nudges"`

	// WorkMode is what this agent may do to the worktree mounted for it at /work: "ro",
	// the default, or "rw". Unset means read-only, so an agent has to be told it may change
	// the project rather than get that permission by omission - the mount is the guard, and
	// no amount of prompting writes through a read-only one. Every agent gets the task's
	// worktree; this decides the mode, not the source. See workSourceFor.
	//
	// reload: the container's mounts are built when the run starts, so the next run
	// gets the new mode and a container already up keeps the one it was given.
	WorkMode string `yaml:"workMode"`

	// Timeout is the deadline a run of this agent has, from when its container starts
	// to the end of the whole run, nudges included: a nudge is another turn on the
	// same run, so it buys no fresh time, and a container that has said nothing for
	// the whole of it is stopped exactly like one that has said everything - the check
	// is a clock, not a gap between lines. The elapsed it counts is the wall clock's,
	// so the time the machine spends suspended counts against the run as the time it
	// took; a deadline that passed during a suspend is found at the next check after
	// the machine wakes, and the checks are ten seconds apart - on the deadline
	// itself when the deadline is shorter - which is the whole of how late a stop can
	// be. When a run passes it the container is stopped and the task says so, with the
	// elapsed the wall clock had reached. A duration, as in 30m or 1h30m. Unset means
	// DefaultAgentTimeout, not no timeout; a value of zero or less, or one that does
	// not parse as a duration, is refused at load like a bad workMode.
	//
	// The same number bounds two waits, and only one of them is counted this way: how
	// long a run waits for one of this agent's slots is a time.Timer, so that wait
	// counts awake time. See lockAgents.
	//
	// reload: the deadline is set when the run starts, so a change applies to the
	// runs that start after it and never to one already counted down.
	Timeout *time.Duration `yaml:"timeout"`

	// GitDir is whether this agent's mount of the repository's git directory at
	// /repo.git is read-write. Every run gets the mount, read-only by default: git
	// can read the branch, the index and the refs, and it refuses to change them.
	// A commit needs the index and the branch written, and the worktree's own of
	// those live under /repo.git/worktrees/<task id>, so committing in a container
	// needs this set. It is this agent's decision only - write access to the
	// repository's git directory is not something the others inherit - and the
	// same mount carries hooks/ and every other worktree's metadata, which is what
	// a read-write agent gets in full rather than a corner of.
	//
	// reload: read when the run's mounts are built, so the next run's container is
	// the one with the difference.
	GitDir bool `yaml:"gitDir"`

	// Mounts is what this agent's container gets that the common docker.mounts does
	// not. An entry with a target a common entry already holds replaces it whole,
	// source and mode alike, rather than field by field - the rule agent entries
	// already use. See Mount.
	//
	// Layers append: an entry list this agent's own layer writes joins the list the
	// layers below it accumulated for the same agent, replacing the entries at the
	// targets it names, so a project that differs from the machine by one path names
	// that path and keeps the rest. !override and !reset say otherwise. See MountList.
	// An agent the layer goes on to name without any mounts therefore inherits the
	// ones below it named; only !reset leaves it with none.
	//
	// reload: as a list it is read whole when a run's container is built, so it
	// reaches the runs that start after the reload. The sources are checked when the
	// config is published, not when a container fails to start.
	Mounts MountList `yaml:"mounts"`

	// Next is what follows this agent's run: a map from the stage that may come
	// next to the question that picks it.
	//
	//   next: {review: ""}          # one candidate, so nothing is asked
	//   next:                       # several, so one of them is asked for
	//     commit: the work stands as it is
	//     coder: there are defects to fix
	//
	// A map of one is taken as it stands, and its question may be empty because
	// nothing reads it. A map of several is decided by one request to the decision
	// model, named once for the server as agent.decision.model rather than by the
	// stages, with each entry's question as that stage's criteria. See workflow.go.
	//
	// Unset is not a fourth shape but the default written out: an agent with no
	// next has exactly one stage, blocked, and its ticket waits there for a
	// person, which is what every run does today.
	//
	// reload: read when a run ends and its hand-off is worked out, so a chain edited
	// while a ticket is in flight is followed from the run that ends after the edit.
	Next map[string]string `yaml:"next"`
}

// The two stages a next map may name that are nobody's agent: blocked leaves the
// ticket where the end of a run already put it, waiting for a person, and
// complete runs the completion instead of handing on to another agent. Either may
// sit beside agent names in a map, so "let a person decide" can be one option a
// decision chooses between. Neither may be configured as an agent: a stage is
// where a ticket goes, not who runs on it.
const (
	stageBlocked  = "blocked"
	stageComplete = "complete"
)

// isReservedStage reports whether name is one of the two stages that belong to
// the pipeline rather than to an agent.
func isReservedStage(name string) bool { return name == stageBlocked || name == stageComplete }

// validateNext rejects a next map that could not be followed: one present but
// empty, a stage that is neither a configured agent nor one of the two reserved
// stages, and a map of several whose entry asks nothing - with more than one
// candidate something has to pick between them, and what picks is the question.
//
// A nil map is not under review: it is the default, and it means blocked.
func validateNext(name string, next map[string]string, agents map[string]AgentSpec) error {
	if next == nil {
		return nil
	}
	if len(next) == 0 {
		return fmt.Errorf("config: agents.%s.next is empty: name at least one stage, or leave it out to end the run in %s",
			name, stageBlocked)
	}
	for _, stage := range sortedKeys(next) {
		if _, ok := agents[stage]; !ok && !isReservedStage(stage) {
			return fmt.Errorf("config: agents.%s.next names %q, which is no configured agent and neither %q nor %q",
				name, stage, stageBlocked, stageComplete)
		}
		if len(next) > 1 && strings.TrimSpace(next[stage]) == "" {
			return fmt.Errorf("config: agents.%s.next offers %d stages, so %q needs the question that picks it",
				name, len(next), stage)
		}
	}
	return nil
}

// The two work modes an agent can be given. Committing is a decision on its own,
// agents.<name>.gitDir: the git directory is mounted read-only on every run, and
// the flag is what makes that one agent's copy read-write, which is what a
// commit to the worktree's own branch needs.
const (
	WorkModeReadOnly  = "ro"
	WorkModeReadWrite = "rw"
)

// DefaultNudges is how many times a run is told to carry on or submit when it stops
// without calling SubmitResults, unless agents.<name>.nudges says otherwise. Two: one
// for a turn that ended early, one for a run that forgot, and then it is a failure.
const DefaultNudges = 2

// DefaultAgentTimeout is the deadline a run gets when agents.<name>.timeout does
// not say: one hour, a starting point rather than a measurement.
const DefaultAgentTimeout = time.Hour

// DefaultGracePeriod is how long a run that passed its deadline is given to hand in what
// it has, on a machine that names no agent.gracePeriod.
//
// Three minutes because the window has to cover the rest of the turn that is running when
// the deadline fires plus one answer's worth of writing the results down: shorter than
// this and the ask catches runs mostly mid-tool-call, whose answer cannot arrive in time
// whatever it says; longer, and a container that answers nothing holds a machine slot for
// minutes at the end of every timed-out run.
const DefaultGracePeriod = 3 * time.Minute

// GraceWindow is the gracePeriod in force: DefaultGracePeriod where the machine names
// none, and the named value otherwise, which is how a zero or a negative turns the
// deadline's ask off rather than silently meaning the default.
func (a AgentSettings) GraceWindow() time.Duration {
	if a.GracePeriod == nil {
		return DefaultGracePeriod
	}
	return *a.GracePeriod
}

// RunTimeout is this agent's run deadline: the configured timeout, or the
// default when the spec was never validated - a nil there is the default, not
// a run that never stops.
func (a AgentSpec) RunTimeout() time.Duration {
	if a.Timeout == nil {
		return DefaultAgentTimeout
	}
	return *a.Timeout
}

// NudgeCount is the number of nudges this agent's runs get: negative is none, and
// validateAgents has already turned an unset 0 into the default.
func (a AgentSpec) NudgeCount() int {
	if a.Nudges < 0 {
		return 0
	}
	return a.Nudges
}

// The two kinds of mount an entry can be. A bind comes from the host; a tmpfs is an empty
// writable directory in memory, which is the only way a run gets somewhere to write that
// outlives nothing and hands nothing on the host write access.
const (
	mountTypeBind  = "bind"
	mountTypeTmpfs = "tmpfs"
)

// The two directories a relative mount source hangs under, which is a question the entry
// has to answer because a run is given two trees and they are not the same checkout.
//
// A worktree source is the tree this run was cut into: the branch's own copy of a file
// committed to the repository, which is what a fixture or a project config wants to be.
//
// A project source is the checkout the config was read from, and it exists for what no
// branch holds: the two files the server writes into docker.agentDir at startup. Those
// are never in a run's tree, because nothing commits them, so a mount of them measured
// from the tree would refuse the claim for a file that cannot exist on any branch. This
// is the setting that lets a project name those mounts without naming where the machine
// keeps it.
const (
	mountBaseWorktree = "worktree"
	mountBaseProject  = "project"
)

// Writable reports whether this agent's container gets /work read-write.
func (a AgentSpec) Writable() bool { return a.WorkMode == WorkModeReadWrite }

// Mount is one entry of a mount list, docker.mounts or agents.<name>.mounts. A bind
// entry, the default, has the container's path at Target coming from the host's Source.
// A tmpfs entry has no source: it is an empty directory in memory, writable by
// construction and gone with the container, which is how a run is given somewhere to
// write without anything on the host becoming writable.
//
// Mode is "ro" unless it says "rw", so a bind entry has to be told it may be written
// rather than getting that by omission - leaving it off cannot hand out write access by
// accident. A tmpfs is writable and has no mode: say neither source nor mode with one.
//
// Source is resolved at load only as far as it can be: ~ expands to the home directory
// and an absolute path stands as it is. A relative source is left exactly as written -
// the one setting in this file that is, where mailbox.* and agent.logDir become absolute
// as they are read - because which directory it hangs under is Base's answer, and neither
// of the two is a directory with the file in it until a task is claimed. toMounts does the
// joining, and stops the run when the source is not there. Target is the path inside the
// container, made absolute and cleaned. A mount at /work replaces the
// automatic entry workMode provides, source and mode alike.
type Mount struct {
	// Type is "bind", the default, or "tmpfs".
	//
	// reload: the entry as a whole is read when a run's container is built, so every
	// field below travels with it - a mount list is one setting to a reload, not four.
	Type string `yaml:"type"`
	// Source is the file or directory on the host. Absolute, or relative to Base.
	Source string `yaml:"source"` // reload: with the list it belongs to
	Target string `yaml:"target"` // reload: with the list it belongs to
	Mode   string `yaml:"mode"`   // reload: with the list it belongs to
	// Base is which directory a relative Source hangs under: "worktree", the default
	// and what every list written before it meant, or "project", the checkout the
	// config was read from - see mountBaseWorktree for the difference and why a run
	// needs both. An absolute Source is already somewhere, so naming a base beside one
	// is refused rather than ignored.
	//
	// reload: with the list it belongs to, and read again by the next run planned.
	Base string `yaml:"base"`
}

// MergeKind is what one config layer's mount list does to the lists the layers below
// it accumulated. A list with no tag appends, which is the vocabulary Compose uses
// for the same problem: a project whose only difference from the machine is two
// generated files should add those two rather than repeat every entry it wanted to
// keep, as replacing wholesale made it do.
type MergeKind int

const (
	// MergeAppend is a list with no tag: its entries join the ones below, and an entry
	// at a target one of them already holds replaces it.
	MergeAppend MergeKind = iota
	// MergeOverride is !override: the list is exactly these entries, and what the
	// layers below accumulated is gone.
	MergeOverride
	// MergeReset is !reset: the list is empty. The sequence has to be empty, because
	// "clear it, then add these" is what !override means, and accepting entries here too
	// would make the two tags one tag. So the clearing is written as the empty sequence,
	// !reset []: a bare !reset has no sequence to merge, and is refused as one.
	MergeReset
)

// The two tags a mount list may carry, spelled as Compose spells them. The tag sits on
// the sequence it fronts:
//
//	mounts: !override
//	  - {source: ./orc-agent, target: /tmp/.pi/agent}
const (
	mergeTagOverride = "!override"
	mergeTagReset    = "!reset"
)

// MountList is a mount list as one layer writes it: the entries, and beside them what
// they do to the layers below. docker.mounts and agents.<name>.mounts are of this type
// and nothing else is: every other list in the config still replaces wholesale.
//
// Saying nothing and saying none are different writings. A list with no entries and no
// tag - `mounts:`, or `mounts: []` - says nothing, and what the layers below accumulated
// stands; `!reset []` is the one that empties it.
type MountList struct {
	Merge   MergeKind
	Entries []Mount
}

// UnmarshalYAML reads the sequence and the tag in front of it. The tag is the reason the
// type exists: a []Mount would lose it, and the merge cannot be done until the layers
// below are beside it, which is where mergeMountLists and applyMountLists are.
//
// An anchored list and an alias naming it arrive as one node: the decoder follows the
// alias to the sequence it points at before it asks a type to read one, so a list
// written once and referenced twice is read the same way both times and nothing here has
// to follow anything.
//
// The entries are decoded with the same field checking as the rest of the config, so a
// typo inside an entry is refused rather than read as an empty field.
//
// A tag with no sequence after it reaches this as a value of its own and is refused: the
// tag belongs to a sequence, and a merge with nothing to merge has said which list it
// meant without naming one. An untagged nothing never gets here at all, because the
// decoder answers a setting with no value before it asks the type, and leaves it alone.
func (l *MountList) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.SequenceNode {
		if node.Tag == mergeTagOverride || node.Tag == mergeTagReset {
			// The tag arrived with nothing after it. It belongs to a sequence, and the
			// sequence is what is missing, so the answer says that rather than describing
			// a tag as though it were a mount entry.
			return fmt.Errorf("%s fronts the sequence it merges: %s [] clears a list, and %s with entries under it replaces one",
				node.Tag, mergeTagReset, mergeTagOverride)
		}
		return errors.New("a mount list is a sequence of entries, a source and a target each")
	}
	merge := MergeAppend
	switch node.Tag {
	case "", "!!seq":
	case mergeTagOverride:
		merge = MergeOverride
	case mergeTagReset:
		merge = MergeReset
		if len(node.Content) > 0 {
			return fmt.Errorf("%s clears the list and takes no entries of its own: %s is the one that replaces a list with the entries it names",
				mergeTagReset, mergeTagOverride)
		}
	default:
		return fmt.Errorf("a mount list is untagged (append), %s or %s; got %q",
			mergeTagOverride, mergeTagReset, node.Tag)
	}
	var entries []Mount
	if err := node.Load(&entries, yaml.WithKnownFields(true)); err != nil {
		return err
	}
	*l = MountList{Merge: merge, Entries: entries}
	return nil
}

// mergeMountLists is what one layer's list does to the accumulated one: the whole of
// the config's layering rule for mounts, and the only place MergeKind is read. It
// applies to docker.mounts and to each agent's own list, and to no other list.
//
// Appending replaces at the target rather than adding a second entry there, which is how
// one entry overrides one entry: a cross-layer duplicate is the merge's to resolve, and
// it is resolved before validateMounts runs.
//
// What the merge does not resolve is a layer naming the same target twice. The second
// entry is kept beside the first rather than merged into it, so the list the layers add
// up to still reads as the duplicate it is and validateMounts refuses it: two entries at
// one target in one layer's own writing is a mistake, not a merge to guess at.
//
// !reset answers with an empty list carrying no tag, which is what makes a layer that
// said nothing about a list safe to fold again: folding the accumulated list into itself
// changes nothing, whatever it came out of.
func mergeMountLists(lower, layer MountList) MountList {
	switch layer.Merge {
	case MergeReset:
		return MountList{} // the tag's own emptiness was checked where it was read
	case MergeOverride:
		return MountList{Merge: MergeOverride, Entries: cloneMounts(layer.Entries)}
	}

	merged := MountList{Entries: cloneMounts(lower.Entries)}
	// The first accumulated entry at each target, and the targets this layer has already
	// taken a slot in.
	at := make(map[string]int, len(merged.Entries))
	for i, m := range merged.Entries {
		key := mountTargetKey(m.Target)
		if _, seen := at[key]; !seen {
			at[key] = i // the first accumulated entry at a target is the one holding the slot
		}
	}
	taken := make(map[string]bool, len(layer.Entries))
	for _, m := range layer.Entries {
		key := mountTargetKey(m.Target)
		if i, ok := at[key]; ok && !taken[key] {
			taken[key] = true
			merged.Entries[i] = m // whole: source and mode alike, not field by field
			continue
		}
		merged.Entries = append(merged.Entries, m)
	}
	return merged
}

// cloneMounts is a list the merge can write into without reaching the layer's own.
func cloneMounts(entries []Mount) []Mount {
	if len(entries) == 0 {
		return nil
	}
	return append([]Mount(nil), entries...)
}

// mountTargetKey is a target as the merge compares them: absolute and cleaned where
// the entry says enough to tell, so /docs and docs name one mount, and exactly as
// written where it does not. A target that needs the run's tree is resolved later, by
// resolvePathsIn, and an empty one is refused by validateMounts rather than guessed at
// here.
func mountTargetKey(target string) string {
	key, err := mountTarget(target)
	if err != nil {
		return target
	}
	return key
}

// AgentSettings is the agent block: settings shared by every run.
type AgentSettings struct {
	// Preamble is shared text set after each agent's own prompt, and
	// SubmitInstructions explains the tool it finishes with, while PromptTemplate
	// places them around the task. All three have a hardcoded default that config
	// replaces.
	//
	// reload: all three are read when a run's prompt is rendered, which is once, at
	// its start, so a change reaches the next run and not the one being written to.
	Preamble           string `yaml:"preamble"`
	PromptTemplate     string `yaml:"promptTemplate"`
	SubmitInstructions string `yaml:"submitInstructions"`

	// LogDir is where the logs go, one subdirectory per task; unset saves nothing.
	// reload: the directory is opened when a run starts logging, so a reload sends
	// the next run's logs elsewhere while one already writing keeps its own file.
	LogDir string `yaml:"logDir"`

	// ShowThinking keeps pi's reasoning lines in the log. reload: read when a run's
	// renderer is built, so it is the next run that answers differently.
	ShowThinking bool `yaml:"showThinking"`
	// ShowEvents writes each of pi's records to the log by type alone -
	// [agent_end], [turn_start], [message_update] - before whatever that record
	// says. Off by default: it is how the log answers "what was pi doing", and it
	// is noise in a log somebody is reading for the work. It shows the records the
	// renderer otherwise drops, so a run that dies can be read for where it was.
	//
	// live: read per run, when that run's renderer is built, so a reload turns the
	// record lines on for the next run, and off again, without a restart.
	//
	// server-level: one process renders every run's log the same way, so this is the
	// machine's setting to make and a project's file naming it is refused.
	ShowEvents bool `yaml:"showEvents"`

	// Max is the machine's limit on our containers at once, across agents and across
	// the servers running them: the one cap that has to be counted from somewhere
	// other than this process, which is why it is counted from the containers the
	// docker daemon reports by their labels and reserved under a lock every server on
	// the machine takes. See capacity.go.
	//
	// It defaults to 4, which is deliberately not 1: the number is machine-wide, so a
	// default of one would mean a machine whose config said nothing running a single
	// container in total, and refusing to start anything at all while some other
	// server's container happens to be up. Zero or less means no cap - the reading a
	// config that defaulted nothing has to mean.
	//
	// server-level: the cap counts the containers up on the machine, which is one
	// number for the whole process and not one per tree, so a project's file naming it
	// is refused. What a project may still set is its own agents', at
	// agents.<name>.max, which caps one agent's runs within this cap.
	//
	// reload: read on every tick, alongside each agent's own agents.<name>.max, so a
	// reload that raises it can let a queued ticket start on the next tick and one
	// that lowers it stops new claims while the runs already going finish.
	Max int `yaml:"max"`

	// GracePeriod is how long a run that has passed its agents.<name>.timeout is given
	// to hand in what it has before its container is stopped. At the deadline the run
	// is asked once, in one message, to call SubmitResults immediately with whatever it
	// has - half-done work and all - and to start nothing new, and the window is the
	// time from the deadline in which that submission can arrive.
	//
	// The window is measured from the deadline and not from the moment the ask is
	// written, because the delay between the two is the machine's and not the run's: a
	// supervisor suspended when the deadline passed wakes to a window already partly
	// spent, and a window restarted at the ask would hand the run the whole sleep as
	// extra deadline. A window already spent when the deadline is noticed stops the run
	// with no ask at all, since what the ask is for can no longer arrive inside it.
	//
	// Zero or less turns the mechanism off: the run is stopped at its deadline exactly
	// as it was before the setting existed, and no ask is written.
	//
	// The window is spent inside the run's slot. The container is still up, so it
	// counts against agents.<name>.max and the machine's agent.max for as long as the
	// run is being asked to hand work in: a run in its window is a container, and
	// nothing about it is free because it has been told to stop.
	//
	// reload: read when a run's deadline is armed, so a change is the next run's; a
	// window already running keeps the length it started with.
	GracePeriod *time.Duration `yaml:"gracePeriod"`

	// Instance is the agent running the task a prompt is being built for. It
	// exists only during rendering and is not a config setting.
	Instance *AgentSpec `yaml:"-"`

	// MaxHops is how many times a decision model may be asked what happens to one
	// ticket, and answer, before the workflow stops where it is and waits for a
	// person. It caps the hand-offs that had more than one stage on offer, since
	// those are the ones whose answer can send a ticket back round - coder, review,
	// coder, review. The answers are counted on the ticket itself, as its
	// `decisions` count, rather than in anything this process keeps, so restarting
	// the server does not hand a looping ticket a fresh run of hops. Runs a person
	// sent, approved, cancelled or timed out are not decisions and are not counted,
	// and neither is a hand-off with a single candidate, which no model is asked
	// about: such a chain is uncapped by design, and a person who wants it bounded
	// gives the stage a second candidate. See workflow.go.
	//
	// reload: read at each hand-off, from the config the run claimed with, so a
	// reload caps the chains decided after it.
	MaxHops int `yaml:"maxHops"`

	// Decision is what a stage with more than one candidate is decided by: one
	// model, named once for the whole server rather than chosen by the stages, the
	// probability an answer has to reach to count as a choice, and the budget the
	// state it is given has to fit inside.
	//
	// reload: every field of it reloads; see DecisionSettings.
	Decision DecisionSettings `yaml:"decision"`
}

// DecisionSettings is the agent.decision block.
type DecisionSettings struct {
	// Model is the decision model's name as the router's catalog spells it - the
	// same name as the entries of the models.json the router is started with - and
	// the one thing a stage may not choose for itself.
	//
	// reload: the catalog the containers are given is rewritten from it, and a router
	// that will not answer for the new name refuses the reload rather than leaving a
	// decision to choose between models it does not serve.
	Model string `yaml:"model"`

	// Threshold is the probability the chosen stage has to reach for the ticket to
	// move: strictly between zero and one. A pointer is what tells an unset
	// threshold from one written down; see ChoiceThreshold.
	//
	// reload: read when a decision is asked, so the next question uses the new bar.
	Threshold *float64 `yaml:"threshold"`

	// Ticket and Result split the budget the state has to fit in, counted in
	// tokens: the ticket's own prose, then the submission the run just made. Neither
	// is negative and neither is a wall, and zero is a real setting - it drops that
	// half of the state altogether - which is how a decision is asked about the
	// submission alone; see DecisionBudget.
	//
	// reload: both are read when the state for a decision is built, so the next
	// decision is cut to the new budget.
	Ticket *int `yaml:"ticket"`
	Result *int `yaml:"result"`

	// Limit is the most tokens the state may take together with the question, which is
	// the context the decision model was started with - 8192 for the one serving this
	// workflow. Zero is no ceiling, and a ceiling smaller than ticket plus result is
	// refused at load rather than by a router that answers 400 to a prompt it cannot
	// hold. The question itself is what the headroom is for: a state that fills the
	// context leaves nothing to ask in.
	//
	// reload: it is a check on the other two, so a reload that raises it takes effect
	// with the budget the next decision is built from.
	Limit int `yaml:"limit"`

	// KeyFile is a file whose whole contents are the key the decision endpoint
	// wants, trimmed; KeyEnv names an environment variable holding it instead. At
	// most one of them is set, and the key is never written into this file. A
	// router that wants no key has neither, which is the default.
	//
	// reload: read when a decision is asked, so a key rotated in the file, or set
	// differently in the environment, is used by the next decision.
	KeyFile string `yaml:"keyFile"`
	KeyEnv  string `yaml:"keyEnv"`
}

// The defaults of the decision block and of the hop cap: a starting point rather
// than a measurement, and the config file's comments say as much.
const (
	DefaultDecisionThreshold = 0.6
	DefaultDecisionTicket    = 5000
	DefaultDecisionResult    = 3000
	DefaultMaxHops           = 6
)

// ChoiceThreshold is the probability a decision's answer has to reach: the
// configured one, or the default when the block was never read from a file - a
// nil there is the default, not a threshold of nothing.
func (d DecisionSettings) ChoiceThreshold() float64 {
	if d.Threshold == nil {
		return DefaultDecisionThreshold
	}
	return *d.Threshold
}

// DecisionBudget is the state's two shares in tokens, configured or default. They
// are a floor rather than a wall: a half shorter than its share leaves the rest to
// the other, so a long submission is not cut off by a ticket of a dozen words.
// See buildDecisionState.
func (d DecisionSettings) DecisionBudget() (ticket, result int) {
	ticket, result = DefaultDecisionTicket, DefaultDecisionResult
	if d.Ticket != nil {
		ticket = *d.Ticket
	}
	if d.Result != nil {
		result = *d.Result
	}
	return ticket, result
}

// HopLimit is the cap on how many times a model may have decided what happens to
// one ticket: the configured one, or the default when the settings were never read
// from a file.
func (a AgentSettings) HopLimit() int {
	if a.MaxHops <= 0 {
		return DefaultMaxHops
	}
	return a.MaxHops
}

// validate refuses a decision block that could not be used: a threshold that is
// not a probability, and a budget half that is negative. Zero is allowed and is not
// the same as unset: unset takes the default for that half, zero drops it. The model
// is checked against the router's catalog where the catalog is read, in
// writeModelsConfig, since that is the one place that knows what the router serves.
func (d DecisionSettings) validate() error {
	// Above zero and below one, the ends left out: a threshold of one refuses every
	// answer a model can give, and a threshold of zero takes one made on nothing.
	if d.Threshold != nil && (*d.Threshold <= 0 || *d.Threshold >= 1) {
		return fmt.Errorf("config: agent.decision.threshold is %v: want a probability above zero and below one", *d.Threshold)
	}
	if d.Ticket != nil && *d.Ticket < 0 {
		return fmt.Errorf("config: agent.decision.ticket is %d: want a count of tokens, zero or more", *d.Ticket)
	}
	if d.Result != nil && *d.Result < 0 {
		return fmt.Errorf("config: agent.decision.result is %d: want a count of tokens, zero or more", *d.Result)
	}
	if d.Limit < 0 {
		return fmt.Errorf("config: agent.decision.limit is %d: want a count of tokens, zero or more", d.Limit)
	}
	if ticket, result := d.DecisionBudget(); d.Limit > 0 && ticket+result > d.Limit {
		return fmt.Errorf("config: agent.decision.ticket and result add up to %d tokens, over the %d agent.decision.limit sets: the state has to leave room for the question",
			ticket+result, d.Limit)
	}
	if strings.TrimSpace(d.KeyFile) != "" && strings.TrimSpace(d.KeyEnv) != "" {
		return fmt.Errorf("config: agent.decision sets both keyFile and keyEnv: name one, since there is no order between two credentials")
	}
	return nil
}

// DecisionKey returns the key to send as a bearer token to the decision endpoint,
// and where it came from so a refusal can say which source was used. Both empty
// means no key is configured, which is what a router wanting none looks like.
//
// The value is read at the moment it is needed and is never logged: the source is
// what a person needs to see when a request is refused.
func (d DecisionSettings) DecisionKey() (key, source string, err error) {
	if file := strings.TrimSpace(d.KeyFile); file != "" {
		path, err := resolveMountSource(file)
		if err != nil {
			return "", "", fmt.Errorf("config: agent.decision.keyFile %q: %w", file, err)
		}
		source = "file " + path
		data, err := os.ReadFile(path)
		if err != nil {
			return "", source, fmt.Errorf("config: agent.decision.keyFile: %w", err)
		}
		key = strings.TrimSpace(string(data))
		if key == "" {
			return "", source, fmt.Errorf("config: agent.decision.keyFile %s is empty: it holds the key and nothing else", path)
		}
		return key, source, nil
	}
	if name := strings.TrimSpace(d.KeyEnv); name != "" {
		source = "env " + name
		key := strings.TrimSpace(os.Getenv(name))
		if key == "" {
			return "", source, fmt.Errorf("config: agent.decision.keyEnv %s is not set in this environment", name)
		}
		return key, source, nil
	}
	return "", "", nil
}

// The config is written at two levels, and every setting belongs to exactly one of
// them.
//
// The server's are the ones a process can only have one of: the port it listens on,
// the projects it watches, the cap on how many containers are up on the machine, how
// it renders a log, and how often it scans. A project's file that names one is refused
// rather than ignored: a second opinion on the port, the cap or the cadence would be
// obeyed by nobody or by everybody, and a setting quietly dropped is worse than a file
// that will not load.
//
// A project's are everything about a tree, a mailbox or an agent. The machine's file
// may name those too, as the default every project inherits; a project that names one
// uses its own for the runs it owns.
//
// serverSettings and settingLevel are the split, in one place, and the merge asks them
// for every key a layer sets.
type configLevel int

const (
	// projectLevel is a setting about one tree, one mailbox or one set of agents:
	// the machine's value is the default, and a project's own value wins for that
	// project.
	projectLevel configLevel = iota
	// serverLevel is a setting a process can only have one of, so only the
	// machine's file may say it.
	serverLevel
)

// String spells the level out: whose setting a path is, which is the question, and not
// something 0 and 1 answer.
func (l configLevel) String() string {
	if l == serverLevel {
		return "the server's"
	}
	return "a project's"
}

// serverSettings is the whole of the split: the settings a process can only have one
// of, each with the reason it is the process's rather than the tree's. Everything the
// config can set that is not in here is a project's, and the machine's value of it is
// the default a project inherits - except for the settings listed in
// projectOnlySettings, which inherit nothing.
var serverSettings = map[string]string{
	"server.port":          "a process binds one port, and every container it starts is told that one",
	"server.projects":      "the projects one server watches belong to that process, not to a tree",
	"server.projectsRoots": "the ring a project may be opened from is the whole machine's answer, not one tree's",

	// The operator endpoint's two settings, for the port's shape of reason and one
	// more besides: the socket is the machine's to bind, and the secret that opens it
	// opens every project on the machine, so it is nothing a project gets to write -
	// least of all in a file that travels with a repository.
	"server.operatorPort":      "a process binds one operator socket, and it binds it once, at startup",
	"server.operatorTokenFile": "the bearer token that opens the operator endpoint opens every project on the machine, so it is the machine's secret and not one project's",
	"agent.max":                "it holds to one number of containers up on this machine at once, counted across every project",
	"agent.showEvents":         "one process renders every log line the same way",
	"mailbox.poll":             "a process scans on one cadence, and it cannot scan two",
}

// projectOnlySettings are the project's settings that the machine's file may not write
// even as a default. They are the exception to the rule above, and they are separate
// because inheriting is not always harmless: the machine's value of most settings says
// how this machine does a thing, which a project can live with, while the value of these
// says what a project *is* - the image its containers are built from, the script that
// decides its tree is sound. Inherited, each is a project running a toolchain it never
// chose, checked by a script written for somebody else's language: that is how one
// project came to build its code in another project's image with its own never written.
//
// Nothing supplies them, so a project that leaves one out is answered where the setting
// is asked for - validateImage at load, which makes the project invalid and skips its
// claims, and resolveChecks at the completion that needs the script.
var projectOnlySettings = map[string]string{
	"docker.image": "it names an image built from this repository's own Dockerfile, so a machine-wide value has every project running in somebody else's toolchain",
	"checks.run":   "it is how one project decides its own tree is sound, and a machine-wide script is the hardcoded gate this setting replaced, arriving by inheritance instead of by name",
	"checks.image": "it names the image one project's check runs in, and it means nothing without that project's own checks.run",
}

// projectOnlyReason answers, for a dotted setting path spelled the way configDiff spells
// them, whether the machine's file may write it even as a default, and the reason it may
// not.
func projectOnlyReason(path string) (string, bool) {
	reason, ok := projectOnlySettings[path]
	return reason, ok
}

// settingLevel answers, for a dotted setting path spelled the way configDiff spells
// them - agent.decision.model, agents.coder.max - which level of the config owns it.
// The server's settings are all exact leaves, so everything below a name the file
// invents, an agent's own max among them, is a project's.
func settingLevel(path string) configLevel {
	if _, ok := serverSettings[path]; ok {
		return serverLevel
	}
	return projectLevel
}

// configLayer is one of the two files the config is read from: which of the two levels
// a file writes at.
type configLayer int

const (
	// machineLayer is this machine's own config, which holds the server's settings
	// and the defaults for every project setting.
	machineLayer configLayer = iota
	// projectLayer is one project's file: the config.yaml of the directory the command is
	// about, which selectProject found and named for the load. It is never the -config
	// argument - that names the machine's file, and has since a project became a directory
	// rather than a file someone pointed at. Its server-level settings are refused.
	projectLayer
)

// OrcAiConfig is the whole configuration, and the thing a reload replaces.
//
// Every setting in it is one of three kinds, and each field says which:
//
//   - live, read on every tick or every run, so the loop is already asking the live
//     config: mailbox.poll, agents.<name>.max, agent.showEvents.
//
//   - reload, read at startup and read again by a reload, reaching the next run or
//     the next decision: everything an agent carries, agent.decision, agent.maxHops,
//     docker.image, docker.mounts, docker.modelBaseURL.
//
//   - restart, a fact the process is committed to rather than a value it reads.
//     There are six, and a reload that moves one is refused with the setting named:
//
//     server.port          it is a bound socket
//     server.operatorPort  it is a bound socket too, and no reload opens a listener
//     docker.workDir       it is the repository every worktree is cut from
//     mailbox.blocked      the ticket files are already there
//     mailbox.active       the ticket files are already there
//     mailbox.complete     the ticket files are already there
//
// A run keeps the config it claimed its ticket with, so nothing a reload changes
// reaches a run already going. See reload.go and, for what a reload answers, the
// POST /reload handler.
type OrcAiConfig struct {
	// loadedFrom are the files that were read, lowest layer first. Unexported, so a
	// prompt template cannot reach it; it is only here so the server can say at
	// startup which config it is running on. Not a setting of any kind: reloads read
	// the same layers the process started from and report the difference in what
	// they say, not in where they came from.
	loadedFrom []string

	// projectFile is the project's own config.yaml: the file this load read over the
	// machine's, or - when an optional one was not there - the file it would have read.
	// Unexported like loadedFrom, and not a setting of any kind: it is here so a refusal
	// about a project's own setting can name the file to write it in, which is the only
	// advice a person can follow. A load with no project (`serve`) leaves it empty.
	projectFile string

	// projectWritten says whether that file was there to read. It is what separates a
	// project that left one of its own settings out - refused, because the setting is the
	// project's to write - from a directory that is not a project at all, which is
	// answered by missingProjectConfig instead. Unexported, and no setting of any kind.
	projectWritten bool

	// Git is where runs get a tree of their own: every agent runs in a worktree of the
	// repository docker.workDir sits in, at <git.worktreeDir>/<task id> on a branch named
	// <task id>, mounted read-only or read-write according to workMode. That is what makes
	// a run separable - a run that goes wrong changes a branch nobody is standing in - and
	// resumable - a second run of a ticket finds the directory and the branch the first one
	// left - and what lets a review read the tree the coder wrote in.
	//
	// reload, field by field below.
	Git struct {
		// WorktreeDir is the directory the per-task worktrees are created under, one
		// subdirectory per task. Unset means a sibling of the repository root named
		// <repo folder name>-wt, worked out from git when a worktree is first needed -
		// not from docker.workDir, which may point inside the repository.
		//
		// reload: asked when a run's tree is cut or found, so the next run looks in
		// the new place. A worktree already cut sits where it was cut, and a run in
		// flight is standing in it.
		WorktreeDir string `yaml:"worktreeDir"`

		// AuthorName and AuthorEmail are the identity a run commits under, exported
		// to every container as the four GIT_AUTHOR_* and GIT_COMMITTER_* variables.
		// Both are optional: the container's HOME is /tmp, which has no .gitconfig,
		// so without them git is left to its own devices - which for a commit means
		// it fails to find an identity and says so.
		//
		// reload: exported when a container is built, so the next run commits under
		// the new identity and one already up has the environment it started with.
		AuthorName  string `yaml:"authorName"`
		AuthorEmail string `yaml:"authorEmail"`
	} `yaml:"git"`

	Server struct {
		// Port is where the MCP server listens, and the port agent containers
		// connect back to through host.docker.internal. Defaults to 8765, which is
		// open to them.
		//
		// server-level: one process binds one port, so only the machine's file may
		// name it, and a project's file that does is refused.
		//
		// restart: it is a bound socket. The listener is opened once, at startup, and
		// the mcp.json the containers are handed names that port as the way back to
		// this server - so a reload that moved it would leave the running server on
		// one port and every future container told to reach another.
		Port int16 `yaml:"port"`

		// Projects is the list of the projects this server watches. An empty list is
		// the default, and it is the whole of what a server of this build polls: the
		// process reads no project's config.yaml to start - see serveConfig - so which
		// project one server works on is not settled by a command line yet, and polling
		// this list is the ticket after the one that made the list readable.
		//
		// server-level, like the port: a process watches one list, so this is the
		// machine's setting to write and a project's file naming it is refused.
		//
		// Every entry is an absolute path, and a relative one is refused at load - see
		// validateProjects. `orc.ai project add` writes the list through absProjectPath,
		// so a file the tool edited already says so; the refusal is for a hand-written one.
		//
		// `orc.ai project add`, `remove` and `list` in cmd_project.go are what edit it,
		// and a server says at startup which list it is watching. Watching the list -
		// polling each project in it for tickets - and serving it to something that
		// asks are later tickets.
		Projects []string `yaml:"projects"`

		// ProjectsRoots is the directories a project may be opened from: the ring
		// around `orc.ai project add`. A path outside every root is refused with the
		// path, the roots and this setting named, and with nothing created - no mailbox
		// directories, no list entry. Containment is decided on the filesystem, not on
		// the spelling: symlinks are resolved out of both sides before the compare, so
		// a path that only a string agrees is inside does not pass. See
		// project_roots.go, which is where the gate lives.
		//
		// Entries expand the way docker.mounts sources do - a leading ~ is the home
		// directory, an absolute path is cleaned - because a root is a thing a person
		// writes by hand; a relative one after that expansion is refused, since the
		// machine's file has no directory to measure it from, which is the same
		// reasoning validateProjects states for server.projects.
		//
		// Unset means two things, because the two callers are two things: at a keyboard
		// `project add` goes where the person typed it, as it always has, while the
		// operator surface - an add made by a model reading a message, with no eyeballs
		// on the machine and no remove beside it - refuses with this setting's name in
		// the error. A machine that has never heard of roots is not a machine where a
		// message opens a project in an arbitrary directory.
		//
		// server-level, like projects and the port, and for the same shape of reason:
		// the ring is the machine's answer to where projects may open, and one server
		// per machine can hold one answer.
		//
		// restart in spirit, though nothing here reloads it: the gate reads the
		// machine's file fresh on every add, so a written root binds the next add the
		// way it is written; no run, container or watch reads it at all.
		ProjectsRoots []string `yaml:"projectsRoots"`

		// OperatorPort is the second listener: the port the operator-facing MCP
		// endpoint binds, beside the run-facing one at server.port. Zero, which is the
		// default, means there is no operator endpoint at all and the keyboard stays
		// the only way in - the shape every machine had before this setting existed,
		// and the safe answer for a machine that has not decided to expose itself.
		//
		// It is a second port rather than a second set of tools on server.port because
		// the two surfaces prove their caller differently. A run proves itself with the
		// run id this process minted and handed it, in a header, from a container on
		// this machine; an operator proves itself with a bearer token, because it is
		// whoever is holding a phone. Two doors and two locks - and neither lock
		// unlocked by a request that happens to carry the other's credentials.
		//
		// server-level, like the port beside it: one process binds one socket.
		//
		// restart: it is a bound socket, and no reload opens a listener.
		OperatorPort int16 `yaml:"operatorPort"`

		// OperatorTokenFile is the file the operator endpoint reads its bearer token
		// from, and the only place that token is written down. It is read on every
		// request rather than once at startup, because the way to take back access to
		// a machine you exposed is to rewrite the file, and a token cached in memory
		// would keep working until a restart nobody was waiting for.
		//
		// The file holds nothing but the token: one line, trailing newline optional.
		// It must be mode 0600, and it must sit outside every repository, worktree
		// directory, log directory and agent directory on the machine - a secret
		// inside a tree a run mounts, or a directory a run is handed, is a secret
		// every run can read. That is the leak this endpoint must not create, so it is
		// refused at load rather than left to whoever wrote the file: see
		// validateOperatorEndpoint.
		//
		// server-level, like the port: the key opens every project on the machine, so
		// a project's file naming it would be a project handing out its own keys.
		//
		// reload: the path is read off the live config with every request, so pointing
		// it at a new file is a reload, which is what rotating the secret into a new
		// file needs. Whether the endpoint exists at all is server.operatorPort's,
		// which is a bound socket and a restart.
		OperatorTokenFile string `yaml:"operatorTokenFile"`
	} `yaml:"server"`

	Docker struct {
		// Image is the container image every run starts from.
		//
		// It is the project's to write and nobody else's to supply: project-only, so the
		// machine's file is refused for naming it and no default stands behind a project
		// that says nothing. The value names an artifact built from that repository's own
		// Dockerfile, which is the one thing a machine cannot know about a tree.
		//
		// reload: named when a container is created, so the next run is the one on
		// the new image and a container already up keeps the one it was started from.
		Image string `yaml:"image"`

		// WorkDir is the host directory a read-only agent mounts at /work, and the
		// directory that sits in the repository a writable agent's worktree is cut
		// from. Defaults to the working directory of the server.
		//
		// restart: it is the repository every worktree is cut from, and it is what a
		// relative mount source resolves against - so a reload would leave the trees
		// already cut, and the mounts already resolved, pointing into a repository
		// the server no longer works on. A run's whole claim reads it through the
		// config it started on.
		WorkDir string `yaml:"workDir"`

		// AgentDir is the host directory that becomes pi's agent directory in a
		// container: the server writes its two generated files into it at startup -
		// mcp.json, the way back to this server, and models.json, the catalog of
		// whatever modelBaseURL serves - and a configured mount puts it where pi
		// looks, /tmp/.pi/agent under the container's HOME. Unset writes nothing,
		// and leaves the agents with no way to submit results.
		//
		// reload: a reload that moves it regenerates the two files in the new
		// directory before publishing, so the next run reads them from wherever the
		// config now says. A mount that names the old directory by path is a setting
		// of its own, and moves with it - docker.mounts.
		AgentDir string `yaml:"agentDir"`

		// ModelBaseURL is the OpenAI-compatible endpoint the containers are told
		// to talk to, without the /v1, e.g. http://192.168.1.77:8192. At startup the
		// server asks it what it is serving and writes the catalog pi reads as
		// models.json.
		//
		// It has to be an address a container resolves, and it has to be written
		// down: llama.cpp is not one of the providers pi knows out of the box, so
		// without a catalog --provider llama.cpp is simply unknown. Unset writes
		// nothing, and agents use whatever pi's image and auth.json already give them.
		//
		// reload: the catalog is asked of the endpoint and rewritten before the new
		// config is published, so the change reaches the runs that start after the
		// reload - and an endpoint that will not answer refuses the reload rather
		// than publishing a config whose runs have no models.
		ModelBaseURL string `yaml:"modelBaseURL"`

		// Mounts is what every agent's container gets of the host besides the
		// automatic /work entry that workMode provides. See Mount.
		//
		// Layers append: what a project's file writes joins what this machine's
		// accumulated, entry by entry and replacing at the target, so a project that
		// differs by two generated files names those two instead of repeating every
		// entry it wanted to keep. !override replaces the accumulated list with exactly
		// its entries and !reset clears it. See MountList.
		//
		// reload: built per container, so the runs that start after it get the list
		// as it now reads. Its sources are checked when the config is published.
		Mounts MountList `yaml:"mounts"`
	} `yaml:"docker"`

	// Checks is how this project decides its tree is sound. It is the one gate orc.ai
	// runs on a tree rather than on a run, and it is the orchestrator's only question
	// about the language the tree is written in - which is why the answer is the
	// project's to write and not this program's to guess.
	//
	// There is no default. A project that declares no checks.run cannot be completed:
	// `orc.ai complete` refuses with the setting and the file named, because a merge
	// nobody checked must not look like a merge that passed.
	//
	// reload, both fields: a completion reads them when it reaches the gate after its
	// merge, so a change reaches the next completion and no run in flight.
	Checks struct {
		// Run is the shell script the merged tree has to pass, run as one script with
		// `sh -e` from the repository's root, in a container made from docker.image
		// (or checks.image) with that repository mounted read-only and its caches under
		// /tmp. The first non-zero exit fails the completion, and the whole of the
		// script's output goes into the refusal.
		//
		// Unset, or set to nothing, is refused by the completion rather than read as
		// "no checks": that is a decision a person writes down as one, and an empty
		// string is not it.
		Run string `yaml:"run"`

		// Image is the image to run checks.run in, for a project whose check needs a
		// toolchain its agent image does not carry - a Python project whose agent image
		// is a Node one. Unset means docker.image, the image every run starts from.
		//
		// It names an image and nothing to run in it, so it is refused at load when
		// checks.run is not set as well.
		Image string `yaml:"image"`
	} `yaml:"checks"`

	// Agent is the settings every run shares. reload, except agent.showEvents,
	// which the loop reads per run and is therefore live.
	Agent AgentSettings `yaml:"agent"`

	// Agents are keyed by name, which is what a task's agent header names.
	//
	// reload: every field of an entry reloads (see AgentSpec), and so does the set of
	// names itself - an agent added is claimable from the tick that reads the new
	// config, and one removed stops being claimable while any run of it is up.
	Agents map[string]AgentSpec `yaml:"agents"`

	// Mailbox holds the three task directories. They are independent paths, not
	// relative to one another: blocked is drafts and parked work, active is the
	// watched directory holding every queued and in-flight task, complete is
	// finished work.
	Mailbox struct {
		// Blocked, Active and Complete are the three task directories: restart, all
		// three. The ticket files are already sitting in them, under names that say
		// which stage each is in, and a run mid-flight has its worktree and its .wip
		// file named from the ones it was claimed with - so moving them under a
		// running server would leave a queue nobody is watching and a run whose
		// result has nowhere to go.
		Blocked  string `yaml:"blocked"`
		Active   string `yaml:"active"`
		Complete string `yaml:"complete"`

		// Poll is how often the active directory is scanned.
		//
		// server-level: a process scans on one cadence, so this is the machine's
		// setting to make and a project's file naming it is refused.
		//
		// live: the scan re-arms its own timer from the live config, so the wait
		// after a reload is the new interval and a reload that made it shorter shows
		// up on the next tick. Zero falls back to DefaultMailboxPoll.
		Poll time.Duration `yaml:"poll"`

		// TaskExt is the list of extensions a task file may carry, as in
		// mailbox.taskExt: a file is a task only if its name, once the state
		// suffixes are removed, ends in one of these. Unset defaults to [.md]; an
		// explicitly empty list is refused, because a mailbox that accepts nothing
		// is never what anyone means, and it would fail silently. resolvePathsIn
		// normalizes each entry to a lowercase dotted form.
		//
		// reload: the list is read on every scan and when a run names its own files,
		// so a new extension takes effect at the next tick. Files already claimed are
		// named by the extension they arrived with, which no reload rewrites.
		TaskExt []string `yaml:"taskExt"`
	} `yaml:"mailbox"`
}

// loadConfig reads the configuration in three layers, each winning over the last
// key by key: the defaults below, this machine's file, then the project's - the
// project being the one at path, or the one the process is standing in when path is
// empty.
//
// This is the shape a command line no longer has: `-config` names the machine's file,
// not the project's, and the project is picked by the directory it lives in. A caller
// with a command line in front of it goes through selectProject, which is where those
// two are named apart, and the server's own load is serveConfig, which reads no project's
// file at all.
//
// Which leaves this a function every caller of is a test. It stays because those tests
// hold one project's file on disk and want the machine's default beside it - the reload
// fixtures through newConfigHolder, and the config tests that name a project's config
// directly - and a shim that says "this file is the project layer, the machine's own file
// is wherever the machine keeps it" is the thing they are testing. No command reaches it:
// a project is a directory now, and loadLayers, which the directory callers go through, is
// where the two files are named apart.
//
// A yaml decoder only sets the keys a file mentions, so a project can override one
// setting and inherit everything else from the machine. Blocks, maps and lists merge
// and replace as decodeConfig describes.
//
// Each layer is read at its own level: the machine's file may set anything, and what
// it sets of a project's settings is the default every project inherits, while a
// project's file is refused for naming one of the server's settings - which is what
// makes one machine config honest about what it shares. See settingLevel.
//
// Relative paths are resolved against the working directory, not the file they came
// from, so the machine's file should hold absolute paths or nothing at all.
func loadConfig(path string) (*OrcAiConfig, error) {
	path = strings.TrimSpace(path)
	// A project's file the caller named has to be there. An empty path means the
	// working directory's own ./config.yaml, which need not be.
	if path == "" {
		return loadLayers("", "", "", projectConfigOptional)
	}
	return loadLayers("", path, "", projectConfigRequired)
}

// configLayerFile is one file to read at one level of the layering, and optional says
// this load can go on without it - which is a property of who asked, not of the file.
type configLayerFile struct {
	file     string
	optional bool
	level    configLayer
}

// projectConfigPolicy is what a load should do about the project's half of the layering,
// which is a three-way question once a command line picks the project by its directory
// rather than by a config file named on the command line:
//
//   - projectConfigRequired: the file is a project's config.yaml and had better exist,
//     because the command line pointed at that directory - `-C <dir>`, `<project>:<ref>`,
//     `status <project>` - and a person who typed a path has to be told when it is not a
//     project. Nothing else is read in to fill the gap.
//   - projectConfigOptional: the directory may hold no config.yaml, because it is the
//     working directory and nobody promised it was a project. A scratch tree, and the
//     directory a `task new` has always been able to run from.
//   - projectConfigNone: there is no project to read at all, and no directory standing in
//     for one. This is `serve`: a machine's process, whose working directory is not an
//     input, whose projects are the list in the machine's file, and each of which is read
//     from its own directory when its turn comes.
type projectConfigPolicy int

const (
	projectConfigOptional projectConfigPolicy = iota
	projectConfigRequired
	projectConfigNone
)

// loadLayers is the same three layers with the two files named apart, which is what a
// command line has once `-C` and `-config` mean what they now mean:
//
//   - serverFile is the machine's own config - what `-config` names - and "" is the one
//     at globalConfigPath(). A file the caller named has to exist; the machine's own
//     file may be missing, since a machine that never wrote one says nothing.
//   - projectFile and policy say which project's config goes over the top of it, and how
//     much to insist there is one. projectConfigNone reads no third layer whatever
//     projectFile says, since a load with no project has no file to read.
//   - base is the directory every relative setting in either file is meant against -
//     the project's directory, so that `-C /srv/other` means that project's tickets and
//     not the ones under the caller's feet. It is one base for the merged result rather
//     than one per file, because the layers are merged before anything is resolved: a
//     relative `mailbox.blocked: ./mb/blocked` written in the machine's file and read
//     under a `-C` project lands in that project, not under the directory the command was
//     typed in. "" says the working directory, which is what it has always been, and what
//     it stays for a server: with no project to read, a server has no directory of its own
//     either - the other reason its file should hold absolute paths or nothing at all.
//
// One list is deliberately left unmeasured by base: server.projects, which is the machine's
// and so has no project to hang under. It is refused rather than resolved - see
// validateProjects - and a list added to the walk above should be asked the same question
// first: whose path is this, and whose directory measures it?
func loadLayers(serverFile, projectFile, base string, policy projectConfigPolicy) (*OrcAiConfig, error) {
	cfg := &OrcAiConfig{}
	// 8765 because agent containers reach the MCP endpoint through
	// host.docker.internal, and this is the port open to them.
	cfg.Server.Port = 8765
	// No image here, and no machine-wide one either: see projectOnlySettings and
	// validateImage. A default would be a project running a toolchain it never named.
	cfg.Docker.WorkDir = "."
	cfg.Docker.AgentDir = "./orc-agent"
	cfg.Agent.ShowThinking = true
	// 4 rather than 1: agent.max is counted across every server on the machine, so a
	// default of one would serialise a machine whose configs said nothing, and leave one
	// project waiting on another project's container. See AgentSettings.Max.
	cfg.Agent.Max = 4
	cfg.Agent.Preamble = defaultPreamble
	cfg.Agent.PromptTemplate = defaultPromptTemplate
	cfg.Agent.SubmitInstructions = defaultSubmitInstructions
	cfg.Mailbox.Blocked = "./tickets/blocked"
	cfg.Mailbox.Active = "./tickets/active"
	cfg.Mailbox.Complete = "./tickets/complete"
	cfg.Mailbox.Poll = DefaultMailboxPoll

	serverFile = strings.TrimSpace(serverFile)
	serverGiven := serverFile != ""
	if !serverGiven {
		global, err := globalConfigPath()
		if err != nil {
			return nil, err
		}
		serverFile = global
	}
	// The machine's file always, and the project's over it unless this load has no
	// project. A missing file that nobody asked for is skipped below; the rest are read.
	layers := []configLayerFile{{serverFile, !serverGiven, machineLayer}}
	if policy != projectConfigNone {
		if strings.TrimSpace(projectFile) == "" {
			projectFile = projectConfigDefault // the working directory's own, as ever
		}
		// Remembered whether or not it was read, because the refusal that names it is
		// the answer to a file that does not say something - and it is named as the
		// directory the load is meant against measures it, which is the path a person
		// can open.
		if abs, err := absIn(base, projectFile); err == nil {
			cfg.projectFile = abs
		} else {
			cfg.projectFile = projectFile
		}
		// And whether it was there at all, which is what tells a project that left a
		// setting out from a directory that is not a project: the first is refused its
		// settings, the second is refused by missingProjectConfig.
		if _, err := os.Stat(projectFile); err == nil {
			cfg.projectWritten = true
		}
		layers = append(layers, configLayerFile{projectFile, policy == projectConfigOptional, projectLayer})
	}

	// A missing machine file is normal, and so is a missing project file that nobody
	// asked for. Anything else has to exist, and anything that exists has to read and
	// parse: running on half a config is worse than not starting.
	for _, layer := range layers {
		if err := decodeConfig(layer.file, cfg, layer.level); err != nil {
			if layer.optional && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return nil, err
		}
		cfg.loadedFrom = append(cfg.loadedFrom, layer.file)
	}

	if err := cfg.resolvePathsIn(base); err != nil {
		return nil, err
	}
	if err := cfg.validateProjects(serverFile); err != nil {
		return nil, err
	}
	if err := cfg.validateOperatorEndpoint(); err != nil {
		return nil, err
	}
	// The endpoint is this process's own business - the socket it binds and the file its
	// one key lives in - and a project's config is what a run is built from. Machine-level
	// and read as machine-level, the two settings are still in every project's config
	// because a project is loaded over the machine's file; they are taken out here, at the
	// one place every project config is made, so no run's config, prompt, environment or
	// generated agent file can carry the path to the machine's key. The server keeps its own
	// copy on the machine config it loaded at startup and re-reads on reload.
	if policy != projectConfigNone {
		cfg.stripOperatorEndpoint()
	}
	if err := cfg.validateMounts(); err != nil {
		return nil, err
	}
	if err := cfg.validateChecks(); err != nil {
		return nil, err
	}
	if err := cfg.validateImage(); err != nil {
		return nil, err
	}
	if err := cfg.Agent.Decision.validate(); err != nil {
		return nil, err
	}
	if err := cfg.validateAgents(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// DefaultMailboxPoll is the scan interval a config that says nothing takes, and what
// the poll falls back to when it is handed a config that never settled one.
const DefaultMailboxPoll = 500 * time.Millisecond

// globalConfigPath is this machine's own config: $XDG_CONFIG_HOME/orc.ai, which is
// ~/.config/orc.ai unless told otherwise. A project file overrides it, which is how
// one project runs a different set of agents, or more of them, than the machine
// default.
func globalConfigPath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); dir != "" {
		return filepath.Join(dir, "orc.ai", "config.yaml"), nil
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "orc.ai", "config.yaml"), nil
}

// decodeConfig reads one layer over what cfg already holds, at the level that layer
// writes at. Unknown keys are an error rather than a shrug, because a typo that is
// quietly ignored is how an agent ends up running the machine's model instead of the
// project's.
//
// A project's layer is asked, once its keys are known, which level each of them is
// written at, and is refused for naming one of the server's: see
// refuseServerSettingsIn. The check is here rather than in validate because only the
// layer knows the file it came from, which is the thing a refusal has to name.
//
// Blocks in the config struct merge field by field, which is what makes the layers
// work at all. Maps replace per key, so overriding one field of an agent named in the
// machine's file means repeating the rest of it: an entry written as
// agents.planner.model on its own drops that agent's provider, and validateAgents then
// refuses the result rather than running something unspecified. A plain list replaces
// wholesale too.
//
// A mount list is the exception, and the only one: it layers per entry the way its
// tag says, which is mergeMountLists and applyMountLists, done here rather than in
// yaml's decoding order so a layer's list meets the ones below it.
//
// Nothing removes a key. A lower layer's scalar has to be shadowed, and there is no
// syntax for "the machine defined an agent I don't want"; a list is the one place a
// layer can say "not these", with !reset.
func decodeConfig(path string, cfg *OrcAiConfig, level configLayer) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	// What the layers below accumulated, taken before this one decodes over it: the
	// decode leaves a mount list holding exactly what this layer wrote, tag included,
	// and folding is what turns that into the list the layers together mean.
	lower := cfg.accumulatedMounts()

	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(cfg); err != nil {
		// An empty file, or one holding only comments, is a layer that sets nothing
		// rather than a broken one.
		if errors.Is(err, io.EOF) {
			return nil
		}
		return fmt.Errorf("%s: %w", path, err)
	}
	// The document decoded, so every key in it is one the config knows and the only
	// question left about its writing is which level it wrote at.
	if err := refuseServerSettingsIn(path, level, data); err != nil {
		return err
	}
	if err := refuseProjectOnlyIn(path, level, data); err != nil {
		return err
	}
	cfg.applyMountLists(lower)
	return nil
}

// refuseServerSettingsIn is the level check the merge makes: a project's file may set
// what is about its tree, its mailbox and its agents, and is refused for naming a
// setting a process can only have one of. The port, the cap and the scan cadence are
// the process's, and a second opinion on them would be obeyed by nobody or by
// everybody - which is why the refusal names the setting, the file that wrote it and
// the reason, rather than letting the value pass and stand for nothing.
//
// The machine's layer holds the server's settings, so this question is not put to it -
// but another is, by refuseProjectOnlyIn, because what it holds of a project's settings
// is the default every project inherits and some settings must not be inherited.
//
// A reload reports this the way it reports any other load failure, so the live config
// keeps serving; see configHolder.reload.
func refuseServerSettingsIn(path string, level configLayer, data []byte) error {
	if level != projectLayer {
		return nil
	}
	written, err := settingPathsIn(data)
	if err != nil {
		// The decode above read this same document, so there is nothing for this to
		// find that it did not; name the file the way that one does.
		return fmt.Errorf("%s: %w", path, err)
	}

	var bad []string
	for _, setting := range written {
		if settingLevel(setting) != serverLevel {
			continue
		}
		bad = append(bad, fmt.Sprintf("%s, because %s", setting, serverSettings[setting]))
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("config: %s is a project's config, so it cannot set %s; the machine's config is where that belongs",
		path, strings.Join(bad, "; "))
}

// refuseProjectOnlyIn is the other half of the same question: the settings that describe
// what a project *is* - the image its containers are built from, the script that decides
// its tree is sound - may not be written by the machine's file even as a default, because
// a default of those is obeyed by every project and chosen by none. The refusal names the
// setting, the file that wrote it and the reason, the way the project layer's refusal
// does, and sends the person to the file where the setting means what it says.
//
// A project's layer is not asked this: that is exactly where these belong.
func refuseProjectOnlyIn(path string, level configLayer, data []byte) error {
	if level != machineLayer {
		return nil
	}
	written, err := settingPathsIn(data)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}

	var bad []string
	for _, setting := range written {
		reason, ok := projectOnlyReason(setting)
		if !ok {
			continue
		}
		bad = append(bad, fmt.Sprintf("%s, because %s", setting, reason))
	}
	if len(bad) == 0 {
		return nil
	}
	return fmt.Errorf("config: %s is the machine's config, so it cannot set %s; each project's own config.yaml is where that belongs, and nothing inherits it",
		path, strings.Join(bad, "; "))
}

// settingPathsIn are the dotted setting paths one layer's document sets, in the order
// it writes them, spelled the way configDiff spells them: server.port, agent.max,
// agents.coder.model. A setting that is a list, or a map of values the file has no name
// for, is reported as that setting - docker.mounts, agents.coder.next - since which
// level owns a setting is settled by the setting and not by an entry of it.
//
// A merge key is followed to the node it merges, so a setting pulled in with `<<` is
// one the file set too. An empty file, or one holding only comments, sets nothing.
func settingPathsIn(data []byte) ([]string, error) {
	var doc yaml.Node
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, nil
		}
		return nil, err
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil, nil // a document holding no mapping sets no setting; decoding it says so
	}
	var out []string
	collectSettingPaths(doc.Content[0], "", &out)
	return out, nil
}

// collectSettingPaths walks one node of a config document, naming each leaf by the keys
// above it. A mapping's own path is not a setting - `agent:` with `max:` under it sets
// agent.max and nothing beside it - and anything else is a value, so its path is.
func collectSettingPaths(node *yaml.Node, path string, out *[]string) {
	if node.Alias != nil {
		node = node.Alias // an alias is the node it points at, written twice
	}
	if node.Kind != yaml.MappingNode {
		if path != "" {
			*out = append(*out, path)
		}
		return
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Tag == "!!merge" { // `<<: *base` sets base's keys here, at this path
			collectSettingPaths(value, path, out)
			continue
		}
		name := strings.TrimSpace(key.Value)
		if name == "" {
			continue
		}
		child := name
		if path != "" {
			child = path + "." + name
		}
		collectSettingPaths(value, child, out)
	}
}

// accumulatedMounts is the two places a layer may name a mount list, held aside while
// the next layer decodes: what the layers read so far mean, entry for entry.
type accumulatedMounts struct {
	docker MountList
	agents map[string]MountList
}

// accumulatedMounts reads the lists a config has gotten to so far. Take it before a
// layer decodes, and hand it to applyMountLists after.
func (c *OrcAiConfig) accumulatedMounts() accumulatedMounts {
	lower := accumulatedMounts{docker: c.Docker.Mounts, agents: make(map[string]MountList, len(c.Agents))}
	for name, agent := range c.Agents {
		lower.agents[name] = agent.Mounts
	}
	return lower
}

// applyMountLists folds the list each entry now holds - the one the layer just decoded
// wrote, and nothing else - into what the layers below it had accumulated. An agent the
// layer never named still holds the accumulated list, and folding a list into itself is
// what mergeMountLists leaves alone.
func (c *OrcAiConfig) applyMountLists(lower accumulatedMounts) {
	c.Docker.Mounts = mergeMountLists(lower.docker, c.Docker.Mounts)
	for name, agent := range c.Agents {
		agent.Mounts = mergeMountLists(lower.agents[name], agent.Mounts)
		c.Agents[name] = agent
	}
}

// absIn is filepath.Abs with a base other than the working directory: an absolute path
// stands as it is, and a relative one hangs under base. An empty base is the working
// directory, so absIn("", path) is filepath.Abs(path).
func absIn(base, path string) (string, error) {
	if base == "" {
		return filepath.Abs(path)
	}
	if filepath.IsAbs(path) {
		return filepath.Clean(path), nil
	}
	return filepath.Clean(filepath.Join(base, path)), nil
}

// resolvePathsIn turns the configured directories into absolute paths, so the server and
// the task commands agree no matter where they were invoked from, with the directory the
// relative settings are meant against named: the project's own directory once -C picks
// one, so a project's tickets, its workdir and its agent directory hang under itself
// whatever directory the command was typed in. An empty base is the working directory,
// which is what every caller until -C existed meant, and what a server still means: it
// has no project's directory to mean, reading none.
//
// Mount entries come after the directories above because one of their two bases is
// docker.workDir, which has just taken this same base on the way through: base project
// means the checkout the config was read from, so a project can name the files the server
// writes into its own agent directory without naming where the machine keeps it.
func (c *OrcAiConfig) resolvePathsIn(base string) error {
	for _, dir := range []*string{
		&c.Mailbox.Blocked, &c.Mailbox.Active, &c.Mailbox.Complete,
		&c.Agent.LogDir, &c.Docker.WorkDir, &c.Docker.AgentDir,
		&c.Git.WorktreeDir,
	} {
		if strings.TrimSpace(*dir) == "" {
			continue // agent.logDir may legitimately be unset
		}
		abs, err := absIn(base, *dir)
		if err != nil {
			return err
		}
		*dir = abs
	}

	// git.worktreeDir is deliberately left empty when it is unset: its default is a sibling
	// of the repository, which git has to be asked for, so it is worked out in worktreeRoot
	// when a worktree is first needed rather than here.

	// server.projectsRoots expands the way a mount source does - ~ first, then the
	// clean - because the setting is handwritten and a ring whose first entry is a
	// directory literally named `~` is a ring around nothing. A relative entry survives
	// neither: unlike a mount source there is no run behind it that knows a tree to
	// resolve it against, so it is refused here and said from every add the file binds.
	for i, root := range c.Server.ProjectsRoots {
		expanded, err := expandProjectsRoot(root)
		if err != nil {
			return fmt.Errorf("config: %s[%d]: %w", projectsRootsSetting, i, err)
		}
		c.Server.ProjectsRoots[i] = expanded
	}

	// Only the shape of the source is settled here, not its directory: ~ expands and an
	// absolute path is cleaned, and a relative one is left for the run, which is the only
	// thing that knows its own tree. See Mount.Source.
	for i := range c.Docker.Mounts.Entries {
		if err := c.resolveMount(&c.Docker.Mounts.Entries[i]); err != nil {
			return fmt.Errorf("config: docker.mounts[%d]: %w", i, err)
		}
	}
	for name, agent := range c.Agents {
		for i := range agent.Mounts.Entries {
			if err := c.resolveMount(&agent.Mounts.Entries[i]); err != nil {
				return fmt.Errorf("config: agents.%s.mounts[%d]: %w", name, i, err)
			}
		}
	}

	switch {
	case c.Mailbox.Blocked == "":
		return errors.New("config: mailbox.blocked must be set")
	case c.Mailbox.Active == "":
		return errors.New("config: mailbox.active must be set")
	case c.Mailbox.Blocked == c.Mailbox.Active:
		return errors.New("config: mailbox.blocked and mailbox.active must be different directories")
	}

	// Unset means the default; an explicitly empty list is a mailbox that accepts
	// no tasks at all, which is never what anyone means, and it would fail
	// silently - a warning a person would never read - so it is refused.
	switch {
	case c.Mailbox.TaskExt == nil:
		c.Mailbox.TaskExt = []string{task.MarkdownSuffix}
	case len(c.Mailbox.TaskExt) == 0:
		return errors.New("config: mailbox.taskExt must not be empty: no extension means no task is ever claimed")
	}
	for i, ext := range c.Mailbox.TaskExt {
		ext = strings.ToLower(strings.TrimSpace(ext))
		if ext == "" {
			return errors.New("config: mailbox.taskExt contains an empty entry")
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		c.Mailbox.TaskExt[i] = ext
	}
	return nil
}

// validateProjects is the one rule server.projects has that resolvePathsIn cannot
// settle, because it is the one list resolvePathsIn deliberately does not walk: every
// entry has to be an absolute path.
//
// The rest of the merge has a base to measure a relative path against - the project's
// directory - and this setting has none. It is the machine's list, read the same way for
// every project on the machine, so the project in hand is the wrong base by definition;
// the working directory is the wrong one too, since that is only where a person happened
// to stand. A `./alpha` left as written would name one project when the command was typed
// inside alpha and nothing anywhere else, and `status -all` would report the same project
// twice under two spellings, one of them a path that is not a place. Refusing it is the
// same rule loadLayers states about the machine's file as a whole: absolute paths, or
// nothing at all.
//
// machineFile names which file the entry came from, because the advice has to be
// followable. `orc.ai project add` writes every entry through absProjectPath, so this is
// the shape a hand-edited file reaches, and `add` cannot fix one: it appends, and leaves
// the bad entry standing. So the refusal says which file to open and which file to write,
// and points at `project remove` with the entry exactly as that file spells it - the one
// spelling that matches it, since a relative entry means no directory this program will
// agree to resolve.
func (c *OrcAiConfig) validateProjects(machineFile string) error {
	for i, entry := range c.Server.Projects {
		if strings.TrimSpace(entry) == "" {
			return fmt.Errorf("config: server.projects[%d] in %s is empty: an empty path names no project. Write the whole path in that file, or drop the line from it", i, machineFile)
		}
		if !filepath.IsAbs(entry) {
			return fmt.Errorf("config: server.projects[%d] in %s is %q, a relative path. server.projects is the machine's list, which has no directory to measure from: the same entry would name a different project depending on where a command was typed. Write the whole path in %s, or drop the entry with orc.ai project remove %s", i, machineFile, entry, machineFile, entry)
		}
	}
	return nil
}

// The three settings the operator endpoint is made of, spelled the way a person writes
// them and the way a fault quotes them.
const (
	serverPortSetting        = "server.port"
	operatorPortSetting      = "server.operatorPort"
	operatorTokenFileSetting = "server.operatorTokenFile"
)

// validateOperatorEndpoint checks the two halves of the operator endpoint against each
// other, and the token file against where this machine keeps everything a run can reach.
//
// A port with no token file, and a token file with no port, are one door built twice and
// finished neither: the first can only ever refuse, the second is a secret written down for
// nothing to read. Both are refused at load, because the person who wrote one is going to
// stand in front of an endpoint that does not answer and had best be told which line of
// which file to mend.
//
// The containment rule is what lets this endpoint exist at all. The token must not stand
// inside a repository, a worktree directory, a log directory, an agent directory or any
// listed project, because every one of those is mounted into a container or written where a
// run can read: a secret a run can read is in whatever that run logs, and the whole point of
// a second, keyed door is that the people running tickets are not the people holding the key.
// Directories are compared by identity, symlinks walked, so a token file reached through a
// link into a tree is caught and one that merely looks nested is not.
//
// A zero port with no token file is the shape every machine had before this endpoint
// existed, and nothing is checked: no door, nothing to check its key for.
func (c *OrcAiConfig) validateOperatorEndpoint() error {
	port := c.Server.OperatorPort
	file := strings.TrimSpace(c.Server.OperatorTokenFile)
	if port == 0 && file == "" {
		return nil
	}
	if port == 0 {
		return fmt.Errorf("config: %s names %s and %s is unset, so nothing would ever take that token. Write the port the operator endpoint should bind in %s, or take %s out",
			operatorTokenFileSetting, file, operatorPortSetting, operatorPortSetting, operatorTokenFileSetting)
	}
	if file == "" {
		return fmt.Errorf("config: %s is %d and %s is unset, so the operator endpoint has no token to answer with and would refuse every request, the right ones included. Name the file holding the token in %s, or set %s back to 0 to serve no operator endpoint",
			operatorPortSetting, port, operatorTokenFileSetting, operatorTokenFileSetting, operatorPortSetting)
	}
	if port == c.Server.Port {
		return fmt.Errorf("config: %s and %s are both %d. The run-facing listener and the operator listener are two doors with two different locks, and one port cannot be both: the socket a run reaches would be the socket holding the key to the machine",
			operatorPortSetting, serverPortSetting, port)
	}

	expanded, err := expandOperatorTokenFile(file)
	if err != nil {
		return fmt.Errorf("config: %s: %w", operatorTokenFileSetting, err)
	}
	c.Server.OperatorTokenFile = expanded

	for _, guarded := range c.runReachableDirs() {
		if !pathWithinRoot(dirIdentity(expanded), dirIdentity(guarded.dir)) {
			continue
		}
		return fmt.Errorf("config: %s is %s, which stands inside %s (%s), and a run can read that directory: a token a run can read is a token every run has. Move the file somewhere no run reaches - %s/%s is the usual place - and chmod 600 it",
			operatorTokenFileSetting, expanded, guarded.setting, guarded.dir, defaultOperatorTokenDir, operatorTokenFileName)
	}
	return nil
}

// guardedDir is one directory a run can reach, named by the setting that names it, since
// whoever is told about it has a file to open and a line to find.
type guardedDir struct {
	setting string
	dir     string
}

// runReachableDirs are the directories an operator token must not stand in: the two trees a
// run works in, the two the machine writes for it, and every listed project - which is a
// tree by definition, and the one entry of the four a machine can hold many of.
//
// Unset settings are left out: an empty path claims no directory, and a default that is
// derived from a setting is already covered by the setting it came from.
func (c *OrcAiConfig) runReachableDirs() []guardedDir {
	guarded := []guardedDir{
		{"docker.workDir", strings.TrimSpace(c.Docker.WorkDir)},
		{"docker.agentDir", strings.TrimSpace(c.Docker.AgentDir)},
		{"agent.logDir", strings.TrimSpace(c.Agent.LogDir)},
		{"git.worktreeDir", strings.TrimSpace(c.Git.WorktreeDir)},
	}
	for i, dir := range c.Server.Projects {
		if strings.TrimSpace(dir) == "" {
			continue
		}
		guarded = append(guarded, guardedDir{fmt.Sprintf("server.projects[%d]", i), dir})
	}
	return guarded
}

// expandOperatorTokenFile is the rule the machine's other hand-written paths already
// follow: `~` is the home directory, and a relative path is refused, because the machine's
// file has no directory to measure one from.
func expandOperatorTokenFile(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("an empty path names no file")
	}
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%q is a relative path: %s is the machine's setting, which has no directory to measure from, so write the whole path", path, operatorTokenFileSetting)
	}
	return filepath.Clean(path), nil
}

// stripOperatorEndpoint takes the operator endpoint out of a config that is going anywhere
// other than the process that binds it.
//
// The two settings are the machine's and they are read off the machine's layer, which every
// project is loaded onto - so without this, a project's config, and everything planned from
// it, would be holding the path to the key that opens the machine. Nothing below the server
// has a use for them: no run, no container, no prompt and no generated agent file asks
// either one, which is what makes taking them out cost nothing.
func (c *OrcAiConfig) stripOperatorEndpoint() {
	c.Server.OperatorPort = 0
	c.Server.OperatorTokenFile = ""
}

// resolveMount makes one entry absolute on both sides: the source on the host,
// the target in the container. Both are cleaned, so the same path spelled two ways
// is the same mount and the same target.
func (c *OrcAiConfig) resolveMount(m *Mount) error {
	target, err := mountTarget(m.Target)
	if err != nil {
		return err
	}
	m.Target = target
	if m.Type == mountTypeTmpfs {
		return nil // nothing on the host to resolve
	}
	source, err := resolveMountSource(m.Source)
	if err != nil {
		return err
	}
	m.Source = source
	return nil
}

// resolveMountSource is what can be settled about a source without a run: ~ expands
// to the home directory, and an absolute path is cleaned. A relative path is left exactly
// as it was written, because it means "under the directory my base names" and neither of
// the two is known until a task is claimed - see toMounts.
//
// Expanding ~ is what makes a home-directory source absolute before validateMounts sees
// it, which is the right order: a source that says where it is has no distance left to
// measure, so a base written beside one is refused rather than obeyed by whoever reads
// the entry first.
func resolveMountSource(source string) (string, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return "", errors.New("source must be set")
	}
	if source == "~" || strings.HasPrefix(source, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		source = filepath.Join(home, strings.TrimPrefix(source, "~"))
	}
	if !filepath.IsAbs(source) {
		return source, nil // the run's tree resolves it
	}
	return filepath.Clean(source), nil
}

// mountTarget is the container side of a mount: an absolute, cleaned path, with a
// bare name read as one under the container's root rather than left for Docker to
// refuse.
func mountTarget(target string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", errors.New("target must be set")
	}
	if !strings.HasPrefix(target, "/") {
		target = "/" + target
	}
	return filepath.Clean(target), nil
}

// agentNamePattern bounds agent names to something safe to use in a file name.
// A task naming an agent that isn't configured is not an error here; it is
// returned to the blocked directory at claim time.
var agentNamePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// validateAgents rejects an agent that could not be run: a name that would land
// outside its log directory, a missing model to point at, a workMode or a timeout
// that does not mean what it says, and it fills in the defaults a run reads
// rather than re-deriving them.
func (c *OrcAiConfig) validateAgents() error {
	for name, spec := range c.Agents {
		if !agentNamePattern.MatchString(name) {
			return fmt.Errorf("config: agent name %q may use only letters, digits, dot, dash and underscore", name)
		}
		if isReservedStage(name) {
			return fmt.Errorf("config: agents.%s is a reserved stage: %q and %q are where a ticket goes, not who runs on it", name, stageBlocked, stageComplete)
		}
		if strings.TrimSpace(spec.Provider) == "" {
			return fmt.Errorf("config: agents.%s.provider must be set", name)
		}
		if strings.TrimSpace(spec.Model) == "" {
			return fmt.Errorf("config: agents.%s.model must be set", name)
		}
		switch spec.WorkMode {
		case "":
			spec.WorkMode = WorkModeReadOnly
		case WorkModeReadOnly, WorkModeReadWrite:
		default:
			return fmt.Errorf("config: agents.%s.workMode is %q, want %q or %q",
				name, spec.WorkMode, WorkModeReadOnly, WorkModeReadWrite)
		}

		if spec.Max < 1 {
			spec.Max = 1
		}
		if spec.Nudges == 0 {
			spec.Nudges = DefaultNudges
		}
		if spec.Timeout != nil && *spec.Timeout <= 0 {
			return fmt.Errorf("config: agents.%s.timeout is %s, must be a positive duration such as 30m or 1h30m",
				name, *spec.Timeout)
		}
		if spec.Timeout == nil {
			d := DefaultAgentTimeout
			spec.Timeout = &d
		}

		// Either of the two above may have just filled in a default, and every reader
		// of the map should see one answer rather than a re-derivation of it.
		c.Agents[name] = spec
	}

	// What follows a run is checked once every agent is settled, since a stage a
	// next map names has to be an agent the config does configure. The names are
	// sorted, so the first bad map is the same one every time.
	for _, name := range agentNames(c) {
		if err := validateNext(name, c.Agents[name].Next, c.Agents); err != nil {
			return err
		}
	}

	return nil
}

// validateMounts refuses a mount list that could not be mounted: a mode that is
// not ro or rw, and two entries of one list at the same target. The second is the
// ambiguity Docker would refuse: two mounts at one target is a container it will
// not create, so it is refused at load with the target named rather than at
// container creation with Docker's reason. The same target in docker.mounts and an
// agent's own list is not a conflict - the agent's entry replaces the common one
// whole, which mountsFor says - and neither is the same target in two layers:
// mergeMountLists resolves that before this runs. A list that still repeats a target
// was written that way by one layer, and no merge is to guess at it.
func (c *OrcAiConfig) validateMounts() error {
	validate := func(what string, mounts []Mount) error {
		at := map[string]bool{}
		for i, m := range mounts {
			typ := m.Type
			if typ == "" {
				typ = mountTypeBind // a bind, as it always was
				mounts[i].Type = typ
			}
			switch typ {
			case mountTypeBind:
			case mountTypeTmpfs:
				// An in-memory directory: writable by construction, so it has no
				// source to come from and no mode to settle. Saying either is a
				// misunderstanding worth refusing.
				if m.Source != "" {
					return fmt.Errorf("config: %s.mounts[%d] is a tmpfs with a source; a tmpfs comes from nowhere", what, i)
				}
				if m.Mode != "" {
					return fmt.Errorf("config: %s.mounts[%d] is a tmpfs with a mode; a tmpfs is writable by definition", what, i)
				}
				if m.Base != "" {
					return fmt.Errorf("config: %s.mounts[%d] is a tmpfs with a base; a tmpfs comes from nowhere", what, i)
				}
			default:
				return fmt.Errorf("config: %s.mounts[%d].type is %q, want %q or %q",
					what, i, m.Type, mountTypeBind, mountTypeTmpfs)
			}
			// One of two words, or nothing, which is the worktree base every entry had
			// before the word existed. Recorded on the entry rather than left blank, so
			// what a run resolves a source against is a fact about the loaded config and
			// not a rule the resolver has to remember.
			switch m.Base {
			case "":
				mounts[i].Base = mountBaseWorktree
			case mountBaseWorktree, mountBaseProject:
			default:
				return fmt.Errorf("config: %s.mounts[%d].base is %q, want %q or %q",
					what, i, m.Base, mountBaseWorktree, mountBaseProject)
			}
			// A base measures a relative source. An absolute one has no distance to
			// travel, so the pair says two things at once and only Docker gets to say
			// which it obeyed.
			if mounts[i].Base == mountBaseProject && filepath.IsAbs(m.Source) {
				return fmt.Errorf("config: %s.mounts[%d] gives base %q to the absolute source %q: the source is already where it is, so say nothing about where to measure from",
					what, i, mountBaseProject, m.Source)
			}
			if typ == mountTypeBind {
				switch m.Mode {
				case "":
					mounts[i].Mode = WorkModeReadOnly // an entry has to be told it may be written
				case WorkModeReadOnly, WorkModeReadWrite:
				default:
					return fmt.Errorf("config: %s.mounts[%d].mode is %q, want %q or %q",
						what, i, m.Mode, WorkModeReadOnly, WorkModeReadWrite)
				}
			}
			if at[m.Target] {
				return fmt.Errorf("config: %s has two mounts at %s", what, m.Target)
			}
			at[m.Target] = true
		}
		return nil
	}

	if err := validate("docker", c.Docker.Mounts.Entries); err != nil {
		return err
	}
	names := make([]string, 0, len(c.Agents))
	for name := range c.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := validate("agents."+name, c.Agents[name].Mounts.Entries); err != nil {
			return err
		}
	}
	return nil
}

// validateChecks refuses the one shape the checks block can be written in that
// says nothing: an image named with no script to run in it. `checks.image` picks
// the image and nothing else, so on its own it is a half-written setting, and the
// refusal says which half is missing.
//
// What it does not refuse is an unset checks.run. That is a project that has not
// written its check *yet*, which is a thing a directory can be while its config is
// read for other reasons - a server watching it, a `status` asking after its
// tickets - and it is refused where it matters, by the completion that has nothing
// to run. Refusing it at load would take the whole project down, warnings and all,
// for a setting only one command asks about.
func (c *OrcAiConfig) validateChecks() error {
	if strings.TrimSpace(c.Checks.Image) != "" && strings.TrimSpace(c.Checks.Run) == "" {
		return errors.New("config: checks.image is set with no checks.run: it names an image to run the project's check in and leaves the check unwritten")
	}
	return nil
}

// validateImage requires a project that wrote a config to name the image its runs start
// from. There is no default and nothing inherited: the value names an artifact built from
// that repository's own Dockerfile, so a machine-wide one - or a built-in one - is a
// project running in a toolchain it never chose and, worse, one whose absence looks like
// a working configuration right up until a container starts.
//
// A load with no project file is not refused. `serve` reads the machine's config and no
// project's, starts no container of its own, and opens each project on its own account,
// where this bites; and a directory with no config.yaml is not a project that forgot its
// image, which is why projectWritten is the guard rather than the name of a file.
func (c *OrcAiConfig) validateImage() error {
	if !c.projectWritten || strings.TrimSpace(c.Docker.Image) != "" {
		return nil
	}
	return fmt.Errorf("config: %s does not say docker.image: it names the image this project's runs start from, and that image is built from this repository's own Dockerfile, so nothing supplies it by default. Write it beside docker.workDir, and build what it names", c.projectFile)
}

// checkMountSources says, before a task is claimed, whether every declared mount
// can be made at all: each source has to exist on the host, and the answer names
// the one that does not. Nothing is created on a run's behalf - a missing
// directory is a misconfiguration to name at startup, not a path to make and a
// run to start over.
func (c *OrcAiConfig) checkMountSources() error {
	seen := map[string]bool{}
	check := func(m Mount) error {
		if m.Type == mountTypeTmpfs {
			return nil // a tmpfs has no source to look for
		}
		if !filepath.IsAbs(m.Source) {
			return nil // relative to the run's tree: nothing exists to stat until then
		}
		if seen[m.Source] {
			return nil
		}
		seen[m.Source] = true
		if _, err := os.Stat(m.Source); err != nil {
			return fmt.Errorf("config: mount source does not exist: %s", m.Source)
		}
		return nil
	}
	for _, m := range c.Docker.Mounts.Entries {
		if err := check(m); err != nil {
			return err
		}
	}
	names := make([]string, 0, len(c.Agents))
	for name := range c.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		for _, m := range c.Agents[name].Mounts.Entries {
			if err := check(m); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveAgent finds the agent a task named, reporting whether it is configured.
// The returned spec carries its Name, which the map key holds and the value does
// not.
func (c *OrcAiConfig) resolveAgent(name string) (AgentSpec, bool) {
	spec, ok := c.Agents[name]
	if !ok {
		return AgentSpec{}, false
	}
	spec.Name = name
	return spec, true
}
