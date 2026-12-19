// The edges of the rule that a command works on one project: where a relative path is
// measured from when the machine's file and a project's file are one merge, what a project
// is called when two of them share a name, what `status` does with a project and a bucket
// in the same line, and which command lines take `-C` at all.
package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
)

// The machine's file and a project's file are one merge with one base, and the base is the
// project's directory: a relative path written in the machine's file lands in the project
// it was read for, which is what makes `-C /srv/other` mean that project whole rather than
// that project's tickets under whoever typed the line. The other half of the rule is what a
// server pays: with no project there is no base of its own, so the same line is measured
// from the working directory - which is why a machine's file should hold absolute paths, or
// nothing at all.
func TestMachineFileRelativePathsAreMeasuredFromTheProject(t *testing.T) {
	root := t.TempDir()
	alpha := filepath.Join(root, "alpha")
	elsewhere := filepath.Join(root, "elsewhere")
	for _, dir := range []string{alpha, elsewhere} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	writeProjectFile(t, alpha)

	machine := filepath.Join(root, "machine.yaml")
	if err := os.WriteFile(machine, []byte(
		"agent:\n  logDir: ./machine-logs\ndocker:\n  workDir: ./machine-repo\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", machine, err)
	}

	// The step every project-scoped command takes, typed in a directory that is nobody's
	// project: both of the machine's relative settings come out under alpha, and so does
	// the project's own ./tickets/blocked. Nothing here is measured from `elsewhere`.
	t.Chdir(elsewhere)
	sel, err := selectProject(machine, alpha)
	if err != nil {
		t.Fatalf("selectProject -C %s: %v", alpha, err)
	}
	for _, got := range []struct{ what, got, want string }{
		{"agent.logDir of the machine's file", sel.cfg.Agent.LogDir, filepath.Join(alpha, "machine-logs")},
		{"docker.workDir of the machine's file", sel.cfg.Docker.WorkDir, filepath.Join(alpha, "machine-repo")},
		{"mailbox.blocked of the project's file", sel.cfg.Mailbox.Blocked, filepath.Join(alpha, "tickets", "blocked")},
	} {
		if got.got != got.want {
			t.Errorf("%s = %q, want %q: one merge, one base, and the base is the project", got.what, got.got, got.want)
		}
	}

	// The same machine's file with no project in hand, which is how a server reads it: no
	// base, so the working directory is the base, and the machine's ./machine-logs lands
	// beside wherever the server was started rather than beside any project.
	served, err := serveConfig(machine)
	if err != nil {
		t.Fatalf("serveConfig %s: %v", machine, err)
	}
	for _, got := range []struct{ what, got string }{
		{"a server's agent.logDir", served.Agent.LogDir},
		{"a server's docker.workDir", served.Docker.WorkDir},
	} {
		want := filepath.Join(elsewhere, filepath.Base(got.got))
		if got.got != want {
			t.Errorf("%s = %q, want %q: a server has no project to measure from, so the working directory is",
				got.what, got.got, want)
		}
	}

	// And the same server's config from a second directory is a second answer, which is the
	// cost of the rule and the reason the machine's file wants absolute paths: a relative
	// path there means wherever the server was started, and two servers started from two
	// places get two of it.
	t.Chdir(root)
	again, err := serveConfig(machine)
	if err != nil {
		t.Fatalf("serveConfig %s from %s: %v", machine, root, err)
	}
	if again.Agent.LogDir == served.Agent.LogDir {
		t.Errorf("a server's agent.logDir is %q from two different directories: with no project it is the working directory's",
			again.Agent.LogDir)
	}
	if want := filepath.Join(root, "machine-logs"); again.Agent.LogDir != want {
		t.Errorf("a server's agent.logDir from %s = %q, want %q", root, again.Agent.LogDir, want)
	}
}

// A project is named by its directory's name, which the machine's list can walk two ways.
// Two entries that are one directory - the same path spelled twice - are one project, and
// reporting it twice, or refusing a name that stands for it, would be a report with a lie
// in it. Two different directories with one name are two projects that cannot be told apart
// from a command line at all, and both the reference prefix and `status <project>` refuse
// rather than take the first hit in list order.
func TestTwoProjectEntriesWithOneName(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)

	// The same project listed twice, the second time through a directory that exists, so
	// the `..` resolves through the filesystem rather than as a string.
	mirror := filepath.Join(pair.root, "mirror")
	if err := os.MkdirAll(mirror, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", mirror, err)
	}
	// Spelled across a directory that exists, and kept that way: filepath.Join would clean
	// the `..` away and hand back the first spelling, which is the less interesting case.
	twice := mirror + "/../alpha"

	machine := writeGlobal(t, fmt.Sprintf("server:\n  projects:\n    - %s\n    - %s\n    - %s\n",
		pair.alpha, twice, pair.beta))
	pair.draft(t, pair.alpha, "alpha note", "note-alpha-1a2b3c4d")

	// Standing in a directory that is nobody's project, so that the report is the list and
	// nothing else.
	t.Chdir(pair.plain)
	sel, err := selectProject(machine, "")
	if err != nil {
		t.Fatalf("selectProject from %s: %v", pair.plain, err)
	}
	dirs := knownProjects(sel)
	if len(dirs) != 2 {
		t.Fatalf("knownProjects = %v, want the two projects and not the same one twice", dirs)
	}
	for _, dir := range dirs {
		if dir == twice {
			t.Errorf("knownProjects kept the second spelling %q of %s: one directory, one entry", twice, pair.alpha)
		}
	}

	code, stdout, stderr := runCommand(t, "status", "-config", machine, "-all")
	if code != 0 {
		t.Fatalf("status -all ended %d: %s", code, stderr)
	}
	if n := strings.Count(stdout, pair.alpha); n != 1 {
		t.Errorf("status -all named %s %d times, want once:\n%s", pair.alpha, n, stdout)
	}
	if !strings.Contains(stdout, pair.beta) {
		t.Errorf("status -all =\n%s\nwant %s reported beside %s", stdout, pair.beta, pair.alpha)
	}

	// The name of a project listed twice is still one project's name, so it is answered
	// rather than refused as a tie.
	code, stdout, stderr = runCommand(t, "status", "-config", machine, "alpha", "draft")
	if code != 0 {
		t.Errorf("status alpha draft ended %d, want the one project at %s\nstdout %s\nstderr %s",
			code, pair.alpha, stdout, stderr)
	}

	// Two directories, one name. Nothing in a command line says which of them `gamma`
	// means, and taking the first in list order would work on a ticket in a project nobody
	// chose.
	one := filepath.Join(pair.root, "one", "gamma")
	other := filepath.Join(pair.root, "two", "gamma")
	for _, dir := range []string{one, other} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
		writeProjectFile(t, dir)
	}
	tied := writeGlobal(t, fmt.Sprintf("server:\n  projects:\n    - %s\n    - %s\n", one, other))

	code, stdout, stderr = runCommand(t, "status", "-config", tied, "gamma")
	if code != 2 {
		t.Errorf("status gamma ended %d, want the refusal of a name two projects answer to\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	// Both directories, so the person typing can see which two, and the way to pick one:
	// a name cannot separate them, so the advice is the flag that does.
	for _, want := range []string{"gamma", one, other, "-C <dir>"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status gamma stderr = %q, want it to name %q", stderr, want)
		}
	}

	// The same tie on a reference prefix, from the resolver every command uses.
	t.Chdir(pair.alpha)
	sel, err = selectProject(tied, "")
	if err != nil {
		t.Fatalf("selectProject: %v", err)
	}
	if _, _, err := sel.refProject("gamma:something-1a2b3c4d"); err == nil {
		t.Errorf("gamma:something-1a2b3c4d resolved; want the refusal naming both %s and %s", one, other)
	} else {
		for _, want := range []string{one, other, "-C <dir>"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("err = %v, want it to name %q", err, want)
			}
		}
	}

	// And `-all` reports both of a tied pair, each under its own path: the report is the
	// place the two can be told apart, since the command line cannot.
	code, stdout, stderr = runCommand(t, "status", "-config", tied, "-all")
	if code != 0 {
		t.Fatalf("status -all over a tied pair ended %d: %s", code, stderr)
	}
	for _, want := range []string{one, other} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status -all =\n%s\nwant the report to name %s", stdout, want)
		}
	}

	// The directory underfoot is a third way for one name to be two: a project nobody
	// listed, called the same thing as a project the machine does list. The in-hand project
	// is one of the things a name can stand for, which is what makes `gamma` two directories
	// here rather than none - and the tie is refused rather than settled for whoever typed
	// the line. Preferring the directory underfoot would work on a ticket in one of two
	// projects while the report prints both under the same word.
	unlisted := filepath.Join(pair.root, "elsewhere", "gamma")
	if err := os.MkdirAll(unlisted, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", unlisted, err)
	}
	writeProjectFile(t, unlisted)
	const localID = "note-unlisted-9f8e7d6c"
	pair.draft(t, unlisted, "note unlisted", localID)
	listedOne := writeGlobal(t, fmt.Sprintf("server:\n  projects:\n    - %s\n", one))

	t.Chdir(unlisted)
	code, stdout, stderr = runCommand(t, "status", "-config", listedOne, "gamma")
	if code != 2 {
		t.Errorf("status gamma, where the directory underfoot and a listed project share the name, ended %d\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	for _, want := range []string{"gamma", unlisted, one, "-C <dir>"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status gamma stderr = %q, want it to name %q: the tie is between these two",
				stderr, want)
		}
	}

	// The reference prefix, over the same tie: refused, and nothing in either mailbox moves.
	code, stdout, stderr = runCommand(t, "approve", "-config", listedOne, "gamma:"+localID)
	if code != 2 {
		t.Errorf("approve gamma:%s ended %d, want the tie refused\nstdout %s\nstderr %s",
			localID, code, stdout, stderr)
	}
	for _, want := range []string{unlisted, one} {
		if !strings.Contains(stderr, want) {
			t.Errorf("approve gamma:%s stderr = %q, want it to name %q", localID, stderr, want)
		}
	}

	// What the refusal does not touch is the bare reference: the ticket in this project is
	// still reachable from it, name-tied or not, because a bare reference never consults the
	// list at all.
	code, stdout, stderr = runCommand(t, "approve", "-config", listedOne, localID)
	if code != 0 {
		t.Fatalf("approve of %s bare, from its own project, ended %d\nstdout %s\nstderr %s",
			localID, code, stdout, stderr)
	}
	if !strings.Contains(stdout, filepath.Join(blockedOf(unlisted), localID)) {
		t.Errorf("approve %s printed %q, want the ticket under %s", localID, stdout, unlisted)
	}

	// And a name the list holds nothing else for is still the project in hand's to use: a
	// project that is not listed can name itself, or the only way out of `status <this>`
	// from inside it would be a cd.
	betaOnly := writeGlobal(t, fmt.Sprintf("server:\n  projects:\n    - %s\n", pair.beta))
	code, stdout, stderr = runCommand(t, "status", "-config", betaOnly, "gamma")
	if code != 0 {
		t.Fatalf("status gamma, an unlisted project with no rival for the name, ended %d\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	if !strings.Contains(stdout, unlisted) {
		t.Errorf("status gamma =\n%s\nwant the unlisted project in hand reported under %s", stdout, unlisted)
	}
}

