// The project a command works on is a directory: the one it was run in, or the one -C
// names. These tests run that rule end to end over two projects on one machine, with a
// ticket in each, from three places - inside the project a command is about, inside the
// other one, and in a directory that is nobody's project - because the whole point of
// picking the project by its directory is that a relative path in a project's config
// means that project's file whoever typed the command and wherever they typed it.
//
// The pair the tests share is built once per test rather than once per package: t.Chdir
// is the working directory of the whole process, so a test that moves it cannot run
// beside another one that does.
package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// projectPair is one machine holding two projects and a directory that is not one.
type projectPair struct {
	// root is where the three live, so a test can chdir to it and name the projects by
	// a path relative to there.
	root string
	// alpha and beta are projects: directories holding a config.yaml.
	alpha, beta string
	// plain holds no config.yaml, which makes it a directory and not a project.
	plain string
	// machineFile is the machine's own config, at $XDG_CONFIG_HOME/orc.ai/config.yaml,
	// listing both projects. Every test passes it as -config as well, so the file is
	// read the same way whether a command line names it or the machine's default finds
	// it - which is the point: -config and the project are two different things.
	machineFile string
}

func newProjectPair(t *testing.T) projectPair {
	t.Helper()

	root := t.TempDir()
	pair := projectPair{
		root:  root,
		alpha: filepath.Join(root, "alpha"),
		beta:  filepath.Join(root, "beta"),
		plain: filepath.Join(root, "plain"),
	}
	for _, dir := range []string{pair.alpha, pair.beta, pair.plain} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	// The machine's file lists both projects, which is what makes `<project>:<ref>` and
	// `status -all` have something to work on.
	pair.machineFile = writeGlobal(t, fmt.Sprintf(
		"server:\n  projects:\n    - %s\n    - %s\n", pair.alpha, pair.beta))

	writeProjectFile(t, pair.alpha)
	writeProjectFile(t, pair.beta)
	return pair
}

// writeProjectFile makes a directory a project: a config.yaml whose mailbox is its own
// tickets/, spelled the way a project spells them - relative to itself, because a
// project's file cannot know the absolute path it will be read from - and the three
// directories, which a project has because its tickets go in them.
func writeProjectFile(t *testing.T, dir string) {
	t.Helper()

	for _, name := range []string{"blocked", "active", "complete"} {
		if err := os.MkdirAll(filepath.Join(dir, "tickets", name), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", filepath.Join(dir, "tickets", name), err)
		}
	}
	const body = "# A project's own config: the image its runs start from, and the mailbox that is\n" +
		"# this directory's tickets.\n" +
		"docker:\n  image: " + defaultProjectImage + "\n" +
		"mailbox:\n" +
		"  blocked: ./tickets/blocked\n" +
		"  active: ./tickets/active\n" +
		"  complete: ./tickets/complete\n"

	path := filepath.Join(dir, projectConfigName)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// blockedOf and activeOf are a project's ticket directories - what the ./tickets of its
// own config resolve to, which is what every assertion here is about.
func blockedOf(projectDir string) string { return filepath.Join(projectDir, "tickets", "blocked") }
func activeOf(projectDir string) string  { return filepath.Join(projectDir, "tickets", "active") }

// draft leaves one undrafted ticket in a project's blocked directory, the way a person
// leaves it before approve takes it. The name is the words the id was minted from,
// because that is what an id is: the slug of a name, then eight hex characters.
func (p projectPair) draft(t *testing.T, projectDir, name, id string) string {
	t.Helper()

	proj, err := openProject(p.machineFile, projectDir, projectConfigRequired)
	if err != nil {
		t.Fatalf("openProject %s: %v", projectDir, err)
	}
	path, err := writeTaskDraft(proj.cfg, id, name, "human", 5)
	if err != nil {
		t.Fatalf("writeTaskDraft %s: %v", id, err)
	}
	return path
}

// filesIn lists a directory, failing the test if it is not there: a mailbox directory a
// command was supposed to write is not a directory to shrug at.
func filesIn(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	return fileNames(entries)
}

// filesInIfAny lists a directory that a refusing command had no business creating, where
// absence is the answer wanted and not a failure: nothing there includes no directory
// there.
func filesInIfAny(t *testing.T, dir string) []string {
	t.Helper()

	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		t.Fatalf("read %s: %v", dir, err)
	}
	return fileNames(entries)
}

func fileNames(entries []fs.DirEntry) []string {
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// noRunsInFlight answers the container query with "no container of ours is up", for a status
// test that has tickets and no docker: the executing bucket is empty and nothing hangs
// on a socket nobody is listening to.
func noRunsInFlight(t *testing.T) {
	t.Helper()

	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		return nil, nil
	}
	t.Cleanup(func() { statusRunState = realState })
}

