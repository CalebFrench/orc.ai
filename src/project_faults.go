package main

// Which listed projects this machine cannot serve, and what says so.
//
// A project is a line in server.projects and a directory holding a config.yaml. Most of
// what makes one unservable is a fault of that project's own - a file that will not parse,
// an agent whose model the router does not have - and two are faults of the *list*: two
// projects with one directory name, or two projects naming one agent directory or one log
// directory. Neither of those can be answered by looking at one project, which is why they
// are derived here, over the whole list in its own order, by whoever walks the list: a
// server coming up, a server reloading, and the commands that print what a machine holds.
//
// The list order decides who keeps a contested directory: the first project to name one
// holds it, and every later one that names the same is faulted. Nothing is reordered and
// nothing is removed - a project a person added is not taken off their list by a tool
// tidying up after itself - so a fault is the only way this can be said, both to a running
// server's log and to `project list` and `status`.
//
// The faults are per-project, and that is the whole of the point: a machine whose list
// holds one bad entry serves the rest. The machine's own config is the exception, because
// every project is read over it - there would be nothing to measure a project against - and
// that one fault stays fatal, at startup and at reload alike.
//
// What is deliberately not derived here is a model the router does not serve, and the cost of that
// decision is stated rather than glossed: a project the running server sets aside because its model
// is not on the router is printed by these two commands with no mark on it. That is the whole of
// what `!` promises - the machine refused this project for a reason the report can name - and not a
// promise that nothing about the project is wrong.
//
// The reason is where the answer lives: every fault here is a fact about local files, readable in
// the time a report takes, while "is this model on the router" can only be asked of the router, so
// deriving it would make `project list` and `status` answer slowly, or not at all, whenever the
// router is down - which is exactly when a person is most likely to ask what is wrong with the
// machine. The server that takes a project on does ask, because it has to write the agent's model
// catalog, and its log names the project with the fault that says so.

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// holdsNoProjectConfig says whether a directory holds no config.yaml at all, which is the state
// `project add` leaves a machine in - it makes the three mailbox directories and writes no file -
// and so the reason a command can be told to expect it. A directory that holds one which will not
// parse answers false: that is a project with a broken file, which is news, rather than a project
// nobody has written yet, which is a to-do.
func holdsNoProjectConfig(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, projectConfigName))
	return errors.Is(err, fs.ErrNotExist)
}

// invalidMark is what stands in front of a listed project's path wherever a report prints
// one this machine cannot serve: a line of `project list`, and the heading of a block of
// `status -all`.
//
// It is on the report and never in the file. server.projects is what a person wrote, and
// the fault is a fact about the machine's whole set of projects - this one shares a
// directory with that one - so writing it into their config would mark the wrong thing, and
// would be a tool editing what a person wrote to tidy up after itself. The path stays plain
// in the file, and the mark is put back on every read.
const invalidMark = "!"

// projectListLine is one listed project's line of `project list`: the path exactly as the
// file holds it, and for a project that cannot be served the mark in front of it and the
// fault beside it.
//
// One line per project either way, so the command is still something a shell reads a line at
// a time: a mark at the front of a line is easier to leave out of a loop than a second
// column is to skip.
func projectListLine(entry string, fault error) string {
	if fault == nil {
		return entry
	}
	return invalidMark + " " + entry + "  " + fault.Error()
}

// sharedDirSetting is one of the settings two projects may not share: how a project
// resolves it, and why sharing it is not a thing two projects can do.
type sharedDirSetting struct {
	// path is the setting as a config spells it, which is the thing a fault has to name:
	// whoever is fixing this edits a file, and the file says this word.
	path string

	// dir is where the setting points for one project, "" when the project names none. An
	// unset log directory is nothing to share, which is why the default is unset.
	dir func(*OrcAiConfig) string

	// why is the harm, in the sentence the fault quotes.
	why string
}

