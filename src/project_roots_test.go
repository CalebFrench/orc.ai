// These tests are the ring: server.projectsRoots, the directories a project may be
// opened from, and the gate `orc.ai project add` walks before it creates anything.
// project.go owns the list and cmd_project.go the command; here the question is where an
// add is allowed to happen and what a refusal must not have left behind - no mailbox
// directories, no list entry - because the caller that cannot see the machine (an add
// arriving over the operator port, made by a model reading a message) is the reason the
// ring exists, and for that caller "it refused, but it mkdir'd three directories first"
// is the harm itself.
//
// The shape the tests hold to, in the ticket's words: the test runs on filepath.Clean of
// the absolute path with symlinks resolved over the part of it that exists. A path
// spelled inside a root whose .. or whose symlink walks it out of one is outside it to
// the filesystem, and a ring that only a string agrees with is decoration. And unset
// splits: roots unset leaves the keyboard command exactly as it has always been, while
// the networked rules refuse with server.projectsRoots named in the error.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// rootsMachine gives the test a machine whose config names exactly these roots - call
// it with none and the machine never heard of the setting - and answers the config's
// path, which the nothing-created tests read back to prove the refusal touched no list.
func rootsMachine(t *testing.T, roots ...string) string {
	t.Helper()

	var b strings.Builder
	b.WriteString("server:\n")
	if len(roots) > 0 {
		b.WriteString("  projectsRoots:\n")
		for _, root := range roots {
			fmt.Fprintf(&b, "    - %q\n", root)
		}
	}
	return projectTestMachine(t, b.String())
}

// assertNothingCreated is the proof a refused add has to stand behind: no mailbox
// directory anywhere under the refused directory - none of the three, and no tickets/
// parent that half-reached them - and no entry written to the machine's config.
func assertNothingCreated(t *testing.T, dir, machineFile string) {
	t.Helper()

	if isDir(filepath.Join(dir, "tickets")) {
		t.Errorf("a refused add still made %s", filepath.Join(dir, "tickets"))
	}
	for _, sub := range []string{"blocked", "active", "complete"} {
		if got := filepath.Join(dir, "tickets", sub); isDir(got) {
			t.Errorf("a refused add still made the default mailbox directory %s", got)
		}
	}
	listed, err := listedProjects()
	if err != nil {
		t.Fatalf("listedProjects: %v", err)
	}
	for _, entry := range listed {
		if entry == dir {
			t.Errorf("a refused add still listed %q", entry)
		}
	}
	if machineFile != "" {
		if text := readMachineConfig(t, machineFile); strings.Contains(text, dir) {
			t.Errorf("the machine's config names the refused path after a refusal:\n%s", text)
		}
	}
}

// A project standing inside a root is listed exactly as it was before the ring, roots
// and all - and a root further down the file counts as much as the first one.
func TestProjectAddInsideARootIsListed(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	rootsMachine(t, first, second)

	// Bare on purpose: no config.yaml, so the result's NoProjectConfig is the fact the
	// reply has to carry, and the servability walk skips the half-made project rather
	// than faulting on the config that does not exist yet.
	dir := newProjectDir(t, second, "alpha")

	res, err := addProject(dir)
	if err != nil {
		t.Fatalf("addProject inside a root: %v", err)
	}
	if res.Added != dir {
		t.Errorf("Added = %q, want %q", res.Added, dir)
	}
	if len(res.Mailbox.Created) != 3 {
		t.Errorf("Created = %q, want the three default mailbox directories", res.Mailbox.Created)
	}
	if !res.NoProjectConfig {
		t.Error("NoProjectConfig = false on a directory with no config.yaml, which is what the reply has to name")
	}
	listed, err := listedProjects()
	if err != nil || len(listed) != 1 || listed[0] != dir {
		t.Errorf("server.projects = %q (%v), want the one path", listed, err)
	}

	// A root may be the project itself: inside means at or under, and a machine whose
	// only root is that very directory lists it.
	rootsMachine(t, dir)
	if _, err := addProject(dir); err != nil {
		t.Errorf("adding the root directory itself = %v, want at-or-under containment", err)
	}
}