// The project `status` reports and the bucket within it are two arguments, and the second
// of them is the two-word `executing <agent>`. Naming one project and then refusing the
// narrowed bucket because it takes two words would leave `status beta executing coder`
// unaskable - the one question about a named project that no cd answers.
func TestStatusReportsOneProjectAndOneAgent(t *testing.T) {
	pair := newProjectPair(t)

	// One run in flight in each project, both of them coder's: the only proof that a report
	// of one project left the other's runs out is a row to leave out.
	const (
		betaRun, betaCont   = "beta-in-flight-1a2b3c4d", "a1b2c3d4e5f6"
		alphaRun, alphaCont = "alpha-in-flight-5e6f7081", "0f1e2d3c4b5a"
	)
	now := time.Now()
	writeStatusTask(t, activeOf(pair.beta), betaRun+"."+betaCont+".md.wip",
		task.Header{ID: betaRun, Agent: "coder", Priority: 5}, now.Add(-time.Minute))
	writeStatusTask(t, activeOf(pair.alpha), alphaRun+"."+alphaCont+".md.wip",
		task.Header{ID: alphaRun, Agent: "coder", Priority: 5}, now.Add(-time.Minute))

	live := map[string]string{betaCont: "coder", alphaCont: "coder"}
	realState := statusRunState
	statusRunState = func(ctx context.Context, run string) (*docker.RunInfo, error) {
		if agent, ok := live[run]; ok {
			return &docker.RunInfo{
				ID:     run + "0000000000",
				State:  "running",
				Labels: map[string]string{docker.LabelRun: run, docker.LabelAgent: agent},
			}, nil
		}
		return nil, nil
	}
	t.Cleanup(func() { statusRunState = realState })

	t.Chdir(pair.root)

	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "beta", "executing", "coder")
	if code != 0 {
		t.Fatalf("status beta executing coder ended %d, want the narrowed bucket of one project\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	if !strings.Contains(stdout, betaRun) {
		t.Errorf("status beta executing coder =\n%s\nwant beta's run %s", stdout, betaRun)
	}
	if strings.Contains(stdout, alphaRun) {
		t.Errorf("status beta executing coder =\n%s\nwant no row for %s, which is alpha's", stdout, alphaRun)
	}
	if !strings.Contains(stdout, pair.beta) {
		t.Errorf("status beta executing coder =\n%s\nwant the heading naming beta's directory %s", stdout, pair.beta)
	}

	// The other project, the same question.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "alpha", "executing", "coder")
	if code != 0 {
		t.Fatalf("status alpha executing coder ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, alphaRun) || strings.Contains(stdout, betaRun) {
		t.Errorf("status alpha executing coder =\n%s\nwant %s and not %s", stdout, alphaRun, betaRun)
	}

	// All the machine's runs of one agent, which is the `-all` of the same two arguments:
	// both projects answer, each under its own heading, and the agent narrows the rows.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "-all", "executing", "coder")
	if code != 0 {
		t.Fatalf("status -all executing coder ended %d: %s", code, stderr)
	}
	for _, want := range []string{betaRun, alphaRun, pair.alpha, pair.beta} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status -all executing coder =\n%s\nwant it to name %s", stdout, want)
		}
	}

	// An agent nobody is running is the bucket that is not there, and one project's empty
	// bucket is refused the way the whole mailbox's is: the rows it would print belong to
	// another agent, and printing them under a review heading would be a lie.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "beta", "executing", "review")
	if code != 1 {
		t.Errorf("status beta executing review ended %d, want 1 for the bucket this project has no runs in\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	// Nothing at all on stdout, not merely no rows: the line naming the project the argument
	// pointed at is part of the report rather than a banner printed ahead of it, so a refusal
	// leaves no `beta  /path` standing over the error looking like a report that lost a row.
	if stdout != "" {
		t.Errorf("status beta executing review printed:\n%s\nwant the refusal to be the whole answer, heading included", stdout)
	}

	// Past one project and one bucket there is nothing left to say, and a line over the
	// limit is refused before any project is read.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "beta", "executing", "coder", "extra")
	if code != 2 {
		t.Errorf("status with four words after it ended %d, want the usage\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if stdout != "" {
		t.Errorf("status with four words after it printed:\n%s\nwant nothing before the usage", stdout)
	}
}

// A word after `status` that holds a path separator is a directory, and a directory with no
// config.yaml in it is refused as the path it is. Reading it as a bucket would answer "no
// bucket named ./not-a-project" - a message about the seven bucket names, sent to someone
// who typed a path.
func TestStatusRefusesAPathThatIsNotAProject(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)
	pair.draft(t, pair.alpha, "alpha note", "note-alpha-1a2b3c4d")

	t.Chdir(pair.root)

	for _, path := range []string{
		"./plain",
		pair.plain,
		"./nowhere",
		filepath.Join(pair.alpha, "tickets"),
	} {
		code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, path)
		if code != 2 {
			t.Errorf("status %s ended %d, want the refusal of a path holding no %s\nstdout %s\nstderr %s",
				path, code, projectConfigName, stdout, stderr)
			continue
		}
		if !strings.Contains(stderr, path) {
			t.Errorf("status %s stderr = %q, want the argument quoted back", path, stderr)
		}
		if strings.Contains(stderr, "no bucket") {
			t.Errorf("status %s stderr = %q, want a word about the path and not about the buckets", path, stderr)
		}
	}

	// A path with a config.yaml in it is the project it points at, which is what makes the
	// refusals above about the file rather than about the reading.
	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "./alpha", "draft")
	if code != 0 {
		t.Fatalf("status ./alpha draft ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, pair.alpha) {
		t.Errorf("status ./alpha draft =\n%s\nwant the heading naming %s", stdout, pair.alpha)
	}
	if !strings.Contains(stdout, "note-alpha-1a2b3c4d") {
		t.Errorf("status ./alpha draft =\n%s\nwant alpha's draft in the report", stdout)
	}

	// A bare word that is neither a bucket nor a named project keeps the report's own
	// refusal: nothing about a path belongs in a word that could not be one.
	code, _, stderr = runCommand(t, "status", "-config", pair.machineFile, "bogus")
	if code != 1 {
		t.Errorf("status bogus ended %d, want 1 for a bucket nothing is in", code)
	}
	if !strings.Contains(stderr, `no bucket "bogus"`) {
		t.Errorf("status bogus stderr = %q, want the buckets that are", stderr)
	}
}