// sharedDirSettings are the two directories a project writes that belong to that project
// alone.
//
// The mailbox directories are not among them, although sharing those is worse: they are
// restart-only, they hold the project's tickets, and a reload cannot move them, so a fault
// about them could not be answered by anything a running server does. The loader already
// refuses a mailbox that is another project's. These two are the ones the server itself
// writes into, once per project, every time it takes one on.
var sharedDirSettings = []sharedDirSetting{
	{
		path: "docker.agentDir",
		dir:  func(c *OrcAiConfig) string { return strings.TrimSpace(c.Docker.AgentDir) },
		why:  "each project's mcp.json and models.json are written into it, so two projects sharing one read whichever catalog the other's runs asked for",
	},
	{
		path: "agent.logDir",
		dir:  func(c *OrcAiConfig) string { return strings.TrimSpace(c.Agent.LogDir) },
		why:  "every run's log is written under it in a directory named by the task, so two projects sharing one overwrite each other's logs and read each other's",
	},
}

// listClaim is one walk over a list of projects, remembered as far as it has got: which of
// them holds which shared directory, and which of them has which name.
//
// Both are facts about the set rather than about a project, which is why the walk carries
// them. Whoever walks a list makes one of these and asks it of each project in turn; a
// server that has already taken some projects on seeds one with them, so the question a
// newcomer is asked is asked of the set this machine is actually serving, and a project
// whose own reload was refused is asked about the config it is still running on rather than
// the one its file now says.
type listClaim struct {
	// dirs maps a resolved directory to the project that named it first.
	dirs map[string]heldDir

	// names maps a project name to the entry that had it first.
	names map[string]string
}

// heldDir is one claimed directory: the project that named it first, and the setting that
// named it, both for the fault.
type heldDir struct {
	project string
	setting string
}

func newListClaim() *listClaim {
	return &listClaim{dirs: map[string]heldDir{}, names: map[string]string{}}
}

// note records this entry's name and answers the fault of a name another listed project
// already has.
//
// The name belongs to the directory, not to the config, so it is noted whether or not the
// project's config reads: a project with a broken config still stands on another project's
// name, and the third project to land on that name is faulted either way.
func (c *listClaim) note(entry string) error {
	name := projectName(entry)
	other, held := c.names[name]
	if !held {
		c.names[name] = entry
		return nil
	}
	if sameProject(other, entry) {
		// One directory spelled twice, or reached through a symlink: one project, which
		// `listed` watches once, so its name is not a second project's claim on it.
		return nil
	}
	return fmt.Errorf("another listed project is called %q: %s. A project is named by the name of its directory, so the two cannot be told apart by name from here: give one of the directories its own name, or take one of them off the list with orc.ai project remove",
		name, other)
}

// dirsFault is the fault of a project that names a directory already held by another of
// these projects, and nil when every directory it names is its own or is unset.
//
// A project re-asking about directories it already holds is not in conflict with itself,
// which is what lets a holder ask this of its own project's new config: the project has
// been holding those directories since it was taken on.
func (c *listClaim) dirsFault(cfg *OrcAiConfig, entry string) error {
	if c == nil || cfg == nil {
		return nil
	}
	for _, s := range sharedDirSettings {
		path := s.dir(cfg)
		if path == "" {
			continue
		}
		got, taken := c.dirs[dirIdentity(path)]
		if !taken || sameProject(got.project, entry) {
			continue
		}
		return fmt.Errorf("%s %s is already %s's: two projects may not share it, since %s. Give this project a directory of its own, in its own %s",
			s.path, path, got.project, s.why, projectConfigName)
	}
	return nil
}

// hold records the project as holding the directories its config names. It is called for
// every project whose config read, including one faulted for something else: the directory
// is named either way, and a third project naming the same one has the same fault whatever
// else went wrong with the second.
func (c *listClaim) hold(cfg *OrcAiConfig, entry string) {
	if c == nil || cfg == nil {
		return
	}
	for _, s := range sharedDirSettings {
		if path := s.dir(cfg); path != "" {
			if _, taken := c.dirs[dirIdentity(path)]; !taken {
				c.dirs[dirIdentity(path)] = heldDir{project: entry, setting: s.path}
			}
		}
	}
}