// A project is the same project whether the command stands in it or points at it with
// -C, and the answer is not "the config file I was given" but the directory: every
// relative setting in the project's config is meant against the project, so -C /srv/x
// means /srv/x's tickets and not the ones under whoever typed the line.
func TestProjectFlagCAndTheWorkingDirectoryPickTheSameProject(t *testing.T) {
	pair := newProjectPair(t)

	t.Chdir(pair.alpha)
	standing, err := selectProject(pair.machineFile, "")
	if err != nil {
		t.Fatalf("selectProject from the working directory: %v", err)
	}

	// Now from a directory that is nobody's project, pointing back at alpha.
	t.Chdir(pair.plain)
	pointed, err := selectProject(pair.machineFile, pair.alpha)
	if err != nil {
		t.Fatalf("selectProject -C %s: %v", pair.alpha, err)
	}

	if pointed.dir != standing.dir {
		t.Errorf("-C chose %s, the working directory chose %s: one project, one directory", pointed.dir, standing.dir)
	}
	if pointed.name() != "alpha" {
		t.Errorf("name() = %q, want the project named by its directory", pointed.name())
	}
	for _, want := range []struct{ got, name string }{
		{pointed.cfg.Mailbox.Blocked, "blocked"},
		{pointed.cfg.Mailbox.Active, "active"},
		{pointed.cfg.Mailbox.Complete, "complete"},
	} {
		if !strings.HasPrefix(want.got, pair.alpha) {
			t.Errorf("-C %s = %q, want a path under %s", want.name, want.got, pair.alpha)
		}
	}
	if got, want := pointed.cfg.Mailbox.Blocked, standing.cfg.Mailbox.Blocked; got != want {
		t.Errorf("-C blocked = %q, the working directory read %q", got, want)
	}

	// And -C relative to where the line was typed is the same directory again: it is a
	// path, so it is read as one, and then everything under it is absolute.
	t.Chdir(pair.root)
	relative, err := selectProject(pair.machineFile, "alpha")
	if err != nil {
		t.Fatalf("selectProject -C alpha from %s: %v", pair.root, err)
	}
	if relative.dir != pointed.dir {
		t.Errorf("-C alpha chose %s, -C %s chose %s", relative.dir, pair.alpha, pointed.dir)
	}
}

// `-C <dir>` promises a project at that path. A directory with no config.yaml is not one,
// and the answer is a refusal that names -C and the path - not the project the caller
// happens to be standing in, and not the defaults, both of which would have the command
// succeed against a tree nobody chose.
func TestProjectFlagCRefusesADirectoryThatIsNotAProject(t *testing.T) {
	pair := newProjectPair(t)
	// A real project underfoot, so that a fallback was possible and would have been
	// wrong: the -C has to win, by refusing.
	t.Chdir(pair.alpha)

	// Two commands that answer with an exit code of their own. `task new` and the rest of
	// the task commands ask selectProject the same question and end the process with its
	// answer, which is their house style and not something a test can run through `run`.
	for _, line := range [][]string{
		{"status", "-config", pair.machineFile, "-C", pair.plain},
		{"approve", "-config", pair.machineFile, "-C", pair.plain, "anything-1a2b3c4d"},
	} {
		code, stdout, stderr := runCommand(t, line...)
		if code == 0 {
			t.Errorf("orc.ai %s ended 0 against %s, which holds no %s:\nstdout %s\nstderr %s",
				strings.Join(line, " "), pair.plain, projectConfigName, stdout, stderr)
			continue
		}
		for _, want := range []string{"-C", pair.plain, projectConfigName} {
			if !strings.Contains(stderr, want) {
				t.Errorf("orc.ai %s stderr = %q, want it to name %q", strings.Join(line, " "), stderr, want)
			}
		}
		// The refusal is the whole of it: nothing was drafted, in the plain directory or
		// in the project underfoot.
		if names := filesInIfAny(t, blockedOf(pair.plain)); len(names) != 0 {
			t.Errorf("%s holds %v after a refusal", blockedOf(pair.plain), names)
		}
		if names := filesIn(t, blockedOf(pair.alpha)); len(names) != 0 {
			t.Errorf("%s holds %v: the refusal fell back to the project underfoot", blockedOf(pair.alpha), names)
		}
	}

	// The same refusal from the step every one of those commands asks, so the wording is
	// pinned for the ones a test cannot run end to end: it names -C, the path, and what a
	// project has to hold to be one.
	_, err := selectProject(pair.machineFile, pair.plain)
	if err == nil {
		t.Fatalf("selectProject(-C %s) found a project where there is no %s", pair.plain, projectConfigName)
	}
	for _, want := range []string{"-C", pair.plain, projectConfigName} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("selectProject err = %q, want it to name %q", err.Error(), want)
		}
	}

	// A path that is not there at all, and a file rather than a directory, are the same
	// refusal with -C in it: whoever typed the line has to be able to tell which part of
	// it was wrong, and "no such directory" is not the same news as "not a project".
	for _, notAProject := range []string{
		filepath.Join(pair.root, "nowhere"),
		filepath.Join(pair.alpha, projectConfigName),
	} {
		_, err := selectProject(pair.machineFile, notAProject)
		if err == nil {
			t.Errorf("selectProject(-C %s) ended without a refusal", notAProject)
			continue
		}
		if !strings.Contains(err.Error(), "-C "+notAProject) {
			t.Errorf("err = %v, want it to name -C %s", err, notAProject)
		}
	}
}