// A named project whose own config will not read is refused with that reason, and it is not
// met with "no such bucket" nor with an empty report. `-all` has a block to put the reason
// in (TestStatusAllReportsAProjectItCannotRead); a line naming one project has nothing but
// the refusal, so the refusal has to carry it - and the exit code says the command did not
// answer the question rather than that there was nothing to answer.
func TestStatusRefusesANamedProjectItCannotRead(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)

	// beta's project file sets a setting only the machine's file may set: the directory is
	// a project, and what it says cannot be used.
	broken := filepath.Join(pair.beta, projectConfigName)
	if err := os.WriteFile(broken, []byte("mailbox:\n  poll: 2s\n"), 0o644); err != nil {
		t.Fatalf("write %s: %v", broken, err)
	}

	t.Chdir(pair.alpha)
	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "beta")
	if code != 2 {
		t.Errorf("status beta, whose config will not read, ended %d, want the refusal of the project\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	if stdout != "" {
		t.Errorf("status beta printed:\n%s\nwant the refusal to be the whole answer", stdout)
	}
	// `beta:` on the front of it, not the name anywhere in a path: this argument position is
	// the one that can also be a bucket name, so the refusal has to say which word it
	// refused rather than only which file it choked on.
	for _, want := range []string{"beta:", "poll"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status beta stderr = %q, want it to name %q", stderr, want)
		}
	}
	if strings.Contains(stderr, "no bucket") {
		t.Errorf("status beta stderr = %q, want a word about the project's config and not about the buckets", stderr)
	}

	// The project that reads is untouched by its neighbour's broken file: the same command
	// naming alpha is answered, because a named project is read one at a time.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "alpha")
	if code != 0 {
		t.Errorf("status alpha ended %d with beta's config broken: %s", code, stderr)
	}
	if !strings.Contains(stdout, pair.alpha) {
		t.Errorf("status alpha =\n%s\nwant the heading naming %s", stdout, pair.alpha)
	}
}

// -all says which projects to report - the machine's list, and this directory when it is a
// project - and a name says one of them. Both at once has no answer that is not a guess, so
// it is refused; and a word that turns out to be a bucket rather than a project is not the
// second half of that pair, which is why `-all draft` stands.
func TestStatusRefusesAllAndAProjectTogether(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)
	pair.draft(t, pair.beta, "beta note", "note-beta-5e6f7081")

	t.Chdir(pair.alpha)

	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "-all", "beta")
	if code != 2 {
		t.Errorf("status -all beta ended %d, want the refusal of two answers about which projects\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	for _, want := range []string{"-all", "beta"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status -all beta stderr = %q, want it to name %q", stderr, want)
		}
	}
	if strings.Contains(stdout, pair.beta) {
		t.Errorf("status -all beta printed a report:\n%s\nwant the refusal to be the whole answer", stdout)
	}

	// The bucket reading of the same argument position is not a second project, so -all
	// keeps it: `status -all draft` is one bucket across the machine's projects.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "-all", "draft")
	if code != 0 {
		t.Fatalf("status -all draft ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "note-beta-5e6f7081") {
		t.Errorf("status -all draft =\n%s\nwant beta's draft", stdout)
	}
}

// A machine with nothing to report is the one case `-all` used to answer with silence: a
// directory holding no config.yaml, and a machine's list with nothing in it. Plain `status`
// in the same spot prints a line saying the mailbox is empty, and a report that prints no
// line at all cannot be told from a command that never ran - which is worse here, since
// -all is the command you reach for when you are not sure what this machine holds.
func TestStatusAllSaysSoWhenThereIsNothingToReport(t *testing.T) {
	root := t.TempDir()
	plain := filepath.Join(root, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", plain, err)
	}
	machine := filepath.Join(root, "machine.yaml")
	if err := os.WriteFile(machine, []byte("server:\n  port: 9911\n"), 0o600); err != nil {
		t.Fatalf("write %s: %v", machine, err)
	}

	t.Chdir(plain)
	code, stdout, stderr := runCommand(t, "status", "-config", machine, "-all")
	if code != 0 {
		t.Errorf("status -all on a machine with no projects ended %d, want 0 with a line saying so\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	if strings.TrimSpace(stdout) == "" {
		t.Fatalf("status -all printed nothing, want one line naming the reason there is nothing to report")
	}
	for _, want := range []string{"no projects", projectConfigName, "project add"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status -all = %q, want it to say %q", stdout, want)
		}
	}

	// A bucket named at the same time gets the same line: the reason there is no `draft`
	// row is that there is no project to look in, and that is the news either way.
	code, stdout, _ = runCommand(t, "status", "-config", machine, "-all", "draft")
	if code != 0 {
		t.Errorf("status -all draft ended %d, want 0", code)
	}
	if !strings.Contains(stdout, "no projects") {
		t.Errorf("status -all draft = %q, want the reason there is nothing to report", stdout)
	}

	// The project underfoot, by contrast, has an empty mailbox and says so: that is the line
	// this behaviour was modelled on, and one project with nothing in it is different news
	// from no projects at all.
	writeProjectFile(t, plain)
	code, stdout, stderr = runCommand(t, "status", "-config", machine)
	if code != 0 {
		t.Fatalf("status in an empty project ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "empty") {
		t.Errorf("status in an empty project = %q, want the line saying the mailbox is empty", stdout)
	}
}

// A bucket that no project on the machine has is refused, and the refusal is one line and no
// report: `status -all executing coder` is what `orc.ai watch` points somebody at when a run
// has gone missing, and a heading per project with nothing under it would read as a report
// that lost rows. The wording says it was the bucket that found nothing, so it is not
// confused with the projects being missing, which is the other empty answer.
func TestStatusAllWithABucketNobodyHas(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)
	pair.draft(t, pair.alpha, "alpha note", "note-alpha-1a2b3c4d")

	t.Chdir(pair.root)
	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "-all", "executing", "coder")
	if code != 1 {
		t.Errorf("status -all executing coder ended %d, want the refusal of a bucket no project has\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	// The point of the refusal is what it does not print: a heading per project with nothing
	// under it, which reads as a report that lost rows rather than as a machine with none.
	if stdout != "" {
		t.Errorf("status -all executing coder printed:\n%s\nwant no project headings over empty bodies", stdout)
	}
	for _, want := range []string{"executing coder", "none of the 2 projects"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status -all executing coder stderr = %q, want it to say %q", stderr, want)
		}
	}

	// A bucket at least one project has is reported, by that project and with its project
	// named - so the refusal above is not a report that dropped a row.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "-all", "draft")
	if code != 0 {
		t.Fatalf("status -all draft ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "note-alpha-1a2b3c4d") {
		t.Errorf("status -all draft =\n%s\nwant alpha's draft, with its project named", stdout)
	}
	if !strings.Contains(stdout, pair.alpha) {
		t.Errorf("status -all draft =\n%s\nwant the heading naming %s", stdout, pair.alpha)
	}
}

// A depends-on reference with a `<project>:` on the front of it can never be answered: a
// task id holds no colon, and a dependency reaches only its own project's mailbox. To the
// resolver it is a reference that matches nothing, and "matches nothing" is this gate's
// answer for "waits on nobody" - the ticket would run early, with no word said about the
// wait it was written to have. So it is refused where the reason can be given, the way a
// self-dependency is.
func TestDependsOnNamingAnotherProjectIsRefused(t *testing.T) {
	pair := newProjectPair(t)

	const (
		id   = "waits-on-beta-1a2b3c4d"
		dep  = "some-beta-ticket-0000abcd"
		hold = "held-by-a-local-ticket-5e6f7081"
	)
	writeTask(t, blockedOf(pair.alpha), task.Header{ID: hold, Agent: "coder", Priority: 5}, "# "+hold+"\n")
	unanswerable := writeTask(t, blockedOf(pair.alpha), task.Header{
		ID: id, Agent: "coder", Priority: 5, DependsOn: []string{"beta:" + dep},
	}, "# "+id+"\n")

	alpha, err := openProject(pair.machineFile, pair.alpha, projectConfigRequired)
	if err != nil {
		t.Fatalf("openProject alpha: %v", err)
	}

	// The resolver, asked directly, is the reason the gate cannot let this through: the
	// reference matches nothing, and a ticket held by nothing is a ticket that runs.
	if got := dependencyMatches(alpha.cfg, []string{"beta:" + dep}); len(got) != 0 {
		t.Errorf("beta:%s matched %v, want nothing", dep, got)
	}

	unmet, err := dependencyGate(alpha.cfg, unanswerable)
	if err == nil {
		t.Fatalf("the gate let %s through with depends-on: beta:%s (unmet %v): it would have run holding a wait that holds nothing",
			id, dep, unmet)
	}
	for _, want := range []string{id, "beta:" + dep, "depends-on", "no other project"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to name %q", err, want)
		}
	}

	// The same ticket holding a reference this mailbox can answer is held by it and refused
	// nothing: the new refusal is about the prefix, not about waiting - and a reference to
	// work nobody has written yet stays legal, which is what lets a ticket name tomorrow's
	// task today.
	held := writeTask(t, blockedOf(pair.alpha), task.Header{
		ID: "held-locally-9ab8c7d6", Agent: "coder", Priority: 5, DependsOn: []string{hold},
	}, "# held\n")
	unmet, err = dependencyGate(alpha.cfg, held)
	if err != nil {
		t.Fatalf("dependencyGate on a local reference: %v", err)
	}
	if len(unmet) != 1 || unmet[0] != hold {
		t.Errorf("unmet = %v, want the one local ticket %s", unmet, hold)
	}
	if got := dependencyMatches(alpha.cfg, []string{dep}); len(got) != 0 {
		t.Errorf("%s matched %v, want nothing yet", dep, got)
	}
	notYet := writeTask(t, blockedOf(pair.alpha), task.Header{
		ID: "waits-on-nothing-yet-0badc0de", Agent: "coder", DependsOn: []string{dep},
	}, "# waits\n")
	if _, err := dependencyGate(alpha.cfg, notYet); err != nil {
		t.Errorf("the gate refused a ticket waiting on a task nobody has written: %v", err)
	}
}

