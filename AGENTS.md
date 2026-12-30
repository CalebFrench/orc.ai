# orc.ai

Go MCP server plus a mailbox watcher that runs `pi` agents in Docker against tasks it
finds in `tickets/`. The module lives in `src/`.

## Which config a command reads

A project is a directory holding a `config.yaml`. The commands that work on one project
(`task`, `approve`, `complete`, `watch`, `status`) read the machine's file -
`~/.config/orc.ai/config.yaml`, or whatever `-config` names - and that project's
`config.yaml` over it, with the project's directory as the base for every relative path in
either. The project is the directory the command was run in, or the one `-C` names; a task
reference resolves inside it, and `<project>:<ref>` is the only way to name another
project's ticket.

A directory holding no `config.yaml` is no project, and the two ways of getting there are
answered differently on purpose: `-C` pointed at one is refused, because `-C` promises a
project, while a command run in one works on the tickets under that directory, which is what
a mailbox with no project's config over it has always been. Neither reads `server.projects`
as the project underfoot; the list is what `<project>:<ref>`, `status -all` and `serve` use.
A name is the base name of the project's directory through every symlink, so two projects
with one directory name cannot be told apart by name - the refusal says so, and `-C <dir>`
is the way to pick one.

`serve`, and `project add|remove|list|solo`, are about the machine: none of them offers `-C`,
and none reads the working directory as a project. A server comes up on the built-in
defaults plus the machine's file and reads no `./config.yaml` at all: the directory it was
started in is where a person happened to stand, and a process that runs for days cannot take
its idea of what is running from that.

What a server does read is every directory in `server.projects`. One server watches them all
on the one port the machine's file names, reading each project's `config.yaml` over the
machine's - which is why `agent.logDir` and the two `docker.mounts` in this repository's
`config.yaml` are what the runs of this checkout get, and nothing of that has to be copied into
`~/.config/orc.ai/config.yaml`: a project's file applies whole over the machine's, so a setting
written there would be the whole machine's version of it, hanging under every project on the list
rather than under this checkout alone. Each project gets its own mailbox watcher, its own set of
agent gates, and its own `mcp.json` and `models.json` written into its own agent directory, so
a run of a project reaches this process and finds its own ticket.

What a project's own gates change is whose runs it waits behind: one project's runs no longer
queue behind the slots another project's runs are holding. They do not change what the numbers
mean. `agents.<name>.max` is enforced from that agent's containers machine-wide as well as by
the gates, because a container carries no label saying which project started it, so two projects
that both say `coder: 2` get two coder containers between them rather than two each; and
`agent.max` stays the machine's cap, likewise counted from the containers. Splitting
`agents.<name>.max` per project is the ticket after this one.

Which project takes the next free slot is the server's rotation, and it is memory: one cursor over
the queues it watches, pointing at the project that gets first pick, moved to the one behind by a
project that claims a ticket. Two things are not turns: a queue with nothing claimable in it is not
in the running at all, because asking an empty queue whether it is empty spends nothing, and an
attempt that claimed nothing moves the cursor nowhere. A queue whose own tickets could not start -
its agents full, a dependency unfinished, a plan that will not build - is set aside for the rest of
the round, because one project's trouble is no reason for another to wait; a poll the machine itself
refused, at `agent.max` or with containers it could not count, is not set aside, because that answer
is the same for every queue and the pick should stay with whoever is holding it. A project that comes
off the machine's list leaves the rotation when its claims stop, along with its loop: its mailbox is
left exactly as it stands, so its queue looks claimable for ever to a rotation that will never ask it
again, and a queue that looks claimable and is never asked is a first pick that never passes - the
round cannot close over it, and every project still being polled waits behind a mailbox nobody reads.

`orc.ai project solo <name>` puts one queue in front of the cursor: the others take no new claims
while it runs, and it ends by itself, with a line in the log, when that project's own scan finds
nothing left to start from. Two things answer that, because two things are meant by it: a queue with
not one bare task file in it, which a listing says and no walk is spent on, and a queue whose files
a scan went over and started nothing from and could not see starting by themselves - a dependency
parked in `blocked/`, which nothing watches, frontmatter nothing can read, a run that was refused. A
chain of tickets is read to its end, because a ticket whose dependency is still in the queue is only
as startable as that dependency is, and a queue that stops at a link nothing can start stops there
for good. The line in the log names the ticket in the second case, and the end of a chain rather than
the ticket at the front of it, because the queue was not empty and saying it was is no use to the
person who has to go and look. A queue whose tickets wait on an agent's slot, or on a save still
landing, is a queue still working, and the solo waits on that; what ends a solo is a ticket waiting
on a person, never one waiting on the machine. `solo off` ends it sooner, and setting a solo over a
solo ends the first of them, with a line saying which gave way. Solo decides who claims next and
nothing else, so runs already going in other projects go on going, and a run in flight is not what
the solo waits for either. A name not on the list is refused, and so is a project the server is
holding but not polling, because a solo ends when that queue says it has nothing left to claim and a
queue with no loop never says; a project's directory is the spelling that tells two projects of one
name apart, and it is the list with every directory once, on both ends, that a name is read
against. A solo naming a project that comes off the list ends at the moment the project does, with the
reason in the log, because what ends a solo is that queue's own scan saying it has run out and a queue
with no loop runs no scan; left on, it would hold the machine with nothing left to end it. None of this is in a config file and a restart forgets it, which is why `project list` and
`status` ask the running server over loopback - one line when solo is on, and the report they gave
before, line for line, when it is off or nothing answers.

