// The machine lock.
//
// One file under the config directory is the only thing two orc.ai servers on one
// machine share, so these tests hold it from outside the gate - with their own file
// descriptor and their own flock - and check what the waiter sees, says, and does when
// it has to give up.
package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// theSlot is the counts half of the lock's lines, in the words capacity.slotLine puts
// them in. The lock quotes them rather than counting them itself - it cannot, since it is
// the lock that keeps another server from counting - so these tests hand it a machine with
// room in it and read back the one that checks they arrived.
const theSlot = "coder has 0 up of its 2 and the machine has 1 up of agent.max 4"

// theLockPath is agentsLockPath for a test that has no use for a machine with no config
// directory of any kind.
func theLockPath(t *testing.T) string {
	t.Helper()
	path, err := agentsLockPath()
	if err != nil {
		t.Fatalf("where is this machine's agent lock: %v", err)
	}
	return path
}

// holdLock takes the machine lock the way another server would and writes the line in
// it that says who is holding it. It answers the file, which the test must keep open -
// the lock goes with the descriptor - and its Close releases it.
func holdLock(t *testing.T, line string) *os.File {
	t.Helper()
	path := theLockPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { f.Close() })

	// An abandoned waiter from a moment ago may be letting go right now, which reads
	// as EAGAIN here and is the lock working, not the machine being wedged.
	eventually(t, 2*time.Second, "the lock to be free for a holder to take", func() bool {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		return err == nil
	})
	if err != nil {
		t.Fatalf("take %s: %v", path, err)
	}
	if _, err := f.WriteAt([]byte(line+"\n"), 0); err != nil {
		t.Fatalf("write the holder into %s: %v", path, err)
	}
	return f
}

// TestAgentLockIsTheMachinesOwnFile: the path is under the config directory, so every
// server running as this user waits behind the same one - and XDG_CONFIG_HOME moves it,
// which is how a test keeps out of the real machine's way.
func TestAgentLockIsTheMachinesOwnFile(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got, want := theLockPath(t), filepath.Join("/xdg", "orc.ai", "agents.lock"); got != want {
		t.Errorf("lock path = %q, want %q", got, want)
	}

	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "/home/someone")
	if got, want := theLockPath(t), filepath.Join("/home/someone", ".config", "orc.ai", "agents.lock"); got != want {
		t.Errorf("lock path with no XDG_CONFIG_HOME = %q, want %q", got, want)
	}
}

// TestAgentLockMakesItsOwnDirectory: a machine that has never run an orc.ai server has
// no config subdirectory for the lock to live in, and a lock that cannot be opened is a
// machine that runs nothing.
func TestAgentLockMakesItsOwnDirectory(t *testing.T) {
	oneMachine(t)
	if _, err := os.Stat(theLockPath(t)); !os.IsNotExist(err) {
		t.Fatalf("the lock is already there: %v", err)
	}

	release, ok := lockAgents(context.Background(), 2*time.Second, "one coder container for task first-run-1a4b3c4d", theSlot)
	if !ok {
		t.Fatal("the first lock on a fresh machine was refused")
	}
	if _, err := os.Stat(theLockPath(t)); err != nil {
		t.Errorf("taking the lock left no %s: %v", theLockPath(t), err)
	}
	release()
}

// TestAgentLockKeepsOutAParticularHolderAndSaysWho: the waiter cannot name the server it
// is behind, so the holder's own line is what the give-up repeats. One line, not one per
// attempt: a queue of tickets behind one lock has one reason.
func TestAgentLockKeepsOutAParticularHolderAndSaysWho(t *testing.T) {
	oneMachine(t)
	const holder = "pid 4242 on box-a running /usr/local/bin/orc.ai serve --tickets /srv/tickets"
	holdLock(t, holder)

	out := watchLog(t)
	waiting := "one coder container for task behind-lock-1a4b3c4d"
	release, ok := lockAgents(context.Background(), 60*time.Millisecond, waiting, theSlot)
	if ok {
		release()
		t.Fatal("the lock was taken from under its holder")
	}

	lines := linesWith(out, "gave up waiting for the agent lock")
	if len(lines) != 1 {
		t.Fatalf("give-up lines = %d, want exactly one:\n%s", len(lines), out.String())
	}
	// The holder, what it was waited for, and the counts the caller was working to: the
	// line is the whole answer to "why is nothing running", so it carries the numbers as
	// well as the name.
	for _, want := range []string{holder, waiting, theSlot} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("give-up line = %q, want it to name %q", lines[0], want)
		}
	}

	// The wait was waited out rather than given up on at once, and it said who it was
	// waiting behind while it was still waiting.
	if held := linesWith(out, "capacity: waiting for the agent lock", "held by"); len(held) != 1 {
		t.Errorf("waiting lines = %d, want one naming the holder:\n%s", len(held), out.String())
	} else if !strings.Contains(held[0], theSlot) {
		t.Errorf("waiting line = %q, want the counts the slot is measured against too", held[0])
	}
}

