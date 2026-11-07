package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/CalebFrench/task"
)

// mdExt is the default task file extensions, as loadConfig fills it in.
var mdExt = []string{".md"}

func TestFreezeAndUnfreeze(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "t-1.md")
	if err := os.WriteFile(from, []byte("original\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	frozen, err := freeze(from, dir, "", mdExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if want := filepath.Join(dir, "t-1.md"+task.FrozenSuffix); frozen != want {
		t.Fatalf("frozen = %q, want %q", frozen, want)
	}
	// .frozen and .wip are mutually exclusive: being edited and being run are
	// different things, and the name should never have to mean both.
	if strings.Contains(filepath.Base(frozen), task.WIPSuffix) {
		t.Errorf("a frozen file should not also claim to be running: %s", frozen)
	}
	if _, err := os.Stat(from); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the original name should be gone, stat: %v", err)
	}

	// The edit happens while the name says so, then one rename publishes it.
	if err := os.WriteFile(frozen, []byte("edited\n"), 0o644); err != nil {
		t.Fatalf("edit: %v", err)
	}

	// Publishing is what turns the claim on: the run suffix arrives here and only
	// here.
	to, err := unfreeze(frozen, "t-1.md"+task.WIPSuffix)
	if err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if want := filepath.Join(dir, "t-1.md"+task.WIPSuffix); to != want {
		t.Fatalf("to = %q, want %q", to, want)
	}

	data, err := os.ReadFile(to)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "edited\n" {
		t.Errorf("content = %q", data)
	}
}

// A second freeze of the same task fails instead of sneaking past the first, which
// is the whole point of the frozen name being a claim.
func TestFreezeRefusesAnAlreadyFrozenTask(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "t-2.md")
	if err := os.WriteFile(from, []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	if _, err := freeze(from, dir, "", mdExt); err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if _, err := freeze(from, dir, "", mdExt); err == nil {
		t.Fatal("a second freeze should fail")
	}
}