// The other side of that refusal, and the asymmetry the help states: `-C` a directory with
// no config.yaml is refused, because naming a project is a promise, while a command run in
// such a directory works on the tickets under it, because a mailbox with no project's
// config over it is what it has always been and the machine's list is no part of it.
//
// The write is the half worth pinning: a draft that lands under the directory underfoot is
// the one answer a person cannot take back with a cd, and both halves have to agree that
// the projects the machine lists stay out of it - the pointed-at directory refused and the
// projects untouched, the stood-in directory used and the projects still untouched.
func TestADirectoryThatIsNoProjectIsTheMailboxUnderfoot(t *testing.T) {
	pair := newProjectPair(t)

	// Pointed at, the plain directory is refused and nothing is written. In a child, because
	// `task new` takes its refusal out with os.Exit, and a refusal that ends the process has
	// to be read from outside it.
	got := runLineInChild(t, pair.plain, nil, "task", "new", "-config", pair.machineFile, "-C", pair.plain, "stray-ticket")
	if !got.returned {
		t.Fatal("task new -C a directory with no project config did not come back")
	}
	if got.code == 0 {
		t.Fatalf("task new -C %s, which holds no %s, ended 0:\nstdout %s\nstderr %s",
			pair.plain, projectConfigName, got.stdout, got.stderr)
	}
	for _, want := range []string{"-C", pair.plain, projectConfigName} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("task new -C %s stderr = %q, want it to name %q", pair.plain, got.stderr, want)
		}
	}
	// Nothing was made on the way to the refusal, and that includes the mailbox the draft
	// would have needed: a refused line leaves no skeleton of a project behind in the
	// directory it turned down.
	if held := filesInIfAny(t, pair.plain); len(held) != 0 {
		t.Errorf("%s holds %v after the refusal of -C %s, want the directory left as it was",
			pair.plain, held, pair.plain)
	}
	if held := filesInIfAny(t, blockedOf(pair.plain)); len(held) != 0 {
		t.Errorf("%s holds %v after the refusal", blockedOf(pair.plain), held)
	}

	// Stood in, the same directory is answered as a mailbox rather than refused: the reading
	// of it comes back empty, in words about the mailbox, and not with a complaint that there
	// is no project here.
	t.Chdir(pair.plain)
	code, stdout, stderr := runCommand(t, "status")
	if code != 0 || !strings.Contains(stdout, "empty") {
		t.Errorf("status in %s ended %d with stdout %q and stderr %q, want the empty mailbox reported",
			pair.plain, code, stdout, stderr)
	}

	// And the write goes to that mailbox: the draft is written under the directory, and under
	// no project on the machine.
	code, stdout, stderr = runCommand(t, "task", "new", "-config", pair.machineFile, "stray-ticket")
	if code != 0 {
		t.Fatalf("task new in %s, which holds no %s, ended %d:\nstdout %s\nstderr %s",
			pair.plain, projectConfigName, code, stdout, stderr)
	}
	names := filesIn(t, blockedOf(pair.plain))
	if len(names) != 1 || !strings.Contains(names[0], "stray-ticket") {
		t.Fatalf("%s holds %v, want the one draft", blockedOf(pair.plain), names)
	}
	if !strings.Contains(stdout, filepath.Join(blockedOf(pair.plain), names[0])) {
		t.Errorf("stdout = %q, want the path it wrote under %s", stdout, pair.plain)
	}
	for _, dir := range []string{pair.alpha, pair.beta} {
		if listed := filesIn(t, blockedOf(dir)); len(listed) != 0 {
			t.Errorf("%s holds %v: a command run outside every project writes in no project",
				blockedOf(dir), listed)
		}
	}

	// One draft in one of the listed projects, so that the reports below have something to
	// report: an `-all` over projects that hold nothing says so and ends 1, which is about the
	// bucket word and not about this directory.
	pair.draft(t, pair.alpha, "note alpha", "note-alpha-1a2b3c4d")

	// The report of that mailbox answers in the bucketed form too, which is the one that
	// names no project of its own: the draft under the directory is in it, under the id the
	// write handed back.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "draft")
	if code != 0 {
		t.Fatalf("status draft in %s ended %d:\nstdout %s\nstderr %s", pair.plain, code, stdout, stderr)
	}
	if !strings.Contains(stdout, "stray-ticket") {
		t.Errorf("status draft in %s =\n%s\nwant the draft the directory holds", pair.plain, stdout)
	}

	// Reading answers the same way. A bare reference is searched under the directory
	// underfoot, which is the project the command is about even though it holds no
	// config.yaml, and the machine's two projects are not searched beside it.
	code, stdout, stderr = runCommand(t, "approve", "-config", pair.machineFile, "nothing-here-1a2b3c4d")
	if code == 0 {
		t.Fatalf("approve of a ticket nobody wrote ended 0:\nstdout %s", stdout)
	}
	if !strings.Contains(stderr, blockedOf(pair.plain)) {
		t.Errorf("approve stderr = %q, want it to name the mailbox it searched under %s", stderr, pair.plain)
	}
	for _, dir := range []string{blockedOf(pair.alpha), blockedOf(pair.beta)} {
		if strings.Contains(stderr, dir) {
			t.Errorf("approve stderr = %q, want no %s in it", stderr, dir)
		}
	}

	// Naming the directory underfoot is answered by that directory, project or not. That is
	// the promise that spelling the project you are in means exactly what not spelling it
	// means, kept for the one case where the thing underfoot holds no config.yaml: the bare
	// reference searched this mailbox a few lines above, and so does the same reference with
	// this directory's own name in front of it. Resolving the name by re-opening the listed
	// projects instead would refuse here for want of a project config, and the two halves of
	// the promise would disagree about one directory.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "plain")
	if code != 0 {
		t.Errorf("status plain, naming the directory underfoot, ended %d\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	if !strings.Contains(stdout, pair.plain) || !strings.Contains(stdout, "draft") {
		t.Errorf("status plain, naming the directory underfoot, =\n%s\nwant a report headed with %s and holding its draft count",
			stdout, pair.plain)
	}
	code, stdout, stderr = runCommand(t, "approve", "-config", pair.machineFile, "plain:nothing-here-1a2b3c4d")
	if code == 0 {
		t.Fatalf("approve of a ticket nobody wrote ended 0:\nstdout %s", stdout)
	}
	if !strings.Contains(stderr, blockedOf(pair.plain)) {
		t.Errorf("approve plain:<nobody> stderr = %q, want it to name the mailbox it searched under %s",
			stderr, pair.plain)
	}
	for _, dir := range []string{blockedOf(pair.alpha), blockedOf(pair.beta)} {
		if strings.Contains(stderr, dir) {
			t.Errorf("approve plain:<nobody> stderr = %q, want no %s in it", stderr, dir)
		}
	}

	// `-all` is the machine's list, and standing in a directory puts it on nothing: no block
	// and no line naming the plain directory, in either form of the report.
	for _, args := range [][]string{{"-all"}, {"-all", "draft"}} {
		code, stdout, stderr = runCommand(t, append([]string{"status", "-config", pair.machineFile}, args...)...)
		if code != 0 {
			t.Fatalf("orc.ai status %v ended %d:\nstdout %s\nstderr %s", args, code, stdout, stderr)
		}
		if !strings.Contains(stdout, pair.alpha) {
			t.Fatalf("orc.ai status %v =\n%s\nwant the listed project reported, so that the lines below are about a report that has content",
				args, stdout)
		}
		if strings.Contains(stdout, pair.plain) {
			t.Errorf("status %v =\n%s\nwant no %s in it: a directory with no %s is no project",
				args, stdout, pair.plain, projectConfigName)
		}
		if strings.Contains(stdout, "stray-ticket") {
			t.Errorf("status %v =\n%s\nwant no row for this directory's draft: the tickets under a directory nobody listed are no project's",
				args, stdout)
		}
	}

	// And this is how a directory of one's own comes to be read as a project: not by standing
	// in it, which every line above did and which made nothing of it, but by the machine being
	// told to watch it. Told, the report holds a block for it - one that says the directory
	// cannot be read, since a watched directory with no %s is a broken project and not a
	// working one. `project remove` is what stops it, and the report has no line for the
	// directory afterwards.
	if code, stdout, stderr := runCommand(t, "project", "add", pair.plain); code != 0 {
		t.Fatalf("project add %s ended %d:\nstdout %s\nstderr %s", pair.plain, code, stdout, stderr)
	}
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "-all", "draft")
	if code != 0 {
		t.Fatalf("status -all draft with %s listed ended %d:\nstdout %s\nstderr %s",
			pair.plain, code, stdout, stderr)
	}
	if !strings.Contains(stdout, pair.plain) || !strings.Contains(stdout, "cannot be read") {
		t.Errorf("status -all draft with %s listed =\n%s\nwant a block naming the directory and saying it cannot be read",
			pair.plain, stdout)
	}
	if strings.Contains(stdout, "stray-ticket") {
		t.Errorf("status -all draft =\n%s\nwant no row for a ticket of a project that will not read", stdout)
	}

	if code, stdout, stderr := runCommand(t, "project", "remove", pair.plain); code != 0 {
		t.Fatalf("project remove %s ended %d:\nstdout %s\nstderr %s", pair.plain, code, stdout, stderr)
	}
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "-all", "draft")
	if code != 0 {
		t.Fatalf("status -all draft after the remove ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if strings.Contains(stdout, pair.plain) {
		t.Errorf("status -all draft after removing %s =\n%s\nwant no line naming it",
			pair.plain, stdout)
	}
}

