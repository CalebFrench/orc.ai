// The list of projects one server watches.
//
// It lives in the machine's own config - ~/.config/orc.ai/config.yaml, or
// $XDG_CONFIG_HOME/orc.ai/config.yaml when that is set - at server.projects, which is
// a server-level setting like the port and the cap: what a process watches belongs to
// the process, not to any one tree.
//
// This file is the list itself - read it, write one key of it, make the mailbox a newly
// listed project needs. cmd_project.go is the command line over the top of it, and
// nothing here watches the list: polling each project in it for tickets, and serving the
// list to something that asks, are later tickets.
//
// The rewrite is done on the decoded document - a tree of yaml.Node - rather than by
// marshalling a config struct, because the file is something a person wrote. They put
// their other settings in it, their comments and their order of keys, and this command
// came for one key of it. Two things give way to the rewrite: the blank lines between
// blocks, which a node does not hold, and the comments that hung off the projects list
// being replaced - written on the `projects:` entries or indented under them - which
// described the entries that are no longer there. Everything else about the file stays,
// including an opening `---` marker and, when the config is a symlink into a repository,
// the link itself: the write goes to the file the link names.
//
// Reading the list takes nothing either: `projects` on its own leaves the tree exactly as
// the file had it, so a command that only looks cannot be the one that rewrote something.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"go.yaml.in/yaml/v4"
)

// The keys the list and its ring sit under, as the machine's config spells them.
const (
	serverKeyInConfig        = "server"
	projectsKeyInConfig      = "projects"
	projectsRootsKeyInConfig = "projectsRoots"
)

// defaultMachineConfigMode is the permission bits of a machine's config that has to be
// written before there was one to copy; an existing file keeps its own.
const defaultMachineConfigMode os.FileMode = 0o644

// machineConfig is the machine's own config file, held as the document it is so that
// one key of it can be rewritten without disturbing any other.
type machineConfig struct {
	// path is the file: $XDG_CONFIG_HOME/orc.ai/config.yaml, or the same under the
	// home directory. It is the name a refusal quotes, whether or not that name is a
	// link - a person looks for the file they wrote, not for wherever it lives.
	path string

	// target is the same file with every symlink walked out of it, which is what the
	// rewrite renames onto. A rename replaces the name it is given, so renaming onto a
	// symlink would leave the real file untouched and turn the link into a regular file
	// that the repository it came from never hears from again.
	target string

	// doc is the file's first document. Its Content is empty when the file held
	// nothing a parse could name - nothing at all, or nothing but comments - which is
	// the case root handles by starting the mapping.
	doc yaml.Node

	// text is the file exactly as it was read. It is kept for that same case: the
	// comments in a file with no settings in it are dropped by the parser, so the
	// rewrite puts them back at the front rather than publishing a file that lost
	// somebody's notes.
	text string

	// bareText says the parse named no settings at all, so text is all the file had.
	bareText bool

	// docStart says the file opens with an explicit `---`, which is the line that says
	// "a document starts here". Encoding a single document leaves it out, so the
	// rewrite puts it back rather than dropping somebody's first line.
	docStart bool

	// mode is the file's own permission bits, handed to the temp file the rewrite
	// publishes.
	mode os.FileMode
}

// openMachineConfig reads the machine's config for editing. A file that is not there is
// not an error - a machine whose config was never written says nothing, and the first
// `project add` writes it - but a file that is there has to read, parse, and hold a
// mapping of settings: this command rewrites one key of what it finds and never
// replaces a file it could not read.
func openMachineConfig() (*machineConfig, error) {
	path, err := globalConfigPath()
	if err != nil {
		return nil, err
	}
	m := &machineConfig{path: path, target: path, mode: defaultMachineConfigMode}

	data, err := os.ReadFile(path)
	switch {
	case err == nil:
		m.text = string(data)
		// A config managed in a dotfiles repository is often a link into it, and the
		// file behind the link is the one the person edits; that is the one to write.
		// A name that resolves to nothing - a link pointing nowhere, which reads as no
		// file at all - keeps the name, and the write replaces the broken link.
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			m.target = resolved
		}
		if info, err := os.Stat(path); err == nil {
			m.mode = info.Mode().Perm()
		}
	case errors.Is(err, fs.ErrNotExist):
		// Nothing to read and nothing to keep.
		return m, nil
	default:
		return nil, err
	}

	docs, err := yamlDocuments(m.text)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	m.docStart = opensWithDocumentMarker(m.text)

	switch len(docs) {
	case 0:
		// An empty file, or one holding only comments: the settings start below the
		// text, which save puts back.
		m.bareText = strings.TrimSpace(m.text) != ""
		m.doc = yaml.Node{Kind: yaml.DocumentNode}
	case 1:
		root := documentContent(docs[0])
		switch {
		case root == nil, root.Kind == yaml.ScalarNode && root.Tag == "!!null":
			// A document that names no settings: the marker on its own, or a marker
			// with nothing under it but comments. That is the same nothing case 0
			// covers, reached through the line that opens the document - the settings
			// start under the text, which keeps whatever was written above.
			m.bareText = strings.TrimSpace(m.text) != ""
			m.doc = yaml.Node{Kind: yaml.DocumentNode}
		case root.Kind != yaml.MappingNode:
			return nil, fmt.Errorf("%s: its document is %s, not a mapping of settings", path, yamlKindWords(root))
		default:
			m.doc = *docs[0]
		}
	default:
		return nil, fmt.Errorf("%s: %d documents in it: this command rewrites one key of one document", path, len(docs))
	}
	return m, nil
}

