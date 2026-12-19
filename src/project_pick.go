// Which project a command line is about.
//
// A project is a directory holding a config.yaml, and the project a command works on is
// the directory it was run in, which is what makes "wherever I am standing" an answer
// nobody has to remember. `-C <dir>` says the same thing from somewhere else, and it is
// resolved before any setting is read, so a project chosen by the command line cannot
// leave a path behind that was measured against the directory the command was typed in.
//
// `-config` names the machine's own file and never a project's. That is the flag's whole
// meaning now: the port, the cap and the list of projects live there, a project's
// config.yaml is read over the top of it, and the two are named apart here rather than
// guessed from one path. It is why this file, and not the flag, is where a project's
// file is picked.
//
// A task reference resolves inside the project the command is about and nowhere else.
// `<project>:<ref>` - the name of another project's directory, one of the ones the
// machine's config lists - is the way to reach across without a cd, and it is the only
// way: a bare reference is never looked for outside the project, so two projects holding
// one id is not a case the resolver has to report.
//
// The server's commands take none of this. `serve` and `project add|remove|list` are
// about the machine and its list: neither offers -C, neither reads the working directory
// as a project, and the projects a server has are the list in the machine's file rather
// than the directory it was started in.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// projectConfigName is the file that makes a directory a project, and the file a
// project's config is read from without being told.
const projectConfigName = "config.yaml"

// projectConfigDefault is the same file reached from where the command was run, which is
// how the loader names the project layer when nothing said otherwise - with the ./ on
// it, because that is how every message about a project's file has quoted it, and
// because the loader resolves a relative path against the working directory it was told
// rather than against the file it came from.
const projectConfigDefault = "./config.yaml"

// refProjectSep separates the project from the task reference in `<project>:<ref>`. A
// task id cannot hold one: the characters a task name can hold are the ones task.Slug
// takes, and the resolver hands anything with a colon in it back as matching nothing.
const refProjectSep = ":"

// projectFlags adds the two flags every project-scoped command takes to its flag set,
// and answers them for selectProject:
//
//   - config names the machine's own config file - the server's port, its cap, the list
//     of projects - and never a project's, which is what it used to name. The project's
//     file is found by the project's directory, which is what makes the directory the
//     thing worth picking.
//   - C names that directory, and is resolved before a single setting is read.
//
// The two are handed back rather than resolved here because each command says its own
// name in front of a refusal, and several of them have opinions about the exit code.
func projectFlags(fs *flag.FlagSet) (machineFile, dir *string) {
	machineFile = fs.String("config", "", "the machine's config file")
	dir = fs.String("C", "", "the project directory")
	return machineFile, dir
}

// project is the pair a project-scoped command works on: the directory, and the config
// its config.yaml makes over the machine's.
type project struct {
	// dir is the project's own directory, absolute: the working directory, or the one
	// -C named. Every path in cfg is under it or absolute, because the loader resolved
	// them with dir as their base.
	dir string

	// cfg is what the command runs on: defaults, then the machine's file, then this
	// project's config.yaml.
	cfg *OrcAiConfig

	// machineFile is the machine's own config as -config named it ("" when it named
	// none), kept so a `<project>:<ref>` can read that project the same way this one
	// was read rather than through a second set of defaults.
	machineFile string

	// configured says the directory really does hold a config.yaml. A working directory
	// with none is read anyway - it is what `serve` stands in, and what a `task new` in a
	// scratch tree has always been - and `status -all` uses this to keep such a directory
	// out of a list of projects it is not one of.
	configured bool
}

// projects is the machine's list of projects, as this command line read it: -config and
// all. The project layer cannot say server.projects, so what the loaded config holds is
// the machine's own answer, and a command that goes looking for another project by name
// has to look in the same file the person pointed at - not in whatever the machine's
// default path happens to hold.
func (p *project) projects() []string { return p.cfg.Server.Projects }

// name is the project as a reference spells it: p.dir under the one rule for the name of
// a directory, so the name a report prints, the name the lookup answers to and the name
// the refusal lists are one name.
func (p *project) name() string { return projectName(p.dir) }

// projectName is the name a reference spells the project at dir with: the base name of
// that directory through every symlink. Resolving is what makes it one rule rather than
// two spellings - it is the name a person typed once when they made the directory, the
// name `<project>:<ref>` looks a list entry up by, and the name the refusal that lists
// what can be named prints.
//
// The base of dir as written is not always that name. server.projects holds paths, a path
// can be a link to a project, and a report that headed one project with the name a
// reference takes while tagging its rows with the link has printed two names for one
// project - only one of which `approve <name>:<ref>` answers to.
func projectName(dir string) string { return filepath.Base(projectIdentity(dir)) }