// A bare reference is the local project's and nothing else: a ticket that lives in
// another project is not found by it, and is found by the same reference with the
// project's name in front. Searching every project for a bare reference would make the
// answer depend on what else the machine happens to list, and would let a prefix typed
// for one ticket move another project's.
func TestTaskRefIsLocalUnlessTheProjectIsNamed(t *testing.T) {
	pair := newProjectPair(t)
	const id = "fix-beta-1a2b3c4d"
	draft := pair.draft(t, pair.beta, "fix beta", id)

	// Standing in alpha, which has no tickets at all.
	t.Chdir(pair.alpha)

	code, stdout, stderr := runCommand(t, "approve", "-config", pair.machineFile, id)
	if code == 0 {
		t.Fatalf("approve of beta's ticket by bare reference ended 0:\nstdout %s\nstderr %s", stdout, stderr)
	}
	if !strings.Contains(stderr, blockedOf(pair.alpha)) {
		t.Errorf("stderr = %q, want it to name the directory it searched, %s", stderr, blockedOf(pair.alpha))
	}
	if strings.Contains(stderr, blockedOf(pair.beta)) {
		t.Errorf("stderr = %q, want no word of %s: a bare reference never searched there", stderr, blockedOf(pair.beta))
	}
	if _, err := os.Stat(draft); err != nil {
		t.Errorf("beta's draft was moved by a command that refused: %v", err)
	}

	// Named, it is beta's ticket the command works on: approve undrafts it there, and
	// prints the path it moved to - in beta, while the shell is still in alpha.
	code, stdout, stderr = runCommand(t, "approve", "-config", pair.machineFile, "beta:"+id)
	if code != 0 {
		t.Fatalf("approve beta:%s ended %d: %s", id, code, stderr)
	}
	if !strings.Contains(stdout, filepath.Join(blockedOf(pair.beta), id)) {
		t.Errorf("stdout = %q, want the path of beta's ticket under %s", stdout, blockedOf(pair.beta))
	}
	if _, err := os.Stat(draft); err == nil {
		t.Errorf("beta's draft is still there: %s", draft)
	}
	if names := filesIn(t, blockedOf(pair.alpha)); len(names) != 0 {
		t.Errorf("alpha, the project in hand, holds %v", names)
	}

	// A name that is no project's is refused with the names that are, rather than
	// resolving against the local project as a reference with no prefix would.
	code, _, stderr = runCommand(t, "approve", "-config", pair.machineFile, "gamma:"+id)
	if code == 0 {
		t.Fatalf("approve of a project nobody lists ended 0:\nstderr %s", stderr)
	}
	for _, want := range []string{"gamma", "alpha", "beta"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to name %q and the projects that exist", stderr, want)
		}
	}
}