// A path outside every root is refused, and the refusal names the three things the
// person or caller needs: the path it was given, the roots it was checked against, and
// the setting that would allow it. Nothing is created anywhere. A sibling directory
// whose name starts with a root's spelling is outside it - containment has a boundary,
// not a prefix.
func TestProjectAddOutsideEveryRootIsRefusedWithNothingCreated(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	machineFile := rootsMachine(t, filepath.Join(root, "projects"))

	outside := newProjectDir(t, other, "stale-checkout")
	writeProjectConfigFile(t, outside)

	_, err := addProject(outside)
	if err == nil {
		t.Fatal("an add outside every root was accepted")
	}
	for _, want := range []string{outside, filepath.Join(root, "projects"), "server.projectsRoots"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal = %v, want it to name %q", err, want)
		}
	}
	assertNothingCreated(t, outside, machineFile)

	// The prefix trap: /x/projects-app is not under /x/projects however the strings
	// start out alike.
	trap := filepath.Join(filepath.Dir(filepath.Join(root, "projects")), "projects-app")
	if err := os.MkdirAll(trap, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", trap, err)
	}
	writeProjectConfigFile(t, trap)
	if _, err := addProject(trap); err == nil {
		t.Errorf("an add of %s was accepted beside the root %s: the boundary between them is not decoration",
			trap, filepath.Join(root, "projects"))
	}
	assertNothingCreated(t, trap, machineFile)

	// The CLI says it too, ending 1 on stderr rather than 0 with a warning.
	code, stdout, stderr := runCommand(t, "project", "add", outside)
	if code != 1 {
		t.Errorf("`project add` outside every root = %d, want 1. stdout %q stderr %q", code, stdout, stderr)
	}
	for _, want := range []string{outside, "server.projectsRoots"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to name %q", firstLine(stderr), want)
		}
	}

	// And after every refusal above, the list is still the empty list it started as.
	if listed, err := listedProjects(); err != nil || len(listed) != 0 {
		t.Errorf("server.projects = %q (%v) after four refused adds, want nothing listed", listed, err)
	}
}

// The test runs on the filesystem, not on the string. Four spellings are tried around
// a root, each of which a bare prefix compare would let through or would wrongly
// refuse:
//
//   - a `..` walk: the path as cleaned lands outside, and the cleaned path is what the
//     add would have written into the list and built its mailbox under, so the gate and
//     the writes agree on exactly the path the filesystem holds.
//   - a symlink whose cleaned spelling sits inside the root but whose target stands
//     outside it: outside to the filesystem, refused - the ticket's stale checkout
//     wearing a good name.
//   - a root written through a symlink: the ring itself is resolved, so a project under
//     the directory the link names is inside it.
func TestProjectAddRingIsDecidedByTheFilesystemNotByTheString(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "src")
	elsewhere := filepath.Join(base, "elsewhere")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", root, err)
	}
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", elsewhere, err)
	}

	// The .. walk: spelled through the root, cleaned out of it.
	dotdot := newProjectDir(t, elsewhere, "notes")
	writeProjectConfigFile(t, dotdot)
	t.Run("double dot", func(t *testing.T) {
		machineFile := rootsMachine(t, root)
		// Not filepath.Join - Join would clean it away before the gate ever saw it.
		arg := root + "/anything/../../elsewhere/notes"
		_, err := addProject(arg)
		if err == nil {
			t.Fatalf("an add spelled %q was accepted; the cleaned path is %q, which is outside the root %q",
				arg, dotdot, root)
		}
		if !strings.Contains(err.Error(), dotdot) {
			t.Errorf("refusal = %v, want it to name the cleaned path %q", err, dotdot)
		}
		assertNothingCreated(t, dotdot, machineFile)
	})

	// The symlink wearing the root's clothing: <root>/linked-checkout ->
	// <elsewhere>/proj. Cleaned it reads inside; resolved it is nowhere near.
	t.Run("symlink out", func(t *testing.T) {
		machineFile := rootsMachine(t, root)
		hidden := newProjectDir(t, elsewhere, "proj")
		writeProjectConfigFile(t, hidden)
		link := filepath.Join(root, "linked-checkout")
		if err := os.Symlink(hidden, link); err != nil {
			t.Fatalf("symlink %s -> %s: %v", link, hidden, err)
		}
		if _, err := addProject(link); err == nil {
			t.Fatalf("an add of %s was accepted; it resolves to %q, which is outside the root", link, hidden)
		}
		assertNothingCreated(t, link, machineFile)
		assertNothingCreated(t, hidden, machineFile)
	})

	// The ticket's own shape: ~/src/orc.dev is a symlink out, and the typed path walks
	// .. through it. Whatever the string says, the filesystem decides, and the refusal
	// creates nothing on either side.
	t.Run("orc.dev dotdot", func(t *testing.T) {
		machineFile := rootsMachine(t, root)
		trapped := filepath.Join(elsewhere, "stale")
		if err := os.MkdirAll(trapped, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", trapped, err)
		}
		writeProjectConfigFile(t, trapped)
		if err := os.Symlink(elsewhere, filepath.Join(root, "orc.dev")); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		// spelled <root>/orc.dev/../stale: cleaned it sits inside the root and names a
		// directory that is not there; resolved the way the kernel walks it, it leaves
		// through the link and never comes back. Neither reading reaches a list entry,
		// and neither makes a directory.
		arg := root + "/orc.dev/../stale"
		if _, err := addProject(arg); err == nil {
			t.Fatalf("an add spelled %q was accepted with the root ringed: the spelling inside the root names a directory that is not there, and the spelling on the filesystem escapes the root", arg)
		}
		assertNothingCreated(t, trapped, machineFile)
	})

	// The root through a link of its own: the ring is resolved on both sides, so a
	// project under the directory the link names is inside it.
	t.Run("symlinked root", func(t *testing.T) {
		real := filepath.Join(base, "real-projects")
		if err := os.MkdirAll(real, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", real, err)
		}
		link := filepath.Join(base, "links", "projects")
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.Symlink(real, link); err != nil {
			t.Fatalf("symlink %s -> %s: %v", link, real, err)
		}
		rootsMachine(t, link)

		dir := newProjectDir(t, real, "under")
		writeProjectConfigFile(t, dir)
		if _, err := addProject(dir); err != nil {
			t.Errorf("an add under %q, named through its link %s, = %v, want the ring to resolve the root", real, link, err)
		}
	})
}

