// These tests are the project list itself: server.projects in the machine's config, and
// the file that holds it. See cmd_project_test.go for the `project` command over the top
// - the dispatch, the exit codes and what the three verbs print - and project.go for the
// list, which is what this file exercises directly.
//
// What they hold to is the shape of the feature. `add` makes the path absolute, makes the
// project's three mailbox directories, and appends. `remove` drops the entry and nothing
// else - the mailbox, its tickets, its worktrees, its branches and its logs are the same
// bytes afterwards, because a project that is no longer watched is a project that is
// being left alone, not a project that is being deleted. `list` prints the file. And
// since the file is one a person wrote by hand, an add leaves every other setting, every
// comment, the order of the keys, the file's opening `---` and the link a symlinked config
// is made of exactly where they were: the command came for one key.
//
// Each test points $XDG_CONFIG_HOME at a directory of its own, so the machine whose
// config is being edited is the test's and not the one the tests run on.
package main

import (
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// projectTestMachine gives the test a machine of its own: an XDG_CONFIG_HOME that holds
// nothing else, and a machine's config written with body when body is not empty - since
// a machine whose config was never written is one of the states `add` has to handle. It
// answers the config file's path, which is where the tests read the list back from.
func projectTestMachine(t *testing.T, body string) string {
	t.Helper()

	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	path := filepath.Join(xdg, "orc.ai", "config.yaml")
	if body == "" {
		return path
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// readMachineConfig is the file as text: what a person would see if they opened it,
// which is what the tests about comments, keys and order compare.
func readMachineConfig(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// machineConfigKeyOrder is the top-level keys of the machine's config, in the order the
// file writes them. It reads the file the way the command does, so a test about order is
// about the same tree the rewrite produced rather than a guess at it.
func machineConfigKeyOrder(t *testing.T, path string) []string {
	t.Helper()

	machine, err := openMachineConfig()
	if err != nil {
		t.Fatalf("openMachineConfig: %v", err)
	}
	if machine.path != path {
		t.Fatalf("the machine's config is %q, want the test's own %q", machine.path, path)
	}
	var keys []string
	root := machine.root()
	for i := 0; i+1 < len(root.Content); i += 2 {
		keys = append(keys, root.Content[i].Value)
	}
	return keys
}

// newProjectDir leaves a project directory under one fresh root, with nothing in it but
// what the test adds: a project whose mailbox has not been made yet is the state `add`
// is asked about most.
func newProjectDir(t *testing.T, root, name string) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	return dir
}

// writeProjectConfigFile makes a directory a project this machine can serve, in the cheapest
// way there is: a config.yaml that says the minimum. The list tests that call it are about the
// order of paths and about the mark on the ones that will not serve, and a directory with no
// config in it is the second of those, not the first - so a project that is only being counted
// is given the file that makes it one.
//
// The minimum is no longer nothing. One setting - docker.image - is the project's to write and
// inherits from nowhere, so a config that says nothing at all is a project the server marks `!`
// and skips, and a fixture that wanted a counted project rather than a marked one would get the
// mark.
func writeProjectConfigFile(t *testing.T, dir string) string {
	t.Helper()

	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	path := filepath.Join(dir, projectConfigName)
	if err := os.WriteFile(path, []byte("docker:\n  image: "+defaultProjectImage+"\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
	return path
}

// A project added to a machine that lists nothing: the path goes into the machine's
// config as an absolute path, its three mailbox directories are made under it, and a
// second add appends rather than replaces.
func TestProjectAddListsThePathAndMakesTheThreeMailboxDirectories(t *testing.T) {
	cfgPath := projectTestMachine(t, "")
	root := t.TempDir()
	one := newProjectDir(t, root, "one")
	two := newProjectDir(t, root, "two")

	res, err := addProject(one)
	if err != nil {
		t.Fatalf("addProject(%s): %v", one, err)
	}
	if res.Added != one {
		t.Errorf("added = %q, want the absolute path %q", res.Added, one)
	}
	want := []string{
		filepath.Join(one, "tickets", "blocked"),
		filepath.Join(one, "tickets", "active"),
		filepath.Join(one, "tickets", "complete"),
	}
	if strings.Join(res.Mailbox.Created, " ") != strings.Join(want, " ") {
		t.Errorf("created = %q, want the three mailbox directories %q", res.Mailbox.Created, want)
	}
	for _, dir := range want {
		if !isDir(dir) {
			t.Errorf("%s was not made", dir)
		}
	}
	if res.Mailbox.ConfigProblem != nil {
		t.Errorf("a project with no config of its own names no mailbox and is not a problem: %v",
			res.Mailbox.ConfigProblem)
	}

	// The file holds it, and loadConfig reads it as the server will.
	got, err := listedProjects()
	if err != nil {
		t.Fatalf("listedProjects: %v", err)
	}
	if strings.Join(got, " ") != one {
		t.Errorf("server.projects = %q, want %q", got, one)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Errorf("the machine's config was not written at %s: %v", cfgPath, err)
	}

	// And the next project is appended: the list is the order it was built in.
	if _, err := addProject(two); err != nil {
		t.Fatalf("addProject(%s): %v", two, err)
	}
	got, err = listedProjects()
	if err != nil {
		t.Fatalf("listedProjects: %v", err)
	}
	if strings.Join(got, " ") != one+" "+two {
		t.Errorf("server.projects = %q, want %q then %q", got, one, two)
	}
}

// A relative path is listed as an absolute one, since the server that reads the list may
// be started from anywhere and `./proj` means different projects to two of them.
func TestProjectAddListsAnAbsolutePathHoweverThePathWasTyped(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	dir := newProjectDir(t, root, "proj")

	t.Chdir(root)
	res, err := addProject("./proj")
	if err != nil {
		t.Fatalf("addProject(./proj): %v", err)
	}
	if res.Added != dir {
		t.Errorf("added = %q, want the absolute %q", res.Added, dir)
	}
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != dir {
		t.Errorf("server.projects = %q (%v), want the absolute path %q", got, err, dir)
	}
}

// The mailbox directories are the ones the project's own config names - and only the
// missing ones are made, so a project that already has tickets keeps them.
func TestProjectAddMakesTheMailboxDirectoriesTheProjectNames(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	dir := newProjectDir(t, root, "named")

	if err := os.WriteFile(filepath.Join(dir, "config.yaml"),
		[]byte("docker:\n  image: "+defaultProjectImage+"\nmailbox:\n  blocked: ./mb/drafts\n  active: ./mb/queue\n  complete: ./mb/done\n"), 0o644); err != nil {
		t.Fatalf("write the project's config: %v", err)
	}
	// One of the three is already there, with a ticket in it.
	existing := filepath.Join(dir, "mb", "queue")
	if err := os.MkdirAll(existing, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", existing, err)
	}
	ticket := filepath.Join(existing, "a-task-01234567.md")
	if err := os.WriteFile(ticket, []byte("id: a-task-01234567\n---\nbody\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", ticket, err)
	}

	res, err := addProject(dir)
	if err != nil {
		t.Fatalf("addProject: %v", err)
	}
	want := []string{
		filepath.Join(dir, "mb", "drafts"),
		filepath.Join(dir, "mb", "done"),
	}
	if strings.Join(res.Mailbox.Created, " ") != strings.Join(want, " ") {
		t.Errorf("created = %q, want only the two that were missing: %q", res.Mailbox.Created, want)
	}
	for _, held := range []string{
		filepath.Join(dir, "mb", "drafts"), existing, filepath.Join(dir, "mb", "done"),
	} {
		if !isDir(held) {
			t.Errorf("%s is not there afterwards", held)
		}
	}
	if data, err := os.ReadFile(ticket); err != nil || !strings.Contains(string(data), "body") {
		t.Errorf("the ticket already in the mailbox was disturbed: %q, %v", data, err)
	}
}

// The ordinary case is a project that already has its mailbox, and an add over it makes no
// directory at all and claims none: the list is the only thing that changed. (What the
// command prints about it - the absence said in words rather than an empty list - is
// TestProjectAddSaysWhatItMadeAndThatItMadeNothing.)
func TestProjectAddCreatesNothingWhereTheMailboxAlreadyIs(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	dir := newProject(t, root, "busy")
	before := treeSnapshot(t, dir)

	res, err := addProject(dir)
	if err != nil {
		t.Fatalf("addProject: %v", err)
	}
	if len(res.Mailbox.Created) != 0 {
		t.Errorf("created = %q, want nothing: all three directories were there", res.Mailbox.Created)
	}
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != dir {
		t.Errorf("server.projects = %q (%v), want the project listed", got, err)
	}
	if after := treeSnapshot(t, dir); after != before {
		t.Errorf("an add over a full project changed it:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// What add refuses: a directory that is not there, something that is not a directory,
// and a project that is already listed. Each names the path and the reason.
func TestProjectAddRefusesWhatItCannotWatch(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	dir := newProjectDir(t, root, "proj")
	file := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(file, []byte("a file where a project should be\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", file, err)
	}

	if _, err := addProject(filepath.Join(root, "never-made")); err == nil {
		t.Error("a path that is not there was accepted")
	} else if !strings.Contains(err.Error(), "is not there") {
		t.Errorf("err = %v, want it to say the path is not there", err)
	}

	if _, err := addProject(file); err == nil {
		t.Error("a plain file was accepted as a project")
	} else if !strings.Contains(err.Error(), "not a directory") {
		t.Errorf("err = %v, want it to say the path is not a directory", err)
	}

	if _, err := addProject(dir); err != nil {
		t.Fatalf("the first add: %v", err)
	}
	if _, err := addProject(dir); err == nil {
		t.Error("a second add of the same project was accepted")
	} else if !strings.Contains(err.Error(), "already listed") {
		t.Errorf("err = %v, want it to say the project is already listed", err)
	}
	// And the two refusals added nothing: the list holds the one path that was
	// accepted, and nothing else was written on the way to them.
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != dir {
		t.Errorf("server.projects = %q (%v), want the one path it held", got, err)
	}
}

// Two spellings of one directory are one project: a symlink to a listed project is
// refused, and so is the directory a listed symlink points at. Two entries would be
// watched twice, which is two worktree roots cut over one repository.
func TestProjectAddRefusesAnotherSpellingOfAListedProject(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	realDir := newProjectDir(t, root, "real")
	link := filepath.Join(root, "link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, realDir, err)
	}

	// The directory is listed first; the symlink is the second spelling.
	if _, err := addProject(realDir); err != nil {
		t.Fatalf("addProject(%s): %v", realDir, err)
	}
	if _, err := addProject(link); err == nil {
		t.Error("a symlink to a listed project was accepted")
	} else if !strings.Contains(err.Error(), "already listed") {
		t.Errorf("err = %v, want it to say the project is already listed", err)
	}

	// And the other way round: a symlink in the list is that directory, so the
	// directory itself is the second spelling.
	projectTestMachine(t, "")
	other := newProjectDir(t, root, "other")
	otherLink := filepath.Join(root, "other-link")
	if err := os.Symlink(other, otherLink); err != nil {
		t.Fatalf("symlink %s -> %s: %v", otherLink, other, err)
	}
	if _, err := addProject(otherLink); err != nil {
		t.Fatalf("addProject(%s): %v", otherLink, err)
	}
	if _, err := addProject(other); err == nil {
		t.Error("the directory behind a listed symlink was accepted")
	} else if !strings.Contains(err.Error(), "already listed") {
		t.Errorf("err = %v, want it to say the project is already listed", err)
	}
}

// Remove drops one line and nothing else. The project is full - tickets in all three
// mailbox directories, a worktree, a log, the repository itself - and every byte of it is
// where it was afterwards, because a path that is no longer watched is a path that is
// being left alone rather than a path that is being deleted.
func TestProjectRemoveDropsThePathAndLeavesAPopulatedProjectAlone(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()

	one := newProject(t, root, "one")
	two := newProject(t, root, "two")

	if _, err := addProject(one); err != nil {
		t.Fatalf("addProject(%s): %v", one, err)
	}
	if _, err := addProject(two); err != nil {
		t.Fatalf("addProject(%s): %v", two, err)
	}

	before := treeSnapshot(t, root)
	dropped, err := removeProject(one)
	if err != nil {
		t.Fatalf("removeProject(%s): %v", one, err)
	}
	if dropped != one {
		t.Errorf("dropped = %q, want the listed path %q", dropped, one)
	}

	got, err := listedProjects()
	if err != nil {
		t.Fatalf("listedProjects: %v", err)
	}
	if strings.Join(got, " ") != two {
		t.Errorf("server.projects = %q, want only %q left", got, two)
	}
	if after := treeSnapshot(t, root); after != before {
		t.Errorf("remove changed the tree underneath it:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// A path the list does not hold is refused, and the refusal names what is listed, which
// is the thing the next line of the shell needs.
func TestProjectRemoveRefusesAPathThatIsNotListed(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	listed := newProject(t, root, "listed")
	watched := newProjectDir(t, root, "never-added")

	if _, err := addProject(listed); err != nil {
		t.Fatalf("addProject: %v", err)
	}

	if _, err := removeProject(watched); err == nil {
		t.Error("a path that is not listed was removed")
	} else if !strings.Contains(err.Error(), "not listed") {
		t.Errorf("err = %v, want it to say the path is not listed", err)
	} else if !strings.Contains(err.Error(), listed) {
		t.Errorf("err = %v, want it to name the projects that are listed", err)
	}
	// The path that is listed is still listed, and the one it refused is still on
	// disk: a refusal takes nothing away.
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != listed {
		t.Errorf("server.projects = %q (%v), want %q still", got, err, listed)
	}
	if !isDir(watched) {
		t.Error("the refused project's directory is gone")
	}

	// A machine that lists nothing refuses the same way, and says so.
	projectTestMachine(t, "")
	if _, err := removeProject(listed); err == nil || !strings.Contains(err.Error(), "not listed") {
		t.Errorf("removeProject on a machine that lists nothing = %v, want a refusal", err)
	}
}

// Remove takes the entry by what the path is rather than by how it was spelled, so a
// project listed under a symlink can be dropped by the directory and the other way
// round. What it prints is the entry as the file had it.
func TestProjectRemoveFindsAListedProjectThroughItsSymlink(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	dir := newProjectDir(t, root, "proj")
	link := filepath.Join(root, "proj-alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, dir, err)
	}

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	dropped, err := removeProject(link)
	if err != nil {
		t.Fatalf("removeProject(%s): %v", link, err)
	}
	if dropped != dir {
		t.Errorf("dropped = %q, want the entry as the file held it, %q", dropped, dir)
	}
	if got, err := listedProjects(); err != nil || len(got) != 0 {
		t.Errorf("server.projects = %q (%v), want the list empty", got, err)
	}
	if !isDir(dir) {
		t.Error("the project's directory went with the list entry")
	}
}

// An add rewrites one key of a file somebody wrote. Everything else about that file -
// the settings, the comments, the order of the keys, and where the server block sits in
// it - is left where it was.
func TestProjectAddKeepsEveryOtherSettingCommentAndOrder(t *testing.T) {
	const original = `# This machine's orc.ai settings, written by hand.
server:
  port: 9100 # the port containers reach this server on

# The judge is asked once per hand-off, and only about the submission.
agent:
  decision:
    model: the-judge
  max: 6

docker:
  modelBaseURL: http://router.example:8192 # the router every run asks

agents:
  coder:
    provider: llama.cpp
    model: coder-model # the cheap one
mailbox:
  poll: 2s
# the end, and a note about it
`
	cfgPath := projectTestMachine(t, original)
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}

	after := readMachineConfig(t, cfgPath)
	for _, line := range strings.Split(strings.TrimSpace(original), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "#") && !strings.Contains(after, line) {
			t.Errorf("the comment %q is gone from the rewritten file:\n%s", line, after)
		}
	}
	// A setting's own line, comment and all, where it was.
	if !strings.Contains(after, "  port: 9100 # the port containers reach this server on") {
		t.Errorf("the port's line was rewritten:\n%s", after)
	}
	if !strings.Contains(after, "    model: coder-model # the cheap one") {
		t.Errorf("the agent's line was rewritten:\n%s", after)
	}

	// The key order is the file's, with the one block that already existed still in
	// its place rather than moved to the end for having been edited.
	if keys := machineConfigKeyOrder(t, cfgPath); !slices.Equal(keys,
		[]string{"server", "agent", "docker", "agents", "mailbox"}) {
		t.Errorf("the file's keys are %v, want server, agent, docker, agents, mailbox", keys)
	}

	// And what the server reads out of it is what was written, plus the one path.
	t.Chdir(t.TempDir()) // a project of no particular kind, so the machine's file is all of it
	cfg, err := loadConfig("")
	if err != nil {
		t.Fatalf("loadConfig after the add: %v", err)
	}
	if cfg.Server.Port != 9100 {
		t.Errorf("server.port = %d, want the file's 9100", cfg.Server.Port)
	}
	if cfg.Agent.Max != 6 || cfg.Agent.Decision.Model != "the-judge" {
		t.Errorf("agent = {max %d judge %q}, want the file's 6 and the-judge",
			cfg.Agent.Max, cfg.Agent.Decision.Model)
	}
	if cfg.Docker.ModelBaseURL != "http://router.example:8192" || cfg.Agents["coder"].Model != "coder-model" {
		t.Errorf("docker.modelBaseURL %q or agents.coder.model %q is not the file's",
			cfg.Docker.ModelBaseURL, cfg.Agents["coder"].Model)
	}
	if strings.Join(cfg.Server.Projects, " ") != dir {
		t.Errorf("server.projects = %q, want the path just added, %q", cfg.Server.Projects, dir)
	}
}

// A machine whose config does not name a server block at all gains one, at the end of the
// keys it had: the ones already written stay where they were.
func TestProjectAddAddsTheServerBlockWhereTheFileHasNone(t *testing.T) {
	cfgPath := projectTestMachine(t, "docker:\n  modelBaseURL: http://router.example:8192\nagent:\n  max: 2\n")
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	if keys := machineConfigKeyOrder(t, cfgPath); !slices.Equal(keys,
		[]string{"docker", "agent", "server"}) {
		t.Errorf("the file's keys are %v, want docker, agent and then the new server block", keys)
	}
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != dir {
		t.Errorf("server.projects = %q (%v), want %q", got, err, dir)
	}
}

// A file of nothing but comments is somebody's notes, and an add that has no settings to
// keep still keeps them.
func TestProjectAddKeepsTheCommentsOfAFileThatSetsNothing(t *testing.T) {
	cfgPath := projectTestMachine(t, "# my orc.ai settings live here one day\n")
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	after := readMachineConfig(t, cfgPath)
	if !strings.Contains(after, "# my orc.ai settings live here one day") {
		t.Errorf("the file's only comment was rewritten away:\n%s", after)
	}
	if !strings.Contains(after, "  projects:") || !strings.Contains(after, "    - "+dir) {
		t.Errorf("the list was not written under the comment:\n%s", after)
	}
}

// A machine whose config is broken is not overwritten by a command that cannot read it:
// there is no way to add one key to a file that will not parse, and publishing a file
// built from nothing would be a config destroyed instead of one edited.
func TestProjectAddRefusesAMachineConfigItCannotRead(t *testing.T) {
	const broken = "server:\n  port: [this, is, not, a port\nagent:\n"
	cfgPath := projectTestMachine(t, broken)
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err == nil {
		t.Fatal("an add rewrote a config file that does not parse")
	}
	if after := readMachineConfig(t, cfgPath); after != broken {
		t.Errorf("the file a command refused to read is:\n%s\nwant, untouched:\n%s", after, broken)
	}
	if isDir(filepath.Join(dir, "tickets", "active")) {
		t.Error("the mailbox was made before the refusal to write the file")
	}
}

// The shapes of the machine's config this command will not edit. Each is refused rather
// than replaced, because the command came for one key of the file and has nothing to say
// about the rest of it - and the refusal comes before anything is written, so a project
// is not given a mailbox by an add that then refused to list it.
func TestProjectAddRefusesAConfigShapeItCannotEdit(t *testing.T) {
	cases := []struct {
		name, body, wantInErr string
	}{
		{"a document that is a list", "- /srv/one\n- /srv/two\n", "not a mapping of settings"},
		{"server written as one value", "server: offline\n", "server is one value"},
		{"server written as a list", "server:\n  - /srv/one\n", "server is a list"},
		{"projects written as one path", "server:\n  projects: /srv/one\n", "server.projects is one value"},
		{"projects written as a mapping", "server:\n  projects:\n    one: /srv/one\n", "server.projects is a block of key: value settings"},
		{"projects written as a reference to an anchor", "shared: &paths\n  - /srv/one\nserver:\n  projects: *paths\n",
			"server.projects is a reference to another part of the file"},
		{"two documents in one file", "server:\n  port: 8765\n---\nserver:\n  port: 9999\n", "2 documents"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := projectTestMachine(t, tc.body)
			dir := newProjectDir(t, t.TempDir(), "proj")

			_, err := addProject(dir)
			if err == nil {
				t.Fatalf("an add rewrote a config whose %s:\n%s", tc.name, tc.body)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("err = %v, want it to name %q", err, tc.wantInErr)
			}
			if !strings.Contains(err.Error(), cfgPath) {
				t.Errorf("err = %v, want it to name the file %s", err, cfgPath)
			}
			if after := readMachineConfig(t, cfgPath); after != tc.body {
				t.Errorf("the refused file is:\n%s\nwant, untouched:\n%s", after, tc.body)
			}
			if isDir(filepath.Join(dir, "tickets")) {
				t.Errorf("the add that refused still made %s's mailbox", dir)
			}
		})
	}
}

// `projects:` with nothing under it is an empty list rather than a shape to refuse, so
// an add fills it in where it sits.
func TestProjectAddFillsAProjectsKeyThatHoldsNothing(t *testing.T) {
	cfgPath := projectTestMachine(t, "# what this server watches\nserver:\n  port: 8765\n  projects:\n")
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	after := readMachineConfig(t, cfgPath)
	if !strings.Contains(after, "  projects:\n    - "+dir) {
		t.Errorf("the empty projects key was not filled in:\n%s", after)
	}
	if !strings.Contains(after, "port: 8765") {
		t.Errorf("the port did not survive:\n%s", after)
	}
}

// The shapes the command edits rather than refuses, and what they come back as. A block
// written on one line would take the new list onto that line with it, so its flow style
// goes and the settings inside stay; a list written on one line is still the same list of
// paths, and keeps them in its own order with the new one behind.
func TestProjectAddRewritesWhatWasWrittenOnOneLine(t *testing.T) {
	cases := []struct {
		name, body   string
		wantInFile   string
		wantListed   []string
		wantPortRead int16
	}{
		{
			name:         "a server block on one line",
			body:         "server: {port: 8765}\n",
			wantInFile:   "server:\n  port: 8765\n  projects:\n    - ",
			wantListed:   nil,
			wantPortRead: 8765,
		},
		{
			name:       "a list on one line",
			body:       "server:\n  projects: [/srv/one, /srv/two]\n",
			wantInFile: "  projects:\n    - /srv/one\n    - /srv/two\n    - ",
			wantListed: []string{"/srv/one", "/srv/two"},
		},
		{
			name:       "a list whose dashes are at the key's own indent",
			body:       "server:\n  port: 8765\n  projects:\n  - /srv/one\n",
			wantInFile: "  projects:\n    - /srv/one\n    - ",
			wantListed: []string{"/srv/one"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := projectTestMachine(t, tc.body)
			dir := newProjectDir(t, t.TempDir(), "proj")

			if _, err := addProject(dir); err != nil {
				t.Fatalf("addProject: %v", err)
			}
			after := readMachineConfig(t, cfgPath)
			if !strings.Contains(after, tc.wantInFile) {
				t.Errorf("the file is:\n%s\nwant it to hold:\n%s", after, tc.wantInFile)
			}

			want := append(append([]string{}, tc.wantListed...), dir)
			got, err := listedProjects()
			if err != nil || !slices.Equal(got, want) {
				t.Errorf("server.projects = %q (%v), want %q", got, err, want)
			}

			if tc.wantPortRead == 0 {
				return
			}
			t.Chdir(t.TempDir())
			cfg, err := loadConfig("")
			if err != nil {
				t.Fatalf("loadConfig after the add: %v", err)
			}
			if cfg.Server.Port != tc.wantPortRead {
				t.Errorf("server.port = %d, want the file's %d", cfg.Server.Port, tc.wantPortRead)
			}
		})
	}
}

// `list` is the file: one path per line, in the order the file lists them, with the
// absence said outright rather than answered with silence.
func TestProjectListPrintsWhatTheFileHolds(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	second := newProjectDir(t, root, "second")
	first := newProjectDir(t, root, "first")
	third := newProjectDir(t, root, "third")
	for _, dir := range []string{second, first, third} {
		writeProjectConfigFile(t, dir)
	}
	for _, dir := range []string{second, first, third} {
		if _, err := addProject(dir); err != nil {
			t.Fatalf("addProject(%s): %v", dir, err)
		}
	}

	var out strings.Builder
	if code := listProjectsTo(&out, io.Discard); code != 0 {
		t.Fatalf("project list ended %d, want 0: %s", code, out.String())
	}
	want := second + "\n" + first + "\n" + third + "\n"
	if out.String() != want {
		t.Errorf("list printed\n%q\nwant, in the file's own order\n%q", out.String(), want)
	}

	// An empty list says so, in one line: a command that prints nothing looks like one
	// that broke.
	projectTestMachine(t, "")
	out.Reset()
	if code := listProjectsTo(&out, io.Discard); code != 0 {
		t.Fatalf("project list of an empty machine ended %d, want 0", code)
	}
	if got := out.String(); !strings.Contains(got, "no projects") {
		t.Errorf("an empty list printed %q, want it to say there are no projects", got)
	}
	if got := strings.TrimSuffix(out.String(), "\n"); strings.Contains(got, "\n") {
		t.Errorf("an empty list printed more than its one line: %q", out.String())
	}
}

// The list a person wrote by hand, in the order they wrote it, is what prints.
func TestProjectListPrintsAHandwrittenListAsItStands(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"alpha", "beta"} {
		writeProjectConfigFile(t, filepath.Join(root, name))
	}
	projectTestMachine(t, fmt.Sprintf(`server:
  projects:
    - %[1]s/alpha
    - %[1]s/beta
`, root))

	var out strings.Builder
	if code := listProjectsTo(&out, io.Discard); code != 0 {
		t.Fatalf("project list ended %d, want 0: %s", code, out.String())
	}
	if want := filepath.Join(root, "alpha") + "\n" + filepath.Join(root, "beta") + "\n"; out.String() != want {
		t.Errorf("list printed\n%q\nwant\n%q", out.String(), want)
	}
}

// The startup line: what this process watches, with the absence said outright. A server
// watching nothing is one no tickets are reaching, and it should not read as a server
// whose mailbox just happens to be empty.
func TestTheServerSaysWhichProjectsItWatches(t *testing.T) {
	cfg := &OrcAiConfig{}
	if got := watchedProjects(cfg); !strings.Contains(got, "nothing") {
		t.Errorf("watchedProjects of a config that lists nothing = %q, want it to say nothing is watched", got)
	}
	if got := watchedProjects(cfg); !strings.Contains(got, "server.projects") {
		t.Errorf("watchedProjects = %q, want it to name the setting that is empty", got)
	}

	cfg.Server.Projects = []string{"/srv/one"}
	if got := watchedProjects(cfg); got != "1 project: /srv/one" {
		t.Errorf("watchedProjects of one project = %q, want %q", got, "1 project: /srv/one")
	}

	cfg.Server.Projects = []string{"/srv/one", "/srv/two"}
	if got := watchedProjects(cfg); got != "2 projects: /srv/one, /srv/two" {
		t.Errorf("watchedProjects of two projects = %q, want %q", got, "2 projects: /srv/one, /srv/two")
	}
}

// newProject leaves a project directory that looks like somewhere work has happened:
// its three mailbox directories with a ticket in each, a worktree, a log directory and a
// repository. `remove` may not touch a byte of it.
func newProject(t *testing.T, root, name string) string {
	t.Helper()

	dir := newProjectDir(t, root, name)
	for _, sub := range []string{
		filepath.Join("tickets", "blocked"),
		filepath.Join("tickets", "active"),
		filepath.Join("tickets", "complete"),
		filepath.Join("worktrees", "a-done-33333333"),
		filepath.Join("logs", "a-done-33333333"),
		".git",
	} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", sub, err)
		}
	}
	files := map[string]string{
		"config.yaml": "# this project's own config\ndocker:\n  workDir: .\n",
		filepath.Join("tickets", "blocked", "a-draft-11111111.md"):       "a ticket waiting for a reviewer\n",
		filepath.Join("tickets", "active", "a-queued-22222222.md"):       "a ticket somebody is on\n",
		filepath.Join("tickets", "complete", "a-done-33333333.md"):       "a ticket that finished\n",
		filepath.Join("worktrees", "a-done-33333333", "notes.txt"):       "a file inside the worktree\n",
		filepath.Join("logs", "a-done-33333333", "run-1.log"):            "a line of a finished run\n",
		filepath.Join(".git", "HEAD"):                                    "ref: refs/heads/main\n",
		filepath.Join(".git", "refs", "heads", "orc-task-done-33333333"): "3d6c1a2b4e5f60718293a4b5c6d7e8f901234567\n",
	}
	for rel, body := range files {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
	}
	return dir
}

// treeSnapshot is everything under a directory as one string: every path, whether it is
// a directory, its mode, and for a file a digest of its contents. A test compares it
// before and after when the claim is that nothing was touched, so the one equality covers
// what was added, what was removed, what was chmodded and what was rewritten - which is
// more than the tree of paths in main_usage_test.go, and is why it is a second helper.
func treeSnapshot(t *testing.T, root string) string {
	t.Helper()

	var lines []string
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if entry.IsDir() {
			lines = append(lines, fmt.Sprintf("d %s %04o", rel, info.Mode().Perm()))
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		digest := sha256.Sum256(data)
		lines = append(lines, fmt.Sprintf("f %s %04o %d %x", rel, info.Mode().Perm(), len(data), digest[:8]))
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// A refusal, and then no half of a mailbox. `add` wants three directories, and three
// directories are one mailbox: the add that cannot make the third makes none of them,
// rather than leaving two under a project it then refused to list.
func TestProjectAddRefusesAMailboxPathThatIsInTheDocument(t *testing.T) {
	cases := []struct {
		name     string
		inTheWay string
	}{
		{"one of the three is a plain file", "tickets/complete"},
		{"the directory they would all sit under is a plain file", "tickets"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectTestMachine(t, "")
			dir := newProjectDir(t, t.TempDir(), "proj")

			hole := filepath.Join(dir, filepath.FromSlash(tc.inTheWay))
			if err := os.MkdirAll(filepath.Dir(hole), 0o755); err != nil {
				t.Fatalf("mkdir %s: %v", filepath.Dir(hole), err)
			}
			if err := os.WriteFile(hole, []byte("in the way\n"), 0o644); err != nil {
				t.Fatalf("write %s: %v", hole, err)
			}
			blocked := filepath.Join(dir, "tickets", "blocked")

			if _, err := addProject(dir); err == nil {
				t.Fatal("an add made a mailbox with something in its way")
			} else if !strings.Contains(err.Error(), hole) {
				t.Errorf("err = %v, want it to name %s", err, hole)
			}
			if isDir(blocked) {
				t.Errorf("%s was made by an add that refused: three directories are one mailbox, and it made two of them", blocked)
			}
			if got, err := listedProjects(); err != nil || len(got) != 0 {
				t.Errorf("server.projects = %q (%v), want nothing listed by a refused add", got, err)
			}
		})
	}
}

// A read is a look rather than an edit: opening the machine's config and asking for the
// list leaves the document exactly as the file had it, so a command that reads and never
// writes cannot be the one that reshaped somebody's file. Each body here comes back from
// a read-and-encode as the bytes that were read - `server:` still a key with nothing under
// it, a block written on one line still on one line.
//
// The next ticket reads this same list from a place that also writes, which is why the
// read is the thing pinned here rather than the file being left alone afterwards.
func TestProjectReadingTheListLeavesTheDocumentAsTheFileHadIt(t *testing.T) {
	for _, body := range []string{
		"server:\n",
		"server: {port: 8765}\n",
		"server:\n  port: 8765\n",
		"server:\n  projects:\n    - /srv/one\n",
		"docker:\n  modelBaseURL: http://router.example:8192\n",
	} {
		cfgPath := projectTestMachine(t, body)

		machine, err := openMachineConfig()
		if err != nil {
			t.Fatalf("openMachineConfig(%q): %v", body, err)
		}
		if _, err := machine.projects(); err != nil {
			t.Fatalf("projects(%q): %v", body, err)
		}
		// What a write would publish from this tree, which is the tree a write would
		// have taken: reading must have left it as the file.
		out, err := machine.encode()
		if err != nil {
			t.Fatalf("encode(%q): %v", body, err)
		}
		if out != body {
			t.Errorf("reading the list of\n%s\nleaves a document that encodes to\n%s", body, out)
		}
		if after := readMachineConfig(t, cfgPath); after != body {
			t.Errorf("reading the list rewrote the file to\n%s\nwant, untouched:\n%s", after, body)
		}
	}
}

// A machine config that is a symlink - the usual way a dotfiles repository hands one over
// - is written through rather than over: the file behind the link gains the entry, and the
// link is still a link afterwards. A rename onto the link's own name leaves the
// repository's copy saying something else from then on, with `list` disagreeing with the
// file the person has open in their editor.
func TestProjectAddWritesThroughASymlinkedMachineConfig(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)

	repo := t.TempDir()
	realPath := filepath.Join(repo, "orc-ai-config.yaml")
	if err := os.WriteFile(realPath, []byte("server:\n  port: 8765\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", realPath, err)
	}
	link := filepath.Join(xdg, "orc.ai", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(link), err)
	}
	if err := os.Symlink(realPath, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, realPath, err)
	}

	one := newProjectDir(t, t.TempDir(), "one")
	if _, err := addProject(one); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	if !isSymlink(t, link) {
		t.Errorf("%s is a plain file after the add: the rename replaced the link, and %s is stale from now on",
			link, realPath)
	}
	held := readMachineConfig(t, realPath)
	if !strings.Contains(held, "port: 8765") || !strings.Contains(held, "    - "+one) {
		t.Errorf("the file behind the link is\n%s\nwant the port it had and the new path", held)
	}
	// The bits are the file's own, read through the link, not the temp file's 0600 made
	// explicit or the default 0644.
	if info, err := os.Stat(realPath); err != nil {
		t.Fatalf("stat %s: %v", realPath, err)
	} else if info.Mode().Perm() != 0o600 {
		t.Errorf("the file behind the link is %o, want the 600 it had", info.Mode().Perm())
	}

	// And it stays that way over the next add and a remove: the same file keeps being
	// edited, and the link keeps pointing at it.
	two := newProjectDir(t, t.TempDir(), "two")
	if _, err := addProject(two); err != nil {
		t.Fatalf("the second addProject: %v", err)
	}
	if _, err := removeProject(one); err != nil {
		t.Fatalf("removeProject: %v", err)
	}
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != two {
		t.Errorf("server.projects = %q (%v), want only %q", got, err, two)
	}
	if !isSymlink(t, link) {
		t.Errorf("%s is not a symlink after the add and the remove", link)
	}
	for _, dir := range []string{repo, filepath.Dir(link)} {
		if loose := looseTempWrites(t, dir); len(loose) != 0 {
			t.Errorf("%s holds %q: the rewrite publishes by rename and leaves nothing else", dir, loose)
		}
	}
}

// A config whose name is a link pointing nowhere reads as no config at all, and the write
// replaces the broken link with the real file rather than failing on a name that goes
// nowhere.
func TestProjectAddReplacesAMachineConfigLinkThatPointsNowhere(t *testing.T) {
	cfgPath := projectTestMachine(t, "")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(cfgPath), err)
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "gone.yaml"), cfgPath); err != nil {
		t.Fatalf("symlink %s: %v", cfgPath, err)
	}
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject over a link to nowhere: %v", err)
	}
	if isSymlink(t, cfgPath) {
		t.Errorf("%s is still a link, and to nowhere", cfgPath)
	}
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != dir {
		t.Errorf("server.projects = %q (%v), want %q", got, err, dir)
	}
}