// `status -all` is the one view that spans projects, so it says which project every line
// belongs to: a heading of name and path per project, the one in hand marked, and the
// project on each row of a per-task view. A project that will not read is reported with
// the reason instead of dropped.
func TestStatusAllReportsEveryProjectWithItsPath(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)

	const alphaID, betaID = "note-alpha-1a2b3c4d", "fix-beta-5e6f7081"
	pair.draft(t, pair.alpha, "note alpha", alphaID)
	writeTask(t, activeOf(pair.beta), task.Header{ID: betaID, Agent: "coder", Priority: 5}, "# "+betaID+"\n")

	t.Chdir(pair.alpha)

	// The summaries of both projects, each under its own heading.
	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "-all")
	if code != 0 {
		t.Fatalf("status -all ended %d: %s", code, stderr)
	}
	for _, want := range []string{"alpha", pair.alpha, "beta", pair.beta, "(in hand)"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status -all output =\n%s\nwant a line naming %q", stdout, want)
		}
	}
	if strings.Contains(stdout, pair.plain) {
		t.Errorf("status -all reported %s, a directory with no %s:\n%s", pair.plain, projectConfigName, stdout)
	}

	// One bucket across the projects: the row says which project the ticket is in, and
	// the project with nothing of that bucket adds nothing.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "-all", "draft")
	if code != 0 {
		t.Fatalf("status -all draft ended %d: %s", code, stderr)
	}
	var alphaRow, betaRow bool
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, alphaID) {
			alphaRow = strings.Contains(line, "alpha")
		}
		if strings.Contains(line, betaID) {
			betaRow = true
		}
	}
	if !alphaRow {
		t.Errorf("status -all draft =\n%s\nwant %s on a row naming its project", stdout, alphaID)
	}
	if betaRow {
		t.Errorf("status -all draft =\n%s\nwant no row for %s, which is queued in beta and not drafted", stdout, betaID)
	}

	// One project by name, from another one's directory: the report is beta's, and it
	// does not pretend to be the project in hand.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "beta")
	if code != 0 {
		t.Fatalf("status beta ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, pair.beta) {
		t.Errorf("status beta =\n%s\nwant it to say which project it is reporting, %s", stdout, pair.beta)
	}
	if strings.Contains(stdout, pair.alpha) {
		t.Errorf("status beta =\n%s\nwant only beta, and a line about %s", stdout, pair.alpha)
	}
}