// opensWithDocumentMarker reports whether the file's first line is the `---` that says a
// document starts here. The encoder writes a single document without one, so a file that
// was written with it would otherwise lose the line - which is the same kind of loss as
// the second document that got the file refused above.
func opensWithDocumentMarker(text string) bool {
	line, _, _ := strings.Cut(strings.TrimLeft(text, "\n"), "\n")
	line = strings.TrimRight(line, " \t")
	return line == "---" || strings.HasPrefix(line, "--- ")
}

// yamlDocuments is every document a file holds. It is asked rather than assumed,
// because the rewrite publishes one document: a second one in the same file would be
// silently dropped, and a file being quietly shortened is not something a command that
// came for one key gets to do.
func yamlDocuments(text string) ([]*yaml.Node, error) {
	dec := yaml.NewDecoder(strings.NewReader(text))
	var docs []*yaml.Node
	for {
		node := new(yaml.Node)
		if err := dec.Decode(node); err != nil {
			if errors.Is(err, io.EOF) {
				return docs, nil
			}
			return nil, err
		}
		docs = append(docs, node)
	}
}

// documentContent is the node the settings live in, or nil when the document holds
// nothing at all. An aliased root is answered as the alias, and openMachineConfig refuses
// it: editing through to what the reference points at would move whatever else in the
// file shares it, which is why `projects: *paths` is refused for the same reason.
func documentContent(doc *yaml.Node) *yaml.Node {
	if doc == nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil
	}
	return doc.Content[0]
}

// yamlKindWords names a node's shape for a refusal, in the words a person writing the
// file would use for it - so the sentence says what was found as well as what was wanted.
func yamlKindWords(node *yaml.Node) string {
	switch node.Kind {
	case yaml.SequenceNode:
		return "a list"
	case yaml.MappingNode:
		return "a block of key: value settings"
	case yaml.ScalarNode:
		if node.Tag == "!!null" {
			return "nothing"
		}
		return "one value"
	case yaml.AliasNode:
		// An anchor's list is read by the loader as if it were written here, but it is
		// written somewhere else, and this command edits what is here: replacing the
		// reference with a list of its own would silently unhook whatever else shared
		// the anchor. So it is named, and refused, and the person writes the list out.
		return "a reference to another part of the file"
	default:
		return "something this command does not recognise"
	}
}

// documentMap is the mapping the settings live in, or nil when the file named none. It
// makes nothing: this is what a read walks, so looking at a config cannot change it.
func (m *machineConfig) documentMap() *yaml.Node {
	if m.doc.Kind != yaml.DocumentNode || len(m.doc.Content) == 0 {
		return nil
	}
	return m.doc.Content[0]
}

// root is the mapping the settings live in, made at the end of the document when the
// file held no mapping to begin with. Only a command that is about to write asks for it;
// a read uses documentMap and leaves the tree as it found it.
func (m *machineConfig) root() *yaml.Node {
	if m.doc.Kind != yaml.DocumentNode {
		m.doc = yaml.Node{Kind: yaml.DocumentNode}
	}
	if len(m.doc.Content) == 0 {
		m.doc.Content = []*yaml.Node{{Kind: yaml.MappingNode, Tag: "!!map"}}
	}
	return m.doc.Content[0]
}

// projects is server.projects as the file holds it: the paths, in the order the file
// lists them. A file that never mentions the key holds an empty list, which is what a
// server that watches nothing reads. Reading is a look and nothing more: the document is
// left exactly as it was parsed, so a caller that reads and never writes cannot be the
// one that reshaped the file.
func (m *machineConfig) projects() ([]string, error) {
	node, err := m.projectsNode(false)
	if err != nil || node == nil {
		return nil, err
	}
	var out []string
	for i, entry := range node.Content {
		if entry.Kind != yaml.ScalarNode || entry.Tag == "!!null" {
			return nil, fmt.Errorf("%s: server.projects[%d] is %s, not a path",
				m.path, i, yamlKindWords(entry))
		}
		out = append(out, entry.Value)
	}
	return out, nil
}