// TestAgentLockTellsItsWaiterWhenTheTakeFails: a blocking flock that comes back an error
// has not been slow - nothing is going to be handed over - and a waiter parked in a
// select would sit out its whole timeout for a verdict that is already in the log. The
// failure is answered at once, with the reason, and no give-up line about a holder.
func TestAgentLockTellsItsWaiterWhenTheTakeFails(t *testing.T) {
	oneMachine(t)
	holdLock(t, "pid 7 on box-a holding the machine lock") // so the non-blocking take is refused

	real := flock
	flock = func(f *os.File, how int) error {
		if how&syscall.LOCK_NB == 0 {
			return syscall.EIO // the blocking take, which is the one that cannot be cancelled
		}
		return real(f, how)
	}
	t.Cleanup(func() { flock = real })

	out := watchLog(t)
	start := time.Now()
	release, ok := lockAgents(context.Background(), 10*time.Second, "one coder container for task wedged-lock-1a4b3c4d", theSlot)
	if ok {
		if release != nil {
			release()
		}
		t.Fatal("the lock was handed over by a flock that was made to fail")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("the waiter waited %s for a take that had already failed, want it back at once", elapsed)
	}
	if got := linesWith(out, "input/output error"); len(got) != 1 {
		t.Errorf("lines with the failure = %d, want the one the syscall gave:\n%s", len(got), out.String())
	}
	// A timeout is the wrong story here: nothing was held for the length of the wait.
	if got := linesWith(out, "gave up waiting for the agent lock"); len(got) != 0 {
		t.Errorf("a failed take was reported as a timeout:\n%s", strings.Join(got, "\n"))
	}
}

// TestAgentLockWaitsForTheHolderAndThenHandsOver: the lock is a queue, not a refusal. The
// holder writes who it is, and the next one finds it free the moment it is let go.
func TestAgentLockWaitsForTheHolderAndThenHandsOver(t *testing.T) {
	oneMachine(t)

	got, ok := lockAgents(context.Background(), 2*time.Second, "the first", theSlot)
	if !ok {
		t.Fatal("the first lock was refused")
	}

	// What the holder wrote is readable by the waiter that comes after it, which is how
	// a person reading the file finds the server to go and talk to.
	data, err := os.ReadFile(theLockPath(t))
	if err != nil {
		t.Fatalf("read %s: %v", theLockPath(t), err)
	}
	if !strings.Contains(string(data), "the first") {
		t.Errorf("the lock file holds %q, want the holder's own line", string(data))
	}

	second := make(chan bool, 1)
	start := time.Now()
	go func() {
		release, ok := lockAgents(context.Background(), 3*time.Second, "the second", theSlot)
		if ok {
			release()
		}
		second <- ok
	}()

	time.Sleep(80 * time.Millisecond)
	select {
	case <-second:
		t.Fatal("the second lock was handed over while the first was still held")
	default:
	}

	got() // the holder lets go
	select {
	case ok := <-second:
		if !ok {
			t.Error("the second waiter gave up on a lock that was released while it waited")
		}
	case <-time.After(3 * time.Second):
		t.Error("the second waiter never got the lock")
	}
	if elapsed := time.Since(start); elapsed < 80*time.Millisecond {
		t.Errorf("the second waiter was handed the lock after %s, want the holder's 80ms waited out", elapsed)
	}
}

