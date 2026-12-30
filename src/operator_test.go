// The operator endpoint's tests: what the port answers, who it answers, and what it
// never hands to a run.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/CalebFrench/docker"
	"github.com/CalebFrench/task"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"go.yaml.in/yaml/v4"
)

// opFixture is a machine with two projects on its list, the operator endpoint switched on,
// and both project directories real git repositories - so the tools that merge and remove
// can be driven through their real command paths rather than stand-ins for them.
type opFixture struct {
	root        string
	alpha, beta string
	machineFile string
	tokenFile   string
	token       string
	side        *configHolder
	tools       *operatorTools
}

// The project every opFixture project is: its own tickets, its own trees, an agent to send
// work to, and a check that passes. The operator endpoint's two settings are deliberately
// absent - they are the machine's, and a project that wrote one would be refused outright.
//
// The log directory is each project's own rather than one the fixture shares: two listed
// projects naming one agent.logDir is a fault of the machine's set, so a fixture that
// shared the directory would leave every list this file prints carrying a fault no test
// asked for - and a test that tolerated that would tolerate the real ones too. The share
// is made on purpose where a fault of the set is the subject, in its own test.
const opProjectConfig = `docker:
  image: ` + defaultProjectImage + `
  workDir: .
  agentDir: ./orc-agent
git:
  worktreeDir: ../worktrees
agent:
  logDir: ./logs
checks:
  run: exit 0
agents:
  coder:
    provider: anthropic
    model: claude-test
    max: 2
  review:
    provider: anthropic
    model: claude-test
    max: 1
mailbox:
  blocked: ./tickets/blocked
  active: ./tickets/active
  complete: ./tickets/complete
`

func newOpFixture(t *testing.T) *opFixture {
	t.Helper()

	root := t.TempDir()
	f := &opFixture{root: root, alpha: filepath.Join(root, "alpha"), beta: filepath.Join(root, "beta")}

	// The key stands in a directory of its own. Pointed at a project, a worktree, a log
	// directory or an agent directory, the machine's file would not load at all - which is
	// the config test below, and the reason this one has to put the file somewhere else.
	f.tokenFile = filepath.Join(t.TempDir(), "operator.token")
	f.token = "0f1e2d3c4b5a69788769a5b4c3d2e1f0"
	if err := os.WriteFile(f.tokenFile, []byte(f.token+"\n"), operatorTokenPerm); err != nil {
		t.Fatalf("write the token: %v", err)
	}

	for _, dir := range []string{f.alpha, f.beta} {
		for _, name := range []string{"blocked", "active", "complete"} {
			if err := os.MkdirAll(filepath.Join(dir, "tickets", name), 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, projectConfigName), []byte(opProjectConfig), 0o600); err != nil {
			t.Fatalf("write %s: %v", filepath.Join(dir, projectConfigName), err)
		}
		gitRepo(t, dir)
		commitTree(t, dir)
	}

	f.machineFile = writeGlobal(t, fmt.Sprintf(
		"server:\n  port: 18765\n  operatorPort: 18766\n  operatorTokenFile: %s\n"+
			"  projectsRoots:\n    - %s\n  projects:\n    - %s\n    - %s\n",
		f.tokenFile, root, f.alpha, f.beta))

	cfg, err := serveConfig(f.machineFile)
	if err != nil {
		t.Fatalf("serveConfig: %v", err)
	}
	if cfg.Server.OperatorPort != 18766 || cfg.Server.OperatorTokenFile != f.tokenFile {
		t.Fatalf("the machine's file did not carry the endpoint: port %d, token %q", cfg.Server.OperatorPort, cfg.Server.OperatorTokenFile)
	}

	// The machine's own holder, because that is what the port is mounted on: the project
	// list and the token path come out of the live config, and the one tool that changes the
	// list goes through this holder's reload.
	f.side = newServerConfigHolder(f.machineFile, cfg)
	f.tools = newOperatorTools(f.side, f.machineFile)

	for _, kv := range [][2]string{
		{"GIT_AUTHOR_NAME", "orc"}, {"GIT_AUTHOR_EMAIL", "orc@example.com"},
		{"GIT_COMMITTER_NAME", "orc"}, {"GIT_COMMITTER_EMAIL", "orc@example.com"},
	} {
		t.Setenv(kv[0], kv[1])
	}
	return f
}

// commitTree commits everything in a fixture repository, so the project's own config.yaml is
// part of main rather than an uncommitted file - and a completion, which refuses a dirty
// tree before it merges anything, sees a clean one.
func commitTree(t *testing.T, dir string) {
	t.Helper()
	env := gitEnv()
	for _, args := range [][]string{{"-C", dir, "add", "-A"}, {"-C", dir, "commit", "-m", "project", "--allow-empty"}} {
		cmd := exec.Command("git", args...)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, out)
		}
	}
}

// openAlpha is alpha's config, for the assertions and fixtures that need the same one the
// tools open.
func (f *opFixture) openAlpha(t *testing.T) *OrcAiConfig {
	t.Helper()
	proj, err := openProject(f.machineFile, f.alpha, projectConfigRequired)
	if err != nil {
		t.Fatalf("openProject alpha: %v", err)
	}
	return proj.cfg
}

// toolSession is a client wired straight to an MCP server, with no socket between them: the
// tool surface and the handlers are what is under test, and a port would only add a port to
// the things that can go wrong.
func toolSession(t *testing.T, srv *mcp.Server) *mcp.ClientSession {
	t.Helper()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, serverT, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })

	cli := mcp.NewClient(&mcp.Implementation{Name: "orc.ai-operator-test", Version: "test"}, nil)
	cs, err := cli.Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}

// toolNames is a server's tool surface as a sorted list of names.
func toolNames(t *testing.T, srv *mcp.Server) []string {
	t.Helper()
	res, err := toolSession(t, srv).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names
}

// opCall runs one operator tool the way a caller does - by name, with arguments, over the
// wire - and hands back the prose it answered with and whether that prose was a refusal.
func opCall(t *testing.T, tools *operatorTools, name string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := toolSession(t, newOperatorMCPServer(tools)).CallTool(context.Background(),
		&mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("call %s: %v", name, err)
	}
	var text string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	if text == "" {
		t.Fatalf("%s answered with no text at all: %+v", name, res)
	}
	return text, res.IsError
}

// wantRefusal is the assertion every refusal test makes: the tool said no, and said it in
// words, and those words contain what the caller needs in order to do better next time.
func wantRefusal(t *testing.T, name string, text string, refused bool, want ...string) {
	t.Helper()
	if !refused {
		t.Errorf("%s answered %q as a success, want a refusal", name, text)
	}
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s refused with %q, want it to say %q", name, text, w)
		}
	}
}

// wantSaid is the same for the answers that are not refusals.
func wantSaid(t *testing.T, name string, text string, refused bool, want ...string) {
	t.Helper()
	if refused {
		t.Errorf("%s refused: %q", name, text)
	}
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("%s answered %q, want it to say %q", name, text, w)
		}
	}
}

// The two surfaces, and the boundary between them. The agent's list is the one thing a run
// can do; the operator's is the machine's own commands. Neither is allowed to grow into the
// other by accident, which is what these two read.
func TestAgentEndpointStillOffersOnlySubmitResults(t *testing.T) {
	names := toolNames(t, newAgentServer(func(string) (*OrcAiConfig, error) {
		return nil, errors.New("no run in this test")
	}, "0123456789ab", newSubmissions()))

	if len(names) != 1 || names[0] != "SubmitResults" {
		t.Errorf("the run-facing server offers %v, want exactly [SubmitResults]", names)
	}
}

func TestOperatorEndpointOffersExactlyTheElevenTools(t *testing.T) {
	f := newOpFixture(t)
	got := toolNames(t, newOperatorMCPServer(f.tools))

	want := slices.Clone(operatorToolNames)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the operator server offers %v, want exactly %v", got, want)
	}
	if len(got) != 12 {
		t.Errorf("the operator server offers %d tools, want twelve", len(got))
	}
	if slices.Contains(got, "SubmitResults") {
		t.Error("the operator server offers SubmitResults, which is a run's tool and nobody else's")
	}
}

// The three ways the wrong key arrives - absent, wrong, and once right and no longer - have
// to be one answer. A caller told "no such token file" has learned the file's whereabouts;
// one told "wrong token" has learned that the rest of the setup is right. Either sentence is
// a step up a ladder this endpoint exists to keep at the bottom.
func TestOperatorAuthRefusalsAreByteIdentical(t *testing.T) {
	f := newOpFixture(t)

	srv, err := newOperatorServer(f.side, f.machineFile)
	if err != nil {
		t.Fatalf("newOperatorServer: %v", err)
	}
	ts := httptest.NewServer(srv.Handler)
	t.Cleanup(ts.Close)

	type answer struct {
		status    int
		body      []byte
		challenge string
	}
	post := func(header string) answer {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, ts.URL+operatorPath, strings.NewReader("{}"))
		if err != nil {
			t.Fatalf("new request: %v", err)
		}
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return answer{status: res.StatusCode, body: body, challenge: res.Header.Get("WWW-Authenticate")}
	}

	noKey := post("")
	wrongKey := post("Bearer not-the-token-but-a-plausible-one")
	rightKey := post("Bearer " + f.token)

	if rightKey.status == http.StatusUnauthorized {
		t.Fatalf("the right token was refused: %s", rightKey.body)
	}
	for name, got := range map[string]answer{"no token": noKey, "wrong token": wrongKey} {
		if got.status != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, got.status)
		}
		if !bytes.Equal(got.body, noKey.body) {
			t.Errorf("%s answered %q, want the same bytes as no token at all: %q", name, got.body, noKey.body)
		}
		if got.challenge == "" {
			t.Errorf("%s sent no WWW-Authenticate challenge", name)
		}
	}
	for _, leak := range []string{f.token, f.tokenFile} {
		if bytes.Contains(noKey.body, []byte(leak)) {
			t.Errorf("the refusal repeats %q, which is the thing the refusal is about not saying", leak)
		}
	}

	// Revocation without a restart: the file is rewritten, and the token that used to open
	// the door is now the wrong token - answered the same way as one that never was right.
	// The new value opens it on the same process, on the very next request.
	rotated := "a9b8c7d6e5f401233210f4e5d6c7b8a9"
	if err := os.WriteFile(f.tokenFile, []byte(rotated+"\n"), operatorTokenPerm); err != nil {
		t.Fatalf("rotate the token: %v", err)
	}
	revoked := post("Bearer " + f.token)
	if !bytes.Equal(revoked.body, noKey.body) || revoked.status != http.StatusUnauthorized {
		t.Errorf("a revoked token got %d %q, want the same refusal as no token: %d %q",
			revoked.status, revoked.body, noKey.status, noKey.body)
	}
	if fresh := post("Bearer " + rotated); fresh.status == http.StatusUnauthorized {
		t.Errorf("the rotated token was refused without a restart: %s", fresh.body)
	}
}