// Publishing never overwrites: the frozen file stays put for a person to sort out.
func TestUnfreezeNeverOverwrites(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "t-3.md")
	if err := os.WriteFile(from, []byte("new\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	final := filepath.Join(dir, "t-3.md"+task.WIPSuffix)
	if err := os.WriteFile(final, []byte("already there\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	frozen, err := freeze(from, dir, "", mdExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}

	if _, err := unfreeze(frozen, "t-3.md"+task.WIPSuffix); err == nil {
		t.Fatal("unfreeze should refuse to overwrite")
	}
	if _, err := os.Stat(frozen); err != nil {
		t.Errorf("the frozen file should still be there for a person: %v", err)
	}

	data, err := os.ReadFile(final)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "already there\n" {
		t.Errorf("the existing file was changed: %q", data)
	}
}

// Publishing is a rename, so it stays inside the directory the file is frozen in.
// A target elsewhere would be a copy, and a half-copied task under a live name is
// what freezing is there to prevent.
func TestUnfreezePublishesOnlyInItsOwnDirectory(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "t-6.md")
	if err := os.WriteFile(from, []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	frozen, err := freeze(from, dir, "", mdExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}

	for _, name := range []string{"", "../t-6.md", "subdir/t-6.md", "."} {
		if _, err := unfreeze(frozen, name); err == nil {
			t.Errorf("unfreeze with name %q should fail", name)
		}
	}
	if _, err := os.Stat(frozen); err != nil {
		t.Errorf("the frozen file should be untouched: %v", err)
	}
}

// The run id is in the name from the moment a run owns the file, including while it
// is frozen on the way in, and goes out of it when the file leaves the pipeline.
func TestFreezeCarriesTheRunID(t *testing.T) {
	dir := t.TempDir()
	from := filepath.Join(dir, "note-11223344.md")
	if err := os.WriteFile(from, []byte("body\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	frozen, err := freeze(from, dir, run, mdExt)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if want := "note-11223344." + run + ".md" + task.FrozenSuffix; filepath.Base(frozen) != want {
		t.Fatalf("frozen = %q, want %q", filepath.Base(frozen), want)
	}
	if got := task.RunFromName(frozen, mdExt); got != run {
		t.Errorf("RunFromName = %q, want %q", got, run)
	}
	if got := task.Stem(frozen, mdExt); got != "note-11223344" {
		t.Errorf("Stem = %q, want the task id alone", got)
	}

	claimed, err := unfreeze(frozen, "note-11223344."+run+".md"+task.WIPSuffix)
	if err != nil {
		t.Fatalf("unfreeze: %v", err)
	}
	if want := "note-11223344." + run + ".md" + task.WIPSuffix; filepath.Base(claimed) != want {
		t.Fatalf("claimed as %q, want %q", filepath.Base(claimed), want)
	}
	if strings.Contains(filepath.Base(claimed), task.FrozenSuffix) {
		t.Errorf("a running file is not being edited, so .frozen should be off it: %s", claimed)
	}

	// Back out of the pipeline, and the run id is gone from the name: it names a run
	// that is happening, not one that happened.
	parked, err := moveTask(claimed, filepath.Join(dir, "done"), mdExt)
	if err != nil {
		t.Fatalf("moveTask: %v", err)
	}
	if want := "note-11223344.md"; filepath.Base(parked) != want {
		t.Errorf("parked as %q, want %q", filepath.Base(parked), want)
	}
}

// A .task file keeps its extension through the whole pipeline: frozen, running
// and parked names all carry it, and only the configured list decides what an
// extension is.
func TestFreezeKeepsASecondExtension(t *testing.T) {
	dir := t.TempDir()
	exts := []string{".md", ".task"}
	from := filepath.Join(dir, "build-1ae4cd69.task")
	if err := os.WriteFile(from, []byte("body\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	frozen, err := freeze(from, dir, run, exts)
	if err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if want := "build-1ae4cd69." + run + ".task" + task.FrozenSuffix; filepath.Base(frozen) != want {
		t.Fatalf("frozen = %q, want %q", filepath.Base(frozen), want)
	}
	if got := task.Stem(frozen, exts); got != "build-1ae4cd69" {
		t.Errorf("Stem = %q, want the task id", got)
	}

	claimed, err := unfreeze(frozen, task.Stem(frozen, exts)+"."+run+".task"+task.WIPSuffix)
	if err != nil {
		t.Fatalf("unfreeze: %v", err)
	}

	parked, err := moveTask(claimed, dir, exts)
	if err != nil {
		t.Fatalf("moveTask: %v", err)
	}
	if want := "build-1ae4cd69.task"; filepath.Base(parked) != want {
		t.Errorf("parked as %q, want %q", filepath.Base(parked), want)
	}
}

// The per-agent slots are the only limit the mailbox enforces, so two different
// agents hold a slot at the same time. This is what agent.max used to prevent:
// a coder running kept a review with its own slot free from starting. It is a
// property of acquire given separate channels, not of the mailbox, and nothing
// here claims otherwise.
func TestAcquireDifferentAgentsOverlap(t *testing.T) {
	perAgent := map[string]chan struct{}{
		"coder":  make(chan struct{}, 1),
		"review": make(chan struct{}, 1),
	}
	// A bound on the context, so a broken take or release fails this test in five
	// seconds rather than hanging it until the package timeout.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	releaseCoder, ok := acquire(ctx, perAgent["coder"])
	if !ok {
		t.Fatal("the coder should take its own slot")
	}

	// The review does not wait on the slot the coder holds: different agents share
	// no limit. This is acquire on separate channels, so it takes the second slot
	// whatever the mailbox does upstream.
	releaseReview, ok := acquire(ctx, perAgent["review"])
	if !ok {
		t.Fatal("the review should take its own slot while the coder is running")
	}

	// Both held at once; both come back cleanly.
	releaseCoder()
	releaseReview()
	again, ok := acquire(ctx, perAgent["coder"])
	if !ok {
		t.Fatal("the slot should be free again after release")
	}
	again()
}

// One agent's own max is still enforced: two runs of the same agent, at max 1,
// hold their one slot one at a time.
func TestAcquireSameAgentDoesNotOverlap(t *testing.T) {
	// The same bound as above: a release that no longer releases has to fail here,
	// not hang the run.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	slots := make(chan struct{}, 1)

	release, ok := acquire(ctx, slots)
	if !ok {
		t.Fatal("the first run should take its slot")
	}

	// The second run of the same agent waits, in its own goroutine: a max of 1
	// means it holds nothing while the first run is up.
	done := make(chan bool, 1)
	go func() {
		_, ok := acquire(ctx, slots)
		done <- ok
	}()

	select {
	case <-done:
		t.Fatal("a second run of the same agent started while the first still holds its slot")
	case <-time.After(50 * time.Millisecond):
	}

	// Freeing the slot is what starts the waiting run.
	release()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("the waiting run should acquire once the slot is free")
		}
	case <-time.After(time.Second):
		t.Fatal("the waiting run never started")
	}
}

func TestTaskForRun(t *testing.T) {
	cfg := &OrcAiConfig{}
	cfg.Mailbox.Active = t.TempDir()
	cfg.Mailbox.TaskExt = []string{".md", ".task"}

	run, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}

	path := filepath.Join(cfg.Mailbox.Active, "note-11223344."+run+".md"+task.WIPSuffix)
	body := "---\nid: note-11223344\nagent: planner\npriority: 5\n---\nbody text\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	got, header, err := taskForRun(cfg, run)
	if err != nil {
		t.Fatalf("taskForRun: %v", err)
	}
	if got != path {
		t.Errorf("taskForRun = %q, want %q", got, path)
	}
	if header.Agent != "planner" {
		t.Errorf("header = %+v, want the agent for the heading over the results", header)
	}

	// A run in a second extension is found the same way, by the same run id.
	other, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}
	taskPath := filepath.Join(cfg.Mailbox.Active, "build-1ae4cd69."+other+".task"+task.WIPSuffix)
	taskBody := "---\nid: build-1ae4cd69\nagent: planner\npriority: 5\n---\nbody\n"
	if err := os.WriteFile(taskPath, []byte(taskBody), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, _, err := taskForRun(cfg, other); err != nil || got != taskPath {
		t.Errorf("taskForRun(%q) = %q, %v; want the .task file", other, got, err)
	}

	// A well formed id nothing runs under, and anything that could not be one, both
	// come back as nothing running rather than a filesystem error or a glob.
	third, err := task.NewRunID()
	if err != nil {
		t.Fatalf("NewRunID: %v", err)
	}
	for _, token := range []string{third, "", "*", "../note-11223344", "note-11223344:1", "NotHexNotHex00"} {
		_, _, err := taskForRun(cfg, token)
		if err == nil || !strings.Contains(err.Error(), "nothing is running") {
			t.Errorf("taskForRun(%q) = %v, want nothing is running", token, err)
		}
	}
}

func TestRecordHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "login-crash-aaaaaaaa.md.wip")

	body := []byte("## Plan\n\n- restart the auth service\n")
	original, err := task.Encode(
		task.Header{ID: "login-crash-aaaaaaaa", Agent: "planner", Priority: 2}, body)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := os.WriteFile(path, original, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	// Deliberately not UTC: written as UTC, an attempt has to read back as the same
	// instant rather than the same wall clock in whatever zone the machine is in.
	start := time.Date(2026, 11, 6, 1, 2, 3, 0, time.FixedZone("UTC-6", -6*3600))
	end := start.Add(90 * time.Second)

	if err := recordHistory(path, task.HistoryEntry{
		Agent: "planner", Start: start, End: end, Exit: 0,
	}); err != nil {
		t.Fatalf("recordHistory: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}

	header, got, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}

	// Everything that was there survives; only history grows.
	if header.ID != "login-crash-aaaaaaaa" || header.Agent != "planner" || header.Priority != 2 {
		t.Errorf("header changed: %+v", header)
	}
	if string(got) != string(body) {
		t.Errorf("body changed:\n%q", got)
	}
	if len(header.History) != 1 {
		t.Fatalf("history = %+v, want one entry", header.History)
	}

	entry := header.History[0]
	if entry.Agent != "planner" || entry.Exit != 0 {
		t.Errorf("entry = %+v", entry)
	}
	if !entry.Start.Equal(start) || !entry.End.Equal(end) {
		t.Errorf("times = %v -> %v, want %v -> %v", entry.Start, entry.End, start, end)
	}

	// Flow style, so an attempt is one entry rather than a block of lines.
	if !strings.Contains(string(data), "{agent: planner,") {
		t.Errorf("attempt should be a flow-style entry:\n%s", data)
	}
	// ...and written in UTC: a run that started at 1:02 in UTC-6 is 07:02Z, with no
	// local offset anywhere in the file.
	if !strings.Contains(string(data), "2026-11-06T07:02:03Z") {
		t.Errorf("start should read as 2026-11-06T07:02:03Z:\n%s", data)
	}
	if strings.Contains(string(data), "-06:00") {
		t.Errorf("history should carry no local offset:\n%s", data)
	}

	if err := recordHistory(path, task.HistoryEntry{
		Agent: "reviewer", Start: end, End: end.Add(5 * time.Second), Exit: 1,
	}); err != nil {
		t.Fatalf("recordHistory: %v", err)
	}

	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	header, _, err = task.Parse(data)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}
	if len(header.History) != 2 {
		t.Fatalf("history = %+v, want two entries", header.History)
	}
	if header.History[0].Agent != "planner" || header.History[1].Agent != "reviewer" {
		t.Errorf("attempts out of order: %+v", header.History)
	}
	if header.History[1].Exit != 1 {
		t.Errorf("second attempt exit = %d, want 1", header.History[1].Exit)
	}
}

// A file that arrives as plain markdown, with no frontmatter at all, gains one.
func TestRecordHistoryAddsFrontmatter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "note-11223344.md.wip")
	if err := os.WriteFile(path, []byte("just a note\n"), 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	if err := recordHistory(path, task.HistoryEntry{Agent: "planner", Start: now, End: now, Exit: -1}); err != nil {
		t.Fatalf("recordHistory: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	header, body, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse: %v\n%s", err, data)
	}
	if string(body) != "just a note\n" {
		t.Errorf("body = %q", body)
	}
	if len(header.History) != 1 || header.History[0].Exit != -1 {
		t.Errorf("history = %+v, want one failed attempt", header.History)
	}
}