// The project a command works on is picked by one function, and every command that works on
// one project takes the two flags it needs. That is nine command lines, and the proof they
// all take `-C` is run over all nine rather than inferred from two: a command that grew a
// flag set without `projectFlags` reads the machine's config and the directory underfoot and
// says nothing about either.
//
// Every line here runs in a child copy of this binary, because most of these commands end
// the process themselves - `task send`, `cancel`, `remove` and `rename` take their exit code
// out with os.Exit, and so do complete and watch - and a child is the only place a refusal
// that ends a process can be read from.
func TestEveryProjectScopedCommandTakesTheProjectFlags(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	pair := newProjectPair(t)

	// Two of these commands reach the repository, and which one they reach comes from the
	// project their ticket is in: complete reads the ticket and then its repository, and
	// task remove takes the branch and the worktree named after the ticket.
	gitRepo(t, pair.alpha)
	gitRepo(t, pair.beta)

	// One line per command, each with the arguments it needs to get as far as the project.
	// The flags go before the positional arguments, as the flag package reads them and as
	// every usage line prints them: a flag after a reference is not a flag at all.
	type line struct {
		name string
		head []string
		tail []string
	}
	lines := []line{
		{"task new", []string{"task", "new"}, []string{"note-one"}},
		{"task send", []string{"task", "send"}, []string{"anything-1a2b3c4d", "coder"}},
		{"task cancel", []string{"task", "cancel"}, []string{"anything-1a2b3c4d"}},
		{"task remove", []string{"task", "remove"}, []string{"anything-1a2b3c4d"}},
		{"task rename", []string{"task", "rename"}, []string{"anything-1a2b3c4d", "note-two"}},
		{"approve", []string{"approve"}, []string{"anything-1a2b3c4d"}},
		{"complete", []string{"complete"}, []string{"anything-1a2b3c4d"}},
		{"watch", []string{"watch"}, []string{"anything-1a2b3c4d"}},
		{"status", []string{"status"}, nil},
	}
	// withProject is one line's arguments with the two project flags in the place they are
	// typed, which is the only difference between the nine.
	withProject := func(l line, dir string) []string {
		args := append([]string{}, l.head...)
		args = append(args, "-config", pair.machineFile, "-C", dir)
		return append(args, l.tail...)
	}

	for _, cmd := range lines {
		// `-C` a directory with no config.yaml: the refusal names -C, which is the part of
		// the line that promised a project, and it comes before anything is read.
		got := runLineInChild(t, pair.root, nil, withProject(cmd, pair.plain)...)
		if !got.returned {
			t.Errorf("orc.ai %s -C %s did not come back", cmd.name, pair.plain)
			continue
		}
		if got.code == 0 {
			t.Errorf("orc.ai %s -C %s ended 0, which is a directory with no %s:\nstdout %s\nstderr %s",
				cmd.name, pair.plain, projectConfigName, got.stdout, got.stderr)
		}
		for _, want := range []string{"-C", pair.plain, projectConfigName} {
			if !strings.Contains(got.stderr, want) {
				t.Errorf("orc.ai %s -C %s stderr = %q, want it to name %q", cmd.name, pair.plain, got.stderr, want)
			}
		}
		// The refusal is the whole of the line: the plain directory holds nothing it gained.
		if names := filesInIfAny(t, blockedOf(pair.plain)); len(names) != 0 {
			t.Errorf("%s holds %v after orc.ai %s refused", blockedOf(pair.plain), names, cmd.name)
		}
	}

	for _, cmd := range lines {
		// `-C` a real project: the flag is defined and taken, so whatever the command
		// answers - work done, or a refusal about the ticket - it is not "no such flag".
		got := runLineInChild(t, pair.root, nil, withProject(cmd, pair.alpha)...)
		if !got.returned {
			t.Errorf("orc.ai %s -C %s did not come back", cmd.name, pair.alpha)
			continue
		}
		if strings.Contains(got.stderr, "not defined: -C") {
			t.Errorf("orc.ai %s does not take -C: %s", cmd.name, got.stderr)
		}
	}

	// `<project>:<ref>` is the other half of the same rule, and it is the half that changes
	// which project a command works on rather than where it was typed from: every line below
	// is aimed at alpha and works on beta. `approve` is covered the same way in
	// TestTaskRefIsLocalUnlessTheProjectIsNamed; these are the commands whose answer is a
	// path, a mailbox change, or a run.
	const (
		draftID  = "elsewhere-draft-1a2b3c4d"
		liveID   = "elsewhere-queued-5e6f7081"
		sendID   = "elsewhere-send-2b3c4d5e"
		renameID = "elsewhere-rename-3c4d5e6f"
		removeID = "elsewhere-remove-4d5e6f70"
		cancelID = "elsewhere-cancel-6a7b8c9d"
	)
	pair.draft(t, pair.beta, "beta draft", draftID)
	for _, id := range []string{liveID, sendID, renameID, removeID, cancelID} {
		writeTask(t, blockedOf(pair.beta), task.Header{ID: id, Agent: "coder", Priority: 5}, "# "+id+"\n")
	}

	// Every line is typed in alpha, whether by standing there or by -C, and each either
	// works on beta's ticket or says it found nothing in alpha. The exit code a command
	// gives after the reference has resolved is that command's own business - a cancel with
	// no daemon to stop a container in is not this test's failure - so `anyCode` rows check
	// only that the reference resolved, and where.
	for _, row := range []struct {
		args     []string
		wantCode int
		anyCode  bool
		wantIn   []string
		notIn    []string
	}{
		{
			args: []string{"complete", "-config", pair.machineFile, "-C", pair.alpha, "beta:" + draftID},
			// Past resolution and into beta: the refusal is about the ticket being a
			// draft, which is beta's ticket - not a reference that matched nothing.
			wantCode: 1,
			wantIn:   []string{draftID, "still a draft"},
			notIn:    []string{"no task matches"},
		},
		{
			args:     []string{"complete", "-config", pair.machineFile, "-C", pair.alpha, draftID},
			wantCode: 1,
			wantIn:   []string{"no task matches", blockedOf(pair.alpha)},
			notIn:    []string{"still a draft", blockedOf(pair.beta)},
		},
		{
			args:     []string{"watch", "-config", pair.machineFile, "-C", pair.alpha, "beta:" + liveID},
			wantCode: 3,
			// The path a watch prints is the repository of the project the ticket is in.
			wantIn: []string{"watching " + liveID + " at " + pair.beta},
			notIn:  []string{pair.alpha},
		},
		{
			// The four mailbox edits, done to the other project's ticket: each prints the
			// path it worked on, and the path is beta's.
			args:     []string{"task", "send", "-config", pair.machineFile, "-C", pair.alpha, "beta:" + sendID, "coder"},
			wantCode: 0,
			wantIn:   []string{filepath.Join(activeOf(pair.beta), sendID)},
			notIn:    []string{activeOf(pair.alpha)},
		},
		{
			args:     []string{"task", "send", "-config", pair.machineFile, "-C", pair.alpha, sendID, "coder"},
			wantCode: 2,
			wantIn:   []string{"no task matches", blockedOf(pair.alpha)},
			notIn:    []string{blockedOf(pair.beta)},
		},
		{
			args:     []string{"task", "rename", "-config", pair.machineFile, "-C", pair.alpha, "beta:" + renameID, "renamed-there"},
			wantCode: 0,
			// The -<8 hex> tail is kept, so the new name is beta's and the tail is the one
			// this ticket was minted with - and the directory is beta's.
			wantIn: []string{filepath.Join(blockedOf(pair.beta), "renamed-there-3c4d5e6f")},
			notIn:  []string{blockedOf(pair.alpha)},
		},
		{
			args:     []string{"task", "remove", "-f", "-config", pair.machineFile, "-C", pair.alpha, "beta:" + removeID},
			wantCode: 0,
			wantIn:   []string{removeID},
			notIn:    []string{blockedOf(pair.alpha)},
		},
		{
			// A cancel reaches the run, and a run belongs to the project its ticket is in.
			// Nothing is running here and there may be no daemon at all, so what is checked
			// is that the prefixed form got past the mailbox - the bare one says which
			// directories it searched, and the prefixed one must not say alpha's.
			args:    []string{"task", "cancel", "-config", pair.machineFile, "-C", pair.alpha, "beta:" + cancelID},
			anyCode: true,
			wantIn:  []string{cancelID},
			notIn:   []string{"no task matches", blockedOf(pair.alpha)},
		},
		{
			// The same reference bare is alpha's, and alpha has no such ticket: 1, the code a
			// cancel gives when it found nothing to stop, with the directories it searched.
			args:     []string{"task", "cancel", "-config", pair.machineFile, "-C", pair.alpha, cancelID},
			wantCode: 1,
			wantIn:   []string{"no task matches", blockedOf(pair.alpha)},
			notIn:    []string{blockedOf(pair.beta)},
		},
	} {
		got := runLineInChild(t, pair.root, nil, row.args...)
		if !got.returned {
			t.Errorf("orc.ai %v did not come back", row.args)
			continue
		}
		if !row.anyCode && got.code != row.wantCode {
			t.Errorf("orc.ai %v ended %d, want %d\nstdout %s\nstderr %s",
				row.args, got.code, row.wantCode, got.stdout, got.stderr)
		}
		both := got.stdout + got.stderr
		for _, want := range row.wantIn {
			if !strings.Contains(both, want) {
				t.Errorf("orc.ai %v said %q, want it to name %q", row.args, both, want)
			}
		}
		for _, not := range row.notIn {
			if strings.Contains(both, not) {
				t.Errorf("orc.ai %v said %q, want no %q in it", row.args, both, not)
			}
		}
	}

	// What those lines left behind, on the filesystem rather than in their own account of
	// themselves: each change landed in beta, and alpha - which is where every one of them
	// was pointed away from - holds none of these ids.
	if _, err := os.Stat(filepath.Join(blockedOf(pair.beta), "renamed-there-3c4d5e6f.md")); err != nil {
		t.Errorf("the prefixed rename did not leave beta's ticket renamed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(blockedOf(pair.beta), removeID+".md")); !os.IsNotExist(err) {
		t.Errorf("the prefixed remove left %s in beta's blocked directory (err %v)", removeID, err)
	}
	for _, id := range []string{draftID, liveID, sendID, renameID, removeID, cancelID} {
		for _, dir := range []string{blockedOf(pair.alpha), activeOf(pair.alpha)} {
			matches, err := filepath.Glob(filepath.Join(dir, id+"*"))
			if err != nil {
				t.Fatalf("glob %s: %v", dir, err)
			}
			if len(matches) != 0 {
				t.Errorf("alpha holds %v after commands aimed at beta", matches)
			}
		}
	}

	// The machine's commands take none of it. `serve` has a flag set of its own and
	// `project` has no flags at all: neither offers a project to point at, because a
	// server's projects are the machine's list and the list is the machine's file's.
	got := runLineInChild(t, pair.root, nil, "serve", "-config", pair.machineFile, "-C", pair.alpha)
	if !strings.Contains(got.stderr, "flag provided but not defined: -C") {
		t.Errorf("orc.ai serve -C %s stderr = %q, want the refusal of -C", pair.alpha, got.stderr)
	}
	if got.code != 2 {
		t.Errorf("orc.ai serve -C %s ended %d, want the usage code 2\nstderr %s", pair.alpha, got.code, got.stderr)
	}
	for _, args := range [][]string{
		{"project", "list", "-C", pair.alpha},
		{"project", "list", "-config", pair.machineFile},
	} {
		code, stdout, stderr := runCommand(t, args...)
		if code != 2 || !strings.Contains(stderr, "not defined") {
			t.Errorf("orc.ai %v ended %d with stderr %q, want the refusal of a flag `project` does not take",
				args, code, stderr)
		}
		if stdout != "" {
			t.Errorf("orc.ai %v printed:\n%s\nwant the refusal to be the whole answer", args, stdout)
		}
	}

	// What the two machine flag sets hold, since a runtime refusal and the usage text are
	// two ends of one list: `-config` for the server, and nothing at all for `project`.
	var printed bytes.Buffer
	fs, _ := serveFlagSet(&printed, flag.ContinueOnError)
	if names := flagNames(fs); len(names) != 1 || names[0] != "config" {
		t.Errorf("serve's flag set holds %v, want -config and nothing else", names)
	}
	if names := flagNames(projectFlagSet("list")); len(names) != 0 {
		t.Errorf("project's flag set holds %v, want no flags at all", names)
	}

	// -C is a flag of this program, so a line that puts the command behind it is a command
	// in the wrong place - the answer `-config` there gets - and not a flag that does not
	// exist.
	code, stdout, stderr := runCommand(t, "-C", pair.alpha, "status")
	if code != 2 {
		t.Errorf("orc.ai -C %s status ended %d, want the usage code\nstdout %s\nstderr %s",
			pair.alpha, code, stdout, stderr)
	}
	if !strings.Contains(stderr, "the command comes before its flags") {
		t.Errorf("orc.ai -C %s status stderr = %q, want the command-in-the-wrong-place answer", pair.alpha, stderr)
	}
	if strings.Contains(stderr, "not defined: -C") {
		t.Errorf("orc.ai -C %s status stderr = %q: -C is a flag of this program", pair.alpha, stderr)
	}
}

// A path in the machine's list of projects names a directory on the machine, and a
// relative one says which directory only if you know where the reader is standing: read
// in alpha, `./alpha` is alpha; read anywhere else, it is a directory that is not there.
// Honoured, that is a report that answers from one directory and lies from every other -
// `status -all` printing the same project twice, once under a path that is not a place -
// and the machine's file has no directory to measure from, which is what loadLayers
// already says about every other path in it. So the entry is refused at the load rather
// than understood per directory - and the refusal names the file to open, the entry as
// that file spells it, and the command that can drop it.
//
// What the advice points at matters as much as the refusal, because a refusal that sends a
// person to `orc.ai project add` sends them to a command that cannot do the job: add
// appends, and leaves the bad entry standing. The file is the one to edit, and remove is
// the one command that reads a list the loader will not accept.
//
// The file is also where the entry comes from. `project add` writes the absolute path however
// the path was typed, which is what TestProjectAddListsAnAbsolutePathHoweverThePathWasTyped
// holds, so a relative entry is one a person wrote into the machine's file themselves - and
// the refusal has to work for a list no command of this program would have written.
func TestMachineFileRefusesARelativeProjectPath(t *testing.T) {
	root := t.TempDir()
	alpha := filepath.Join(root, "alpha")
	if err := os.MkdirAll(alpha, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", alpha, err)
	}
	writeProjectFile(t, alpha)

	// The machine's own file, at $XDG_CONFIG_HOME, so that the lines below need no -config
	// to read it and the refusal is about the entry rather than about which file was named.
	machine := writeGlobal(t, "server:\n  projects:\n    - ./alpha\n")
	rewrite := func(text string) {
		t.Helper()
		if err := os.WriteFile(machine, []byte(text), 0o600); err != nil {
			t.Fatalf("write %s: %v", machine, err)
		}
	}

	// Standing in the one directory where the entry means something, which is the case that
	// used to half-work. A report that is right from one directory and wrong from the rest
	// is worse than a refusal, because it is right often enough to be believed.
	t.Chdir(alpha)

	for _, args := range [][]string{
		{"status"},
		{"status", "-all"},
		{"status", "alpha"},
	} {
		code, stdout, stderr := runCommand(t, args...)
		if code != 2 {
			t.Errorf("orc.ai %v ended %d, want the refusal of the machine's list\nstdout %s\nstderr %s",
				args, code, stdout, stderr)
		}
		// The file it came from is named, since the entry is the file's and the fix is
		// editing that file, and `project add` is not named, since it fixes nothing.
		for _, want := range []string{"server.projects[0]", `"./alpha"`, machine, "project remove ./alpha"} {
			if !strings.Contains(stderr, want) {
				t.Errorf("orc.ai %v stderr = %q, want it to name %q", args, stderr, want)
			}
		}
		// The refusal is the whole answer: no report, and no "no bucket" to send somebody
		// looking for a typo in the wrong part of the line.
		if stdout != "" {
			t.Errorf("orc.ai %v printed:\n%s\nwant the refusal of the list to be the whole answer", args, stdout)
		}
		if strings.Contains(stderr, "no bucket") {
			t.Errorf("orc.ai %v stderr = %q, want a word about the list and not about the buckets", args, stderr)
		}
	}

	// `-C` names the part of the line that promised a project, so it is on the front of
	// this refusal like every other one made on that path.
	_, _, stderr := runCommand(t, "status", "-C", alpha)
	if !strings.Contains(stderr, "-C "+alpha) {
		t.Errorf("orc.ai status -C %s stderr = %q, want it to name -C", alpha, stderr)
	}

	// A server reads the same list, and it has even less to measure it from than a project
	// command does: no project at all. Coming up on an entry that means wherever the process
	// was started would be a server watching a different machine depending on the shell it
	// was launched from.
	if _, err := serveConfig(machine); err == nil {
		t.Errorf("serveConfig %s loaded a list holding ./alpha; a server has no project to measure that from", machine)
	} else if !strings.Contains(err.Error(), "server.projects[0]") {
		t.Errorf("serveConfig err = %v, want it to name the entry at fault", err)
	}

	// An empty entry is the same mistake in a form that is harder to see in the file: it
	// resolves to the directory it is read from, which is a project nothing listed.
	rewrite("server:\n  projects:\n    - \"\"\n")
	if _, err := serveConfig(machine); err == nil {
		t.Error("serveConfig loaded a list holding an empty path")
	} else if !strings.Contains(err.Error(), "server.projects[0]") {
		t.Errorf("serveConfig err = %v, want it to name server.projects[0]", err)
	}
	// The same entry through a project command, since it is the load the nine share and not
	// the server's alone: the reason says empty rather than quoting an empty string, and the
	// file to open is the one named.
	code, stdout, stderr := runCommand(t, "status", "-all")
	if code != 2 {
		t.Errorf("status -all over a list holding an empty entry ended %d\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	for _, want := range []string{"server.projects[0]", "empty", machine} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status -all over an empty entry stderr = %q, want it to name %q", stderr, want)
		}
	}

	// And the refusal is about the shape, not about whether the relative path happens to
	// lead somewhere from where the line was typed: `./nowhere` is nowhere from here and
	// from nowhere else, and it is refused for being a relative path in a file with no
	// directory to measure from all the same. Nothing may honour a relative entry from one
	// directory and refuse it from another.
	rewrite("server:\n  projects:\n    - ./nowhere\n")
	code, stdout, stderr = runCommand(t, "status", "-all")
	if code != 2 {
		t.Errorf("status -all over a list holding ./nowhere ended %d\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	for _, want := range []string{"server.projects[0]", `"./nowhere"`, "relative"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status -all over ./nowhere stderr = %q, want it to name %q", stderr, want)
		}
	}

	// The commands that edit the list read the file rather than the loader, so a person can
	// see the entry they have to fix; the refusal is not a locked file.
	rewrite("server:\n  projects:\n    - ./alpha\n")
	code, stdout, stderr = runCommand(t, "project", "list")
	if code != 0 {
		t.Fatalf("project list on a machine whose list holds ./alpha ended %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "./alpha") {
		t.Errorf("project list = %q, want the entry as the file spells it", stdout)
	}

	// And the advice the refusal gives is followable: `project remove` takes the entry back
	// under the spelling the file holds, which is the only spelling that means anything for
	// a path nothing resolves. Typed from a directory where ./alpha is no project at all -
	// so the absolute path the argument makes is nobody's project either - the match is the
	// text of the entry, and the entry is what comes off the list.
	elsewhere := filepath.Join(root, "elsewhere")
	if err := os.MkdirAll(elsewhere, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", elsewhere, err)
	}
	t.Chdir(elsewhere)
	code, stdout, stderr = runCommand(t, "project", "remove", "./alpha")
	if code != 0 {
		t.Fatalf("project remove ./alpha ended %d, want the entry dropped\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}
	if !strings.Contains(stdout, "./alpha") {
		t.Errorf("project remove printed %q, want it to name the entry it dropped", stdout)
	}
	code, stdout, stderr = runCommand(t, "project", "list")
	if code != 0 || !strings.Contains(stdout, "no projects are listed") {
		t.Errorf("project list after the remove ended %d with:\n%s\nstderr %s\nwant the list empty",
			code, stdout, stderr)
	}

	// And the command's own help says it, because `project list` is where a person meets an
	// entry like this and the help is where they learn what to type back for it.
	code, stdout, stderr = runCommand(t, "project", "help")
	if code != 0 || !strings.Contains(stdout, "relative path") {
		t.Errorf("project help ended %d with:\n%s\nstderr %s\nwant it to say how a relative entry is dropped",
			code, stdout, stderr)
	}

	// With the entry gone the machine reads again, which is what "fix it" has to mean.
	t.Chdir(alpha)
	code, stdout, stderr = runCommand(t, "status")
	if code != 0 {
		t.Errorf("status after the bad entry was dropped ended %d:\nstdout %s\nstderr %s",
			code, stdout, stderr)
	}

	// Spelled as an absolute path, the same file is read, and alpha is reported once and by
	// where it is - the two things the refusal exists to keep true.
	rewrite(fmt.Sprintf("server:\n  projects:\n    - %s\n", alpha))
	code, stdout, stderr = runCommand(t, "status", "-all")
	if code != 0 {
		t.Fatalf("status -all ended %d: %s", code, stderr)
	}
	// Once, and by the path the file wrote: counted in lines rather than in bytes, since a
	// report that grows a second line under this project - its mailbox, say - is still one
	// project reported and should not read as two.
	headings := 0
	for _, line := range strings.Split(stdout, "\n") {
		if strings.Contains(line, alpha) {
			headings++
		}
	}
	if headings != 1 {
		t.Errorf("status -all gave %s %d lines, want one, under its own path:\n%s", alpha, headings, stdout)
	}
	if !strings.Contains(stdout, "(in hand)") {
		t.Errorf("status -all =\n%s\nwant the project underfoot marked, the entry having resolved to it", stdout)
	}
}

// Every criterion about `serve` and the directory it was started in comes down to one line
// a person types: `orc.ai serve` where there is no config.yaml. What the proof of that costs
// is a child that does not come back, so this line is watched for the witness instead of
// waited on for a fixed time: polled for the port it holds, under the `serveUp` ceiling,
// and stopped the moment the port is there rather than at the forty-five seconds a line that
// has to return gets. The port is what a server that came up is the only thing that leaves,
// and a serve that refused its config, or died on the way to the listener, comes back inside
// the ceiling - which is the first assertion below.
func TestServeStartsFromADirectoryThatIsNoProject(t *testing.T) {
	pair := newProjectPair(t)

	// The port is the machine's setting, so it is the machine's file that names it, and the
	// list beside it is what the startup line then says it is watching. The file goes at
	// $XDG_CONFIG_HOME, where a person who ran `orc.ai project add` and then `orc.ai serve`
	// has theirs, and is named to the child with -config: TestMain points XDG_CONFIG_HOME at
	// an empty temporary directory in every process of this test binary, children included,
	// so the child could not otherwise see the file the parent wrote. The layer is the same
	// one either way - globalConfigPath is only where the flag leaves off.
	port := freePort(t)
	machine := writeGlobal(t, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n",
		port, pair.alpha, pair.beta))

	// The witness is the port, and it is polled: the answer is there a moment after the
	// child starts, and this is the line whose answer is that it is still running.
	got := runLineWaitingInChild(t, pair.plain, serveUp, serveWitnessPoll,
		func() bool { return portHeld(port) }, "serve", "-config", machine)

	if got.returned {
		t.Fatalf("orc.ai serve in %s, which holds no %s, came back with %d instead of serving.\nstdout %s\nstderr %s",
			pair.plain, projectConfigName, got.code, got.stdout, got.stderr)
	}
	if !got.heldPort {
		t.Errorf("the serve started under %s did not hold the machine's port %d, so it did not come up.\nstderr %s",
			pair.plain, port, got.stderr)
	}

	// What it said on the way up, which is the same news read first: the list it watches, and
	// under each entry of that list the queue it polls - which is that project's own, because
	// the project's config.yaml was read to find out where its tickets are. A mailbox poll per
	// project is the reason a server that runs for days picks up a ticket filed in either.
	for _, want := range []string{
		"Loaded config from " + machine,
		"Watching 2 projects",
		pair.alpha,
		pair.beta,
		filepath.Join(pair.alpha, "tickets", "active"),
		filepath.Join(pair.beta, "tickets", "active"),
	} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("serve's log does not say %q; it was:\n%s", want, got.stderr)
		}
	}
	// And what it did not say: the directory it was started in is not one of the queues, and
	// nothing was read from it as a config. A server is started once and runs for days, so its
	// own ./tickets is not polled - the commands a person runs from here are the ones that
	// leave tickets in it, and those are parked rather than queued.
	for _, absent := range []string{
		filepath.Join(pair.plain, "tickets"),
		"no project's config.yaml is read here",
	} {
		if strings.Contains(got.stderr, absent) {
			t.Errorf("serve's log says %q, and it should not; it was:\n%s", absent, got.stderr)
		}
	}

	// The agent files are the other half of the same rule: one listener, one port, and the
	// pair of files that tell a container where that listener is written under each project -
	// since that is the directory a run of that project's container reads, and the machine has
	// no directory of its own for them to live in.
	for _, dir := range []string{pair.alpha, pair.beta} {
		body, err := os.ReadFile(filepath.Join(dir, "orc-agent", "mcp.json"))
		if err != nil {
			t.Errorf("no mcp.json under the project %s, which a run of that project is mounted on to find the listener: %v", dir, err)
			continue
		}
		if !strings.Contains(string(body), fmt.Sprintf(":%d/mcp", port)) {
			t.Errorf("the mcp.json of %s does not name the machine's port %d; it was:\n%s", dir, port, body)
		}
	}
	// Nothing was written under the directory it was started in - neither the agent files nor
	// a mailbox of its own.
	if entries, err := os.ReadDir(pair.plain); err != nil {
		t.Errorf("read %s: %v", pair.plain, err)
	} else if len(entries) != 0 {
		t.Errorf("serve left %d entries under %s, where it reads no config and runs no project: %v",
			len(entries), pair.plain, entries)
	}

	// A server's account of itself is a log, and the log is stderr: stdout stays empty.
	if got.stdout != "" {
		t.Errorf("serve printed on stdout:\n%s\nwant nothing there", got.stdout)
	}
}