// projectsRoots is server.projectsRoots as the file holds it, each entry expanded the
// way a docker.mounts source is - a leading ~ walked to the home directory, an absolute
// path cleaned - in the order the file lists them. A file that never mentions the key
// holds no roots, which is what `project add` reads as "not ringed" when a person typed
// it and as "refused" when the caller is the operator surface: see project_roots.go.
//
// The shape refusals match projects(): this setting is read off the same document the
// add writes, by a command that never runs the loader, so a list written as a scalar, an
// alias, or an entry that is not a path is said here in the file's own terms rather than
// obeyed as nothing.
func (m *machineConfig) projectsRoots() ([]string, error) {
	server, err := m.serverNode(false)
	if err != nil || server == nil {
		return nil, err
	}
	value, held := yamlMappingLookup(server, projectsRootsKeyInConfig)
	if held > 1 {
		return nil, fmt.Errorf("%s: %s is written %d times in it: one list, written out once, is what this command reads", m.path, projectsRootsSetting, held)
	}
	if value == nil {
		return nil, nil
	}
	if value.Kind == yaml.ScalarNode && value.Tag == "!!null" {
		return nil, nil // `projectsRoots:` with nothing under it names no roots
	}
	if value.Kind != yaml.SequenceNode {
		return nil, fmt.Errorf("%s: %s is %s, not a list of directories", m.path, projectsRootsSetting, yamlKindWords(value))
	}
	out := make([]string, 0, len(value.Content))
	for i, entry := range value.Content {
		if entry.Kind != yaml.ScalarNode || entry.Tag == "!!null" {
			return nil, fmt.Errorf("%s: %s[%d] is %s, not a directory", m.path, projectsRootsSetting, i, yamlKindWords(entry))
		}
		expanded, err := expandProjectsRoot(entry.Value)
		if err != nil {
			return nil, fmt.Errorf("%s: %s[%d]: %w", m.path, projectsRootsSetting, i, err)
		}
		out = append(out, expanded)
	}
	return out, nil
}

// setProjects rewrites server.projects to exactly the paths given, in this order, and
// makes the key and the block it lives in when the file has neither.
//
// The old list's own comments go with it, whether they were written on its entries or
// indented under them: they described the entries being replaced. The comment above the
// `projects:` key belongs to the key, and stays.
func (m *machineConfig) setProjects(list []string) error {
	node, err := m.projectsNode(true)
	if err != nil {
		return err
	}
	*node = yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	for _, path := range list {
		node.Content = append(node.Content, &yaml.Node{
			Kind:  yaml.ScalarNode,
			Tag:   "!!str",
			Value: path,
		})
	}
	return nil
}

// projectsNode finds server.projects, and with create makes the key - and the server
// block above it, if the file has no such block - at the end of the key order they sit
// in. Without create it answers nil for a file that names no list, which is the same
// thing as an empty one, and it changes nothing on the way there: reshaping a node is
// something only a command that then writes the file gets to do.
func (m *machineConfig) projectsNode(create bool) (*yaml.Node, error) {
	server, err := m.serverNode(create)
	if err != nil || server == nil {
		return nil, err
	}

	value, held := yamlMappingLookup(server, projectsKeyInConfig)
	if held > 1 {
		// The loader refuses a file that names the same key twice, so this one is not
		// loadable either way. Reading the first of two and printing it, or editing it
		// and reporting the file as done, would both claim one of them was the list.
		return nil, fmt.Errorf("%s: server.projects is written %d times in it: one list, written out once, is what this command reads and edits", m.path, held)
	}
	switch {
	case value == nil:
		if !create {
			return nil, nil
		}
		value = &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		yamlMappingAdd(server, projectsKeyInConfig, value)
	case value.Kind == yaml.SequenceNode:
	case value.Kind == yaml.ScalarNode && value.Tag == "!!null":
		// `projects:` with nothing under it is an empty list, and an empty list is
		// one this command may fill.
	case value.Kind == yaml.AliasNode:
		// Named apart from the shape refusals below because the fix is different: the
		// list exists, it is just written under an anchor somewhere else in the file,
		// and editing it here would move whatever else shares that anchor.
		return nil, fmt.Errorf("%s: server.projects is %s: write the list out where the key is",
			m.path, yamlKindWords(value))
	case create:
		// Anything else - a single path written as a scalar, a mapping of them - is
		// not a list this command can rewrite without throwing away what it found,
		// and the loader refuses it too. Refuse, and say what to fix.
		return nil, fmt.Errorf("%s: server.projects is %s, not a list of paths",
			m.path, yamlKindWords(value))
	default:
		return nil, nil
	}
	return value, nil
}

