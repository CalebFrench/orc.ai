package main

import (
	"os"
	"os/exec"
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
// It is skipped where it cannot run: no git to ask for a commit, or a tree that cannot take the
// binary. The second is not hypothetical - the merge check runs `go test ./...` with the
// repository mounted read-only, and a test that insists on writing bin/ there would fail a
// completion over an artifact nobody commits.
func TestBuiltBinaryCarriesTheStamp(t *testing.T) {
	if _, err := os.Stat("../.git"); err != nil {
		t.Skipf("no git repository beside this module (%v), so there is no commit to stamp", err)
	}
	if !treeTakesABinary(t) {
		t.Skip("this tree will not take bin/orc.ai (mounted read-only?), so the deploy build cannot run here")
	}

	// What was beside bin/orc.ai before this test is what should be beside it after. A
	// developer's build of the same commit is not this test's to throw away - but neither is
	// an artifact left behind by a test nobody asked to deploy anything.
	_, existed := os.Stat("../bin/orc.ai")
	t.Cleanup(func() {
		if existed != nil {
			_ = os.Remove("../bin/orc.ai")
		}
	})

	out, err := exec.Command("sh", "../scripts/build").CombinedOutput()
	if err != nil {
		t.Fatalf("scripts/build: %v\n%s", err, out)
	}

	stamped, err := exec.Command("../bin/orc.ai", "version").Output()
	if err != nil {
		t.Fatalf("the built binary would not answer version: %v", err)
	}

	line := strings.TrimSpace(string(stamped))
	if strings.HasPrefix(line, "orc.ai dev,") {
		t.Errorf("the deploy build produced an unstamped binary: %q\nbuild said:\n%s", line, out)
	}
	if strings.Contains(line, "built unset") {
		t.Errorf("the built binary carries no build date: %q", line)
	}

	// What it claims to be has to be a commit this repository has. `git describe --always`
	// answers with the abbreviated hash when there is no tag to name, and an abbreviation is
	// always a prefix of the full one; `-dirty` is the tail this tree may add.
	rest := strings.TrimPrefix(line, "orc.ai ")
	commit, _, ok := strings.Cut(rest, ", built ")
	if !ok {
		t.Fatalf("the built binary's line carries no build date to cut at: %q", line)
	}
	if sha := strings.TrimSuffix(commit, "-dirty"); sha == "" {
		t.Errorf("the built binary's version is %q, want a commit", line)
	} else if head := headSHA(t); !strings.HasPrefix(head, sha) {
		t.Errorf("the built binary says %q, which is not a prefix of HEAD (%s)", commit, head)
	}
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

// headSHA is the full hash HEAD points at, so a stamped abbreviation can be checked against
// it. Asked of the repository this module sits in, which is the one scripts/build stamped from.
func headSHA(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "-C", "..", "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatalf("git rev-parse HEAD: %v", err)
	}
	return strings.TrimSpace(string(out))
}