// A `config.yaml` left in the directory a server is started in is the accident this whole
// rule is measured against: `cd /srv/orc.ai && orc.ai serve` there reads the machine's file
// and the listed projects and nothing else, so the file underfoot cannot move the port, the
// list, or a queue. The file is written here with everything in it that a server could be
// talked into reading - a port, a project list of its own, a mailbox, an agent directory -
// and none of it shows.
func TestServeReadsNoConfigFromTheDirectoryItStandsIn(t *testing.T) {
	pair := newProjectPair(t)

	port := freePort(t)
	machine := writeGlobal(t, fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\n",
		port, pair.alpha, pair.beta))

	// The file underfoot, whose every setting disagrees with the machine's: another port, a
	// list with one project that is not listed by the machine, a mailbox that is not any
	// project's, and an agent directory of its own.
	rouge := filepath.Join(pair.root, "rouge")
	if err := os.MkdirAll(filepath.Join(pair.plain, "elsewhere", "active"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pair.plain, projectConfigName), []byte(fmt.Sprintf(
		"server:\n  port: %d\n  projects:\n    - %s\nmailbox:\n  blocked: ./elsewhere/blocked\n  active: ./elsewhere/active\n  complete: ./elsewhere/complete\ndocker:\n  agentDir: ./underfoot\n", freePort(t), rouge)), 0o644); err != nil {
		t.Fatalf("write %s: %v", pair.plain, err)
	}

	// The witness is the port, and once it is held the machine's file is edited and the child is
	// asked to reload. That is the same rule measured at the moment a reload could break it: the
	// machine's config has no project to measure a relative `docker.agentDir` against, so a holder
	// that rewrote the files it publishes would write them here, where the server stands - over a
	// checkout's own agent files, from a config that checkout never said. An answer is the signal
	// to let go of the child; what the reload wrote is read off the tree afterwards, the way
	// everything else here is.
	var (
		edited   sync.Once
		reloaded reloadAnswer
	)
	witness := func() bool {
		if !portHeld(port) {
			return false
		}
		edited.Do(func() { reloaded = reloadingMachine(t, machine, pair.alpha, pair.beta, port) })
		return reloaded.answered
	}

	got := runLineWaitingInChild(t, pair.plain, serveUp, serveWitnessPoll,
		witness, "serve", "-config", machine)

	if got.returned {
		t.Fatalf("orc.ai serve where a %s lies underfoot came back with %d instead of serving.\nstdout %s\nstderr %s",
			projectConfigName, got.code, got.stdout, got.stderr)
	}
	if !got.heldPort {
		t.Errorf("the serve started under %s did not hold the machine's port %d, so the file underfoot moved the port.\nstderr %s",
			pair.plain, port, got.stderr)
	}
	for _, want := range []string{
		"Loaded config from " + machine,
		"Watching 2 projects",
		filepath.Join(pair.alpha, "tickets", "active"),
		filepath.Join(pair.beta, "tickets", "active"),
	} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("serve's log does not say %q; it was:\n%s", want, got.stderr)
		}
	}
	// Neither of the two things the file underfoot tried to say: its queue is not polled, and
	// its project is not on the list. Both would be a setting read from a directory that is
	// not a project to the process standing in it.
	for _, absent := range []string{
		filepath.Join(pair.plain, "elsewhere"),
		rouge,
	} {
		if strings.Contains(got.stderr, absent) {
			t.Errorf("serve's log says %q, read from the %s under %s; it was:\n%s", absent, projectConfigName, pair.plain, got.stderr)
		}
	}
	// The file underfoot names an agent directory of its own, and nothing was written to it:
	// the agent files went under the projects, which is where a run looks for them.
	if _, err := os.Stat(filepath.Join(pair.plain, "underfoot")); err == nil {
		t.Errorf("serve wrote the agent files under %s, the agentDir of the %s it stands in; a config.yaml underfoot is read for nothing",
			pair.plain, projectConfigName)
	}
	for _, dir := range []string{pair.alpha, pair.beta} {
		if _, err := os.Stat(filepath.Join(dir, "orc-agent", "mcp.json")); err != nil {
			t.Errorf("no mcp.json under the project %s: %v", dir, err)
		}
	}

	// The reload reached the child, and said what moved: the machine's setting, and each project's
	// copy of it, since every project is merged onto the machine's layer.
	if !reloaded.answered {
		t.Fatalf("the server under %s never answered POST /reload, so nothing below says anything about"+
			" a reload.\nstdout %s\nstderr %s", pair.plain, got.stdout, got.stderr)
	}
	if reloaded.code != http.StatusOK {
		t.Errorf("POST /reload answered %d, want 200: %s", reloaded.code, reloaded.body)
	}
	for _, want := range []string{
		"docker.agentDir",
		"project " + pair.alpha + ": docker.agentDir",
		"project " + pair.beta + ": docker.agentDir",
	} {
		if !strings.Contains(reloaded.body, want) {
			t.Errorf("the reload's answer does not name %q; it was:\n%s", want, reloaded.body)
		}
	}

	// The pair each run reads moved under each project, into the directory the machine named
	// measured from that project - and nothing at all landed under the directory the server was
	// started in, which is where a machine-level write would have put them.
	for _, dir := range []string{pair.alpha, pair.beta} {
		body, err := os.ReadFile(filepath.Join(dir, "agentfiles", "mcp.json"))
		if err != nil {
			t.Errorf("no mcp.json under the agent directory %s moved to by the reload: %v", dir, err)
			continue
		}
		if !strings.Contains(string(body), fmt.Sprintf(":%d/mcp", port)) {
			t.Errorf("the reloaded mcp.json of %s does not name the machine's port %d; it was:\n%s", dir, port, body)
		}
	}
	if _, err := os.Stat(filepath.Join(pair.plain, "agentfiles")); err == nil {
		t.Errorf("the reload wrote agent files under %s, the directory the server was started in: a reload of the machine's config, which has no project to measure its docker.agentDir against, writes nobody's files",
			pair.plain)
	}
}