// selectProject is the project a command line is about: the one at -C when it names a
// directory, and the working directory when it names none.
//
// machineFile is -config: the machine's own config file, never a project's. "" is the
// one at globalConfigPath(), and a file named has to exist.
//
// The two cases are not interchangeable, and the difference is what a refusal says. A
// working directory with no config.yaml is a machine with no project around, which is a
// thing `serve` is entitled to be, so its file is optional. A `-C <dir>` is a promise
// that a project is at that path: nothing is read from anywhere else to fill it in, and
// the error names -C rather than a file nobody mentioned, because the person typing has
// to be able to see which part of their command line was wrong.
func selectProject(machineFile, dirFlag string) (*project, error) {
	machineFile = strings.TrimSpace(machineFile)
	dirFlag = strings.TrimSpace(dirFlag)

	if dirFlag == "" {
		if err := requireMachineConfig(machineFile); err != nil {
			return nil, err
		}
		wd, err := os.Getwd()
		if err != nil {
			return nil, err
		}
		return openProject(machineFile, wd, projectConfigOptional)
	}

	dir, err := absProjectPath(dirFlag)
	if err != nil {
		return nil, fmt.Errorf("-C %s: %w", dirFlag, err)
	}
	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("-C %s: there is no such directory. A project is a directory holding a %s, and the directory has to be there to hold it", dirFlag, projectConfigName)
	case err != nil:
		return nil, fmt.Errorf("-C %s: %w", dirFlag, err)
	case !info.IsDir():
		return nil, fmt.Errorf("-C %s: not a directory. A project is a directory holding a %s", dirFlag, projectConfigName)
	}
	if err := requireProjectConfig(dir); err != nil {
		return nil, fmt.Errorf("-C %s: %w", dirFlag, err)
	}
	// After the directory, and before the load: `-C` is the promise about which project to
	// read, so a directory that is no project is refused whatever else the line got wrong.
	if err := requireMachineConfig(machineFile); err != nil {
		return nil, err
	}
	found, err := openProject(machineFile, dir, projectConfigRequired)
	if err != nil {
		// The load of a directory that does hold a config.yaml can still be refused - a
		// project file that sets a server setting, a machine's file that will not parse -
		// and that refusal gets -C on the front like every other one here. Without it the
		// line says only which file it choked on, and the person typing has to work out
		// which part of their command line named that file.
		return nil, fmt.Errorf("-C %s: %w", dirFlag, err)
	}
	return found, nil
}

// requireProjectConfig is the promise `-C <dir>` makes before it reads anything: a
// project's config.yaml is in that directory. Its message says what a directory without
// one is - a directory - and what to do about it, because the alternative is a command
// that quietly loads defaults against a tree nobody chose.
func requireProjectConfig(dir string) error {
	_, err := os.Stat(filepath.Join(dir, projectConfigName))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("no %s in it, so it is no project. Write one - a project's config.yaml may say nothing at all and still be a project - or name the directory that holds your work with -C", projectConfigName)
	case err != nil:
		return err
	}
	return nil
}

// missingProjectConfig is the same refusal for a directory the command line named as a
// project rather than pointed at with -C: `<project>:<ref>`, `status <project>`, and the
// projects of `status -all`. It says where to write the file, because the name the person
// typed is not a place; and it says how the directory came to be a listed non-project,
// because `project add` makes a project's mailboxes and no config.yaml, so this is a
// state the tool gets a machine into.
func missingProjectConfig(dir string) error {
	return fmt.Errorf("no %s in %s, so it is no project. Write one there - a project's config.yaml may say nothing at all and still be a project - and note that orc.ai project add makes a project's mailbox directories without writing one", projectConfigName, dir)
}

// requireMachineConfig is the one promise `-config` makes: the file it names has to exist.
// loadLayers says so as well, in the words of os.Stat - `open /srv/nope.yaml: no such file
// or directory` - which names a file and not the part of the command line that named it,
// the way every `-C` refusal does. `-config` is that part, so it says it, and says again
// what the flag is now for: a person whose habit was to name a project's config.yaml here
// is being told, in the refusal, that a project is picked by its directory.
//
// "" is the machine's own default path, which need not exist - a machine that never wrote
// one says nothing - so this refuses nothing that the loader would have accepted.
func requireMachineConfig(machineFile string) error {
	if machineFile == "" {
		return nil
	}
	_, err := os.Stat(machineFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("-config %s: there is no such file. -config names the machine's own config - the server's port, its cap, its list of projects - and never a project's: the project a command works on is its directory, named with -C <dir> or stood in", machineFile)
	case err != nil:
		return fmt.Errorf("-config %s: %w", machineFile, err)
	}
	return nil
}