A project that will not load is a warning naming it and the fault, and never a server that stops.
At startup that means the project is not watched and the rest of the list is; the entry stays on
the server's list with its fault on it, which is what the next reload re-reads and what
`project list`, `status -all` and the report of a project `status` names print with a `!` in front of
the path. The two reports say the fault under the path, in one of two voices: `cannot be read` is the
project's own file, and `not served` is the machine's whole list - the voice of a set-level fault,
which is found before that file is opened and is said however well the file reads. Two of the faults
are about the set rather than about one project - two listed directories with one name, and two projects
naming one `docker.agentDir` or one `agent.logDir` - and they are decided by one walk in the order
the list is written, so the project that names a directory first keeps it and the later one is
refused. `status -all` prints the project under foot first, which is a report's order and not the
file's, so it asks those two questions of the file's. A project's own file failing to reload is a
fault in the report and nothing more: it keeps serving the config it loaded with, along with the
runs it started under it, still watched and still claimed from, and its file is read again at the
next reload.

`project add` walks the list it has just written and warns, on stderr and with exit code 0, about
every entry the machine cannot serve - the added one included, since a project is added to a machine
and not to itself, and the two faults that are about the set can only be decided once the new entry is
on the list. What it keeps quiet about is a fault of the added entry's *own file*: `add` makes a
project's three mailbox directories and writes no `config.yaml`, so the directory most likely to come
back unread is the one just added, and `!` on a report means the machine refused a project rather than
that a file has not been written yet. A set-level fault on that same entry - a name another listed
project already has - is said, and it is decided before that entry's file is opened, so "no config in
hand" is not what tells the two apart.

A project that comes off the list stops claiming: nothing more is started under it, its mailbox is
left exactly where it stands, and its loop ends when the last run this process claimed for it is
over. Runs already going are not this server's to stop, and nothing of the project is deleted -
tickets, worktrees, branches and logs stay where they are, which is what `project remove` says of
what it leaves. A run a previous server claimed is invisible to that count, so a project with only
such a run up ends at once; its submissions still find their tickets, because the entry stays on the
server's list while it has runs to place.

While a run of a removed project is up, the directories it named - `docker.agentDir` and
`agent.logDir`, and the directory's own name - stay claimed against the rest of the list, because
that run's container is mounting files written there and a newcomer given one of them would have its
agent files rewritten under something that is reading them; a newcomer that names one is refused in
the same reload. A removal with nothing of its own running holds nothing, and gives all three up. The
claim exists for the container and not for the entry, and a claim kept past the last run would refuse
a newcomer with a sentence telling the person to take the other project off the list with
`orc.ai project remove` - which they have done, and which now appears not to have worked. What a
settled removal does keep is its entry: it is what a submission from a run that was already away is
placed by, and what the next reload re-reads. A run a previous server claimed is invisible to that
count too, so a project with only such a run up hands its directories over as it comes off the list;
what can be overwritten then is a run's agent files after that run has read them, which is the
narrower of the two harms and the one with no other remedy.

Putting the directory back on the list is the way back: the same entry is claimed from again.

## The second door: the operator endpoint

`server.port` is the port runs reach: the MCP server there offers the one tool a run has,
`SubmitResults`, to whatever presents the run id its own generated `mcp.json` was written
with. `server.operatorPort`, when the machine's file sets it, is a second MCP listener on the
same process for a person's own client. It is a port of its own and not `mcp` on the first one
because the two prove who they are talking to in different ways - a run by the id that came out
of a claim, a person by a bearer token - and one mux cannot require each request to carry one
of two proofs; and because `status`, `complete` and `project add` on the port every container
can already reach is the machine's whole command set, offered twice, behind a door most of its
traffic has already walked through.

It speaks MCP rather than a line protocol because the thing on the other end is already an MCP
client, and a server with eleven named tools and a schema each is a smaller thing to hold than
a socket, a framing rule, an idempotency story and an auth handshake of our own devising.

`server.operatorTokenFile` names the file holding the one bearer token it accepts: mode `0600`,
absolute, read on every request - so rewriting the file rotates the key and replacing it
revokes the old one, with no restart and with no second copy of the secret living in a config
the reports print. A relative path, one standing inside a directory a run can reach (every
project on the list, the worktrees, the log directory, the agent directory), and a half
endpoint - a port with no file, a file with no port, or one port named for both doors - are
refused at load. Whether the file is a usable key is asked of the file rather than of the
config, and the first asking is when the listener opens: a file that is missing, not regular,
group- or world-readable, or holding anything but one token line refuses the startup outright,
and the same question is asked again on every request - so a file that goes loose or is taken
away mid-run closes the door without a restart, while the run-facing port keeps answering. A
`docker.mounts` source is deliberately not among the guarded directories: the guard lists the
directories a run reaches by being a run on this machine, while a mount is a line the operator
wrote saying what goes into the container, and a machine that mounts the token's own directory
has written its own leak rather than missed one this check could catch. No operator tool takes
a path below `server.projects` as an argument - each takes a project and a reference, and
every file it opens is one the project's own layout names - so the ring around `project add`
is the only place on this surface where a path a caller invented is opened, and that one goes
through the same `server.projectsRoots` gate the command line does.