// The published file keeps the permission bits of the file it replaced. A config somebody
// kept to themselves does not come back readable by the group and the world from a command
// that came for one key of it, and a config that had to be written for the first time gets
// the ordinary bits.
func TestProjectAddKeepsTheConfigFileItsOwnPermissionBits(t *testing.T) {
	cfgPath := projectTestMachine(t, "server:\n  port: 8765\n")
	if err := os.Chmod(cfgPath, 0o600); err != nil {
		t.Fatalf("chmod %s: %v", cfgPath, err)
	}
	dir := newProjectDir(t, t.TempDir(), "proj")
	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	info, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat %s: %v", cfgPath, err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("the rewritten config is %o, want the 600 it was written with", info.Mode().Perm())
	}

	// A first config has no bits to inherit, and gets the default.
	fresh := projectTestMachine(t, "")
	other := newProjectDir(t, t.TempDir(), "other")
	if _, err := addProject(other); err != nil {
		t.Fatalf("addProject on a machine with no config: %v", err)
	}
	info, err = os.Stat(fresh)
	if err != nil {
		t.Fatalf("stat %s: %v", fresh, err)
	}
	if info.Mode().Perm() != defaultMachineConfigMode {
		t.Errorf("the config written from nothing is %o, want the %o a first file gets",
			info.Mode().Perm(), defaultMachineConfigMode)
	}
}