// openProject reads the project at dir: machineFile over the defaults, dir's
// config.yaml over that, and every relative setting meant against dir rather than
// against wherever the command was typed. policy says how much to insist dir holds a
// config.yaml: projectConfigRequired for a directory the command line named, and
// projectConfigOptional for the working directory, which nobody promised was a project.
// See projectConfigPolicy; projectConfigNone has no meaning here, since this function is
// reading a directory as a project by definition.
func openProject(machineFile, dir string, policy projectConfigPolicy) (*project, error) {
	if policy == projectConfigRequired {
		// Checked here rather than left to the loader's stat, because the loader answers a
		// missing project layer with `open /srv/gamma/config.yaml: no such file or
		// directory` - true, and the wrong sentence for a directory the command line named
		// as a project. `project add` makes a project's three mailbox directories and writes
		// no config.yaml, so a listed directory with none is a state the tool itself
		// produces, and every caller that opens a listed project reads the answer off here.
		if _, err := os.Stat(filepath.Join(dir, projectConfigName)); errors.Is(err, fs.ErrNotExist) {
			return nil, missingProjectConfig(dir)
		}
	}
	cfg, err := loadLayers(machineFile, filepath.Join(dir, projectConfigName), dir, policy)
	if err != nil {
		return nil, err
	}
	_, statErr := os.Stat(filepath.Join(dir, projectConfigName))
	return &project{dir: dir, cfg: cfg, machineFile: machineFile, configured: statErr == nil}, nil
}

// refProject reads a task reference and answers the project it resolves in, and the
// reference with any project prefix off it.
//
// A bare reference is p's, and only p's: nothing here goes looking in another project
// when the local one has no match, since the ticket a person means is the one at hand,
// and a hit in somebody else's mailbox is worse than no hit at all.
//
// `<project>:<ref>` is the way out, named by the project's directory name - projectName,
// the same derivation the report prints and the refusal lists, so the word a person sees
// is the word that works. That name is looked for among the projects the machine's
// config lists, and p counts as one of them whether or not the list holds it, so
// spelling the project you are in is allowed and means exactly what not spelling it
// means - until the list holds a different project of that same name. Then the word
// stands for two directories and is refused, rather than settled for whoever typed.
//
// A refusal is not a puzzle box: it lists every directory the word stands for, since the
// person typing cannot tell from a count which one they meant, and it names the flag that
// does pick one. `-C` beats the name because it says the directory instead of a word two
// directories answer to.
func (p *project) refProject(ref string) (*project, string, error) {
	name, bare, prefixed := strings.Cut(ref, refProjectSep)
	if !prefixed {
		return p, ref, nil
	}
	// A task id never holds the separator, so a second colon is part of a reference
	// that will match nothing rather than a nested project name to keep cutting.
	if strings.Contains(bare, refProjectSep) {
		return nil, "", fmt.Errorf("%q has more than one %q: a reference names one project and one task", ref, refProjectSep)
	}
	if name == "" {
		return nil, "", fmt.Errorf("%q says a project before the %q and does not name one", ref, refProjectSep)
	}

	listed := p.projects()

	// The directories that answer to the name, which is the machine's list plus the project
	// in hand. The one in hand leads the collection, so a list that holds it under another
	// spelling resolves to this read rather than to a second one of the same directory; it
	// does not win the name. A listed project of that name and a different directory is a
	// tie, and a tie is refused: the list is what a name means on this machine, and a
	// resolver that preferred the directory underfoot would work on a ticket in a project
	// nobody chose - the one in hand not even being listed is how it came to be that two
	// directories answer to one word - while saying nothing about the other.
	found := p.namedBy(name)
	switch len(found) {
	case 0:
		return nil, "", fmt.Errorf("%q names no project. The projects this command can name are %s", ref, p.projectNames(listed))
	case 1: // one directory answering to that name
		if sameProject(p.dir, found[0]) {
			return p, bare, nil
		}
	default:
		return nil, "", fmt.Errorf("%q names %d projects called %q: %s. A project is named by its directory's name, so two of them with one name cannot be told apart by name from here: run the command with -C <dir> for the one you mean, and the reference on its own",
			ref, len(found), name, strings.Join(found, ", "))
	}

	other, err := openProject(p.machineFile, found[0], projectConfigRequired)
	if err != nil {
		return nil, "", fmt.Errorf("%s: %w", name, err)
	}
	return other, bare, nil
}

// namedBy is every project directory a word names from here: the machine's list plus the
// project the command is about - which counts whether or not the list holds it, since a
// person standing in a project can name it - with the one in hand first, and deduped by
// identity so one directory listed under two spellings is one answer rather than a tie.
//
// The order is which directory a single answer opens, not which project wins a name: two
// entries of that name and different directories are two answers, and every caller refuses
// that. Preferring the project in hand over a listed one would make `<project>:<ref>` mean
// "this project, unless the machine lists another of the same name, in which case still
// this one", which is a rule nobody can read off a report: `status -all` prints both paths
// under one name, and the reference would work on one of them in silence.
func (p *project) namedBy(word string) []string {
	var found []string
	for _, dir := range append([]string{p.dir}, p.projects()...) {
		if projectName(dir) != word {
			continue
		}
		if _, dup := matchProject(found, dir); dup {
			continue // the same project listed twice under two spellings
		}
		found = append(found, dir)
	}
	return found
}