// `status -all` on a machine whose list holds a directory that will not read says so, in
// that block, and still reports the projects that do. A list that quietly drops an entry
// is a list nobody trusts - and the moved-away directory is the news.
func TestStatusAllReportsAProjectItCannotRead(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)

	// A listed project whose config is broken rather than missing: the directory is
	// there, and what it says cannot be used.
	broken := filepath.Join(pair.root, "broken")
	if err := os.MkdirAll(filepath.Join(broken, "tickets"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(broken, projectConfigName),
		[]byte("mailbox:\n  poll: 2s\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	// The same machine's file, now listing the broken one. Written over the file the
	// commands are given with -config, since that is the file they read: a second
	// machine file at another path would be a different machine.
	if err := os.WriteFile(pair.machineFile,
		[]byte(fmt.Sprintf("server:\n  projects:\n    - %s\n    - %s\n", pair.alpha, broken)), 0o600); err != nil {
		t.Fatalf("write %s: %v", pair.machineFile, err)
	}

	t.Chdir(pair.alpha)
	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "-all")
	if code != 0 {
		t.Fatalf("status -all ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "broken") || !strings.Contains(stdout, broken) {
		t.Errorf("status -all =\n%s\nwant a block for %s", stdout, broken)
	}
	if !strings.Contains(stdout, "cannot be read") || !strings.Contains(stdout, "poll") {
		t.Errorf("status -all =\n%s\nwant the unreadable project's reason, with the setting at fault", stdout)
	}
	if !strings.Contains(stdout, pair.alpha) {
		t.Errorf("status -all =\n%s\nwant the readable project reported alongside", stdout)
	}
	if strings.Contains(stderr, "mailbox.poll") && strings.Contains(stdout, "alpha") && !strings.Contains(stdout, "broken") {
		t.Errorf("the refusal leaked past the report: %s", stderr)
	}
}

// `task new` writes where the project is, not where the person is: the draft lands in
// the blocked directory of the project -C named, and the project underfoot keeps its
// silence.
func TestTaskNewWritesIntoTheProjectItWasPointedAt(t *testing.T) {
	pair := newProjectPair(t)

	// Standing in beta, writing into alpha.
	t.Chdir(pair.beta)
	code, stdout, stderr := runCommand(t, "task", "new", "-config", pair.machineFile, "-C", pair.alpha, "draft-ticket")
	if code != 0 {
		t.Fatalf("task new -C alpha ended %d: %s", code, stderr)
	}

	drafts := filesIn(t, blockedOf(pair.alpha))
	if len(drafts) != 1 {
		t.Fatalf("alpha's blocked holds %v, want the one draft", drafts)
	}
	if !strings.Contains(stdout, filepath.Join(blockedOf(pair.alpha), drafts[0])) {
		t.Errorf("stdout = %q, want the path the draft was written to", stdout)
	}
	if names := filesIn(t, blockedOf(pair.beta)); len(names) != 0 {
		t.Errorf("beta, the project underfoot, holds %v", names)
	}

	// And the same line with no -C, standing in beta, writes into beta: the working
	// directory is the project when nothing points elsewhere.
	code, stdout, stderr = runCommand(t, "task", "new", "-config", pair.machineFile, "local-ticket")
	if code != 0 {
		t.Fatalf("task new from beta ended %d: %s", code, stderr)
	}
	names := filesIn(t, blockedOf(pair.beta))
	if len(names) != 1 {
		t.Fatalf("beta's blocked holds %v, want the one draft", names)
	}
	if !strings.Contains(stdout, filepath.Join(blockedOf(pair.beta), names[0])) {
		t.Errorf("stdout = %q, want the path under %s", stdout, blockedOf(pair.beta))
	}
}

// A server is a machine's process, not a project's: it is started from wherever it is
// started, takes its project list from the machine's config, and does not need a
// config.yaml under its own feet to have anything to serve.
func TestServeNeedsNoProjectUnderIt(t *testing.T) {
	pair := newProjectPair(t)

	t.Chdir(pair.plain)
	plain, err := serveConfig(pair.machineFile)
	if err != nil {
		t.Fatalf("serveConfig from %s, which holds no %s: %v", pair.plain, projectConfigName, err)
	}
	got := strings.Join(plain.Server.Projects, "\n")
	for _, want := range []string{pair.alpha, pair.beta} {
		if !strings.Contains(got, want) {
			t.Errorf("the machine's list = %q, want %s in it", got, want)
		}
	}

	// The same file from inside a project says the same thing about the list, and takes
	// nothing else from the directory either: the project under a server's feet is not
	// one of its inputs, since a server's projects are the list and each of those is read
	// from its own directory. A project's file read here would be one project's settings
	// becoming the machine's defaults for all the others.
	t.Chdir(pair.alpha)
	fromProject, err := serveConfig(pair.machineFile)
	if err != nil {
		t.Fatalf("serveConfig from %s: %v", pair.alpha, err)
	}
	if strings.Join(fromProject.Server.Projects, "\n") != got {
		t.Errorf("the machine's list read from a project is %q, from elsewhere %q",
			strings.Join(fromProject.Server.Projects, "\n"), got)
	}

	// And a project's own settings stay out of it. docker.image is a project's setting in
	// the strict sense now - the machine's file is refused for writing it - so this is the
	// sharper version of the same question: standing in a project that names one must not
	// make that image the server's, because the server starts no container of its own and
	// every project brings its own. The directory a server starts in is where it was
	// started, not a config layer.
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, projectConfigName),
		[]byte("docker:\n  image: one project's own image\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", filepath.Join(project, projectConfigName), err)
	}
	t.Chdir(project)
	over, err := serveConfig(pair.machineFile)
	if err != nil {
		t.Fatalf("serveConfig from a project holding a docker.image: %v", err)
	}
	if over.Docker.Image != plain.Docker.Image {
		t.Errorf("docker.image = %q under a project that sets %q, want the machine's %q",
			over.Docker.Image, "one project's own image", plain.Docker.Image)
	}
}