// A root written with a leading ~ is the home directory: a person handwrites the
// setting, and the expansion is the one docker.mounts sources get. A directory literally
// named ~ is no one's home, and a root that says ~ does not ring it in.
func TestProjectAddExpandsTildeInRoots(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	srcHome := filepath.Join(home, "src")
	if err := os.MkdirAll(srcHome, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", srcHome, err)
	}
	rootsMachine(t, "~/src")

	dir := newProjectDir(t, srcHome, "inside")
	writeProjectConfigFile(t, dir)
	if _, err := addProject(dir); err != nil {
		t.Fatalf("an add under the ~-written root = %v, want ~/src expanded to %s", err, srcHome)
	}

	// The literal ~ directory: a place named "~" under some other root is not the home
	// directory, and the roots the refusal prints are expanded - home, not a ~/src
	// spelling standing in for it.
	elsewhere := t.TempDir()
	literal := filepath.Join(elsewhere, "~", "proj")
	if err := os.MkdirAll(literal, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", literal, err)
	}
	writeProjectConfigFile(t, literal)
	_, err := addProject(literal)
	if err == nil {
		t.Fatalf("an add of %s was accepted under roots [~]: a directory named ~ is not the home directory", literal)
	}
	if !strings.Contains(err.Error(), srcHome) {
		t.Errorf("refusal = %v, want the expanded root %q among the ones it was checked against", err, srcHome)
	}
}

// Unset roots split the two callers in exactly half, and this is the test that says so.
//
// The CLI - what a person types, sees, and can go and look at - behaves as it has since
// before the setting existed: the add goes through. The networked rules refuse the same
// machine, naming server.projectsRoots, because a machine that has never heard of this
// setting must not be one where a phone opens a project in an arbitrary directory.
func TestUnsetRootsLeaveTheCLIAsItWasAndRefuseTheOperatorAdd(t *testing.T) {
	rootsMachine(t) // no roots key in it at all
	root := t.TempDir()

	atKeyboard := newProjectDir(t, root, "typed")
	writeProjectConfigFile(t, atKeyboard)
	code, stdout, stderr := runCommand(t, "project", "add", atKeyboard)
	if code != 0 {
		t.Fatalf("`project add` on a machine with no roots = %d, want 0: unset means today for a command a person types. stdout %q stderr %q", code, stdout, stderr)
	}
	for _, sub := range []string{"blocked", "active", "complete"} {
		if got := filepath.Join(atKeyboard, "tickets", sub); !isDir(got) {
			t.Errorf("the default mailbox directory %s was not made, as it has always been made", got)
		}
	}

	away := newProjectDir(t, root, "messaged")
	writeProjectConfigFile(t, away)
	_, err := addProjectUnder(away, networkedProjectAdd)
	if err == nil {
		t.Fatal("the networked add went through on a machine with no roots; unset roots bind it")
	}
	if !strings.Contains(err.Error(), "server.projectsRoots") {
		t.Errorf("refusal = %v, want it to name server.projectsRoots as the setting to write", err)
	}
	assertNothingCreated(t, away, "")

	// And the CLI still lists what it listed: only the typed one.
	listed, err := listedProjects()
	if err != nil || len(listed) != 1 || listed[0] != atKeyboard {
		t.Errorf("server.projects = %q (%v), want only %q", listed, err, atKeyboard)
	}
}

