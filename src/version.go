package main

// version and buildDate are the two facts about a deployed binary that its source tree
// cannot answer, and both are placeholders here: scripts/build replaces them at link time
// with -X, one from `git describe --always --dirty` and one from the clock. An unstamped
// build - a plain `go build`, a test binary, whatever an editor ran - therefore answers
// "dev", which is the truth about it rather than a wrong number.
//
// They exist because a deployed orc.ai had nothing to ask it. /opt/orc.ai/orc.ai sat on this
// box answering `status` correctly with no way to say which commit was in it, so the only
// evidence of what a running server held was the file's mtime - which is how a host can be
// months behind its own repository while looking perfectly healthy. The commit is the answer,
// and `--dirty` is part of it: a stamp that describes a tree with uncommitted edits as though
// it were that commit is worse than no stamp, because it is trusted.
var (
	version   = "dev"
	buildDate = "unset"
)

// versionLine is the one spelling of the answer, shared by the `version` command and the
// line the server logs as it comes up, so the log and the binary on disk say the same thing
// in the same words - the log is what tells you which build was serving at three in the
// morning, and it should be readable against `git log` without a translation step.
func versionLine() string {
	return "orc.ai " + version + ", built " + buildDate
}