// A config directory that cannot take the write is refused with the config named - not
// with the temp file's name, which the failing command has already removed - and leaves
// nothing loose in the directory.
func TestProjectAFailedWriteNamesTheConfigAndLeavesNothingLoose(t *testing.T) {
	cfgPath := projectTestMachine(t, "server:\n  port: 8765\n")
	dir := filepath.Dir(cfgPath)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod %s: %v", dir, err)
	}
	// Back to writable so the test's own cleanup can take the directory away.
	defer func() { _ = os.Chmod(dir, 0o755) }()

	// A user who owns the machine ignores directory bits, and for one of those this is
	// not a failing write at all.
	if err := os.WriteFile(filepath.Join(dir, "probe"), []byte("x"), 0o600); err == nil {
		_ = os.Remove(filepath.Join(dir, "probe"))
		t.Skip("this user writes into a directory that is not writable, so the failure cannot be made")
	}

	proj := newProjectDir(t, t.TempDir(), "proj")
	_, err := addProject(proj)
	if err == nil {
		t.Fatal("an add published a config into a directory it cannot write")
	}
	// The config is named first, which is the name that means something to the person:
	// the temp file the operating system tripped on is a name they never asked for and
	// that no longer exists by the time they read this.
	if !strings.HasPrefix(err.Error(), "cannot write "+cfgPath) {
		t.Errorf("err = %v, want it to open by naming the config %s", err, cfgPath)
	}
	if loose := looseTempWrites(t, dir); len(loose) != 0 {
		t.Errorf("the failed write left %q behind in %s", loose, dir)
	}
	// The file says what it said, and the refused project is not listed.
	if after := readMachineConfig(t, cfgPath); after != "server:\n  port: 8765\n" {
		t.Errorf("the config a failed write refused is:\n%s\nwant, untouched:\n%s", after, "server:\n  port: 8765\n")
	}
	if got, err := listedProjects(); err != nil || len(got) != 0 {
		t.Errorf("server.projects = %q (%v), want nothing listed", got, err)
	}
}