// projectNames is what the command line can name after a `:`, for the refusal that has
// to say so: this project, plus the ones the machine's config lists, in the order it
// lists them and without repeats.
func (p *project) projectNames(listed []string) string {
	var names []string
	for _, entry := range append([]string{p.dir}, listed...) {
		name := projectName(entry)
		if name == "" || slices.Contains(names, name) {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// sameProject says whether two spellings are one project's directory, which is the test
// matchProject makes between a path and a list, made between two paths: `-all` marks the
// block that is the project in hand, and a mark that came off because one of the two
// spellings went through a symlink would mark the wrong project.
func sameProject(a, b string) bool { return projectIdentity(a) == projectIdentity(b) }

// knownProjects is every project `status -all` reports: the one the command is about
// first, when it is a project at all, then the ones the machine's config lists that are
// not that same directory under another spelling.
//
// A directory with no config.yaml is not in it. A working directory is read anyway -
// `serve` runs from one, and a scratch tree takes a `task new` - but a list of projects
// that started with a directory which is not one would be a list with a lie at the top.
//
// A listed project whose directory is gone is still reported - with the reason, by the
// caller - because a list that quietly drops entries is a list nobody trusts.
func knownProjects(p *project) []string {
	var dirs []string
	if p.configured {
		dirs = append(dirs, p.dir)
	}
	for _, entry := range p.projects() {
		if _, dup := matchProject(dirs, entry); dup {
			continue
		}
		dirs = append(dirs, entry)
	}
	return dirs
}

// projectByName is `status <project>`: the project a bare word names, by the name of its
// directory (projectName, the one a reference takes), or the project a path points at.
//
// Every refusal it makes carries the word the person typed on the front, the way
// selectProject carries `-C <dir>`: `open /srv/gamma/config.yaml: no such file or
// directory` on its own names a file and leaves them to work out which argument of theirs
// said it, and this argument position is the one that can also be a bucket name.
//
// It answers false rather than an error only for a word that could still be a bucket: the
// same argument position holds the bucket name, and the caller has both readings to try
// before it refuses. Two things are refused rather than handed on as "no such
// bucket". A path with no config.yaml in it is refused as the path it is - a bucket name
// never holds a separator - and a word that does name a project whose config will not
// read is refused with that reason: a project whose config is broken is news, and a
// resolver that swallowed it would send the person off to look for a typo in the wrong
// place.
func (p *project) projectByName(word string) (*project, bool, error) {
	word = strings.TrimSpace(word)
	if word == "" {
		return nil, false, nil
	}

	// A path is a directory someone pointed at, which is -C said in one argument less -
	// and, like -C, it is refused when it is not a project rather than read as a bucket
	// nobody would ever type: no bucket name holds a separator.
	if strings.ContainsRune(word, filepath.Separator) || strings.HasPrefix(word, ".") {
		dir, err := absProjectPath(word)
		if err != nil {
			return nil, false, fmt.Errorf("%s: %w", word, err)
		}
		if err := requireProjectConfig(dir); err != nil {
			return nil, false, fmt.Errorf("%s: %w", word, err)
		}
		if sameProject(p.dir, dir) {
			return p, true, nil
		}
		found, err := openProject(p.machineFile, dir, projectConfigRequired)
		if err != nil {
			return nil, true, fmt.Errorf("%s: %w", word, err)
		}
		return found, true, nil
	}

	// The same rule the reference prefix uses: the project in hand is one of the things a
	// name can stand for, and it is the answer when it is the only one - but a listed
	// project of the same name elsewhere makes the word two projects, and `status` refuses
	// a word two projects answer to rather than reporting whichever it reached first.
	found := p.namedBy(word)
	switch len(found) {
	case 0:
		return nil, false, nil
	case 1: // one directory answering to that name
		if sameProject(p.dir, found[0]) {
			return p, true, nil
		}
	default:
		return nil, true, fmt.Errorf("%q names %d projects: %s. A project is named by its directory's name, so two of them sharing one cannot be told apart by name from here: name the one you mean with -C <dir>",
			word, len(found), strings.Join(found, ", "))
	}
	other, err := openProject(p.machineFile, found[0], projectConfigRequired)
	if err != nil {
		return nil, true, fmt.Errorf("%s: %w", word, err)
	}
	return other, true, nil
}