// serverNode is the server: block. With create it is made at the end of the file's key
// order when the file has no one, which keeps every key that was written where it was.
// A block that holds something other than settings - a list, a value - is refused
// rather than replaced: the command came for one key of it and has nothing to say about
// the rest of the file.
func (m *machineConfig) serverNode(create bool) (*yaml.Node, error) {
	root := m.documentMap()
	if root == nil {
		if !create {
			return nil, nil
		}
		root = m.root()
	}

	value, held := yamlMappingLookup(root, serverKeyInConfig)
	if held > 1 {
		return nil, fmt.Errorf("%s: server is written %d times in it: one block of server settings, written once, is what this command reads and edits", m.path, held)
	}
	switch {
	case value == nil:
		if !create {
			return nil, nil
		}
		value = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		yamlMappingAdd(root, serverKeyInConfig, value)
	case value.Kind == yaml.MappingNode:
		if create {
			// A block written on one line, `server: {port: 8765}`, would take the list
			// onto that line with it; the flow style goes, and the settings inside stay.
			// A read leaves it alone - the style is the file's, not this command's.
			value.Style = 0
		}
	case value.Kind == yaml.ScalarNode && value.Tag == "!!null":
		// `server:` with nothing under it is a block with no settings in it, which
		// names no projects: a read answers that and stops. Only a write turns it into
		// the block it is about to put one in, and the comment above it is about the
		// block, so it outlives the shape changing.
		if !create {
			return nil, nil
		}
		head := value.HeadComment
		*value = yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		value.HeadComment = head
	default:
		return nil, fmt.Errorf("%s: server is %s, not a block of settings",
			m.path, yamlKindWords(value))
	}
	return value, nil
}

// yamlMappingLookup is the value a key of a mapping node holds and how many times the
// file wrote that key, the first value being the one the loader reads. Only the value is
// what this command rewrites - the key it sits under keeps its place in the file either
// way - and the count is there so a caller about to edit can refuse to edit one of two
// blocks and report the file as done.
func yamlMappingLookup(m *yaml.Node, key string) (value *yaml.Node, held int) {
	if m == nil || m.Kind != yaml.MappingNode {
		return nil, 0
	}
	for i := 0; i+1 < len(m.Content); i += 2 {
		if k := m.Content[i]; k.Kind == yaml.ScalarNode && k.Value == key {
			held++
			if value == nil {
				value = m.Content[i+1]
			}
		}
	}
	return value, held
}

// yamlMappingAdd appends a key to a mapping, at the end of the order the file already
// has.
func yamlMappingAdd(m *yaml.Node, key string, value *yaml.Node) {
	m.Content = append(m.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: key}, value)
}

// save writes the file back.
//
// The write is a temp file in the same directory and a rename onto the name, so a reader
// sees the old file or the new one, never a half-written one, and a command that dies
// partway leaves the file it started from. It goes to target rather than path: where the
// config actually is, so that a config which is a symlink into somebody's repository is
// written through the link and stays a link.
//
// A failure names the file the command came for, not the temp name that the failure
// happened on - that one is already gone by the time anybody reads the message.
func (m *machineConfig) save() error {
	body, err := m.encode()
	if err != nil {
		return fmt.Errorf("%s: %w", m.path, err)
	}
	if err := writeFileAtomically(m.target, body, m.mode); err != nil {
		return fmt.Errorf("cannot write %s: %w", m.path, err)
	}
	return nil
}

// encode is the document as text, at the two-space indent every config file of this
// project is written at, behind the original text when the parse named no settings in
// it - a file of comments only, whose comments the parser drops and this does not.
func (m *machineConfig) encode() (string, error) {
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&m.doc); err != nil {
		return "", err
	}
	if err := enc.Close(); err != nil {
		return "", err
	}
	if m.bareText {
		// The original text goes back in front of the settings: it is all the file had,
		// comments included, and it already carries the `---` it opened with.
		return strings.TrimRight(m.text, "\n") + "\n\n" + buf.String(), nil
	}
	if m.docStart {
		// The encoder writes one document without its opening marker, so the marker the
		// file had is put back in front of what it wrote.
		return "---\n" + buf.String(), nil
	}
	return buf.String(), nil
}

// listedProjects is server.projects in the machine's config, in the order the file
// holds it. A file that is not there, or holds no such key, lists nothing.
func listedProjects() ([]string, error) {
	machine, err := openMachineConfig()
	if err != nil {
		return nil, err
	}
	return machine.projects()
}