// The same naming from the other side: a publish that cannot reach its directory at all
// still says which config it was trying to write. The path here is under a plain file, so
// no user - root included - can publish to it, and the message has to name the config
// rather than the temp name it failed on.
func TestProjectSaveNamesTheConfigItCouldNotWrite(t *testing.T) {
	notADirectory := filepath.Join(t.TempDir(), "orc.ai")
	if err := os.WriteFile(notADirectory, []byte("a file where a directory should be\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", notADirectory, err)
	}
	cfgPath := filepath.Join(notADirectory, "config.yaml")

	machine := &machineConfig{path: cfgPath, target: cfgPath, mode: defaultMachineConfigMode}
	if err := machine.setProjects([]string{"/srv/one"}); err != nil {
		t.Fatalf("setProjects: %v", err)
	}
	err := machine.save()
	if err == nil {
		t.Fatal("a config under a plain file was published")
	}
	if !strings.Contains(err.Error(), cfgPath) {
		t.Errorf("err = %v, want it to name the config %s", err, cfgPath)
	}
	if strings.Contains(err.Error(), ".tmp-") {
		t.Errorf("err = %v, want the config named and not the temp file", err)
	}
}

// A config that opens with the line saying a document starts here keeps it. The encoder
// writes a single document without one, and dropping the first line of somebody's file is
// the same kind of loss as dropping a second document - which is the reason a file with
// two of those is refused outright.
func TestProjectAddKeepsTheOpeningDocumentMarker(t *testing.T) {
	cfgPath := projectTestMachine(t, "---\nserver:\n  port: 8765\n")
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	after := readMachineConfig(t, cfgPath)
	if !strings.HasPrefix(after, "---\n") {
		t.Errorf("the rewritten file does not open with the marker it had:\n%s", after)
	}
	if !strings.Contains(after, "  port: 8765") || !strings.Contains(after, "    - "+dir) {
		t.Errorf("the file is\n%s\nwant the port it had and the new path", after)
	}
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != dir {
		t.Errorf("server.projects = %q (%v), want %q", got, err, dir)
	}
}

