package main

// agentslock.go is the one lock every orc.ai server on this machine contends on
// before it reserves a container slot, and the note in the lock file naming whoever
// holds it.
//
// A server's own agent gates count only its own runs, and every server has its own
// mailbox to watch. What servers share is this file and the docker daemon, so the
// machine's limits are counted from the daemon and reserved under this lock: one
// lock file at one path, wherever a server happened to be started from, and not one
// per project.

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// agentsLockName is the lock file inside the machine's own config directory, next
// to the config.yaml those same servers already read.
const agentsLockName = "agents.lock"

// agentsLockPath is that file: $XDG_CONFIG_HOME/orc.ai/agents.lock, which is
// ~/.config/orc.ai/agents.lock unless XDG_CONFIG_HOME says otherwise. It is the
// same layering globalConfigPath reads, so the whole machine reserves on one file
// however many projects a person runs servers for - which is the point of it, and
// the reason it is not beside the mailbox.
func agentsLockPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("no config directory to hold %s: %v", agentsLockName, err)
	}
	return filepath.Join(dir, "orc.ai", agentsLockName), nil
}

// lockAgents takes the machine lock for the length of one count-and-create, and
// hands back the release. waiting says what the caller is waiting the lock for, in
// the lines that say so.
//
// counts is what this scan counted, in the words capacity.slotLine puts together, and
// goes into the two lines a person reads to answer "why is nothing running": the one
// saying this server is behind another, and the one saying it gave up. A server that
// does not hold the lock cannot take the count that decides, so the numbers are the
// scan's, which is what this server believed the moment it came looking for a slot.
//
// It tries non-blocking first, because the ordinary case has no competition and
// should not wait for anything. Contended, it says who holds it and then waits: an
// ordinary holder is counting the daemon and creating one container.
//
// A waiter that has waited this agent's whole run timeout gives up, once, naming the
// holder and what it was waiting for. That is an alarm and not a schedule: a holder
// that keeps the lock for a whole run timeout is wedged, and a run that had to wait
// that long was not going to start anyway.
//
// Worth saying out loud what waits on this wait: a reservation is made on the polling
// goroutine, so a tick queueing here is also the tick that would have applied a
// reload, rotated the config snapshot and started the other agents' runs - the whole
// server idles behind the lock, not just the ticket that needs it. That is affordable
// because the critical section is a count and a create, each with a deadline of its own
// (daemonCallTimeout): a healthy holder is gone in two round trips, and a holder whose
// daemon has stopped answering hands the lock back within two of those deadlines rather
// than sitting on it for the run timeout this wait is given - an hour, unless the config
// for that agent says otherwise. The timeout is the alarm for the holder that cannot even
// do that.
//
// The same goroutine carries one more unbounded stretch, and it is worth knowing about
// now that the ticket is planned before it is claimed: mailbox.planRun makes the task's
// worktree - git rev-parse, git worktree add - and renders the prompt out on the poll,
// before the reservation and so before the lock. Those are host commands with no deadline
// of their own, where both daemon calls in the critical section now have one. The tree has
// to exist before a claim can be withheld from a task that has no room, so this is the
// trade the design makes, but it means a git command that hangs idles the server the same
// way a contended lock does.
//
// A blocking flock cannot be cancelled, so a waiting goroutine takes the lock even
// after its caller gave up. The hand-off below is what keeps such a lock from
// landing in nobody's hands.
func lockAgents(ctx context.Context, timeout time.Duration, waiting, counts string) (release func(), ok bool) {
	path, err := agentsLockPath()
	if err != nil {
		log.Printf("capacity: %v", err)
		return nil, false
	}
	// The directory first: a machine that has never run an orc.ai server has no
	// orc.ai directory, and a lock nobody can open is a machine that runs nothing.
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		log.Printf("capacity: cannot make the config directory %s for the agent lock: %v", dir, err)
		return nil, false
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		log.Printf("capacity: cannot open the agent lock %s: %v", path, err)
		return nil, false
	}

	// The lock call this reserve is made with, read once here rather than at each use:
	// the goroutine below outlives this function on the path where its caller gave up, and
	// a package variable it went on reading after the fact would be a race with whatever
	// the next caller swapped in. Production has one value for it; tests have several.
	take := flock

	if err := take(f, syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		return held(f, waiting, take), true
	}

	// Contended. Say whose it is before waiting, since the one thing a waiter
	// cannot tell from the outside is who it is behind, and say the counts it is
	// waiting on a slot for, since "why is nothing running" wants one line.
	log.Printf("capacity: waiting for the agent lock, held by %s, for %s; %s", holder(path), waiting, counts)

	// The hand-off. Exactly one of this goroutine and the caller gets to say what
	// happens to a lock the syscall takes: the winner keeps it, the loser puts it
	// back. Without that, a lock arriving in the same moment the caller gave up
	// would be held by a process that had already stopped asking.
	got := make(chan struct{})
	// lost is the syscall failing outright - not the lock being slow, never coming - so
	// that the waiter hears about it now instead of sitting out a timeout for an answer
	// that is already in the log.
	lost := make(chan struct{})
	var settled atomic.Bool
	go func() {
		// The descriptor is this goroutine's to close on every path but the one where
		// it hands the lock over: closing it earlier would drop a lock the syscall has
		// not been given back yet.
		if err := take(f, syscall.LOCK_EX); err != nil {
			f.Close()
			log.Printf("capacity: agent lock %s: %v", path, err)
			close(lost)
			return
		}
		if !settled.CompareAndSwap(false, true) {
			take(f, syscall.LOCK_UN)
			f.Close()
			return
		}
		close(got) // the caller holds it now, descriptor and all
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-got:
		return held(f, waiting, take), true

	case <-lost:
		// Nothing was locked and the descriptor is closed, so there is neither a lock
		// to hand back nor a reason to keep waiting. The reason is logged above.
		return nil, false

	case <-timer.C:
		// The lock may have arrived with the deadline, in which case it is ours and
		// we are finished with it: hand it straight back.
		if !settled.CompareAndSwap(false, true) {
			take(f, syscall.LOCK_UN)
			f.Close()
		}
		log.Printf("capacity: gave up waiting for the agent lock after %s: still held by %s, waiting for %s; %s. Nothing was reserved and nothing was claimed.",
			timeout, holder(path), waiting, counts)
		return nil, false

	case <-ctx.Done():
		if !settled.CompareAndSwap(false, true) {
			take(f, syscall.LOCK_UN)
			f.Close()
		}
		log.Printf("capacity: stopped waiting for the agent lock, held by %s, waiting for %s: the server is stopping",
			holder(path), waiting)
		return nil, false
	}
}