// A key that cannot be read is a refusal, and never an open door - and a token file the
// server cannot see at all is refused at startup rather than a listener that answers nothing.
func TestOperatorEndpointRefusesAnUnreadableTokenFile(t *testing.T) {
	f := newOpFixture(t)

	// A file that is there and world-readable is not a secret.
	if err := os.Chmod(f.tokenFile, 0o644); err != nil {
		t.Fatalf("chmod: %v", err)
	}
	srv, err := newOperatorServer(f.side, f.machineFile)
	if err == nil {
		srv.Close()
		t.Fatal("an operator endpoint with a 0644 token file started, and its key is readable by anyone on the machine")
	}
	if !strings.Contains(err.Error(), "0600") && !strings.Contains(err.Error(), "600") {
		t.Errorf("the refusal of a loose mode was %q, want it to name the mode the file needs", err)
	}

	// A file that is not there at all is the other half: the endpoint cannot come up
	// pretending to have a key.
	if err := os.Remove(f.tokenFile); err != nil {
		t.Fatalf("remove the token: %v", err)
	}
	if _, err := newOperatorServer(f.side, f.machineFile); err == nil {
		t.Fatal("an operator endpoint with no token file started")
	}
	_ = os.WriteFile(f.tokenFile, []byte(f.token+"\n"), operatorTokenPerm)

	// And with the file readable again, the same server starts: the refusal above was about
	// the file, not about the endpoint being broken.
	open, err := newOperatorServer(f.side, f.machineFile)
	if err != nil {
		t.Fatalf("newOperatorServer with the key in place: %v", err)
	}
	open.Close()
}

// The token and the road to it belong to this process and to nobody below it. A project is
// loaded over the machine's file, so the two settings are in the air every project config is
// built out of; they are taken out on the way through, and this reads every run of every
// project on the machine to prove nothing was left behind: the config the run is planned
// from, the container it is made of, the prompt it is handed, the agent files written for it,
// and the machine's list of projects beside it.
func TestOperatorTokenReachesNoRunOfAnyProject(t *testing.T) {
	f := newOpFixture(t)

	// Every project the machine serves, from the machine's own list, and every agent each
	// one defines - not a sample, because the leak this guards against is the one where a
	// second project carries what the first one scrubbed.
	listed := serveSideList(t, f)
	if len(listed) < 2 {
		t.Fatalf("the fixture serves %v, want at least two projects", listed)
	}

	for _, dir := range listed {
		proj, err := openProject(f.machineFile, dir, projectConfigRequired)
		if err != nil {
			t.Fatalf("openProject %s: %v", dir, err)
		}
		cfg := proj.cfg

		// The two settings are the machine's, and a project's config is what a run's is
		// built out of, so they are gone from it by the time anything here is planned.
		// Named by path rather than by substring: "the token file is not in the run's
		// config" is the claim, and a path is how a config holds a setting.
		for _, path := range configDiff(&OrcAiConfig{}, cfg) {
			if path == operatorPortSetting || path == operatorTokenFileSetting {
				t.Errorf("the config %s plans its runs from still carries %s", filepath.Base(dir), path)
			}
		}

		// And the whole config as it would be written out, which is every field including
		// the ones behind pointers that %+v leaves as an address.
		written, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatalf("marshal the config of %s: %v", filepath.Base(dir), err)
		}
		checkNoSecret(t, "the config of "+filepath.Base(dir), f, string(written))

		for _, agent := range agentNames(cfg) {
			plan := planRunFor(t, cfg, agent)
			checkNoSecret(t, filepath.Base(dir)+"/"+agent+" run", f,
				specWords(plan.spec)+plan.prompt+plan.workSource+fmt.Sprintf(" %+v", plan.spec))
		}

		// The two files the containers read, written the way a reload writes them.
		if err := writeMCPConfig(cfg); err != nil {
			t.Fatalf("writeMCPConfig %s: %v", dir, err)
		}
		if err := writeModelsConfig(cfg); err != nil {
			t.Fatalf("writeModelsConfig %s: %v", dir, err)
		}
		// mcp.json is written whenever there is an agent directory; models.json only
		// when the project names a catalog, and a project that names none has nothing
		// of the kind to leak.
		for path, must := range map[string]bool{
			mcpConfigPath(cfg):    true,
			modelsConfigPath(cfg): false,
		} {
			if path == "" {
				if must {
					t.Fatalf("%s writes no mcp.json, so the fixture has lost its agent directory", filepath.Base(dir))
				}
				continue
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			checkNoSecret(t, path, f, string(data))
		}

	}

	// The machine itself still knows both: stripping is what a project's config does, not
	// what this process does with its own.
	live := f.side.current()
	if live.Server.OperatorPort == 0 || live.Server.OperatorTokenFile != f.tokenFile {
		t.Errorf("the server's own config lost the endpoint: %+v", live.Server)
	}
}

// serveSideList is the machine's project list as the running server sees it.
func serveSideList(t *testing.T, f *opFixture) []string {
	t.Helper()
	listed := f.side.current().Server.Projects
	if len(listed) == 0 {
		t.Fatal("the machine's file lists no projects")
	}
	return listed
}

// planRunFor is what a run of agent would be made of, assembled the way the poll assembles
// it: the prompt the container is handed, the tree it is cut from, and the container spec with
// its environment, mounts, command and labels.
func planRunFor(t *testing.T, cfg *OrcAiConfig, agent string) runPlan {
	t.Helper()

	const id = "secret-hunt-1a2b3c4d"
	path := writeTask(t, cfg.Mailbox.Active, task.Header{ID: id, Agent: agent, Priority: 5}, "# the work\n")

	plan, ok := planRun(cfg, cfg.Agents[agent], "0123456789ab", path, newPlanFailures())
	if !ok {
		t.Fatalf("no run plan for %s: the tree, the prompt or the container could not be made", id)
	}
	if plan.prompt == "" {
		t.Fatalf("the run plan for %s carries no prompt", id)
	}
	return plan
}

// specWords is every string a container is made of - the command it runs, the environment it
// runs with, the paths it can see, the hosts it can reach and the labels it carries - written
// out in full. A run reads all of it, and a token hiding in any of those is a run holding the
// key to the machine.
func specWords(spec docker.ContainerSpec) string {
	var b strings.Builder
	for _, s := range [][]string{spec.Cmd, spec.Env, spec.Entrypoint, spec.ExtraHosts} {
		b.WriteString(strings.Join(s, "\n"))
		b.WriteString("\n")
	}
	for _, m := range spec.Mounts {
		fmt.Fprintf(&b, "%s\n%s\n%s\n", m.Source, m.Target, m.Type)
	}
	for k, v := range spec.Labels {
		fmt.Fprintf(&b, "%s=%s\n", k, v)
	}
	fmt.Fprintf(&b, "%s\n%s\n%s\n", spec.Image, spec.WorkDir, spec.User)
	return b.String()
}

// checkNoSecret is the assertion the leak test leans on: neither the value of the key nor the
// path it is kept at appears anywhere a run can see.
func checkNoSecret(t *testing.T, what string, f *opFixture, blob string) {
	t.Helper()
	for _, secret := range []struct{ label, value string }{
		{"the token's value", f.token},
		{"the token file's path", f.tokenFile},
	} {
		if strings.Contains(blob, secret.value) {
			t.Errorf("%s carries %s (%s): a run that reads it holds the key to this machine\n%s",
				what, secret.label, secret.value, clip(blob))
		}
	}
}

// clip keeps a failure readable: a config printed in full is thousands of bytes, and the
// interesting part is the neighbourhood of the leak.
func clip(blob string) string {
	if len(blob) <= 400 {
		return blob
	}
	return blob[:200] + "\n... " + fmt.Sprint(len(blob)) + " bytes ...\n" + blob[len(blob)-200:]
}

// Every tool but project_add has to say which project it means, and the answer has to be a
// project the machine serves. The refusal names the list it checked: a caller reading this on
// a phone has no shell to run project list in, so the refusal is the only place the answer can
// be.
func TestOperatorToolsRefuseAProjectThatIsNotOnTheMachinesList(t *testing.T) {
	f := newOpFixture(t)

	cases := []struct {
		tool string
		args map[string]any
	}{
		{"status", map[string]any{"project": "gamma"}},
		{"task_new", map[string]any{"project": "gamma", "name": "somework"}},
		{"task_show", map[string]any{"project": "gamma", "ref": "somework-1a2b3c4d"}},
		{"approve", map[string]any{"project": "gamma", "ref": "somework-1a2b3c4d"}},
		{"task_send", map[string]any{"project": "gamma", "ref": "somework-1a2b3c4d", "agent": "coder"}},
		{"task_cancel", map[string]any{"project": "gamma", "ref": "somework-1a2b3c4d"}},
		{"complete", map[string]any{"project": "gamma", "ref": "somework-1a2b3c4d"}},
		{"task_remove", map[string]any{"project": "gamma", "ref": "somework-1a2b3c4d"}},
		{"watch", map[string]any{"project": "gamma", "ref": "somework-1a2b3c4d", "timeout": "30s"}},
		{"agents", map[string]any{"project": "gamma"}},
	}
	for _, tc := range cases {
		text, refused := opCall(t, f.tools, tc.tool, tc.args)
		wantRefusal(t, tc.tool, text, refused, "is not a project this machine serves", "alpha", "beta")
	}

	// A path is accepted only when it is a listed project, and a relative one is refused for
	// being relative rather than being answered as though it were a name.
	text, refused := opCall(t, f.tools, "status", map[string]any{"project": "sub/dir"})
	wantRefusal(t, "status relative path", text, refused, "relative path")

	text, refused = opCall(t, f.tools, "status", map[string]any{"project": f.root})
	wantRefusal(t, "status unlisted directory", text, refused, "is not a project this machine serves", f.alpha)

	// A directory that exists on the machine, holds a config, and is not on the list: not a
	// project this server watches, whatever it holds.
	plain := filepath.Join(f.root, "plain")
	if err := os.MkdirAll(plain, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plain, projectConfigName), []byte(opProjectConfig), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	text, refused = opCall(t, f.tools, "status", map[string]any{"project": plain})
	wantRefusal(t, "status off-list directory", text, refused, "is not a project this machine serves")

	// The two listed projects are accepted by name, which is the same rule every other
	// report uses for the name of a directory.
	for _, dir := range []string{f.alpha, f.beta} {
		if _, refused := opCall(t, f.tools, "status", map[string]any{"project": filepath.Base(dir)}); refused {
			t.Errorf("status refused the listed project %q", filepath.Base(dir))
		}
	}
}

