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

`serve`, and `project add|remove|list`, are about the machine: none of them offers `-C`,
and none reads the working directory as a project. A server comes up on the built-in
defaults plus the machine's file and reads no `./config.yaml` at all. That costs this
checkout something today: `agent.logDir` and the two `docker.mounts` in this repository's
`config.yaml` are settings the runs a server starts need, so until the ticket that makes a
server read each project in `server.projects` lands, they have to be in
`~/.config/orc.ai/config.yaml` for `orc.ai serve` to work from here.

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
runs the same four, and so does `orc.ai complete` after it merges, so a tree that fails them
here fails again later with less to go on.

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

## devenv lives on the host, not in the container

The host runs this project through devenv, so you may see `devenv shell go test ./...` in
notes and ticket history. There is no devenv where an agent runs: the image is Alpine with
`go`, `git` and `npm` from apk, plus pi from npm, built from `Dockerfile`. Run the tools
directly.

`devenv.nix` is still worth a look when you want to know what version of something the
project expects - it is a reference, not a description of your environment. What is
actually installed where you are standing is what `Dockerfile` says, and when the two
disagree the container is the one you are in.