// The marker with nothing under it but comments is a config that sets nothing, which is a
// file to write into rather than one to refuse - and the marker and the note both stay
// above the settings that come after them.
func TestProjectAddKeepsAFileThatOpensWithAMarkerAndHoldsOnlyComments(t *testing.T) {
	cfgPath := projectTestMachine(t, "---\n# my orc.ai settings, one day\n")
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	after := readMachineConfig(t, cfgPath)
	if !strings.HasPrefix(after, "---\n") {
		t.Errorf("the file lost its opening marker:\n%s", after)
	}
	if !strings.Contains(after, "# my orc.ai settings, one day") {
		t.Errorf("the file's only comment was rewritten away:\n%s", after)
	}
	if !strings.Contains(after, "    - "+dir) {
		t.Errorf("the path was not written under the note:\n%s", after)
	}
}

// The comment above an existing `projects:` key belongs to the key, so it outlives the
// list under it being rewritten. That is the claim on setProjects, checked against a
// published file rather than against the parser alone.
func TestProjectAddKeepsTheCommentAboveAnExistingProjectsKey(t *testing.T) {
	const original = `server:
  port: 8765
  # what this server watches, and why
  projects:
    - /srv/one
`
	cfgPath := projectTestMachine(t, original)
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	after := readMachineConfig(t, cfgPath)
	if !strings.Contains(after, "  # what this server watches, and why\n  projects:\n") {
		t.Errorf("the comment above the projects key did not survive the rewrite:\n%s", after)
	}
	if !strings.Contains(after, "port: 8765") {
		t.Errorf("the port did not survive:\n%s", after)
	}
	if got, err := listedProjects(); err != nil || !slices.Equal(got, []string{"/srv/one", dir}) {
		t.Errorf("server.projects = %q (%v), want the entry the file had and then the new one", got, err)
	}
}