// addProjectResult is what `project add` did: the absolute path it put in the list, and
// what it found and made in the project's mailbox on the way.
type addProjectResult struct {
	Added string

	// NoProjectConfig says the directory held no config.yaml of its own, so the mailbox
	// it got is the default one rather than one the project named. It is carried for the
	// caller that cannot see the machine: the CLI says the same fact with the `created`
	// lines it prints, and a reply that travels further than a terminal has to name the
	// three directories in words. A directory holding a config that will not load is not
	// this case - that one is Mailbox.ConfigProblem.
	NoProjectConfig bool

	// DefaultMailbox is the three default mailbox directories the project took because
	// it held no config, whether this add made them or they were already standing -
	// which is the whole mailbox the reply has to name, not just the half that got
	// created now. Empty when the project's own config said where its tickets live.
	DefaultMailbox []string

	// Mailbox is the project's mailbox as this command found it - the directories it
	// had to make, and, if the project's config refused to be read, why the defaults
	// stood in for what it would have named.
	Mailbox mailboxSetup

	// Unservable is every project on the list now - this one and the others - that this
	// machine cannot serve, each with the fault that says why, in the order the list holds
	// them. The added project being among them is the news whoever typed `add` needs; the others
	// are the same faults the running server warns about at every reload, said again to the one
	// person standing at the machine. Being listed is not the same as being watched, and this is
	// the command's way of saying which is which. There is no half-said field beside it: everything
	// this command can fail at comes before the file is written, and nothing that comes after the
	// write is allowed to talk it out of an add it has already done.
	Unservable []projectFault
}

// addProject puts dir in the machine's list of watched projects under the keyboard
// rules: what a person typed, and what a person can go and look at afterwards.
func addProject(arg string) (addProjectResult, error) {
	return addProjectUnder(arg, keyboardProjectAdd)
}