// A depends-on reference never goes through refProject: the poll reads it out of a
// ticket, and the poll has one project's mailbox to look in and no business reaching
// past it. A task id holds no colon, so a reference written with a project on the front
// contributes nothing - it holds the waiting ticket to no one, rather than to another
// project's work, which is the only answer that does not make one project's queue depend
// on a directory its config never named.
func TestDependsOnReachesNoOtherProject(t *testing.T) {
	pair := newProjectPair(t)
	const id = "fix-beta-1a2b3c4d"
	writeTask(t, blockedOf(pair.beta), task.Header{ID: id, Agent: "coder", Priority: 5}, "# "+id+"\n")

	alpha, err := openProject(pair.machineFile, pair.alpha, projectConfigRequired)
	if err != nil {
		t.Fatalf("openProject alpha: %v", err)
	}
	if got := dependencyMatches(alpha.cfg, []string{"beta:" + id}); len(got) != 0 {
		t.Errorf("alpha's dependency on beta:%s matched %v, want nothing", id, got)
	}

	// The same ticket, resolved where it lives, is the ticket: held, because it is in
	// blocked and not in complete.
	beta, err := openProject(pair.machineFile, pair.beta, projectConfigRequired)
	if err != nil {
		t.Fatalf("openProject beta: %v", err)
	}
	got := dependencyMatches(beta.cfg, []string{id})
	if len(got) != 1 || got[id] {
		t.Errorf("beta's dependency on %s matched %v, want the one unfinished ticket", id, got)
	}
}

// A server's holder reloads what the server started on: the machine's file `-config`
// named, and nothing else. Two things are pinned here. The first is that the holder
// re-reads the file it was given rather than the machine's default path, which a holder
// that stored "" for "the config" could not have done. The second is that a project's
// config.yaml is not part of a server's reload: reading a machine's file as a project's
// is refused outright by the layer rules, and reading whatever project happened to be
// under the process would let one project rewrite the machine.
func TestServerHolderReloadsTheMachineFileItWasGiven(t *testing.T) {
	dir := t.TempDir()
	machine := filepath.Join(dir, "machine.yaml")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(machine, []byte(text), 0o600); err != nil {
			t.Fatalf("write %s: %v", machine, err)
		}
	}

	// Standing where there is no config.yaml: the server started with a machine's file
	// and no project, which is a machine with nothing to serve and still a server.
	t.Chdir(dir)
	write("agent:\n  max: 3\n")
	cfg, err := serveConfig(machine)
	if err != nil {
		t.Fatalf("serveConfig %s: %v", machine, err)
	}
	if cfg.Agent.Max != 3 {
		t.Fatalf("agent.max = %d, read from %s", cfg.Agent.Max, machine)
	}
	holder := newServerConfigHolder(machine, cfg)

	// A reloadable setting changed in the machine's file. agent.max itself is one a
	// running process cannot move, so it stays put and says nothing about this test.
	write("agent:\n  max: 3\n  preamble: the machine's words\n")
	if _, err := holder.reload(); err != nil {
		t.Fatalf("reload of the machine's file: %v", err)
	}
	if got := holder.current().Agent.Preamble; got != "the machine's words" {
		t.Errorf("preamble = %q, want what the machine's file now says", got)
	}
	if got := holder.current().Agent.Max; got != 3 {
		t.Errorf("agent.max = %d, want the machine's 3 to have been read and kept", got)
	}

	// A config.yaml that appeared under the server after startup is not a layer of its
	// reload. It would have been, before -config meant the machine's file: the loader
	// read ./config.yaml whenever nothing said otherwise, so a project written into the
	// server's working directory rewrote the machine from there.
	if err := os.WriteFile(filepath.Join(dir, projectConfigName),
		[]byte("agent:\n  preamble: the project's words\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", projectConfigName, err)
	}
	if _, err := holder.reload(); err != nil {
		t.Fatalf("reload with a config.yaml under the server: %v", err)
	}
	if got := holder.current().Agent.Preamble; got != "the machine's words" {
		t.Errorf("preamble = %q, want the machine's words to stand: a server reloads no project's config", got)
	}

	// The file the holder was given is the file it reads, in preference to the machine's
	// default one at $XDG_CONFIG_HOME, which this test leaves alone.
	write("agent:\n  max: 3\n  preamble: the same file, again\n")
	if _, err := holder.reload(); err != nil {
		t.Fatalf("reload of the machine's file a second time: %v", err)
	}
	if got := holder.current().Agent.Preamble; got != "the same file, again" {
		t.Errorf("preamble = %q, want the second words from %s", got, machine)
	}
}