// The one comment loss the rewrite promises, pinned so it cannot quietly widen: a note
// written under the projects entries goes with them, because it described entries that are
// no longer there. The help text says so; this says which shape it means, and that nothing
// else in the same file goes with it.
func TestProjectAddLosesOnlyTheCommentHangingOffTheProjectsList(t *testing.T) {
	const original = `# the machine, and its settings
server:
  port: 8765 # the port
  projects:
    - /srv/one
    # keep an eye on this one
agent:
  max: 3
`
	cfgPath := projectTestMachine(t, original)
	dir := newProjectDir(t, t.TempDir(), "proj")

	if _, err := addProject(dir); err != nil {
		t.Fatalf("addProject: %v", err)
	}
	after := readMachineConfig(t, cfgPath)
	if strings.Contains(after, "# keep an eye on this one") {
		t.Errorf("the comment on the replaced entries survived, which the help text promises it does not:\n%s", after)
	}
	for _, kept := range []string{"# the machine, and its settings", "port: 8765 # the port"} {
		if !strings.Contains(after, kept) {
			t.Errorf("the comment %q went with the list, and only the list was meant to give way:\n%s", kept, after)
		}
	}
	if got, err := listedProjects(); err != nil || !slices.Equal(got, []string{"/srv/one", dir}) {
		t.Errorf("server.projects = %q (%v), want the entry the file had and then the new one", got, err)
	}
}