// Two projects with one directory name are refused rather than guessed at, since guessing
// would be right often enough to be trusted.
func TestOperatorToolsRefuseANameTwoListedProjectsShare(t *testing.T) {
	f := newOpFixture(t)

	twin := filepath.Join(f.root, "elsewhere", "alpha")
	if err := os.MkdirAll(filepath.Join(twin, "tickets", "blocked"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(twin, projectConfigName), []byte(opProjectConfig), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := os.WriteFile(f.machineFile,
		[]byte(fmt.Sprintf("server:\n  port: 18765\n  operatorPort: 18766\n  operatorTokenFile: %s\n  projects:\n    - %s\n    - %s\n",
			f.tokenFile, f.alpha, twin)), 0o600); err != nil {
		t.Fatalf("write the machine's file: %v", err)
	}
	if _, err := f.side.reload(); err != nil {
		t.Fatalf("reload the machine's list: %v", err)
	}

	text, refused := opCall(t, f.tools, "status", map[string]any{"project": "alpha"})
	wantRefusal(t, "status ambiguous name", text, refused, "cannot be told apart by name", twin)
}

// status is the phone's command, so its answer is the one a person reads most: the buckets,
// the tickets in them, and the project the whole thing is about.
func TestOperatorStatusPrintsOneProjectsMailbox(t *testing.T) {
	f := newOpFixture(t)
	noRunsInFlight(t)

	cfg := f.openAlpha(t)
	const blockedID, activeID = "waiting-work-1a2b3c4d", "working-work-5e6f7081"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: blockedID, Agent: "coder", Priority: 5}, "# waiting\n")
	writeTask(t, cfg.Mailbox.Active, task.Header{ID: activeID, Agent: "review", Priority: 3}, "# working\n")

	text, refused := opCall(t, f.tools, "status", map[string]any{"project": "alpha"})
	wantSaid(t, "status", text, refused, "alpha", f.alpha)
	if !strings.Contains(text, "blocked") {
		t.Errorf("status answered %q, want it to name the blocked bucket", text)
	}
	// The whole mailbox is counted, and the report of one project holds no word of the other.
	if strings.Contains(text, "beta") {
		t.Errorf("the report of alpha reads like more than alpha: %q", text)
	}

	// One bucket names the tickets in it, and a bad bucket is named back as the mistake it is.
	text, refused = opCall(t, f.tools, "status", map[string]any{"project": "alpha", "bucket": "blocked"})
	wantSaid(t, "status blocked", text, refused, blockedID)
	if strings.Contains(text, activeID) {
		t.Errorf("status of one bucket printed another: %q", text)
	}
	text, refused = opCall(t, f.tools, "status", map[string]any{"project": "alpha", "bucket": "nonsense"})
	wantRefusal(t, "status bad bucket", text, refused, "nonsense")
}

// task_new is the tool that starts a ticket, and a draft is what it starts: nothing is sent,
// nothing runs, and the answer says so rather than leaving the reader to ask.
func TestOperatorTaskNewWritesADraftAndWait(t *testing.T) {
	f := newOpFixture(t)
	cfg := f.openAlpha(t)

	text, refused := opCall(t, f.tools, "task_new", map[string]any{
		"project": "alpha", "name": "read-the-mail", "body": "## Why\n\nBecause.\n",
	})
	wantSaid(t, "task_new", text, refused, "Drafted", "read-the-mail-", "waits for approve")

	id := draftedID(t, text)
	path := filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix+task.DraftSuffix)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the draft the tool described is not on disk: %v", err)
	}
	if !strings.Contains(string(data), "Because.") {
		t.Errorf("the draft holds %q, want the body that was passed", string(data))
	}
	header, _, err := task.Parse(data)
	if err != nil {
		t.Fatalf("parse the draft: %v", err)
	}
	if header.Agent != defaultTaskAgent || header.Priority != defaultTaskPrio {
		t.Errorf("draft header = %+v, want the human default at priority %d", header, defaultTaskPrio)
	}
	// Nothing was claimed: a draft is a draft, and it sits in blocked/ under its own name.
	if names := filesIn(t, cfg.Mailbox.Active); len(names) != 0 {
		t.Errorf("a new draft left %v in active/, want nothing", names)
	}

	// The body may be left out, which is the template, and the agent and priority may be
	// named.
	text, refused = opCall(t, f.tools, "task_new", map[string]any{
		"project": "alpha", "name": "no-body", "agent": "coder", "priority": 1,
	})
	wantSaid(t, "task_new no body", text, refused, "no-body-", "coder", "priority 1")

	// A name that is not one word of the alphabet is refused before anything is minted, and
	// a body that opens with the frontmatter delimiter is refused rather than written.
	text, refused = opCall(t, f.tools, "task_new", map[string]any{"project": "alpha", "name": "two words/here"})
	wantRefusal(t, "task_new bad name", text, refused)
	text, refused = opCall(t, f.tools, "task_new", map[string]any{"project": "alpha", "name": "fenced", "body": "---\nid: hand-written\n---\nbody\n"})
	wantRefusal(t, "task_new frontmatter body", text, refused, "---")

	// A ticket in the other project, by the same call shape: two projects, two mailboxes.
	beta := f.openBeta(t)
	if _, refused := opCall(t, f.tools, "task_new", map[string]any{"project": "beta", "name": "elsewhere"}); refused {
		t.Error("task_new refused beta")
	}
	if names := filesInIfAny(t, filepath.Join(beta.Mailbox.Blocked)); len(names) == 0 {
		t.Error("task_new wrote nothing into beta's blocked directory")
	}
	if names := filesInIfAny(t, cfg.Mailbox.Blocked); len(names) != 2 {
		t.Errorf("alpha holds %v after two drafts of its own and one of beta's, want its own two", names)
	}
}

// openBeta is beta's config.
func (f *opFixture) openBeta(t *testing.T) *OrcAiConfig {
	t.Helper()
	proj, err := openProject(f.machineFile, f.beta, projectConfigRequired)
	if err != nil {
		t.Fatalf("openProject beta: %v", err)
	}
	return proj.cfg
}

// draftedID reads the id out of the prose, the way a caller does: it is the one string in the
// answer that is the ticket's name.
func draftedID(t *testing.T, text string) string {
	t.Helper()
	for _, word := range strings.Fields(text) {
		word = strings.Trim(word, ".:,")
		if mintedTail.MatchString(word) {
			return word
		}
	}
	t.Fatalf("no task id in %q", text)
	return ""
}

// A ticket's body is what a run reads, and what a person reading this tool wants to see:
// including every result a finished run filed on it.
func TestOperatorTaskShowPrintsOneTicket(t *testing.T) {
	f := newOpFixture(t)
	cfg := f.openAlpha(t)
	const id = "shown-ticket-1a2b3c4d"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder", Priority: 5},
		"# shown\n\nthe description\n")

	text, refused := opCall(t, f.tools, "task_show", map[string]any{"project": "alpha", "ref": id})
	wantSaid(t, "task_show", text, refused, id, "the description", "coder")

	text, refused = opCall(t, f.tools, "task_show", map[string]any{"project": "alpha", "ref": "shown-*"})
	wantSaid(t, "task_show by pattern", text, refused, id)

	text, refused = opCall(t, f.tools, "task_show", map[string]any{"project": "alpha", "ref": "nothing-here-1a2b3c4d"})
	wantRefusal(t, "task_show nothing", text, refused, "no task matches")
}

// approve without an agent takes a ticket out of draft and leaves it waiting; approve with one
// sends it. Both say which of the two happened, because "approved" alone does not answer the
// only question anybody has about a ticket: is anything running.
func TestOperatorApproveUndraftsAndSends(t *testing.T) {
	f := newOpFixture(t)
	cfg := f.openAlpha(t)

	const plainID, sentID = "approve-me-1a2b3c4d", "approve-send-5e6f7081"
	if _, err := writeTaskDraft(cfg, plainID, "approve-me", defaultTaskAgent, defaultTaskPrio); err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}
	if _, err := writeTaskDraft(cfg, sentID, "approve-send", defaultTaskAgent, defaultTaskPrio); err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}

	text, refused := opCall(t, f.tools, "approve", map[string]any{"project": "alpha", "ref": plainID})
	wantSaid(t, "approve", text, refused, "Approved", plainID, "Nothing is running")
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, plainID+task.MarkdownSuffix)); err != nil {
		t.Errorf("the approved ticket is not the plain file the answer named: %v", err)
	}

	text, refused = opCall(t, f.tools, "approve", map[string]any{"project": "alpha", "ref": sentID, "agent": "coder"})
	wantSaid(t, "approve with an agent", text, refused, "Approved and sent", sentID, "coder")
	data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Active, sentID+task.MarkdownSuffix))
	if err != nil {
		t.Fatalf("the sent ticket is not in active/: %v", err)
	}
	if header, _, err := task.Parse(data); err != nil || header.Agent != "coder" {
		t.Errorf("the sent ticket reads %+v (%v), want coder", header, err)
	}

	// An agent nobody configured is refused with the agents that are - on a ticket that is
	// still a draft, since the state is read first - and a plain ticket is refused with the
	// tool that sends it.
	if _, err := writeTaskDraft(cfg, "agent-check-1a2b3c4d", "agent-check", defaultTaskAgent, 5); err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}
	text, refused = opCall(t, f.tools, "approve", map[string]any{"project": "alpha", "ref": "agent-check-1a2b3c4d", "agent": "wizard"})
	wantRefusal(t, "approve unknown agent", text, refused, "wizard", "coder")
	text, refused = opCall(t, f.tools, "approve", map[string]any{"project": "alpha", "ref": plainID})
	wantRefusal(t, "approve a plain ticket", text, refused, "not a draft", "task send")
}