// dirIdentity is a directory path with every symlink walked out of it, as far along the
// path as there is something to walk.
//
// projectIdentity answers for a directory that exists; this answers for a directory a
// config has named and that nothing has made yet, which is the normal state of an agent
// directory at the moment a server takes a project on - and therefore the moment a shared
// one has still to be caught. Resolving the nearest ancestor that does exist and hanging
// the rest back on it is what makes /srv/link/orc-agent and /srv/real/orc-agent one answer
// before either is written, rather than two names for the one directory whose contents the
// second project's write overwrites.
//
// A path with nothing along it that exists is answered as itself, cleaned, which is what
// projectIdentity answers for the same nothing.
func dirIdentity(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}

	clean := filepath.Clean(path)
	var tail []string
	for dir := clean; ; {
		parent := filepath.Dir(dir)
		if parent == dir {
			return clean
		}
		tail = append([]string{filepath.Base(dir)}, tail...)
		if resolved, err := filepath.EvalSymlinks(parent); err == nil {
			return filepath.Join(append([]string{resolved}, tail...)...)
		}
		dir = parent
	}
}

// projectReading is one listed project as this machine reads it: the entry as the list
// spells it, the config its own file makes over the machine's (nil when the file will not
// read), and the fault that makes it unservable, if there is one.
type projectReading struct {
	entry string
	cfg   *OrcAiConfig
	fault error

	// setLevel says the fault is one of the two the whole list answers rather than one this
	// project's own file answers: a name another listed project has, a directory another
	// listed project holds. It is carried rather than guessed at from `cfg == nil`, because the
	// name of a project is asked before its file is opened, so the later project's fault arrives
	// with no config in hand and a file with nothing wrong with it. A report that inferred the
	// voice from the nil would tell that person their own config cannot be read.
	setLevel bool
}

// projectFaultLine is a reading's fault as a report prints it under the project's path, in one of
// two voices, because the two are two different answers and the person reading has to be sent to
// two different files: `cannot be read` is this project's own config saying something, and `not
// served` is the machine's whole list saying something about a config that reads perfectly well.
//
// The voice comes from where the fault came from, which `setLevel` carries, and not from whether a
// config ended up in hand - see projectReading.setLevel for the case those two disagree.
func projectFaultLine(r projectReading) string {
	if r.fault == nil {
		return ""
	}
	if r.setLevel || r.cfg != nil {
		return "not served: " + r.fault.Error()
	}
	return "cannot be read: " + r.fault.Error()
}

// readListedProjects is the walk over a machine's list, with each project's config in hand
// as well, for the caller that means to use them: `status -all` reports each project's
// mailbox, and would otherwise read every file twice.
//
// Each project answers with at most one fault - the config that will not read, a directory
// name another listed project already has, an agent or log directory another listed project
// already holds, in that order - because the line a person reads is one line, and the first
// is the one that has to be mended before the others can even be seen.
//
// This is the command's side of the two rules that are about the set; a running server
// walks its own list the same way, from what it is serving already - see
// projectServer.loadProject and projectServer.claimOf.
func readListedProjects(machineFile string, dirs []string) []projectReading {
	out := make([]projectReading, 0, len(dirs))
	claim := newListClaim()

	for _, entry := range dirs {
		r := projectReading{entry: entry}
		if r.fault = claim.note(entry); r.fault != nil {
			r.setLevel = true
			out = append(out, r)
			continue
		}

		proj, err := openProject(machineFile, entry, projectConfigRequired)
		if err != nil {
			r.fault = err
			out = append(out, r)
			continue
		}
		r.cfg = proj.cfg
		r.fault = claim.dirsFault(proj.cfg, entry)
		r.setLevel = r.fault != nil
		claim.hold(proj.cfg, entry)
		out = append(out, r)
	}
	return out
}