// A file that writes one key twice has no single list under it, and no single server block,
// which is why the loader refuses the whole file rather than picking one. Reading half of
// it and printing it, or editing it and reporting the file as done, would both claim one of
// the two was the setting - so the file is refused, unread-and-untouched, until it is
// written out once.
func TestProjectAddRefusesAFileThatWritesOneKeyTwice(t *testing.T) {
	cases := []struct{ name, body, wantInErr string }{
		{
			name:      "two server blocks",
			body:      "server:\n  port: 1\nserver:\n  port: 2\n",
			wantInErr: "server is written 2 times in it",
		},
		{
			name:      "two projects keys under one server block",
			body:      "server:\n  projects:\n    - /srv/one\n  projects:\n    - /srv/two\n",
			wantInErr: "server.projects is written 2 times in it",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := projectTestMachine(t, tc.body)
			dir := newProjectDir(t, t.TempDir(), "proj")

			_, err := addProject(dir)
			if err == nil {
				t.Fatalf("an add edited a file with %s:\n%s", tc.name, tc.body)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) || !strings.Contains(err.Error(), cfgPath) {
				t.Errorf("err = %v, want %q named in %s", err, tc.wantInErr, cfgPath)
			}
			if after := readMachineConfig(t, cfgPath); after != tc.body {
				t.Errorf("the refused file is:\n%s\nwant, untouched:\n%s", after, tc.body)
			}
			if isDir(filepath.Join(dir, "tickets")) {
				t.Errorf("the add that refused still made %s's mailbox", dir)
			}
			// `list` reads the same file and refuses for the same reason rather than
			// printing the half it picked.
			var out strings.Builder
			if code := listProjectsTo(&out, io.Discard); code == 0 {
				t.Errorf("`project list` of a file with %s printed %q and ended 0, want a refusal", tc.name, out.String())
			}
		})
	}
}