// reloadAnswer is what a child's POST /reload said, kept for the assertions that run after the
// child has been stopped: the other witnesses a poll leaves are on disk and in the log, and this
// one is an HTTP response, which is nobody's afterwards.
type reloadAnswer struct {
	answered bool
	code     int
	body     string
}

// reloadingMachine edits the machine's file - the one the child was given, which is not necessarily
// where the fixture's own machine layer ended up, since every writeGlobal moves the machine's
// default - and asks the server the child started to read it again. The edit is a relative
// `docker.agentDir`, which is the setting that resolves against whatever base the holder reading it
// has, and the machine's holder has no project, only the working directory. A refused connection
// means the child has not bound the port yet, which the witness asks about again rather than
// failing on.
func reloadingMachine(t *testing.T, machineFile, alpha, beta string, port int) reloadAnswer {
	t.Helper()

	body := fmt.Sprintf("server:\n  port: %d\n  projects:\n    - %s\n    - %s\ndocker:\n  agentDir: ./agentfiles\n",
		port, alpha, beta)
	if err := os.WriteFile(machineFile, []byte(body), 0o644); err != nil {
		t.Fatalf("edit %s: %v", machineFile, err)
	}
	resp, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/reload", port), "application/json", nil)
	if err != nil {
		return reloadAnswer{}
	}
	defer resp.Body.Close()
	text, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the answer to POST /reload: %v", err)
	}
	return reloadAnswer{answered: true, code: resp.StatusCode, body: string(text)}
}

