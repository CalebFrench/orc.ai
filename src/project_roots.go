package main

// Where a project may be opened from.
//
// `project add` is a command two very different callers reach. A person types it at a
// keyboard, sees whatever it prints, and can go and look at what it made; a caller that
// answers a message has no eyes on the machine, and one mistyped letter in
// `Watch ~/src/orc.dev` would otherwise make three mailbox directories inside whatever
// stale checkout carried that name and set the server polling. So the machine holds a
// ring - `server.projectsRoots`, the directories a project may be opened from - and this
// file is the gate across it, asked of an add before a single directory is made and
// before the list is written.
//
// The gate is a *containment*, and containment is a fact about the filesystem rather than
// about a string. The test runs on `filepath.Clean` of the absolute path with symlinks
// resolved over the part of it that exists (`dirIdentity`), for both sides: the path
// being added and each root. A path spelled inside a root whose `..` or whose symlink
// walks it out of one is outside it to the filesystem, and the mailbox and the tickets
// land where the filesystem says, not where the string said - a ring that only a string
// agrees with is decoration.
//
// Unset roots mean two different things on purpose, and `projectAddRules` is where that
// split lives. `server.projectsRoots` is a young setting and machines predate it; a
// person at a keyboard on such a machine goes where they always went. A caller that
// answers a message does not: a machine that has never heard of roots is not a machine
// where a text message opens a project in an arbitrary directory, and the refusal names
// the setting the operator has to write before that surface works at all. The same rules
// object splits one more case on the same side: a directory inside a root with no
// `config.yaml` in it takes the default mailbox, which the CLI has always said with the
// `created` lines it prints and a message-answerer has to be told to mean - and when it
// does mean it, the add hands back the three default directories so the reply can name
// them, because "it used the default mailbox directories" is the part nobody reads until
// it is too late.
//
// Only *opening* is ringed. `project remove` and `project list` read and unlist, create
// nothing, and keep working with paths outside every root - refusing a remove would
// strand an entry nobody could take off the list without a config edit.

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// projectsRootsSetting is the setting spelled the way a person writes it in the machine's
// config, and the way every refusal here quotes it.
const projectsRootsSetting = "server.projectsRoots"

// projectAddRules is the answer to "who is asking, and what may they open where". The
// two values below are the whole of it today; a caller adds a knob by asking for it
// through a method, so no rule is ever dropped by rebuilding the struct by hand.
type projectAddRules struct {
	// rootsRequired makes an unset (or empty) server.projectsRoots a refusal rather
	// than an open door. It is what the machine is not asked of a person: the setting
	// arrived after the command did, and a typed add on a machine that never wrote it
	// goes where it has always gone.
	rootsRequired bool

	// keyboard is the command a person typed, sees, and can go and look at. It is the
	// reason an unset ring binds one caller and not the other, and the reason a missing
	// project config is a printed fact for one caller and a refused surprise for the
	// other.
	keyboard bool

	// defaultMailboxAccepted is the caller saying it means a directory with no
	// config.yaml: the project's mailbox will be the default ./tickets one rather than
	// one the project's own file named. The CLI has never needed the assent - it prints
	// what it made and lets the person read - so only the message-facing half asks.
	defaultMailboxAccepted bool
}

// allowsDefaultProjectConfig answers whether this caller may open a directory that
// holds no config.yaml without saying so first: a keyboard, because its adds print the
// created lines and a person reads them; an accepted message-add, because the caller
// has now said it means the default mailbox; anything else, no.
func (r projectAddRules) allowsDefaultProjectConfig() bool {
	return r.keyboard || r.defaultMailboxAccepted
}

// acceptingDefaultMailbox is that assent, made on top of one of the rule sets rather
// than as a struct literal a caller could get half right.
func (r projectAddRules) acceptingDefaultMailbox() projectAddRules {
	r.defaultMailboxAccepted = true
	return r
}

// keyboardProjectAdd is a command a person typed: bound by server.projectsRoots when the
// machine names any, and by nothing where it names none, which is how the command has
// always behaved; and a directory with no config of its own is one it announces rather
// than refuses.
var keyboardProjectAdd = projectAddRules{keyboard: true}