Neither the token's value nor the file's path is ever handed downward: both are the machine's,
a project's file naming either is refused, and both are stripped from a project's config before
a run is planned from it, so they cannot reach a container's environment, mounts, prompt, or
the `mcp.json` and `models.json` written for it. A test plans a run of every agent of every
listed project and reads those files to hold that.

The eleven tools are `status`, `task_new`, `task_show`, `approve`, `task_send`, `task_cancel`,
`complete`, `task_remove`, `watch`, `project_list` and `project_add`. Each takes the project it
means by name, by absolute directory, or by a path written from the home directory - there is no
shell on this side to expand a `~`, so the tool does it, the way the machine expands one in every
path a person writes by hand. A project that is not on `server.projects` is refused with the list
it checked - the caller has no shell to run `project list` in. Each answers in
prose a person can read on a phone, with the outcome of a completion in its first line, and a
`watch` that reaches its timeout says the ticket is still running rather than that anything
failed. What is not there is deliberate: `task rename` needs a terminal, and `project solo` and
`project remove` move the machine under a person who is not standing at one.

## Building and testing without writing to the tree

Whether your run can write here depends on which agent you are, so check before you rely
on it: `touch .wtest` in the project root, or look at `mount` for the /work line.

The Go commands in this module - `go build`, `go vet`, `go test`, `-race` included -
write nothing to the tree as long as:

  - the build cache is writable (`GOCACHE`, default `$HOME/.cache/go-build`)
  - `TMPDIR` is writable, since test binaries and `-race` artifacts are built there
  - `go.mod` and `go.sum` already cover every import, so nothing gets resolved mid-run

A change is handed back only when those commands pass, run from `src/`: `go build ./...`,
`go vet ./...`, `gofmt -l .` (which must print nothing) and `go test ./...`. The commit agent
runs them, and so does the gate that runs after a merge, which is these four written as
`checks.run` in `config.yaml` - so a tree that fails them here fails again later with less to
go on. That block, and not this paragraph, is what says what a completion checks; changing
the gate means editing it.

The exceptions are the commands that rewrite files: `gofmt -w`, `go mod tidy`, `go get`.
If one of those is what you need and the tree will not take the write, say so in your
results. A copy somewhere else is fine as scratch, but it is deleted when the run ends, so
it is not a way to hand anything back.

The suite must not depend on ambient git variables. An agent container exports
`GIT_DIR`, `GIT_WORK_TREE` and `GIT_INDEX_FILE`, and `go test ./...` inherits them:
a test that builds a repository has to set up its own environment, the way
`gitEnv` in `src/git_test.go` does (and `TestMain` unsets the three for the whole
binary). Do not reach for `os.Environ()` in a helper that shells out to git and
assume it is clean - `TestSuitePassesUnderAmbientGitEnv` fails if the suite ever
does.

## What a completion checks

`orc.ai complete` merges a finished ticket's branch into `main` and then runs the project's
own check on the merged tree: `checks.run` in this project's `config.yaml`, one shell script,
with the first non-zero exit failing the completion. A project that has written no
`checks.run` - or one written empty - is refused *before* anything is merged, with the setting
and the file named, because a merge nobody checked must not look like a merge that passed.
A check that cannot run, because no docker daemon answers or the image is not there, is
refused in the same place for the same reason.

It runs in a container made from `checks.image`, or `docker.image` when that is unset, with
the repository mounted read-only at `/work` and `HOME`, `GOCACHE` and `TMPDIR` under `/tmp`,
so the script starts at the repository's root rather than at `docker.workDir`, the host needs
no toolchain of its own, and nothing the check builds can land in the tree - which is why
there is no snapshot of the tree to take back afterwards. When the script fails, `main` goes
back to its pre-merge commit and the whole of the script's output goes into the refusal.

Nothing about the language is hardcoded: a Go project writes the go commands, a Python or
Rust or Node project writes its own. `sh -e` stops at the first command that fails, so a
script that wants every failure named in one run has to collect them itself.

## devenv lives on the host, not in the container

The host runs this project through devenv, so you may see `devenv shell go test ./...` in
notes and ticket history. There is no devenv where an agent runs: the image is Alpine with
`go`, `git` and `npm` from apk, plus pi from npm, built from `Dockerfile`. Run the tools
directly.

`devenv.nix` is still worth a look when you want to know what version of something the
project expects - it is a reference, not a description of your environment. What is
actually installed where you are standing is what `Dockerfile` says, and when the two
disagree the container is the one you are in.