// A listed directory with no config.yaml is a state the tool itself produces: `project
// add` makes a project's three mailbox directories and writes no file. Naming such a
// project - `status <project>`, `status -all`, `<project>:<ref>` - therefore has to say so
// in those words rather than hand on the loader's `open <dir>/config.yaml: no such file or
// directory`, and each refusal has to carry the word the person typed the way a `-C`
// refusal carries `-C <dir>`: this argument position is the one that can also be a bucket
// name, so "which file choked" is not an answer they can use.
func TestProjectWithNoConfigFileIsRefusedByName(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)
	const id = "note-beta-4b5c6d7e"
	pair.draft(t, pair.beta, "note beta", id)

	// What `project add` leaves behind for a project that never had a file: the mailboxes,
	// and no config.yaml.
	config := filepath.Join(pair.beta, projectConfigName)
	if err := os.Remove(config); err != nil {
		t.Fatalf("remove %s: %v", config, err)
	}

	t.Chdir(pair.alpha)

	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "beta")
	if code != 2 {
		t.Errorf("status beta, a listed directory with no %s, ended %d, want the refusal\nstdout %s\nstderr %s",
			projectConfigName, code, stdout, stderr)
	}
	if stdout != "" {
		t.Errorf("status beta printed:\n%s\nwant the refusal to be the whole answer", stdout)
	}
	// The argument, the directory it stands for, and what to write there - which the bare
	// stat error gives none of.
	for _, want := range []string{"beta:", "no " + projectConfigName + " in " + pair.beta, "orc.ai project add"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status beta stderr = %q, want it to name %q", stderr, want)
		}
	}
	if strings.Contains(stderr, "no bucket") {
		t.Errorf("status beta stderr = %q, want a word about the missing file and not about the buckets", stderr)
	}

	// `-all` has a block to put the reason in, and reports the project that does read
	// beside it: the machine whose list holds a directory that is no project is the news, and
	// a block that says only "no such file" is a block nobody can act on.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "-all")
	if code != 0 {
		t.Fatalf("status -all ended %d:\nstdout %s\nstderr %s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, pair.alpha) {
		t.Errorf("status -all =\n%s\nwant alpha reported beside the project that will not read", stdout)
	}
	for _, want := range []string{"cannot be read", "no " + projectConfigName + " in " + pair.beta} {
		if !strings.Contains(stdout, want) {
			t.Errorf("status -all =\n%s\nwant beta's block to say %q", stdout, want)
		}
	}

	// A reference names the same project, gets the name of it on the front of the refusal,
	// and moves nothing: the ticket is where it was, still a draft.
	code, stdout, stderr = runCommand(t, "approve", "-config", pair.machineFile, "-C", pair.alpha, "beta:"+id)
	if code != 2 {
		t.Errorf("approve beta:%s, whose project has no config.yaml, ended %d\nstdout %s\nstderr %s",
			id, code, stdout, stderr)
	}
	for _, want := range []string{"beta:", "no " + projectConfigName} {
		if !strings.Contains(stderr, want) {
			t.Errorf("approve beta:%s stderr = %q, want it to name %q", id, stderr, want)
		}
	}
	if names := filesIn(t, blockedOf(pair.beta)); len(names) != 1 || !strings.Contains(names[0], id) {
		t.Errorf("beta's blocked directory holds %v after the refusal, want the one draft %q untouched",
			names, id)
	}
}