// networkedProjectAdd is a command that reached the machine away from a keyboard, where
// nobody is watching the output: server.projectsRoots binds it even when unset, and a
// directory with no config of its own needs the caller's explicit acceptance. The
// surface that runs under these rules is the operator endpoint's; the rules are here so
// the gate and its tests live with the gate.
var networkedProjectAdd = projectAddRules{rootsRequired: true}

// expandProjectsRoot is one configured root made usable, the way a docker.mounts source
// is and for the same reason: a root is a thing a person writes by hand, and a `~` they
// wrote means the home directory, not a directory literally named `~`. An absolute path
// is cleaned; a relative one is refused, because the machine's file has no directory to
// measure it from - the same reasoning validateProjects states for server.projects, and
// the reason a root cannot quietly mean "under wherever this command was typed".
func expandProjectsRoot(root string) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", errors.New("an empty path names no directory")
	}
	if root == "~" || strings.HasPrefix(root, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(home, strings.TrimPrefix(root, "~"))
	}
	if !filepath.IsAbs(root) {
		return "", fmt.Errorf("%q is a relative path: server.projectsRoots is the machine's list, which has no directory to measure from, so write the whole path", root)
	}
	return filepath.Clean(root), nil
}

// projectsInsideRoots says whether a project directory stands at or under any of the
// expanded roots. Both sides go through dirIdentity - symlinks walked out of the root as
// far as it exists, and out of the candidate as far as it exists - so a root written
// through a link and a project reached through one are compared where the filesystem
// keeps them, and a candidate whose only claim on a root is its spelling is outside.
func projectsInsideRoots(dir string, roots []string) bool {
	got := dirIdentity(dir)
	for _, root := range roots {
		if pathWithinRoot(got, dirIdentity(root)) {
			return true
		}
	}
	return false
}

// pathWithinRoot is containment with a boundary: /srv/projects-app does not live under
// /srv/projects, whatever a bare prefix compare says.
func pathWithinRoot(candidate, root string) bool {
	if candidate == root {
		return true
	}
	if !strings.HasSuffix(root, string(os.PathSeparator)) {
		root += string(os.PathSeparator)
	}
	return strings.HasPrefix(candidate, root)
}

// gateWithinRoots is the roots half of the rules asked of one directory, with roots as
// the machine's file holds them expanded and machineFile naming which file that was -
// because every refusal here ends by sending somebody to open that file and write the
// line that would have allowed what it refused. An unset and an empty list answer the
// same: no directory stands inside none of nothing, and the ring has not been drawn.
func (r projectAddRules) gateWithinRoots(dir string, roots []string, machineFile string) error {
	if len(roots) == 0 {
		if !r.rootsRequired {
			return nil
		}
		return fmt.Errorf("%s cannot be listed: %s names no roots there, and an add that reaches the machine away from a keyboard may only open a project under one of them. Write the directories projects live in under %s in %s, or have a person type orc.ai project add %s",
			dir, projectsRootsSetting, projectsRootsSetting, machineFile, dir)
	}
	if projectsInsideRoots(dir, roots) {
		return nil
	}
	return fmt.Errorf("%s is outside every directory in %s (%s): the machine only opens projects under those. Add the directory it lives in to %s in %s if it should be watched",
		dir, projectsRootsSetting, strings.Join(roots, ", "), projectsRootsSetting, machineFile)
}

// gateProjectConfig is the other half: a directory inside the ring but holding no
// config.yaml takes the default mailbox, and a caller that answers a message has to say
// it means that. The assent is cheap; the surprise it buys off is not - a project whose
// tickets land in ./tickets under a directory nobody surveyed is exactly the harm the
// ring exists for, told in the past tense.
func (r projectAddRules) gateProjectConfig(dir string) error {
	if r.allowsDefaultProjectConfig() || !holdsNoProjectConfig(dir) {
		return nil
	}
	return fmt.Errorf("%s holds no %s: adding it would make the default mailbox under it (%s). Send the add again accepting the default mailbox if that is what you mean",
		dir, projectConfigName, strings.Join(defaultProjectMailbox(dir), ", "))
}
