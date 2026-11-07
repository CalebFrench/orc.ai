# orc.ai

Go MCP server plus a mailbox watcher that runs `pi` agents in Docker against tasks it
finds in `tickets/`. The module lives in `src/`.

## Building and testing without writing to the tree

Whether your run can write here depends on which agent you are, so check before you rely
on it: `touch .wtest` in the project root, or look at `mount` for the /work line.

The Go commands in this module - `go build`, `go vet`, `go test`, `-race` included -
write nothing to the tree as long as:

  - the build cache is writable (`GOCACHE`, default `$HOME/.cache/go-build`)
  - `TMPDIR` is writable, since test binaries and `-race` artifacts are built there
  - `go.mod` and `go.sum` already cover every import, so nothing gets resolved mid-run

The exceptions are the commands that rewrite files: `gofmt -w`, `go mod tidy`, `go get`.
If one of those is what you need and the tree will not take the write, say so in your
results. A copy somewhere else is fine as scratch, but it is deleted when the run ends, so
it is not a way to hand anything back.

## devenv lives on the host, not in the container

The host runs this project through devenv, so you may see `devenv shell go test ./...` in
notes and ticket history. There is no devenv where an agent runs: the image is Alpine with
`go`, `git` and `npm` from apk, plus pi from npm, built from `Dockerfile`. Run the tools
directly.

`devenv.nix` is still worth a look when you want to know what version of something the
project expects - it is a reference, not a description of your environment. What is
actually installed where you are standing is what `Dockerfile` says, and when the two
disagree the container is the one you are in.