// addProjectUnder puts dir in the machine's list of watched projects: the path made
// absolute first, then the ring - server.projectsRoots, as the rules read it - then the
// three mailbox directories the project will need, then the file with one more entry in
// it.
//
// It refuses a path that is not a directory, and one that is already listed - under
// that spelling or another, since a symlink and the directory it points at are one
// project and would be watched twice.
//
// The ring is asked before anything is created, and the creation is everything after it:
// a path outside every root leaves no mailbox directories and no list entry, because the
// gate stands above the mailbox step and the save, which are the only two writes this
// command makes. A refusal that mkdir'd tickets/ on its way out is the exact harm the
// ring was cut for.
func addProjectUnder(arg string, rules projectAddRules) (addProjectResult, error) {
	dir, err := absProjectPath(arg)
	if err != nil {
		return addProjectResult{}, err
	}

	info, err := os.Stat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return addProjectResult{}, fmt.Errorf("%s is not there: a project has to be a directory that exists", dir)
	case err != nil:
		return addProjectResult{}, err
	case !info.IsDir():
		return addProjectResult{}, fmt.Errorf("%s is not a directory", dir)
	}

	machine, err := openMachineConfig()
	if err != nil {
		return addProjectResult{}, err
	}

	// The ring before the list and before either write: "may a project be opened here"
	// is the machine's answer, and a machine whose roots are miswritten is told so even
	// about a path that is already on the list. dir is absolute and cleaned by
	// absProjectPath - which is also what every later step works on - and the gate
	// resolves what symlinks remain out of it, so containment is the filesystem's and
	// not the string's. See project_roots.go for the whole of that reasoning.
	roots, err := machine.projectsRoots()
	if err != nil {
		return addProjectResult{}, err
	}
	if err := rules.gateWithinRoots(dir, roots, machine.path); err != nil {
		return addProjectResult{}, err
	}

	current, err := machine.projects()
	if err != nil {
		return addProjectResult{}, err
	}
	if held, ok := matchProject(current, dir); ok {
		return addProjectResult{}, fmt.Errorf("%s is already listed as %s", dir, held)
	}

	// And the directory's own promise before its mailbox is made: under the message
	// rules a directory with no config.yaml is refused until the caller says it means
	// the default mailbox, so the refusal creates nothing either. It is asked after the
	// already-listed lookup because a listed project's news is that it is listed.
	if err := rules.gateProjectConfig(dir); err != nil {
		return addProjectResult{}, err
	}
	// Whether that promise was made is a fact about the directory, kept for the reply:
	// a config that exists but will not load is Mailbox.ConfigProblem's to say.
	noConfig := holdsNoProjectConfig(dir)

	// The new list is assembled in memory first, because that is where the file's
	// shape gets objected to - a server.projects holding something that is not a list
	// is refused here, before anything is written for a project that will not be
	// listed. setProjects writes nothing; save is the one and only write of a command
	// that came for one key of the machine's config.
	list := append(current, dir)
	if err := machine.setProjects(list); err != nil {
		return addProjectResult{}, err
	}

	// Then the mailbox, ahead of the file that lists the project: a server that starts
	// watching a project with no tickets in it should find the three directories there
	// rather than fail to look. The order has a price - a config write that fails after
	// this leaves three empty directories under a project that is not listed - and it is
	// the cheaper one: nothing reads an unlisted project, and the next add of it finds
	// the mailbox there and claims none of it.
	mailbox, err := ensureProjectMailbox(dir)
	if err != nil {
		return addProjectResult{}, err
	}

	if err := machine.save(); err != nil {
		return addProjectResult{}, err
	}

	// And the list re-walked now that this project is on it. A project is added to a machine,
	// not to itself: the two faults that are about the set - a directory name another project
	// has, an agent or log directory another project holds - can be answered only once the new
	// entry is part of the list, and the person who just typed `add` is the one to be told.
	// Every other project on the list is walked with it, so a machine that has been quietly
	// holding a project it cannot serve says so again rather than keeping it to itself.
	//
	// The list walked is the one this command wrote, not the file read back out of, which is what
	// leaves nothing after the save able to answer with an error. `add` was asked to list a directory;
	// it has listed it; a report it cannot finish is a sentence to be said, and a failure returned here
	// would send a person to add a project that is already on the list. They are the same list either
	// way - `machine.projects` reads the tree `setProjects` reshaped a moment ago and never goes near
	// the file - so all this changes is what can come back from it.
	res := addProjectResult{Added: dir, Mailbox: mailbox, NoProjectConfig: noConfig}
	if noConfig {
		res.DefaultMailbox = defaultProjectMailbox(dir)
	}
	for _, r := range readListedProjects(machine.path, list) {
		if r.fault == nil {
			continue
		}
		// The entry this command added, faulted by its own file, is not said from here. The two
		// questions this walk asks are about the set, and the added directory is now part of it; a
		// fault of its own config is not one of them, and ensureProjectMailbox above has just read
		// that file to find the project's mailbox, falling back to the default directories and
		// saying the refusal itself when there is a file that will not load. The entry most likely to
		// carry such a fault is this one, because `add` makes a project's three mailbox directories and
		// writes no config.yaml at all - so warning here would tell a person to mend a file this
		// command knows they have not written yet. `project list`, `status` and the server say it
		// once there is a file to say it about.
		//
		// `!r.setLevel` is the half that keeps this from swallowing the news the walk is here for.
		// A name another listed project already has is decided before this entry's file is opened,
		// so such a reading arrives with no config in hand and a directory holding none, and reads
		// like the case above but for the field that says where the fault came from. It is the fault
		// of the set, and the set is what this re-walk exists to report: adding a second `beta`
		// beside a `beta` that is already listed is exactly the mistake the person typing `add` is
		// making, and `project list` marks it a moment later.
		if sameProject(r.entry, dir) && !r.setLevel && r.cfg == nil && holdsNoProjectConfig(r.entry) {
			continue
		}
		res.Unservable = append(res.Unservable, projectFault{Project: r.entry, Err: r.fault})
	}
	return res, nil
}

// removeProject drops dir from the machine's list and answers the entry it dropped,
// which is the path as the file had it.
//
// It touches nothing else. The mailbox, its tickets, the worktrees cut from the
// repository, the branches and the logs are all left exactly where they are: a project
// that is no longer watched is not a project that is being deleted, and `task remove`
// is the command that takes a task's own pieces away. Because nothing is looked at
// outside the config file, a project whose directory has already been moved away can
// still be dropped from the list.
func removeProject(arg string) (string, error) {
	dir, err := absProjectPath(arg)
	if err != nil {
		return "", err
	}

	machine, err := openMachineConfig()
	if err != nil {
		return "", err
	}
	current, err := machine.projects()
	if err != nil {
		return "", err
	}
	dropped, ok := matchProject(current, dir)
	if !ok {
		// A list edited by hand can hold an entry that resolves nowhere - `./alpha`, which
		// every loader refuses - and then there is no absolute path to compare it with.
		// Comparing the two as written is the one way to name such an entry back, and
		// remove is the command that ought to be able to clean up a machine's file.
		dropped, ok = matchListedText(current, arg)
	}
	if !ok {
		if len(current) == 0 {
			return "", fmt.Errorf("%s is not listed, and nothing else is either: orc.ai project add <path> lists one", dir)
		}
		return "", fmt.Errorf("%s is not listed; the projects that are: %s", dir, strings.Join(current, ", "))
	}

	// Every entry that resolves to that project goes, not just the one spelled the same:
	// a list written by hand can hold a directory and a link to it, and leaving the
	// second behind would have the server watch a project the person just said to stop
	// watching, under a name `remove` has already refused to remove twice.
	want := projectIdentity(dropped)
	var kept []string
	for _, entry := range current {
		if projectIdentity(entry) != want {
			kept = append(kept, entry)
		}
	}
	if err := machine.setProjects(kept); err != nil {
		return "", err
	}
	if err := machine.save(); err != nil {
		return "", err
	}
	return dropped, nil
}