// task_send is the one step that hands a ticket to somebody.
func TestOperatorTaskSendSendsAPlainTicket(t *testing.T) {
	f := newOpFixture(t)
	cfg := f.openAlpha(t)
	const id = "send-me-1a2b3c4d"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: defaultTaskAgent, Priority: 5}, "# send\n")

	text, refused := opCall(t, f.tools, "task_send", map[string]any{"project": "alpha", "ref": id, "agent": "review"})
	wantSaid(t, "task_send", text, refused, "Sent", id, "review")
	data, err := os.ReadFile(filepath.Join(cfg.Mailbox.Active, id+task.MarkdownSuffix))
	if err != nil {
		t.Fatalf("the ticket did not land in active/: %v", err)
	}
	if header, _, err := task.Parse(data); err != nil || header.Agent != "review" {
		t.Errorf("the sent ticket reads %+v (%v), want review", header, err)
	}

	// A draft is approve's, a ticket already running is not send's, and both refusals say
	// which tool to use instead.
	if _, err := writeTaskDraft(cfg, "draft-send-1a2b3c4d", "draft-send", defaultTaskAgent, 5); err != nil {
		t.Fatalf("writeTaskDraft: %v", err)
	}
	text, refused = opCall(t, f.tools, "task_send", map[string]any{"project": "alpha", "ref": "draft-send-1a2b3c4d", "agent": "coder"})
	wantRefusal(t, "task_send a draft", text, refused, "draft", "approve")

	// An agent the project does not configure is refused with the ones it does. `task send` at
	// a keyboard writes whatever it is told, because the person typing has the config in front
	// of them; a message does not, and a ticket handed to a name nobody runs sits in active/
	// for ever with nothing wrong printed about it.
	const wizardID = "send-wizard-1a2b3c4d"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: wizardID, Agent: defaultTaskAgent, Priority: 5}, "# wizard\n")
	text, refused = opCall(t, f.tools, "task_send", map[string]any{"project": "alpha", "ref": wizardID, "agent": "wizard"})
	wantRefusal(t, "task_send unknown agent", text, refused, "wizard", "coder", "review")
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Active, wizardID+task.MarkdownSuffix)); !os.IsNotExist(err) {
		t.Errorf("the refused send still moved %s into active/", wizardID)
	}
	assertStillThere(t, filepath.Join(cfg.Mailbox.Blocked, wizardID+task.MarkdownSuffix), "the ticket a refused send left alone")
}

// cancel stops a run and says which one it stopped.
func TestOperatorTaskCancelStopsTheRun(t *testing.T) {
	f := newOpFixture(t)
	cfg := f.openAlpha(t)

	const id = "cancel-me-1a2b3c4d"
	const run = "a1b2c3d4e5f6"
	path := writeTask(t, cfg.Mailbox.Active, task.Header{ID: id, Agent: "coder", Priority: 5}, "# cancel\n")
	claimed := strings.TrimSuffix(path, task.MarkdownSuffix) + "." + run + task.MarkdownSuffix + task.WIPSuffix
	if err := os.Rename(path, claimed); err != nil {
		t.Fatalf("claim the ticket: %v", err)
	}

	seams := installCancelSeams(t,
		map[string][]docker.RunInfo{id: {{ID: "0123456789abcdef0123456789abcdef", State: "running",
			Labels: map[string]string{docker.LabelRun: run, docker.LabelTask: id}}}},
		map[string]int64{run: 143})

	text, refused := opCall(t, f.tools, "task_cancel", map[string]any{"project": "alpha", "ref": id})
	wantSaid(t, "task_cancel", text, refused, id, run)
	if len(seams.stopped) != 1 || seams.stopped[0].run != run {
		t.Errorf("the cancel stopped %v, want the one run %s", seams.stopped, run)
	}

	// Nothing running is not an error the reader has to fix; it is an answer, and the tool
	// says what it found.
	text, refused = opCall(t, f.tools, "task_cancel", map[string]any{"project": "alpha", "ref": "no-such-task-1a2b3c4d"})
	wantRefusal(t, "task_cancel nothing", text, refused, "no task matches")
}

// complete is the tool whose answer decides what happens next, so the first line of it is
// either merged, or checks failed and main rolled back - and both are tested against the real
// merge, the real container stand-in and the real reset.
func TestOperatorCompleteSaysMergedInTheFirstLine(t *testing.T) {
	f := newOpFixture(t)
	newCheckDaemon().install(t)
	cfg := f.openAlpha(t)

	const id = "merge-me-1a2b3c4d"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder", Priority: 5}, "# merge\n")
	work := leaveBranchWork(t, cfg, id)
	commitTree(t, cfg.Docker.WorkDir)

	text, refused := opCall(t, f.tools, "complete", map[string]any{"project": "alpha", "ref": id})
	wantSaid(t, "complete", text, refused, "Merged", id)
	first := strings.SplitN(strings.TrimSpace(text), "\n", 2)[0]
	if !strings.Contains(first, "Merged") {
		t.Errorf("the first line of a merged completion is %q, want it to say Merged", first)
	}
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)); err != nil {
		t.Errorf("the ticket did not reach complete/: %v", err)
	}
	if isDir(work) {
		t.Errorf("the worktree %s outlived the completion", work)
	}
}

// The refusal a completion gives when the project's own check fails: main back where it was,
// and the first line saying so, since the paragraphs under it are the check's own output and
// say nothing about where main is.
func TestOperatorCompleteSaysRolledBackInTheFirstLine(t *testing.T) {
	f := newOpFixture(t)
	daemon := fakeCheck(t)
	daemon.answer = func(docker.ContainerSpec) (string, int64) {
		return "vet: something does not compile\n", 1
	}
	cfg := f.openAlpha(t)

	const id = "red-work-1a2b3c4d"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder", Priority: 5}, "# red\n")
	work := leaveBranchWork(t, cfg, id)
	commitTree(t, cfg.Docker.WorkDir)

	repo := cfg.Docker.WorkDir
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}

	text, refused := opCall(t, f.tools, "complete", map[string]any{"project": "alpha", "ref": id})
	wantRefusal(t, "complete a red check", text, refused, "Checks failed and main rolled back", "does not compile")
	first := strings.SplitN(strings.TrimSpace(text), "\n", 2)[0]
	if !strings.Contains(first, "rolled back") {
		t.Errorf("the first line of a rolled-back completion is %q, want it to say main was rolled back", first)
	}

	after, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	if after != before {
		t.Errorf("main moved from %s to %s on a completion that failed its check", before, after)
	}
	assertStillThere(t, filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix), "the ticket")
	assertStillThere(t, work, "the worktree")
}

// A completion that merged, checked green, and then could not move the ticket is the one
// failure that arrives after success: main holds the work, and "Not merged." about it is a
// sentence that hides a merge somebody has to go and look at. The review's repro is the
// fixture here - the move to complete/ refused while everything before it passed - and the
// first line has to say the true state, with the marker on the command's error deciding
// which first line that is rather than the wording of the wrapped sentence.
func TestOperatorCompleteSaysTheTicketDidNotMoveInTheFirstLine(t *testing.T) {
	f := newOpFixture(t)
	newCheckDaemon().install(t)
	cfg := f.openAlpha(t)

	const id = "stuck-work-1a2b3c4d"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder", Priority: 5}, "# stuck\n")
	leaveBranchWork(t, cfg, id)
	commitTree(t, cfg.Docker.WorkDir)

	// The move is the completion's last act and nothing undoes the merge before it.
	// The rename wants a free spot at <complete>/<id>.md<frozen>: stand a directory
	// in that place and the freeze refuses - for root and for an ordinary uid alike,
	// which a chmod of the mailbox directory would not be.
	standing := filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix+task.FrozenSuffix)
	if err := os.MkdirAll(standing, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	repo := cfg.Docker.WorkDir
	before, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}

	text, refused := opCall(t, f.tools, "complete", map[string]any{"project": "alpha", "ref": id})
	wantRefusal(t, "complete with the ticket unable to move", text, refused,
		"Merged, but the ticket did not move", "still in blocked", id)

	first := strings.SplitN(strings.TrimSpace(text), "\n", 2)[0]
	if !strings.Contains(first, "Merged") || strings.Contains(first, "Not merged") {
		t.Errorf("the first line of a completion that merged is %q, want it to say merged and not to say not merged", first)
	}

	after, err := git(repo, "rev-parse", "main")
	if err != nil {
		t.Fatalf("git rev-parse: %v", err)
	}
	if after == before {
		t.Errorf("main did not advance (%s both times): the refusal is only news when the merge landed", before)
	}
	assertStillThere(t, filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix), "the ticket")
	if isDir(filepath.Join(cfg.Mailbox.Complete, id+task.MarkdownSuffix)) {
		t.Errorf("the ticket reached complete/ even though the answer said it did not move")
	}

	// The answer above is read off the marker rather than off the sentence, so the
	// marker has to be on the error the command answers with. Asked of the command
	// directly - the second completion merges nothing new, finds the branch already
	// in main, and refuses the same move the same way.
	_, err = completeTask(cfg, id, io.Discard)
	var stuck ticketLeftInBlocked
	if !errors.As(err, &stuck) {
		t.Errorf("the stuck completion answered with %v, which does not carry ticketLeftInBlocked: the first line would be read off the wording of the error rather than off what the command did", err)
	}
	if rolledBack(err) {
		t.Errorf("the stuck completion answers as rolled back: %v", err)
	}
}