// The first word after `status` is a bucket or a project, and a bucket wins: the seven
// names are fixed, so `status queued` means what it has always meant on a machine whose
// list happens to hold a project called queued. A word that is neither goes to the report
// as the bucket it is not, which is the refusal that lists the buckets that are - rather
// than a search for a project nobody listed.
func TestStatusCallsABucketBeforeItCallsAProject(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)

	// A project named for a bucket, which is the only way the two readings collide.
	queued := filepath.Join(pair.root, "queued")
	if err := os.MkdirAll(queued, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", queued, err)
	}
	writeProjectFile(t, queued)

	// Something in two of the three mailboxes, so that a refusal about a bucket is the
	// refusal that lists the buckets there are rather than one about an empty mailbox.
	pair.draft(t, pair.alpha, "alpha note", "note-alpha-1a2b3c4d")
	pair.draft(t, pair.beta, "beta note", "note-beta-5e6f7081")

	machine := writeGlobal(t, fmt.Sprintf("server:\n  projects:\n    - %s\n    - %s\n    - %s\n",
		pair.alpha, pair.beta, queued))

	t.Chdir(pair.alpha)

	code, stdout, stderr := runCommand(t, "status", "-config", machine, "queued")
	if code != 1 {
		t.Errorf("status queued ended %d, want 1 for a bucket nothing is in\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if strings.Contains(stdout, queued) {
		t.Errorf("status queued reported the project at %s, want the bucket:\n%s", queued, stdout)
	}

	// Neither a bucket nor a listed project: the report's own refusal, listing the
	// buckets there are, with no project looked for and none invented.
	code, stdout, stderr = runCommand(t, "status", "-config", machine, "bogus")
	if code != 1 {
		t.Errorf("status bogus ended %d, want 1\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	for _, want := range []string{`no bucket "bogus"`, "draft"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status bogus stderr = %q, want it to name %q", stderr, want)
		}
	}

	// A bucket that some project has names the bucket across all three, and never the
	// project called draft: the report is the whole mailbox of every project, one row per
	// ticket, each naming its project.
	code, stdout, stderr = runCommand(t, "status", "-config", machine, "-all", "draft")
	if code != 0 {
		t.Fatalf(`status -all draft ended %d: %s`, code, stderr)
	}
	if strings.Contains(stdout, filepath.Join(pair.root, "queued")) {
		t.Errorf(`status -all draft reported the project at %s as a bucket:\n%s`, pair.root, stdout)
	}

	// And the project by a name that is no bucket's, which is the other reading of the
	// same argument position: its heading says which project it reported.
	code, stdout, stderr = runCommand(t, "status", "-config", machine, "beta", "draft")
	if code != 0 {
		t.Fatalf("status beta draft ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, pair.beta) {
		t.Errorf("status beta draft =\n%s\nwant the heading naming %s", stdout, pair.beta)
	}
}

// `project add`, `remove` and `list` edit the machine's list, so the directory they were
// run in is nothing to them: the same three paths, from a project, from a non-project,
// from anywhere.
func TestProjectListIgnoresTheDirectoryItWasRunFrom(t *testing.T) {
	pair := newProjectPair(t)

	// No -config either: the list is the machine's, and the machine's file is the one at
	// $XDG_CONFIG_HOME, which newProjectPair wrote.
	for _, dir := range []string{pair.plain, pair.alpha, pair.beta, pair.root} {
		t.Chdir(dir)
		code, stdout, stderr := runCommand(t, "project", "list")
		if code != 0 {
			t.Fatalf("project list from %s ended %d: %s", dir, code, stderr)
		}
		for _, want := range []string{pair.alpha, pair.beta} {
			if !strings.Contains(stdout, want) {
				t.Errorf("project list from %s = %q, want %s in it", dir, stdout, want)
			}
		}
	}
}

// `<project>:<ref>` is one project and one task. Two colons is not a nested name to keep
// cutting, and an empty one is not a project either; both are refused rather than read
// as a strange task id, which is what they would otherwise become - a reference that
// matches nothing and says nothing about why.
func TestRefWithMoreThanOneProjectIsRefused(t *testing.T) {
	pair := newProjectPair(t)
	t.Chdir(pair.alpha)

	sel, err := selectProject(pair.machineFile, "")
	if err != nil {
		t.Fatalf("selectProject: %v", err)
	}

	for _, ref := range []string{"beta:gamma:fix-1a2b3c4d", ":fix-1a2b3c4d"} {
		_, _, err := sel.refProject(ref)
		if err == nil {
			t.Errorf("refProject(%q) found a project and a reference; want a refusal", ref)
			continue
		}
		if !strings.Contains(err.Error(), ref) {
			t.Errorf("err = %v, want it to quote %q", err, ref)
		}
	}

	// The same reference with the name of the project the command is already in is
	// allowed, and means the project in hand: spelling it out is a way of being explicit,
	// not a second lookup.
	got, bare, err := sel.refProject("alpha:fix-1a2b3c4d")
	if err != nil {
		t.Fatalf("refProject(alpha:...): %v", err)
	}
	if got != sel {
		t.Errorf("alpha: resolved to %s, want the project in hand %s", got.dir, sel.dir)
	}
	if bare != "fix-1a2b3c4d" {
		t.Errorf("bare reference = %q, want the id with the project off it", bare)
	}
}