// absProjectPath is a project path as the list holds it: absolute and cleaned, so the
// one spelling a person typed and the one a server compares are the same string.
func absProjectPath(arg string) (string, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return "", errors.New("an empty path names no project")
	}
	return filepath.Abs(arg)
}

// matchProject is the lookup add and remove both make: does the list already hold this
// path, under any spelling of it? A symlink and the directory it points at answer yes
// to each other, which is the point: two spellings of one directory would be watched
// twice, and twice means two worktree roots cut over one repository.
func matchProject(listed []string, path string) (string, bool) {
	want := projectIdentity(path)
	for _, entry := range listed {
		if projectIdentity(entry) == want {
			return entry, true
		}
	}
	return "", false
}

// matchListedText is the lookup remove falls back to when resolving answered nothing:
// does the list hold this path written the way the argument wrote it?
//
// It exists for the entry that resolves nowhere. `./alpha` in server.projects is refused
// by every load (validateProjects), because a relative entry means a different project
// from every directory, and absProjectPath therefore turns the argument into a path under
// the working directory with nothing in common with what the file said - so a broken
// entry, and only a broken entry, can be matched no other way. Cleaning both sides is
// enough: two spellings of one relative path mean the same nowhere.
//
// `project add` never asks, and cannot be fooled by it: an entry this can match is one no
// load accepts, and add compares the absolute path it is about to write.
func matchListedText(listed []string, arg string) (string, bool) {
	want := filepath.Clean(strings.TrimSpace(arg))
	if want == "" {
		return "", false
	}
	for _, entry := range listed {
		if filepath.Clean(entry) == want {
			return entry, true
		}
	}
	return "", false
}