// A directory inside the ring but holding no config.yaml keeps today's CLI behaviour -
// the default mailbox, and the created lines naming it - and is refused by the networked
// rules until the call says it means it. When it does, the result carries the three
// default directories so the reply can name them: "it used the default mailbox
// directories" is the part nobody reads until it is too late.
func TestMissingConfigIsWarnedOnTheCLIAndRefusedOnTheOperatorAddUntilAccepted(t *testing.T) {
	root := t.TempDir()
	rootsMachine(t, root)

	// The CLI: today, unchanged - exit 0, defaults made, the created lines saying so.
	onCLI := newProjectDir(t, root, "bare-cli")
	code, stdout, stderr := runCommand(t, "project", "add", onCLI)
	if code != 0 {
		t.Fatalf("`project add` of a directory with no config = %d, want 0 as it is today. stderr %q", code, stderr)
	}
	for _, sub := range []string{"blocked", "active", "complete"} {
		want := filepath.Join(onCLI, "tickets", sub)
		if !strings.Contains(stdout, "created "+want) {
			t.Errorf("stdout = %q, want the default mailbox directory named as created: %s", stdout, want)
		}
	}

	// The networked rules: refused before anything is made, naming the config and the
	// mailbox it would have made.
	away := newProjectDir(t, root, "bare-operator")
	_, err := addProjectUnder(away, networkedProjectAdd)
	if err == nil {
		t.Fatal("the networked add accepted a directory with no config.yaml without being told to mean it")
	}
	if !strings.Contains(err.Error(), "config.yaml") {
		t.Errorf("refusal = %v, want it to name the config.yaml the directory lacks", err)
	}
	for _, sub := range []string{"blocked", "active", "complete"} {
		want := filepath.Join(away, "tickets", sub)
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal = %v, want it to name the default mailbox directory %s it would make", err, want)
		}
	}
	assertNothingCreated(t, away, "")

	// Said it means it: the add goes through, and the result names the whole default
	// mailbox rather than only the half that had to be made.
	res, err := addProjectUnder(away, networkedProjectAdd.acceptingDefaultMailbox())
	if err != nil {
		t.Fatalf("the accepted add = %v", err)
	}
	if !res.NoProjectConfig {
		t.Error("NoProjectConfig = false, want true for a directory with no config of its own")
	}
	if got := strings.Join(res.DefaultMailbox, " "); got != strings.Join(defaultProjectMailbox(away), " ") {
		t.Errorf("DefaultMailbox = %q, want the three default directories the reply has to name", got)
	}
	for _, sub := range []string{"blocked", "active", "complete"} {
		if got := filepath.Join(away, "tickets", sub); !isDir(got) {
			t.Errorf("the accepted add did not make the default mailbox directory %s", got)
		}
	}
	if len(res.Mailbox.Created) != 3 {
		t.Errorf("Created = %q, want all three named as made now", res.Mailbox.Created)
	}

	// A directory that does hold a config needs no assent at all.
	configured := newProjectDir(t, root, "has-config")
	writeProjectConfigFile(t, configured)
	res, err = addProjectUnder(configured, networkedProjectAdd)
	if err != nil {
		t.Fatalf("the networked add of a configured directory = %v", err)
	}
	if res.NoProjectConfig {
		t.Error("NoProjectConfig = true on a directory that holds a config.yaml")
	}
	if res.DefaultMailbox != nil {
		t.Errorf("DefaultMailbox = %q, want empty: the project's own config named the mailbox", res.DefaultMailbox)
	}
}