// TestAgentLockLetsGoOfALockItsWaiterAlreadyGaveUpOn: the holder releases at the moment
// the waiter's timeout runs out. The lock would be the waiter's for one instant and no
// one is there to hand it back, so the helper hands it back itself - otherwise every
// server on the machine would be locked out by a ticket that stopped asking.
func TestAgentLockLetsGoOfALockItsWaiterAlreadyGaveUpOn(t *testing.T) {
	path := oneMachine(t)

	for range 4 {
		other := holdLock(t, "pid 1 on box-a holding the machine lock")
		release, ok := lockAgents(context.Background(), 10*time.Millisecond, "one coder container for task race-1a4b3c4d", theSlot)
		if ok {
			if release != nil {
				release()
			}
			t.Fatal("the lock was handed to a waiter while its holder was still holding")
		}
		if release != nil {
			t.Fatal("a waiter that gave up was handed a release for a lock it never said it took")
		}
		other.Close() // the holder lets go, possibly just after the waiter stopped asking

		// The file is free for the next taker either way, which is the whole point.
		f, err := os.OpenFile(path, os.O_RDWR, 0o644)
		if err != nil {
			t.Fatalf("open %s: %v", path, err)
		}
		eventually(t, 2*time.Second, "the lock to be free for the next taker", func() bool {
			return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
		})
		f.Close()
	}
}

// TestAgentLockIsReleasedForTheNextServer: the release is not just a close - it clears
// the holder's line, so the next reader is not sent to talk to a server that has gone.
func TestAgentLockIsReleasedForTheNextServer(t *testing.T) {
	oneMachine(t)

	release, ok := lockAgents(context.Background(), 2*time.Second, "the only one", theSlot)
	if !ok {
		t.Fatal("the lock was refused")
	}
	release()

	data, err := os.ReadFile(theLockPath(t))
	if err != nil {
		t.Fatalf("read %s: %v", theLockPath(t), err)
	}
	if strings.Contains(string(data), "the only one") {
		t.Errorf("after the release the lock file still says %q", string(data))
	}

	// And it really is free: the same test process can take it again on a fresh
	// descriptor, which a held flock would refuse.
	f, err := os.OpenFile(theLockPath(t), os.O_RDWR, 0o644)
	if err != nil {
		t.Fatalf("open %s: %v", theLockPath(t), err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Errorf("the lock was still held after its release: %v", err)
	}
}

// TestAgentLockGivesUpWithItsWaiter: a scan whose context is cancelled stops waiting for
// the lock rather than queueing a slot for a tick that no longer exists.
func TestAgentLockGivesUpWithItsWaiter(t *testing.T) {
	oneMachine(t)
	holdLock(t, "pid 2 on box-a holding the machine lock")

	ctx, cancel := context.WithCancel(context.Background())
	gaveUp := make(chan bool, 1)
	go func() {
		release, ok := lockAgents(ctx, 10*time.Second, "one coder container for task cancelled-1a4b3c4d", theSlot)
		if ok {
			release()
		}
		gaveUp <- ok
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case ok := <-gaveUp:
		if ok {
			t.Error("a cancelled scan was handed a lock it cannot use")
		}
	case <-time.After(3 * time.Second):
		t.Error("the waiter did not stop when its scan was cancelled")
	}
}

// TestAgentLockOverwritesANoteItsHolderLeftBehind: a server that died holding the lock
// leaves its note in the file, and the note written over it is shorter. Read after the
// take, the file says who is in there now and nothing of the one that died in there.
func TestAgentLockOverwritesANoteItsHolderLeftBehind(t *testing.T) {
	oneMachine(t)
	path := theLockPath(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	stale := "pid 99999 in /a/project/whose/name/goes/on/a/while, holding it for a run that will never come back, since 2020-01-01T00:00:00Z\n"
	if err := os.WriteFile(path, []byte(stale), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}

	release, ok := lockAgents(context.Background(), 2*time.Second, "one coder container for task note-1a4b3c4d", theSlot)
	if !ok {
		t.Fatal("the lock was refused")
	}
	data, err := os.ReadFile(theLockPath(t))
	if err != nil {
		t.Fatalf("read %s: %v", theLockPath(t), err)
	}
	if strings.Contains(string(data), "never come back") {
		t.Errorf("the dead server's note is still readable under the new one: %q", string(data))
	}
	if !strings.Contains(string(data), "one coder container for task note-1a4b3c4d") {
		t.Errorf("the lock does not say what it is held for now: %q", string(data))
	}
	release()
}