// A path in server.projects is a path, and a path may be a link to a project. `-all` that
// headed such a project with the name its directory resolves to and tagged its rows with
// the link printed two names for one project - and only the resolved one is what
// `approve <name>:<ref>` answers to, so half of that report could not be typed back. One
// derivation names both halves.
func TestStatusAllNamesALinkedListProjectOnce(t *testing.T) {
	pair := newProjectPair(t)
	noRunsInFlight(t)

	gamma := filepath.Join(pair.root, "gamma")
	link := filepath.Join(pair.root, "gamma-link")
	writeProjectFile(t, gamma)
	if err := os.Symlink(gamma, link); err != nil {
		// The thing under test is a list entry that is a link, and a filesystem that refuses
		// links cannot hold one. That is the capability missing and not the rule broken - the
		// same derivation over a list of plain paths is what
		// TestTwoProjectEntriesWithOneName and TestStatusAllReportsEveryProjectWithItsPath
		// hold, and they run here.
		t.Skipf("no symlinks here (%v), so no list entry can be one", err)
	}
	// The list holds the link, which is what `project add` writes when pointed at one: the
	// path it was given, absolute, and not the directory behind it.
	pair.machineFile = writeGlobal(t, fmt.Sprintf("server:\n  projects:\n    - %s\n    - %s\n",
		pair.alpha, link))

	const id = "note-gamma-7a8b9c0d"
	pair.draft(t, link, "note gamma", id)

	t.Chdir(pair.alpha)
	code, stdout, stderr := runCommand(t, "status", "-config", pair.machineFile, "-all", "draft")
	if code != 0 {
		t.Fatalf("status -all draft ended %d: %s", code, stderr)
	}

	var heading, row string
	for _, line := range strings.Split(stdout, "\n") {
		switch {
		case strings.Contains(line, link):
			heading = line
		case strings.Contains(line, id):
			row = line
		}
	}
	if heading == "" || row == "" {
		t.Fatalf("status -all draft =\n%s\nwant a block for %s with a row for %s", stdout, link, id)
	}
	// The heading is the project's name, then the path the file holds; the row carries the
	// same name rather than the link's.
	if !strings.HasPrefix(heading, "gamma  ") {
		t.Errorf("the block is headed %q, want it to start with the name a reference takes and a gap",
			heading)
	}
	if first := strings.Fields(row)[0]; first != "gamma" {
		t.Errorf("the row for %s is tagged %q, want %q, the name the heading uses and the command line takes",
			id, first, heading)
	}

	// Naming that project on its own, rather than in a list of every project, is the same
	// name over the same path: a report that spelled the project one way in `-all` and
	// another way here has two names for it somewhere either way.
	code, stdout, stderr = runCommand(t, "status", "-config", pair.machineFile, "gamma")
	if code != 0 {
		t.Fatalf("status gamma ended %d: %s", code, stderr)
	}
	if first := strings.SplitN(stdout, "\n", 2)[0]; !strings.HasPrefix(first, "gamma  ") {
		t.Errorf("status gamma opens with %q, want the project's name and the path the list holds", first)
	}

	// And the printed name is the one that reaches the ticket, from another project's
	// directory: the report and the reference read the project the same way.
	code, stdout, stderr = runCommand(t, "approve", "-config", pair.machineFile, "-C", pair.alpha, "gamma:"+id)
	if code != 0 {
		t.Fatalf("approve gamma:%s ended %d\nstdout %s\nstderr %s", id, code, stdout, stderr)
	}
	if !strings.Contains(stdout, filepath.Join(blockedOf(link), id)) {
		t.Errorf("approve gamma:%s printed %q, want the path the list's own spelling holds under %s",
			id, stdout, link)
	}
}

// `-config` names the machine's file, and no longer a project's. A person whose habit is to
// name a project's config.yaml there deserves a refusal that says which part of the line it
// refused and what picks a project now; `open /srv/nope.yaml: no such file or directory`
// named a file and left the command line to be worked out from it, which is the thing every
// `-C` refusal stopped doing.
func TestMissingMachineConfigNamesTheFlag(t *testing.T) {
	pair := newProjectPair(t)
	gone := filepath.Join(pair.root, "nope.yaml")

	t.Chdir(pair.alpha)
	code, stdout, stderr := runCommand(t, "status", "-config", gone)
	if code != 2 {
		t.Errorf("status -config %s ended %d, want the usage code\nstdout %s\nstderr %s",
			gone, code, stdout, stderr)
	}
	for _, want := range []string{"-config " + gone, "never a project's", "-C"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("status -config %s stderr = %q, want it to name %q", gone, stderr, want)
		}
	}

	// The same refusal on a command that takes its exit code out with os.Exit, since that is
	// half of the project-scoped commands and the one half a child has to be read from. And
	// the refusal comes before the draft: the project underfoot is not a fallback for a
	// machine file that was not there.
	got := runLineInChild(t, pair.root, nil, "task", "new", "-config", gone, "-C", pair.alpha, "a-note")
	if !got.returned {
		t.Fatal("orc.ai task new with a missing -config did not come back")
	}
	if got.code != 2 || !strings.Contains(got.stderr, "-config "+gone) {
		t.Errorf("orc.ai task new -config %s ended %d with stderr %q, want 2 naming the flag",
			gone, got.code, got.stderr)
	}
	for _, dir := range []string{blockedOf(pair.alpha), blockedOf(pair.beta), blockedOf(pair.plain)} {
		if names := filesInIfAny(t, dir); len(names) != 0 {
			t.Errorf("%s holds %v after a refused -config, want nothing drafted anywhere", dir, names)
		}
	}

	// The machine's own default path is not promised to exist - a machine that never wrote
	// one says nothing - so this refusal is only ever about a file the line named. The pair's
	// machine file is at $XDG_CONFIG_HOME, so the emptiness has to be pointed at.
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(pair.root, "no-config-here"))
	code, stdout, stderr = runCommand(t, "status")
	if code != 0 {
		t.Errorf("status with no -config at all ended %d:\nstdout %s\nstderr %s\nwant the machine's missing file to be silence, not a refusal",
			code, stdout, stderr)
	}
}

// flagNames is the flags a set exposes, in the order a person reading the usage meets them.
func flagNames(fs *flag.FlagSet) []string {
	var names []string
	fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
	return names
}