// The completion's first line on this surface is chosen off the marker types, not off the
// words of the command's error, and this is that seam: the real completion with a red check
// has to answer as the rollback it was, and the rollback that itself failed has to answer as
// something else. The second cannot be arranged through a real git - a reset fails when the
// repository is broken, and by then so is the merge before it - so it is assembled by hand and
// told apart from the first, which is the failure the substring test used to risk.
func TestCompletionMarkersTellRolledBackFromMergeLeftInMain(t *testing.T) {
	f := newOpFixture(t)
	daemon := fakeCheck(t)
	daemon.answer = func(docker.ContainerSpec) (string, int64) {
		return "the suite said no\n", 1
	}
	cfg := f.openAlpha(t)

	const id = "red-marker-1a2b3c4d"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder", Priority: 5}, "# red\n")
	leaveBranchWork(t, cfg, id)
	commitTree(t, cfg.Docker.WorkDir)

	_, err := completeTask(cfg, id, io.Discard)
	if err == nil {
		t.Fatal("a completion whose check went red answered with no error")
	}
	if !rolledBack(err) {
		t.Errorf("a red completion answered with %v, which does not carry mainRolledBack: the operator's first line would be read off the wording of the error rather than off what the command did",
			err)
	}
	if mergeWasLeftInMain(err) {
		t.Errorf("a completion that reset main cleanly answers as one that could not: %v", err)
	}

	// The case no fixture can reach, and the whole reason for the second marker: main keeps
	// the merge, so the first line must not promise it went back.
	left := mergeLeftInMain{errors.New("the merged main fails its checks, and resetting main to abc123 failed: exit status 128")}
	if !mergeWasLeftInMain(left) {
		t.Error("a merge left in main does not answer as itself")
	}
	if rolledBack(left) {
		t.Error("a merge left in main answers as rolled back, which is the sentence that makes an unchecked main look looked after")
	}
	// The marker keeps the sentence it wraps, because that sentence - the check's whole output
	// - is what the command at a keyboard prints, and the marker must not swallow it.
	if !strings.Contains(left.Error(), "resetting main to abc123 failed") {
		t.Errorf("the marker lost the message it wraps: %v", left)
	}
}

// leaveBranchWork is what a run leaves for a completion: a worktree on a branch named for the
// ticket, with a commit in it that main does not have.
func leaveBranchWork(t *testing.T, cfg *OrcAiConfig, id string) string {
	t.Helper()
	wt, err := worktreeFor(cfg, id)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "feature.txt"), []byte("the work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "add the feature")
	return wt
}

// task_remove takes a full id and nothing else. A pattern here is a command that deletes
// however many tickets a wildcard happened to reach, from a message, without a terminal in
// the loop - and without force it removes nothing at all, answering with the plan instead.
func TestOperatorTaskRemoveTakesAFullIDAndNeedsForce(t *testing.T) {
	f := newOpFixture(t)
	cfg := f.openAlpha(t)

	const id = "remove-me-1a2b3c4d"
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder", Priority: 5}, "# remove\n")

	// The patterns, all of which would match the ticket above. The answer is the refusal of a
	// pattern, and the ticket is where it was.
	for _, ref := range []string{"*", "remove-*", "remove-me", "remove-me-1a2*"} {
		text, refused := opCall(t, f.tools, "task_remove", map[string]any{"project": "alpha", "ref": ref})
		wantRefusal(t, "task_remove "+ref, text, refused, "full task id")
		assertStillThere(t, filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix), "the ticket")
	}
	// A full id missing its minted tail is a word somebody typed, not a ticket.
	text, refused := opCall(t, f.tools, "task_remove", map[string]any{"project": "alpha", "ref": "remove-me"})
	wantRefusal(t, "task_remove no tail", text, refused, "minted tail")

	// The full id, without force: the whole plan, and nothing removed.
	text, refused = opCall(t, f.tools, "task_remove", map[string]any{"project": "alpha", "ref": id})
	wantRefusal(t, "task_remove unforced", text, refused, id)
	assertStillThere(t, filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix), "the ticket")

	// Forced: gone.
	text, refused = opCall(t, f.tools, "task_remove", map[string]any{"project": "alpha", "ref": id, "force": true})
	wantSaid(t, "task_remove forced", text, refused, id)
	if _, err := os.Stat(filepath.Join(cfg.Mailbox.Blocked, id+task.MarkdownSuffix)); !os.IsNotExist(err) {
		t.Errorf("the forced removal left the ticket: %v", err)
	}

	// A running ticket is not removable from here either, and says so with the tool that
	// stops it.
	const running = "running-one-1a2b3c4d"
	wt, err := worktreeFor(cfg, running)
	if err != nil {
		t.Fatalf("worktreeFor: %v", err)
	}
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	commitIn(t, wt, "work in progress")
	path := writeTask(t, cfg.Mailbox.Active, task.Header{ID: running, Agent: "coder", Priority: 5}, "# running\n")
	claimed := strings.TrimSuffix(path, task.MarkdownSuffix) + ".a1b2c3d4e5f6" + task.MarkdownSuffix + task.WIPSuffix
	if err := os.Rename(path, claimed); err != nil {
		t.Fatalf("claim: %v", err)
	}
	text, refused = opCall(t, f.tools, "task_remove", map[string]any{"project": "alpha", "ref": running, "force": true})
	wantRefusal(t, "task_remove a running ticket", text, refused, running, "task cancel")
	assertStillThere(t, claimed, "the claimed ticket")
}

// watch needs a timeout, because the caller is a message and a message cannot wait. A watch
// that reaches its timeout while the run is still going is a state, not a failure: nothing
// went wrong, the watch simply stopped looking.
func TestOperatorWatchNeedsATimeoutAndReportsOneAsAState(t *testing.T) {
	f := newOpFixture(t)
	cfg := f.openAlpha(t)

	// No timeout, and a timeout that is not a duration, and one that is not positive.
	for _, timeout := range []struct {
		key  string
		args map[string]any
	}{
		{"absent", map[string]any{"project": "alpha", "ref": "watch-me-1a2b3c4d"}},
		{"empty", map[string]any{"project": "alpha", "ref": "watch-me-1a2b3c4d", "timeout": "  "}},
		{"nonsense", map[string]any{"project": "alpha", "ref": "watch-me-1a2b3c4d", "timeout": "ten minutes"}},
		{"negative", map[string]any{"project": "alpha", "ref": "watch-me-1a2b3c4d", "timeout": "-5s"}},
	} {
		text, refused := opCall(t, f.tools, "watch", timeout.args)
		wantRefusal(t, "watch timeout "+timeout.key, text, refused, "timeout")
	}

	const id = "watch-me-1a2b3c4d"
	const run = "a1b2c3d4e5f6"
	path := writeTask(t, cfg.Mailbox.Active, task.Header{ID: id, Agent: "coder", Priority: 5}, "# watch\n")
	claimed := strings.TrimSuffix(path, task.MarkdownSuffix) + "." + run + task.MarkdownSuffix + task.WIPSuffix
	if err := os.Rename(path, claimed); err != nil {
		t.Fatalf("claim the ticket: %v", err)
	}

	// The run is up and the ticket is claimed: the watch waits, reaches the timeout, and the
	// answer says the ticket is still running rather than that anything failed.
	real := operatorRunState
	operatorRunState = func(context.Context, string) (*docker.RunInfo, error) {
		return &docker.RunInfo{ID: "0123456789abcdef0123456789abcdef", State: "running",
			Labels: map[string]string{docker.LabelAgent: "coder"}}, nil
	}
	t.Cleanup(func() { operatorRunState = real })

	started := time.Now()
	text, refused := opCall(t, f.tools, "watch", map[string]any{"project": "alpha", "ref": id, "timeout": "1500ms"})
	wantSaid(t, "watch to a timeout", text, refused, "Still running after 1500ms", id)
	if took := time.Since(started); took < 1500*time.Millisecond {
		t.Errorf("the watch answered after %s, before the 1500ms it was told to wait", took)
	}
	// The ticket is untouched: a watch writes nothing, whatever it timed out on.
	assertStillThere(t, claimed, "the claimed ticket")
}

// A ticket that has finished is the other half of watch: the answer is the run's outcome, and
// the tool says finished.
func TestOperatorWatchReportsAFinishedRun(t *testing.T) {
	f := newOpFixture(t)
	cfg := f.openAlpha(t)

	// A ticket that has a run recorded behind it and is sitting in blocked again - retried
	// work, waiting for the next attempt - is already answered: the watch reads the last
	// entry of its history and says what it finds there.
	const id = "done-thing-1a2b3c4d"
	run := cancelTestRun(t)
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: id, Agent: "coder", Priority: 5,
		History: []task.HistoryEntry{{Run: run, Agent: "coder", Exit: 0,
			Start: time.Now().Add(-3 * time.Minute), End: time.Now()}}}, "# done\n")

	text, refused := opCall(t, f.tools, "watch", map[string]any{"project": "alpha", "ref": id, "timeout": "10s"})
	wantSaid(t, "watch a finished ticket", text, refused, "Finished", id, "exit 0")

	// A ticket never sent has no run to follow, and the answer says so instead of waiting.
	writeTask(t, cfg.Mailbox.Blocked, task.Header{ID: "never-run-1a2b3c4d", Agent: "coder", Priority: 5}, "# fresh\n")
	text, refused = opCall(t, f.tools, "watch", map[string]any{"project": "alpha", "ref": "never-run-1a2b3c4d", "timeout": "10s"})
	wantRefusal(t, "watch a ticket never run", text, refused, "never started")
}