// projectIdentity is a path as the list compares them: what the name resolves through
// every symlink to. A path that is not there - one listed for a directory since moved
// away - answers as itself, cleaned, which is still the same answer as its own.
//
// Everything reaching this from a loaded config is absolute by the time it gets here:
// loadLayers refuses a relative server.projects entry (validateProjects), and `-C`,
// `status <path>` and `project add` all come through absProjectPath. That is not
// decoration. EvalSymlinks resolves a relative path against the working directory of the
// process, so a relative entry would compare equal to a project only from one directory
// and to nothing from every other - a comparison that answers differently depending on
// where a person typed the command, which is the one thing this function is for.
//
// The three commands that edit the list are the callers that do not go through the loader:
// `project list`, `project add` and `project remove` read the machine's file as it stands
// (openMachineConfig), so an entry reaching this from one of them can be the relative one
// a load would have refused. That is why removeProject falls back to comparing the entries
// as written (matchListedText) rather than answering "not listed" about an entry the
// person can see in the file, and why nothing here pretends to resolve a relative path.
func projectIdentity(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

// The three mailbox directories of a project whose config will not say: the same three
// ./tickets ones the loader defaults to - see the top of loadConfig, where they are set
// - reached under the project rather than under whatever directory the command was run
// from, since it is that project's own tickets these are meant to hold.
//
// They are reached on the way past a config that refused to load, past a directory that
// holds no config at all (the message rules' gate names them, and addProjectResult
// carries them so the operator reply can), and nowhere else - which is why they are
// spelled out here rather than read from a loader that has just failed or was never run.
func defaultProjectMailbox(root string) []string {
	return []string{
		filepath.Join(root, "tickets", "blocked"),
		filepath.Join(root, "tickets", "active"),
		filepath.Join(root, "tickets", "complete"),
	}
}

// mailboxSetup is a project's mailbox as `project add` found it: the directories it had
// to make, and the reason the project's own config did not say which three those are.
type mailboxSetup struct {
	Created []string

	// ConfigProblem is why the default ./tickets directories were used instead of the
	// ones the project's config names. It is not a failed add: a project whose config
	// is broken is a project the server marks invalid, not one this command refuses to
	// list, so it costs a line on stderr and nothing else.
	ConfigProblem error
}

// projectMailboxDirs is a project's three mailbox directories, blocked, active and
// complete: the ones its own config names, or ./tickets/{blocked,active,complete} under
// the project when it names none, along with the reason it said none, if it refused to
// say at all.
//
// The project's config is read through the loader, so what its file says wins over what
// this machine's file defaults it to - the layering every other setting has - and with
// the project's own directory as the base the loader resolves relative paths against,
// so `blocked: ./tickets` means that project's tickets whoever ran the command and from
// wherever they ran it.
//
// That base is why there is no chdir here. A chdir is the whole process's, which a
// helper that reads one project on the way to a list of them should not be doing; the
// rule the watcher has to keep as well - a project's paths resolve against that project,
// including a mailbox default the machine's file names - is now a parameter rather than
// a directory to stand in.
func projectMailboxDirs(root string) (dirs []string, problem error) {
	fallback := defaultProjectMailbox(root)

	cfg, err := loadLayers("", filepath.Join(root, projectConfigName), root, projectConfigOptional)
	if err != nil {
		return fallback, err
	}
	if cfg.Mailbox.Blocked == "" || cfg.Mailbox.Active == "" || cfg.Mailbox.Complete == "" {
		// Not a config the loader would accept, so it cannot be the one that says
		// where this project's tickets are.
		return fallback, errors.New("its config leaves a mailbox directory unset")
	}
	return []string{cfg.Mailbox.Blocked, cfg.Mailbox.Active, cfg.Mailbox.Complete}, nil
}

// ensureProjectMailbox makes the project's three mailbox directories and answers the
// ones that had to be made, in the order they are listed. Directories already there are
// left alone and not claimed: `add` is run against projects that already have tickets,
// and a list of what it created says nothing that is not news.
//
// Where this project's mailbox is comes from reading the project; making what is missing
// is makeMailboxDirs, which a server taking a project on calls with the directories its
// own config named.
func ensureProjectMailbox(root string) (mailboxSetup, error) {
	dirs, problem := projectMailboxDirs(root)
	setup := mailboxSetup{ConfigProblem: problem}

	created, err := makeMailboxDirs(dirs)
	setup.Created = created
	return setup, err
}

// makeMailboxDirs makes the three directories of one mailbox and answers, in the order they were
// given, the ones that had to be made. It is the half that `orc.ai project add` and a server
// taking a project on both need, which is why it takes the directories rather than a project:
// `add` works them out by reading the project, and a server has a config already resolved
// against the project and reads them off that.
//
// All of them are looked at before any of them is made. They are one mailbox, and a project
// refused at the third should not have two standing under it - the same rule that keeps the
// config's shape being objected to before the mailbox is built. See mailboxTargetUsable, which is
// the looking.
func makeMailboxDirs(dirs []string) ([]string, error) {
	var created []string
	for _, dir := range dirs {
		if err := mailboxTargetUsable(dir); err != nil {
			return nil, err
		}
	}
	for _, dir := range dirs {
		if isDir(dir) {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return created, fmt.Errorf("cannot make the mailbox directory %s: %w", dir, err)
		}
		created = append(created, dir)
	}
	return created, nil
}

// mailboxTargetUsable refuses a mailbox path that stands in the way as something other
// than a directory, along with anything above it that does: MkdirAll would have made the
// directories it could before reaching the obstruction, which is half a mailbox left by
// an add that refused. A directory, or a link to one, is the mailbox already being there.
func mailboxTargetUsable(path string) error {
	for dir := filepath.Clean(path); ; {
		info, err := os.Stat(dir)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			// Nothing here, unless it is a link pointing at nothing, which Stat cannot
			// tell from a gap and MkdirAll refuses to fill.
			if _, lerr := os.Lstat(dir); lerr == nil {
				return fmt.Errorf("cannot make the mailbox directory %s: %s is a link to nowhere", path, dir)
			}
			return nil
		}
		if !info.IsDir() {
			return fmt.Errorf("cannot make the mailbox directory %s: %s is in the way, and it is not a directory", path, dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

// watchedProjects is the startup line's statement of what this process watches: the list
// when it has one, and the absence said outright when it has none, which is the
// difference between a server that watches nothing and one whose mailbox nobody filled
// in. It is the clause after "Watching ", which is what serve prints it into.
func watchedProjects(cfg *OrcAiConfig) string {
	if len(cfg.Server.Projects) == 0 {
		return "nothing: server.projects is empty, so this server watches no project. orc.ai project add <path> lists one"
	}
	word := "projects"
	if len(cfg.Server.Projects) == 1 {
		word = "project"
	}
	return fmt.Sprintf("%d %s: %s", len(cfg.Server.Projects), word, strings.Join(cfg.Server.Projects, ", "))
}
