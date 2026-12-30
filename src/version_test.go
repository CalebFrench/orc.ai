package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestVersionCommandAnswersWithTheBuild is the whole of what `orc.ai version` owes: one line,
// exit 0, and the same words the server logs at startup. It exists because every way this
// command can quietly stop working - a rename, a dropped case in the switch, a build that
// stops passing the stamp - still leaves a binary that answers `status` perfectly while saying
// nothing about itself.
func TestVersionCommandAnswersWithTheBuild(t *testing.T) {
	code, stdout, stderr := runCommand(t, "version")

	if code != 0 {
		t.Errorf("version exited %d, want 0 (stderr: %s)", code, stderr)
	}
	if got, want := strings.TrimSpace(stdout), versionLine(); got != want {
		t.Errorf("version printed %q, want %q", got, want)
	}
	if !strings.HasPrefix(versionLine(), "orc.ai ") {
		t.Errorf("versionLine() = %q, want it to name the program it is the version of", versionLine())
	}
}

// TestAnUnstampedBuildSaysSo is about the placeholders, which are load-bearing: a plain
// `go build`, this test binary, and whatever an editor runs all link these values unchanged,
// so "dev" is the only honest thing they can hold. A default of "v1.0.0", or of the latest tag,
// would let an unstamped binary claim a release it is not - and the one place that would ever
// be noticed is the line somebody trusted.
func TestAnUnstampedBuildSaysSo(t *testing.T) {
	if version != "dev" {
		t.Errorf(`version = %q: a test build links the placeholder, so this is a stamped test `+
			`run. Change this test together with the refusal in scripts/install`, version)
	}
	if buildDate != "unset" {
		t.Errorf(`buildDate = %q, want the placeholder "unset"`, buildDate)
	}
}

// TestInstallRefusesTheUnstampedSpelling holds the two files that have to agree in place: the
// placeholder above and the pattern scripts/install refuses. They sit on opposite sides of a
// build flag and are edited by hand, and the failure mode of their drifting apart is an
// unstamped binary landing in /opt - the exact condition the pair exists to prevent - noticed
// later, by someone asking a deployed server what it is and getting "dev" back.
//
// The pattern is assembled from the placeholder rather than copied out of the script, so this
// asserts "the refusal matches what an unstamped build answers", which is the contract, and not
// "the script still contains the string I pasted here".
func TestInstallRefusesTheUnstampedSpelling(t *testing.T) {
	script, err := os.ReadFile("../scripts/install")
	if err != nil {
		t.Fatalf("read the install script: %v", err)
	}

	// An unstamped answer begins `orc.ai dev, built unset`, so the refusal has to carry the
	// case pattern that matches it: the program's name, the placeholder, and the comma after
	// it. The comma is what keeps a version that merely starts with those letters - a tag
	// named devel-2, say - from being refused by accident.
	want := `"orc.ai ` + version + `,"*`
	if !strings.Contains(string(script), want) {
		t.Errorf("scripts/install does not refuse an unstamped build with %s:\n%s", want, script)
	}
}

// TestBuiltBinaryCarriesTheStamp is the deploy build's own gate: run the script, then ask the
// binary it made. It is the only test that proves the -X flag reached a variable rather than
// compiling - the linker deletes what nothing reads, and "the build succeeded" is not evidence
// that a stamp arrived.
//
// It brings its own git rather than asking the tree's, because what is under test is the -X
// plumbing and not this checkout's history: a fake first on PATH answers one commit, and the
// assertion is that this exact value comes back out of the binary. That is both weaker about
// nothing and stronger than what it replaced - "is the stamp a prefix of HEAD" could only be
// answered where git can resolve the repository, and the tree an agent works in is a worktree
// whose gitdir is outside the mount, so git answers 128 there. The old form of this test was
// therefore red on every coder run from the day it was written, and told the truth about nothing.
//
// It still skips where it cannot write the binary: the merge check runs `go test ./...` with the
// repository mounted read-only, and a test that insists on writing bin/ there would fail a
// completion over an artifact nobody commits.
func TestBuiltBinaryCarriesTheStamp(t *testing.T) {
	if !treeTakesABinary(t) {
		t.Skip("this tree will not take bin/orc.ai (mounted read-only?), so the deploy build cannot run here")
	}
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("go is not installed, so there is no deploy build to check")
	}

	const stamp = "cafe1234deadbeefcafe1234deadbeefcafe1234"
	t.Setenv("PATH", fakeGitDescribe(t, stamp)+string(os.PathListSeparator)+os.Getenv("PATH"))

	// Whatever was beside bin/orc.ai before this test is beside it after. A developer's build of
	// the same commit is not this test's to throw away, and neither is a fake-stamped artifact
	// this test left where a real one was: the bytes that were there come back.
	if before, err := os.ReadFile("../bin/orc.ai"); err == nil {
		t.Cleanup(func() {
			if err := os.WriteFile("../bin/orc.ai", before, 0o755); err != nil {
				t.Errorf("the built binary is still where this test put it and the old one could not "+
					"be put back: %v", err)
			}
		})
	} else {
		t.Cleanup(func() { _ = os.Remove("../bin/orc.ai") })
	}

	out, err := exec.Command("sh", "../scripts/build").CombinedOutput()
	if err != nil {
		t.Fatalf("scripts/build: %v\n%s", err, out)
	}

	stamped, err := exec.Command("../bin/orc.ai", "version").Output()
	if err != nil {
		t.Fatalf("the built binary would not answer version: %v", err)
	}

	line := strings.TrimSpace(string(stamped))
	if !strings.HasPrefix(line, "orc.ai "+stamp+", built ") {
		t.Errorf("the deploy build stamped %q, want the commit the git on PATH answered (%s)\nbuild said:\n%s",
			line, stamp, out)
	}

	// The date is the other half of the line and the answer to "was this older than that merge",
	// so it gets to be one timestamp and nothing else.
	date := strings.TrimPrefix(line, "orc.ai "+stamp+", built ")
	if date == "" || date == "unset" || strings.ContainsAny(date, " \n") {
		t.Errorf("the built binary's build date is %q, want one UTC timestamp", date)
	}
}

// fakeGitDescribe leaves a directory holding a `git` that answers `describe` with one fixed string
// and everything else with success, and returns the directory to put first on PATH - where the
// real git stays reachable behind it for the compiler. scripts/build asks git exactly one question,
// `git describe --always --dirty`; answering it without being a repository is what lets this test
// run in a container, a tarball, or a shallow clone, and what stops the test from caring what the
// tree it sits in happens to be.
func fakeGitDescribe(t *testing.T, stamp string) string {
	t.Helper()

	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = describe ]; then printf '%s\\n' '" + stamp + "'; fi\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "git"), []byte(script), 0o755); err != nil {
		t.Fatalf("write the fake git: %v", err)
	}
	return dir
}

// treeTakesABinary asks the question the test below cannot assume: whether a file can be
// written where the build puts one. It creates bin/ only to probe, and leaves nothing behind.
func treeTakesABinary(t *testing.T) bool {
	t.Helper()
	if err := os.MkdirAll("../bin", 0o755); err != nil {
		return false
	}
	probe := "../bin/.wtest"
	if err := os.WriteFile(probe, []byte("x"), 0o600); err != nil {
		return false
	}
	_ = os.Remove(probe)
	return true
}