// project_list is how a caller finds the names the other tools want, so it prints the name
// and the directory of every project on the machine - and a project the machine cannot serve
// is on the list with the reason beside it, rather than missing.
func TestOperatorProjectListNamesEveryProjectAndEveryFault(t *testing.T) {
	f := newOpFixture(t)

	text, refused := opCall(t, f.tools, "project_list", map[string]any{})
	wantSaid(t, "project_list", text, refused, "alpha", f.alpha, "beta", f.beta)
	// A clean list on a clean machine. The projects of this fixture each hold a log
	// directory of their own precisely so this line means something: with one shared,
	// beta arrived `not served` on every list in this file, and every assertion that
	// tolerated a fault here tolerated the faults the next two tests arrange.
	if strings.Contains(text, "not served") || strings.Contains(text, "cannot be read") {
		t.Errorf("the fresh list of a fresh machine carried a fault:\n%s", text)
	}

	// A project whose own config will not read is reported with its fault, in the voice that
	// says the file is the problem - and keeps its name at the front of its line, because
	// the instruction under the list says a project is named by the first word on its line,
	// and the project a caller most needs to name from this list is the broken one.
	if err := os.WriteFile(filepath.Join(f.beta, projectConfigName), []byte("docker: [this, is, not, a, mapping]\n"), 0o600); err != nil {
		t.Fatalf("break beta's config: %v", err)
	}
	text, refused = opCall(t, f.tools, "project_list", map[string]any{})
	wantSaid(t, "project_list with a broken project", text, refused, "cannot be read", f.beta)
	if !strings.Contains(text, "alpha") {
		t.Errorf("a broken beta hid alpha from the list: %q", text)
	}
	if line := projectLine(t, text, "beta"); len(line) < 2 || line[1] != f.beta {
		t.Errorf("the faulted project's line is %q, want the name and then its directory", line)
	}
	// alpha, unfaulted, is still two words: name and path, nothing between.
	if line := projectLine(t, text, "alpha"); len(line) != 2 {
		t.Errorf("the clean project's line is %q, want just the name and the path", line)
	}
}

// projectLine is the list's line for a named project - the one whose first word is that
// name, which is the spelling the answer tells its caller to read by. No such line is a
// failure of its own: a faulted project that lost its name has nowhere left to be named.
func projectLine(t *testing.T, text, name string) []string {
	t.Helper()
	for _, line := range strings.Split(text, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && fields[0] == name {
			return fields
		}
	}
	t.Fatalf("no line of the project list starts with %q:\n%s", name, text)
	return nil
}