// flockCall is one flock: the file and what to do with it.
type flockCall func(f *os.File, how int) error

// flock is the machine's lock call, named for how it reads at the call site. A var so
// that a test can make the blocking take fail outright and check whether its waiter is
// told; the production call is one syscall and nothing more. A caller reads it once and
// keeps what it read - see lockAgents - so that a swap mid-flight reaches the calls after
// it and not a goroutine still waiting on a lock from before.
var flock flockCall = func(f *os.File, how int) error { return syscall.Flock(int(f.Fd()), how) }

// held says this process has the lock now: it signs the file for the next server to
// read and hands back the release, which is safe to reach for twice - a run that
// ended and a caller that gave up should both be able to hand the lock back without
// arguing about who got there first.
//
// take is the lock call this holder is on, from the caller that found the lock: the
// release may be reached for from another goroutine long after that call returned, and
// it unlocks with the same call rather than whatever the package holds by then.
func held(f *os.File, waiting string, take flockCall) func() {
	noteHolder(f, waiting)
	var once sync.Once
	return func() {
		once.Do(func() {
			// Emptied on the way out: a lock file still naming a server that let go of
			// it sends the next waiter after the wrong person.
			f.Truncate(0)
			f.Seek(0, 0)
			take(f, syscall.LOCK_UN)
			f.Close()
		})
	}
}

// noteHolder writes who has the lock: this process, the directory its server was
// started in - which is the project it is watching - what it went in for, and since
// when. The file is the only place that record can live, since the servers share
// nothing else, and it is written under the lock so that two of them cannot both
// sign it.
func noteHolder(f *os.File, waiting string) {
	dir, err := os.Getwd()
	if err != nil {
		dir = "a working directory nobody can read"
	}
	// Over rather than after: a server that died holding the lock left its note in the
	// file, and writing a shorter one at the current offset would leave the tail of the
	// old name readable under the new one.
	f.Truncate(0)
	f.Seek(0, 0)
	// A note nobody can read changes nothing about the lock, so its failure goes
	// unremarked: this is a name in someone else's log line, not a reservation.
	f.Write([]byte(fmt.Sprintf("pid %d in %s, holding it for %s, since %s\n",
		os.Getpid(), dir, waiting, time.Now().Format(time.RFC3339))))
}

// holder is who the lock file says holds it, or a sentence saying nobody did. It is
// a courtesy and not a guarantee: flock keeps no such record, and a server that died
// holding the lock leaves its own name behind it. It is read and never trusted.
func holder(path string) string {
	data, err := os.ReadFile(path)
	if err != nil || len(strings.TrimSpace(string(data))) == 0 {
		return "nobody, or a server that died holding it"
	}
	return strings.TrimSpace(string(data))
}