// The ring binds the opening and nothing else: `project remove` keeps working with a
// path outside every root, since refusing a remove would strand an entry nobody could
// take off the list without editing the config by hand. `project list` prints it too,
// unchanged, because reading creates nothing either.
func TestProjectRemoveAndListOfAPathOutsideEveryRootStillWork(t *testing.T) {
	inside := t.TempDir()
	listed := t.TempDir()
	dir := newProjectDir(t, listed, "old-project")
	writeProjectConfigFile(t, dir)

	// The machine: one listed project, and a ring that no longer covers it.
	projectTestMachine(t, fmt.Sprintf("server:\n  projects:\n    - %q\n  projectsRoots:\n    - %q\n", dir, inside))

	code, stdout, stderr := runCommand(t, "project", "list")
	if code != 0 || !strings.Contains(stdout, dir) {
		t.Fatalf("`project list` with the entry outside every root = %d. stdout %q stderr %q", code, stdout, stderr)
	}

	code, stdout, stderr = runCommand(t, "project", "remove", dir)
	if code != 0 || !strings.Contains(stdout, "no longer watching "+dir) {
		t.Fatalf("`project remove` outside every root = %d, want 0: refusing a remove strands the entry. stdout %q stderr %q", code, stdout, stderr)
	}
	if got, err := listedProjects(); err != nil || len(got) != 0 {
		t.Errorf("server.projects = %q (%v), want nothing listed", got, err)
	}
}

// The roots themselves are config: read from the machine's file with the ~ expansion a
// mount source gets, an entry cleaned, and the unusable shapes - a relative path, an
// empty entry, the whole key written as something other than a list - refused rather
// than obeyed as nothing. The command reads the ring off the file without the loader
// (openMachineConfig), so the shape refusals below are asked through an add as well.
func TestProjectsRootsAreLoadedExpandedAndValidated(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)

	writeGlobal(t, "server:\n  projectsRoots:\n    - \"~/src\"\n    - /srv/one/../two\n")
	t.Chdir(t.TempDir())
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	want := []string{filepath.Join(home, "src"), "/srv/two"}
	if got := strings.Join(cfg.Server.ProjectsRoots, " | "); got != strings.Join(want, " | ") {
		t.Errorf("server.projectsRoots = %q, want the expanded %q", got, want)
	}

	// The entries the loader cannot make usable are refused with the index and the
	// reason, not obeyed as nothing: a ring that silently drops its own broken entry
	// is a ring drawn around a smaller place than the file says.
	for _, tc := range []struct{ name, body, want string }{
		{"relative entry", "server:\n  projectsRoots:\n    - projects/here\n", "relative path"},
		{"empty entry", "server:\n  projectsRoots:\n    - \"\"\n", "empty path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeGlobal(t, tc.body)
			t.Chdir(t.TempDir())
			_, err := loadConfig("")
			if err == nil {
				t.Fatalf("the body %q loaded, want it refused", tc.body)
			}
			for _, want := range []string{"server.projectsRoots", tc.want} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("err = %v, want it to name %q", err, want)
				}
			}
		})
	}
}

// The command reads the ring off the machine's file without the loader (the three
// verbs of `orc.ai project` edit the file as a document, see the top of project.go),
// so the shapes the loader would also refuse have to be refused here too - by name of
// the setting and the entry - and a refusal reached through addProject is a refusal
// with nothing created, same as any other.
func TestProjectsRootsShapeIsRefusedWhereTheCommandReadsIt(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"scalar", "server:\n  projectsRoots: /srv/one\n", "server.projectsRoots is one value, not a list of directories"},
		{"mapping entry", "server:\n  projectsRoots:\n    - source: /srv\n", "server.projectsRoots[0] is"},
		{"relative entry", "server:\n  projectsRoots:\n    - projects/here\n", "relative path"},
		{"empty entry", "server:\n  projectsRoots:\n    - \"\"\n", "empty path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			machineFile := projectTestMachine(t, tc.body)
			dir := newProjectDir(t, t.TempDir(), "anywhere")
			writeProjectConfigFile(t, dir)

			_, err := addProject(dir)
			if err == nil {
				t.Fatalf("an add ran against the machine body %q and was accepted", tc.body)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want it to say %q", err, tc.want)
			}
			assertNothingCreated(t, dir, machineFile)
		})
	}
}