// A list somebody wrote by hand can hold one project twice under two spellings - the
// directory and a link to it. `remove` drops the project, which is both of them: leaving
// the second entry standing would have the server go on watching what the person said to
// stop watching, under a name `remove` then refuses to remove a second time.
func TestProjectRemoveDropsEverySpellingOfTheProjectItDrops(t *testing.T) {
	projectTestMachine(t, "")
	root := t.TempDir()
	dir := newProjectDir(t, root, "proj")
	link := filepath.Join(root, "proj-alias")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatalf("symlink %s -> %s: %v", link, dir, err)
	}
	other := newProjectDir(t, root, "other")

	projectTestMachine(t, fmt.Sprintf("server:\n  projects:\n    - %s\n    - %s\n    - %s\n", dir, link, other))

	dropped, err := removeProject(dir)
	if err != nil {
		t.Fatalf("removeProject(%s): %v", dir, err)
	}
	if dropped != dir {
		t.Errorf("dropped = %q, want the entry as the file had it, %q", dropped, dir)
	}
	if got, err := listedProjects(); err != nil || strings.Join(got, " ") != other {
		t.Errorf("server.projects = %q (%v), want only %q left: both spellings of %s are that one project",
			got, err, other, dir)
	}
	// Both spellings are still on disk: dropping a list entry is not deleting anything.
	if !isDir(dir) || !isSymlink(t, link) {
		t.Errorf("the project or its link went with the list entry")
	}
}

// isSymlink is the file as a link, which is a different thing from the file it points at:
// the tests about a symlinked config care that the link itself survived the write.
func isSymlink(t *testing.T, path string) bool {
	t.Helper()

	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat %s: %v", path, err)
	}
	return info.Mode()&os.ModeSymlink != 0
}

// looseTempWrites are the files in dir that the atomic write's temp names would match. A
// publish that failed partway is supposed to have taken its loose end with it, so a test
// that fails a write asks for this afterwards.
func looseTempWrites(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read dir %s: %v", dir, err)
	}
	var loose []string
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp-") {
			loose = append(loose, filepath.Join(dir, entry.Name()))
		}
	}
	return loose
}