// The other voice: `not served` is a fault of the machine's whole list about a config that
// reads perfectly well, and it gets the name on its line for the same reason `cannot be
// read` does. The share is deliberate here - the fixture's projects each have a log
// directory of their own, so pointing a third project at the first one's is the only way
// this fault is made, and it is made rather than imagined.
func TestOperatorProjectListSaysASetLevelFaultWithTheNameOnIt(t *testing.T) {
	f := newOpFixture(t)

	delta := filepath.Join(f.root, "delta")
	if err := os.MkdirAll(delta, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	body := strings.Replace(opProjectConfig, "  logDir: ./logs", "  logDir: "+filepath.Join(f.alpha, "logs")+"\n", 1)
	if body == opProjectConfig {
		t.Fatal("opProjectConfig no longer spells its log directory the way this test shares it")
	}
	if err := os.WriteFile(filepath.Join(delta, projectConfigName), []byte(body), 0o600); err != nil {
		t.Fatalf("write delta's config: %v", err)
	}

	keep, err := os.ReadFile(f.machineFile)
	if err != nil {
		t.Fatalf("read the machine's file: %v", err)
	}
	if err := os.WriteFile(f.machineFile, append(keep, []byte("    - "+delta+"\n")...), 0o600); err != nil {
		t.Fatalf("list delta: %v", err)
	}
	if _, err := f.side.reload(); err != nil {
		t.Fatalf("reload with delta listed: %v", err)
	}

	text, refused := opCall(t, f.tools, "project_list", map[string]any{})
	wantSaid(t, "project_list with a shared log directory", text, refused, "not served", "agent.logDir", delta)

	if line := projectLine(t, text, "delta"); len(line) < 2 || line[1] != delta {
		t.Errorf("the unservable project's line is %q, want the name and then its directory", line)
	}
	// The list order decides who keeps a contested directory, so alpha keeps its own
	// and stands unfaulted while delta is the one told away.
	if line := projectLine(t, text, "alpha"); len(line) != 2 {
		t.Errorf("the project that named its log directory first is now faulted: %q", line)
	}
}

// project_add is the one tool that changes the machine, so it is the one that takes no
// project argument: what it names is a directory, and the machine's list is what it writes.
// It goes through the networked rules - the ones that refuse to decide about a mailbox on a
// caller's behalf - and finishes by saying whether the running server took the new project on.
// TestOperatorAgentsListsOneProjectOwnNamesAlone holds the shape the tool exists to answer:
// the agents of the project named, one per line, and nothing beside them. A header ("alpha runs
// 2 agents:") or a path on the line would be read back as another agent by the caller that asks
// in order to check a name before it sends work somewhere, so the list is the whole answer.
func TestOperatorAgentsListsOneProjectOwnNamesAlone(t *testing.T) {
	f := newOpFixture(t)

	text, refused := opCall(t, f.tools, "agents", map[string]any{"project": "alpha"})
	wantSaid(t, "agents alpha", text, refused, "coder", "review")
	if lines := strings.Split(strings.TrimSpace(text), "\n"); len(lines) != 2 || lines[0] != "coder" || lines[1] != "review" {
		t.Errorf("agents alpha answered\n%q\nwant exactly the two configured names, one per line, sorted", text)
	}

	// Sorted, and steady: two reads of one project say the same thing in the same order, so a
	// caller comparing answers is comparing projects and not a map's mood.
	again, _ := opCall(t, f.tools, "agents", map[string]any{"project": "alpha"})
	if again != text {
		t.Errorf("agents alpha answered %q and then %q: the list is a map read, so it has to be sorted", text, again)
	}

	// The other project's list is its own. This is the half a shared fixture hides: with both
	// projects configured alike, a tool that ignored its argument still passes the test above.
	betaConfig := strings.Replace(opProjectConfig, "  coder:\n", "  sweeper:\n", 1)
	if err := os.WriteFile(filepath.Join(f.beta, projectConfigName), []byte(betaConfig), 0o600); err != nil {
		t.Fatalf("rewrite beta: %v", err)
	}
	text, refused = opCall(t, f.tools, "agents", map[string]any{"project": "beta"})
	wantSaid(t, "agents beta", text, refused, "sweeper")
	if strings.Contains(text, "coder") {
		t.Errorf("agents beta carried alpha's agents: %q", text)
	}
	if lines := strings.Split(strings.TrimSpace(text), "\n"); len(lines) != 2 || lines[0] != "review" || lines[1] != "sweeper" {
		t.Errorf("agents beta answered\n%q\nwant exactly its own two names, sorted, and no other", text)
	}
	// alpha is unchanged by what beta was configured with.
	if text, _ = opCall(t, f.tools, "agents", map[string]any{"project": "alpha"}); strings.Contains(text, "sweeper") {
		t.Errorf("agents alpha carried beta's agent: %q", text)
	}

	// A project that runs nothing is refused rather than answered with silence: an empty list
	// and a failed read have to be two different sentences, or a caller tells nobody that there
	// is nowhere to send the ticket.
	if err := os.WriteFile(filepath.Join(f.beta, projectConfigName),
		[]byte(strings.Replace(opProjectConfig, "agents:\n", "agents: {}\n", 1)), 0o600); err != nil {
		t.Fatalf("strip beta's agents: %v", err)
	}
	if text, refused = opCall(t, f.tools, "agents", map[string]any{"project": "beta"}); !refused {
		t.Errorf("agents answered a project that runs nothing with %q, want a refusal that says so", text)
	}
}

func TestOperatorProjectAddNeedsTheAssentAndSaysWhatTheServerDid(t *testing.T) {
	f := newOpFixture(t)

	gamma := filepath.Join(f.root, "gamma")
	if err := os.MkdirAll(gamma, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	// Without the assent, nothing is written: not the list, not a mailbox.
	text, refused := opCall(t, f.tools, "project_add", map[string]any{"path": gamma})
	wantRefusal(t, "project_add unassented", text, refused, "acceptDefaultMailbox", "config.yaml")
	if listed := f.side.current().Server.Projects; slices.Contains(listed, gamma) {
		t.Error("the unassented add still put the directory on the machine's list")
	}
	if names := filesInIfAny(t, filepath.Join(gamma, "tickets")); len(names) != 0 {
		t.Errorf("the unassented add made %v under the new directory, want nothing", names)
	}

	// With it, the directory joins the list, its default mailbox is named, and the answer
	// says the running server is watching it.
	text, refused = opCall(t, f.tools, "project_add", map[string]any{"path": gamma, "acceptDefaultMailbox": true})
	wantSaid(t, "project_add", text, refused, "Added", gamma, "tickets", "blocked")
	if !slices.Contains(f.side.current().Server.Projects, gamma) {
		t.Errorf("the machine's list is %v, want it to hold %s", f.side.current().Server.Projects, gamma)
	}
	for _, name := range []string{"blocked", "active", "complete"} {
		assertStillThere(t, filepath.Join(gamma, "tickets", name), "the new mailbox")
	}
	// This fixture's side is a bare configHolder: its reload publishes the new list but
	// reports no watchings of its own, so the answer lands on the branch that vouches
	// for the list itself. The two branches a running server really drives - it took the
	// project on, and it refused to reload - are the subject of the test after this one,
	// because a refusal of the reload contains the word "watching" too, and an assertion
	// that accepts either sentence asserts nothing.
	if !strings.Contains(text, "The running server is watching gamma.") {
		t.Errorf("the add did not say what the running server made of the new list: %q", text)
	}

	// A directory outside every projectsRoot is refused, and so is one that is already there.
	outside := filepath.Join(filepath.Dir(f.root), "outside-project")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	text, refused = opCall(t, f.tools, "project_add", map[string]any{"path": outside, "acceptDefaultMailbox": true})
	wantRefusal(t, "project_add outside the roots", text, refused, outside)

	text, refused = opCall(t, f.tools, "project_add", map[string]any{"path": gamma, "acceptDefaultMailbox": true})
	wantRefusal(t, "project_add twice", text, refused, "already")

	// A project whose own config will not read is added with the problem said: the list
	// change stands and the mailbox may not be the one the project meant.
	delta := filepath.Join(f.root, "delta")
	if err := os.MkdirAll(delta, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(delta, projectConfigName), []byte("mailbox: 3\n"), 0o600); err != nil {
		t.Fatalf("write a broken config: %v", err)
	}
	text, refused = opCall(t, f.tools, "project_add", map[string]any{"path": delta, "acceptDefaultMailbox": true})
	wantSaid(t, "project_add a broken config", text, refused, delta)
	if !strings.Contains(text, "config.yaml") {
		t.Errorf("the add of a project whose config will not read said nothing about the config: %q", text)
	}
}

// The two sentences about the running server, driven through the things that really make
// them. The first is a real projectServer reloading: it reads the newcomer's config, and
// the answer has to carry the project's name inside "took <name> on" - a sentence chosen
// by substring from anything mentioning watching would also pass on the refusal below,
// which is why this test and the one above each name exactly one of the branches.
//
// The second is the same add with the reload refusing: the machine's file is made
// unreadable between the write and the re-read, which is the fault a person actually hits
// - an edit elsewhere, a half-written file - and the answer must say refused rather than
// let "Added" stand as a promise the server never made.
func TestOperatorProjectAddTellsTheCallerWhatTheRunningServerDid(t *testing.T) {
	f := newOpFixture(t)

	// The loops a reload starts are the stubbed poll: this test is about what the
	// reload reports, not about what a queue would claim, and a real loop would be a
	// second claimer of the fixture's mailboxes while the assertions read them.
	stubMailboxLoop(t, func(context.Context, *configHolder, string, *submissions, *runMap) {})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	ps := newProjectServer(f.machineFile, newServerConfigHolder(f.machineFile, f.side.current()), ctx, newSubmissions())
	t.Cleanup(ps.stop)
	tools := newOperatorTools(ps, f.machineFile)

	gamma := filepath.Join(f.root, "gamma")
	if err := os.MkdirAll(gamma, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// A project with a config of its own, because that is what "took on" means for: a
	// directory with no config is added but faulted at reload, which is a sentence
	// project_add says elsewhere and on purpose.
	if err := os.WriteFile(filepath.Join(gamma, projectConfigName), []byte(opProjectConfig), 0o600); err != nil {
		t.Fatalf("write gamma's config: %v", err)
	}

	text, refused := opCall(t, tools, "project_add", map[string]any{"path": gamma})
	wantSaid(t, "project_add onto a running server", text, refused, "Added", gamma, "took gamma on")
	if strings.Contains(text, "refused") || strings.Contains(text, "cannot serve") {
		t.Errorf("the running server was told about a healthy project and the answer carries a fault:\n%s", text)
	}

	// The reload that refuses. The add itself still writes the file - that part is
	// the command line's work and it succeeded - so only the sentence about the
	// server can say refused, and refused is what the caller has to read.
	epsilon := filepath.Join(f.root, "epsilon")
	if err := os.MkdirAll(epsilon, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(epsilon, projectConfigName), []byte(opProjectConfig), 0o600); err != nil {
		t.Fatalf("write epsilon's config: %v", err)
	}
	broken := &refusingReload{inner: ps, machineFile: f.machineFile}
	text, refused = opCall(t, newOperatorTools(broken, f.machineFile), "project_add",
		map[string]any{"path": epsilon})
	wantSaid(t, "project_add over a refused reload", text, refused, "Added", "refused to reload", "epsilon")
}

// refusingReload is a server whose machine reload cannot read the machine's file: the file
// is made unparseable for the length of one reload and put back after it, which is the
// difference between "the add wrote the list" and "the server is watching it" with the
// server's answer forced to be the refusing one.
type refusingReload struct {
	inner       operatorSide
	machineFile string
}

func (r *refusingReload) current() *OrcAiConfig { return r.inner.current() }

func (r *refusingReload) reload() (reloadResult, error) {
	keep, err := os.ReadFile(r.machineFile)
	if err != nil {
		panic("refusingReload over a machine file that cannot be read: " + err.Error())
	}
	if err := os.WriteFile(r.machineFile, []byte("server: [this, is, not, a, mapping]\n"), 0o600); err != nil {
		panic("refusingReload could not break the machine file: " + err.Error())
	}
	defer os.WriteFile(r.machineFile, keep, 0o600)
	return r.inner.reload()
}

// A `~` is the shell's work at a keyboard and nobody's here: a caller writing a path into a
// tool argument has no shell to take it out, and the machine expands a leading `~` for every
// other path a person writes by hand. Both arguments that name a directory are checked: the
// one that opens a project, and the one that names a listed project to the other nine.
func TestOperatorPathsTakeTheHomeDirectoryAShellWouldHaveExpanded(t *testing.T) {
	f := newOpFixture(t)

	// HOME is the fixture's root, which is the machine's one projectsRoots entry - so a
	// directory written from home is inside the ring, and the only question left is whether
	// the tilde was read.
	t.Setenv("HOME", f.root)
	gamma := filepath.Join(f.root, "from-home")
	if err := os.MkdirAll(gamma, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	text, refused := opCall(t, f.tools, "project_add", map[string]any{"path": "~/from-home", "acceptDefaultMailbox": true})
	wantSaid(t, "project_add ~/from-home", text, refused, "Added", gamma)
	if strings.Contains(text, "/~/") || strings.Contains(text, "`~`") {
		t.Errorf("project_add answered about a path still holding a tilde, so nothing expanded it: %q", text)
	}
	if !slices.Contains(f.side.current().Server.Projects, gamma) {
		t.Errorf("the machine's list is %v, want the expanded directory %s", f.side.current().Server.Projects, gamma)
	}

	// The same spelling names a listed project to a tool that only reads: what a caller typing
	// `~/alpha` from their own shell history means is that directory, and refusing it as a
	// relative path would be refusing a path the machine can resolve. alpha is used rather
	// than the directory just added, because a project with no config.yaml of its own is what
	// `project add` leaves behind and `status` refuses it at a keyboard too.
	text, refused = opCall(t, f.tools, "status", map[string]any{"project": "~/alpha"})
	wantSaid(t, "status of ~/alpha", text, refused, "alpha")
}

// The machine's two settings cannot be set from a project, and a machine that names one
// without the other, or points its key into a run's reach, is refused at load rather than
// served.
func TestOperatorEndpointSettingsAreTheMachinesAndAreChecked(t *testing.T) {
	f := newOpFixture(t)

	// A project that tries to open an operator door of its own, or to move the machine's key.
	for _, body := range []string{
		"server:\n  operatorPort: 19999\n",
		"server:\n  operatorTokenFile: /etc/shadow\n",
	} {
		dir := filepath.Join(f.root, "ambitious")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, projectConfigName), []byte(opProjectConfig+body), 0o600); err != nil {
			t.Fatalf("write: %v", err)
		}
		_, err := openProject(f.machineFile, dir, projectConfigRequired)
		if err == nil {
			t.Fatalf("a project config that writes %q loaded, and server settings are not a project's to write", body)
		}
		if !strings.Contains(err.Error(), "operator") {
			t.Errorf("the refusal of %q was %q, want it to name the setting", body, err)
		}
	}

	// Half an endpoint is not an endpoint, in either direction.
	for _, body := range []string{
		fmt.Sprintf("server:\n  port: 18765\n  operatorPort: 18766\n"),
		fmt.Sprintf("server:\n  port: 18765\n  operatorTokenFile: %s\n", f.tokenFile),
	} {
		if _, err := loadLayers(writeMachineText(t, body), "", "", projectConfigNone); err == nil {
			t.Errorf("a machine config with half an operator endpoint loaded:\n%s", body)
		}
	}

	// One port for both doors is refused: the socket a run reaches would hold the key.
	both := fmt.Sprintf("server:\n  port: 18765\n  operatorPort: 18765\n  operatorTokenFile: %s\n", f.tokenFile)
	_, err := loadLayers(writeMachineText(t, both), "", "", projectConfigNone)
	if err == nil || !strings.Contains(err.Error(), "two doors") {
		t.Errorf("one port for both listeners was refused with %v, want the two doors said", err)
	}

	// The key inside anything a run can reach is refused, whatever the setting that names
	// the directory is.
	for _, guarded := range []struct{ setting, dir string }{
		{"server.projects", f.alpha},
	} {
		token := filepath.Join(guarded.dir, "operator.token")
		if err := os.WriteFile(token, []byte(f.token+"\n"), operatorTokenPerm); err != nil {
			t.Fatalf("write the token: %v", err)
		}
		body := fmt.Sprintf("server:\n  port: 18765\n  operatorPort: 18766\n  operatorTokenFile: %s\n  projects:\n    - %s\n",
			token, f.alpha)
		_, err := loadLayers(writeMachineText(t, body), "", "", projectConfigNone)
		if err == nil || !strings.Contains(err.Error(), "a run can read") {
			t.Errorf("a token inside %s was accepted (err %v), want the refusal that says a run can read it", guarded.setting, err)
		}
		_ = os.Remove(token)
	}
}

// A project that moves its trees over the machine's key is refused the same way, even though
// the key is named at the machine layer: the run that mounts the log directory is a project's
// run.
func TestOperatorTokenStaysOutsideAProjectsReachableDirs(t *testing.T) {
	root := t.TempDir()
	tokenFile := filepath.Join(root, "operator.token")
	if err := os.WriteFile(tokenFile, []byte("0123456789abcdef0123456789abcdef\n"), operatorTokenPerm); err != nil {
		t.Fatalf("write the token: %v", err)
	}
	projDir := filepath.Join(root, "proj")
	for _, name := range []string{"blocked", "active", "complete"} {
		if err := os.MkdirAll(filepath.Join(projDir, "tickets", name), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	machine := writeMachineText(t, fmt.Sprintf(
		"server:\n  port: 18765\n  operatorPort: 18766\n  operatorTokenFile: %s\n  projects:\n    - %s\n",
		tokenFile, projDir))

	// A project that reads its logs from the directory the machine's key lives in.
	// The setting is rewritten in place rather than a second agent block appended:
	// a duplicated mapping key is a fault of the file that would answer before the
	// containment refusal, and the test would pass having tested the loader.
	body := strings.Replace(opProjectConfig, "  logDir: ./logs", "  logDir: ..\n", 1)
	if body == opProjectConfig {
		t.Fatal("opProjectConfig no longer spells its log directory the way this test rewrites it")
	}
	if err := os.WriteFile(filepath.Join(projDir, projectConfigName), []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, err := openProject(machine, projDir, projectConfigRequired); err == nil {
		t.Error("a project whose log directory is the machine's key directory loaded, and every run of it mounts that key in")
	}
}

// writeMachineText is a machine config written to a path of its own, for a load that is not
// the fixture's.
func writeMachineText(t *testing.T, text string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	return path
}

// With no operator endpoint in the machine's file there is no second door, and nothing about
// the run-facing one changes.
func TestNoOperatorEndpointWhenTheMachineWritesNoPort(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte("server:\n  port: 18765\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg, err := serveConfig(path)
	if err != nil {
		t.Fatalf("serveConfig: %v", err)
	}
	srv, err := newOperatorServer(newServerConfigHolder(path, cfg), path)
	if err != nil {
		t.Fatalf("newOperatorServer with no endpoint: %v", err)
	}
	if srv != nil {
		srv.Close()
		t.Error("an operator listener was built for a machine that never asked for one")
	}
}

// TestServeOpensTheOperatorDoorOnItsOwnPort is the wiring in `serve` itself, which every
// test above stops short of: those drive a handler, and nothing in them notices a serve
// that builds the second listener and never binds it, or binds it on the run-facing port,
// or writes the operator's number into the files a run reads.
//
// So this is one real process with two sockets. The witness is the operator's port, polled
// the way the run-facing port is polled elsewhere, and the HTTP answers have to be taken
// while the child is up, which is why they are captured in the witness and asserted after
// it has been stopped.
func TestServeOpensTheOperatorDoorOnItsOwnPort(t *testing.T) {
	pair := newProjectPair(t)

	runPort, opPort := freePortPair(t)
	token := "the-token-for-the-two-doors-wiring-test"
	tokenFile := filepath.Join(t.TempDir(), operatorTokenFileName)
	if err := os.WriteFile(tokenFile, []byte(token+"\n"), 0o600); err != nil {
		t.Fatalf("write the token file: %v", err)
	}

	machine := writeGlobal(t, fmt.Sprintf(
		"server:\n  port: %d\n  operatorPort: %d\n  operatorTokenFile: %s\n  projects:\n    - %s\n",
		runPort, opPort, tokenFile, pair.alpha))

	// What the two sockets say, read while the server is up: the operator tools behind the
	// token, nothing behind its absence, and one tool behind the run-facing port whether
	// the token is offered there or not - the key to one door opens neither the other nor
	// the first twice.
	var (
		asked     sync.Once
		reached   bool
		keyless   socketAnswer
		wrongKey  socketAnswer
		operator  []string
		runsNoKey []string
		runsKeyed []string
	)
	witness := func() bool {
		if !portHeld(opPort) {
			return false
		}
		asked.Do(func() {
			keyless = postToMCP(t, opPort, "")
			wrongKey = postToMCP(t, opPort, "a-token-somebody-guessed")
			operator, _ = toolsOverSocket(t, opPort, token)
			runsNoKey, _ = toolsOverSocket(t, runPort, "")
			runsKeyed, _ = toolsOverSocket(t, runPort, token)
			reached = true
		})
		return reached
	}

	got := runLineWaitingInChild(t, pair.plain, serveUp, serveWitnessPoll, witness,
		"serve", "-config", machine)

	if got.returned {
		t.Fatalf("serve with an operator endpoint came back with %d instead of serving.\nstdout %s\nstderr %s",
			got.code, got.stdout, got.stderr)
	}
	if !reached {
		t.Fatalf("nothing ever answered on the operator port %d, so the second listener was never opened.\nstdout %s\nstderr %s",
			opPort, got.stdout, got.stderr)
	}

	// A client carrying nothing and a client carrying the wrong thing are refused in exactly
	// the endpoint's own bytes, which is the gate standing in front of a real socket rather
	// than in front of a handler. The bytes are compared and not searched: a refusal that had
	// grown a sentence about what it expected would still contain the words "not authorized".
	for _, c := range []struct {
		word string
		got  socketAnswer
	}{
		{"no bearer token at all", keyless},
		{"a bearer token that is not the machine's", wrongKey},
	} {
		if c.got.code != http.StatusUnauthorized || c.got.body != operatorAuthRefusal {
			t.Errorf("the operator port answered a request carrying %s with %d and body %q, want 401 and exactly %q",
				c.word, c.got.code, c.got.body, operatorAuthRefusal)
		}
	}

	if want := slices.Sorted(slices.Values(operatorToolNames)); !slices.Equal(operator, want) {
		t.Errorf("the operator port offered %v, want the twelve:\n%v", operator, want)
	}
	for _, offered := range [][]string{runsNoKey, runsKeyed} {
		if !slices.Equal(offered, []string{"SubmitResults"}) {
			t.Errorf("the run-facing port offered %v, want only SubmitResults - the token must not widen it, and the operator's tools must not stand on it", offered)
		}
	}

	// Both doors named on the way up, each with its own number, and the file that holds the
	// key to one of them. Whoever wires a client onto a port reads these two lines first.
	for _, want := range []string{
		fmt.Sprintf("MCP server for runs listening @:%d/mcp", runPort),
		fmt.Sprintf("MCP server for operators listening @:%d/mcp", opPort),
		tokenFile,
	} {
		if !strings.Contains(got.stderr, want) {
			t.Errorf("serve's log does not say %q; it was:\n%s", want, got.stderr)
		}
	}
	// The run-facing line says nothing about the second port: a container's URL is copied
	// from the line about the run-facing door, and an operator's number there is a run being
	// told where the machine's key is kept.
	for _, line := range strings.Split(got.stderr, "\n") {
		if strings.Contains(line, "MCP server for runs") && strings.Contains(line, fmt.Sprint(opPort)) {
			t.Errorf("the run-facing startup line names the operator port %d; it was:\n%s", opPort, line)
		}
	}

	// And the files a run of the listed project reads: the run-facing port, and neither the
	// operator's number nor the token.
	body, err := os.ReadFile(filepath.Join(pair.alpha, "orc-agent", "mcp.json"))
	if err != nil {
		t.Fatalf("read the agent MCP config of %s: %v", pair.alpha, err)
	}
	if !strings.Contains(string(body), fmt.Sprintf(":%d/mcp", runPort)) {
		t.Errorf("the agent MCP config does not name the run-facing port %d; it was:\n%s", runPort, body)
	}
	for _, absent := range []string{fmt.Sprint(opPort), token, tokenFile} {
		if strings.Contains(string(body), absent) {
			t.Errorf("the agent MCP config of %s names %q, which belongs to the operator's door and to nobody else; it was:\n%s",
				pair.alpha, absent, body)
		}
	}
}

// socketAnswer is the status line and the body of one raw POST to an MCP endpoint: raw, so a
// refusal can be compared byte for byte with what the endpoint means by one, which no SDK
// client leaves a caller able to do.
type socketAnswer struct {
	code int
	body string
}

// postToMCP posts a request body of its own to 127.0.0.1:port's MCP path under the bearer
// token - empty for a request that carries no credentials. The body it sends is the least a
// request can be: a refusal happens before the transport ever reads it, and a request that
// got through would be answered as the malformed thing it is, which is still not a refusal.
func postToMCP(t *testing.T, port int, token string) socketAnswer {
	t.Helper()

	req, err := http.NewRequest(http.MethodPost, fmt.Sprintf("http://127.0.0.1:%d%s", port, operatorPath), strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("build the request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("post to %d: %v", port, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the answer from %d: %v", port, err)
	}
	return socketAnswer{code: resp.StatusCode, body: string(body)}
}

// toolsOverSocket is a socket-level list of what the MCP endpoint on 127.0.0.1:port offers,
// carried under the bearer token - empty for a client that presents no credentials at all.
// Unlike toolSession, this goes over TCP through whatever gate the listener has.
func toolsOverSocket(t *testing.T, port int, token string) ([]string, error) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cli := mcp.NewClient(&mcp.Implementation{Name: "orc.ai-door-probe", Version: "test"}, nil)
	session, err := cli.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             fmt.Sprintf("http://127.0.0.1:%d%s", port, operatorPath),
		HTTPClient:           &http.Client{Transport: bearerTransport{token: token}},
		DisableStandaloneSSE: true,
		MaxRetries:           -1,
	}, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = session.Close() }()

	res, err := session.ListTools(ctx, nil)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	slices.Sort(names)
	return names, nil
}

// bearerTransport writes one Authorization header on every request it carries, which is the
// whole of what an operator's client adds.
type bearerTransport struct{ token string }

func (b bearerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.token != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// freePortPair is two ports, both free at the moment it answers. freePort twice is not this:
// it scans from a number chosen by process id, so the second call finds the port the first
// released and hands back the same one, and a machine with one port in both slots is refused
// by validateOperatorEndpoint before the child ever starts.
func freePortPair(t *testing.T) (int, int) {
	t.Helper()

	first := 20000 + os.Getpid()%2000
	for a := first; a < first+200; a++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", a))
		if err != nil {
			continue
		}
		for b := a + 1; b < a+200 && b < 32768; b++ {
			ln2, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", b))
			if err != nil {
				continue
			}
			if err := ln.Close(); err != nil {
				t.Fatalf("close the probe listener on %d: %v", a, err)
			}
			if err := ln2.Close(); err != nil {
				t.Fatalf("close the probe listener on %d: %v", b, err)
			}
			return a, b
		}
		_ = ln.Close()
	}
	t.Fatal("no pair of free ports below 32768 to name in a config")
	return 0, 0
}
