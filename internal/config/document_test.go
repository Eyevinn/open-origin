package config

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This file is the mirror of document.go: which file a node may write, what
// bytes go into it, how they get there without a torn read, and the tag a
// transaction is pinned against.
//
// Every test here works against a real file in a real directory, because all
// four questions are about the filesystem rather than about a value. Where a
// test proves a negative — that Load writes nothing, that a rejected write
// leaves the target untouched — it proves it by taking the permission away and
// checking bytes, mtime and the directory listing afterwards, not by asserting
// that no error came back.

// writeConfigFile puts a document where a test can open it, and returns the
// path. Every test here needs a real file, because what is under test is which
// file a node may write and what reaches it.
func writeConfigFile(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.cue")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatalf("writing the test document: %v", err)
	}
	return path
}

// resolve canonicalises a path the way OpenDocument does, so an expectation can
// be written as the path a test created rather than as the path a symlinked
// temporary directory turns it into.
func resolve(t *testing.T, path string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		t.Fatalf("resolving %s: %v", path, err)
	}
	return filepath.Join(dir, filepath.Base(path))
}

// TestTheWritableSourceRuleIsWrittenOverFileSources is ADR-0011. Each case names
// the refusal it expects a substring of, because "refused" is not the property —
// "refused for a reason an operator can act on" is.
func TestTheWritableSourceRuleIsWrittenOverFileSources(t *testing.T) {
	path := writeConfigFile(t, "node: role: \"packager\"\n")
	other := writeConfigFile(t, "logging: level: \"debug\"\n")

	cases := []struct {
		name    string
		sources []Source
		want    string // empty means it must resolve
		chosen  string
	}{
		{
			name:    "one file and no marker names itself",
			sources: []Source{FromFile(path)},
			chosen:  path,
		},
		{
			name:    "one file that is marked anyway",
			sources: []Source{FromFile(path).Writable()},
			chosen:  path,
		},
		{
			name:    "several files with exactly one marked",
			sources: []Source{FromFile(other), FromFile(path).Writable()},
			chosen:  path,
		},
		{
			name:    "several files and none marked",
			sources: []Source{FromFile(other), FromFile(path)},
			want:    "none is marked writable",
		},
		{
			name:    "several files and more than one marked",
			sources: []Source{FromFile(other).Writable(), FromFile(path).Writable()},
			want:    "only one may be",
		},
		{
			name:    "no file source at all",
			sources: []Source{FromBytes("body.cue", []byte("node: role: \"packager\"\n"))},
			want:    "no configuration file in the precedence chain",
		},
		{
			name:    "no sources at all",
			sources: nil,
			want:    "no configuration file in the precedence chain",
		},
		{
			// A marked layer that has no file is a caller's mistake, and the
			// message has to say which layer it was: "not writable" without a
			// name sends the reader to the wrong one of three.
			name:    "bytes marked writable are refused by name",
			sources: []Source{FromBytes("body.cue", nil).Writable()},
			want:    "body.cue is not a file source",
		},
		{
			name:    "fields marked writable are refused by name",
			sources: []Source{FromFile(path), FromFields("flags", map[string]any{}).Writable()},
			want:    "flags is not a file source",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			doc, err := OpenDocument(c.sources...)
			if c.want == "" {
				if err != nil {
					t.Fatalf("OpenDocument: %v", err)
				}
				// Path is the resolved target: t.TempDir sits under a symlinked
				// /var on macOS, so the expectation is canonicalised the same
				// way rather than compared against the spelling that went in.
				// The two candidate files are in different directories, so this
				// is what tells "chose the marked one" from "chose a config.cue".
				if want := resolve(t, c.chosen); doc.Path() != want {
					t.Errorf("wrote back %s, want %s", doc.Path(), want)
				}
				return
			}
			if err == nil {
				t.Fatalf("OpenDocument resolved %s, which should have been refused", doc.Path())
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("refusal does not say %q:\n%v", c.want, err)
			}
		})
	}
}

// TestANodeStartedWithAFlagIsStillWritable is the case the rule is written over
// file sources *for*. A node started with -control-addr has two sources — the
// file and the flag layer — and a rule counting sources rather than files would
// refuse to write the one file it has. The pair below is exactly the one
// serveFlags.sources assembles.
func TestANodeStartedWithAFlagIsStillWritable(t *testing.T) {
	path := writeConfigFile(t, "node: role: \"packager\"\n")

	doc, err := OpenDocument(
		FromFile(path),
		FromFields("flags", map[string]any{
			"listeners": map[string]any{"control": map[string]any{"host": "0.0.0.0", "port": 8080}},
		}),
	)
	if err != nil {
		t.Fatalf("a node with a flag layer was refused a writable document: %v", err)
	}
	if got := len(doc.Sources()); got != 2 {
		t.Errorf("the returned chain has %d layers, want the 2 that were passed in", got)
	}
}

// TestRenderReturnsTheOperatorsDocumentAndNotTheEffectiveRendering is the trap
// this whole file exists to avoid. Effective() materialises every built-in
// default and — worse — has already merged each template's fields into the
// channel that named it, so writing it back would give the channel its own copy
// of everything it inherited and sever it from the template for good.
func TestRenderReturnsTheOperatorsDocumentAndNotTheEffectiveRendering(t *testing.T) {
	source, err := os.ReadFile(filepath.Join("testdata", "cases", "channel-template", "config.cue"))
	if err != nil {
		t.Fatalf("reading the case document: %v", err)
	}
	path := writeConfigFile(t, string(source))

	doc, err := OpenDocument(FromFile(path))
	if err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}
	rendered, err := doc.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	text := string(rendered)

	// The channel still *names* its template rather than carrying its fields.
	if !strings.Contains(text, "template:") {
		t.Errorf("the rendered document no longer names a template:\n%s", text)
	}
	// Two fields no operator wrote, one from the built-in layer of a different
	// subtree and one from the channel defaults, standing in for every default
	// the effective rendering would have baked in.
	for _, leaked := range []string{"maxChannels", "readHeaderTimeout"} {
		if strings.Contains(text, leaked) {
			t.Errorf("the rendered document carries %s, which the operator never wrote:\n%s", leaked, text)
		}
	}
	// With nothing staged the round trip is the operator's file, byte for byte,
	// comments included.
	if text != string(source) {
		t.Errorf("rendering an unedited document changed it:\n--- source\n%s\n--- rendered\n%s", source, text)
	}

	// And the contrast, measured rather than asserted: what Effective() would
	// have written back instead.
	cfg, err := Load(FromBytes("config.cue", source))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	effective := string(cfg.Effective())
	if !strings.Contains(effective, "readHeaderTimeout") {
		t.Fatalf("the effective rendering no longer materialises defaults; the trap this test guards has moved")
	}
	t.Logf("document is %d bytes, the effective rendering of the same document is %d",
		len(rendered), len(effective))
}

// TestStagingIsTextInAndTextOut covers the four channel/template mutations and
// the whole-document one. The bodies go in as CUE text and come out as CUE text,
// which is what keeps cuelang's types out of this package's exported surface.
func TestStagingIsTextInAndTextOut(t *testing.T) {
	path := writeConfigFile(t, `templates: {
	fast: heartbeatInterval: "2s"
	slow: heartbeatInterval: "30s"
}

channels: {
	news: template: "fast"
	weather: {}
}
`)

	doc, err := OpenDocument(FromFile(path))
	if err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}

	// A braced body and a bare field list mean the same thing, because an API
	// body arrives as the first and an operator writes the second.
	if err := doc.StageChannel("sports", []byte(`{template: "fast", heartbeatInterval: "500ms"}`)); err != nil {
		t.Fatalf("StageChannel: %v", err)
	}
	if err := doc.StageTemplate("fast", []byte("heartbeatInterval: \"1s\"\n")); err != nil {
		t.Fatalf("StageTemplate: %v", err)
	}
	if err := doc.DeleteChannel("weather"); err != nil {
		t.Fatalf("DeleteChannel: %v", err)
	}
	if err := doc.DeleteTemplate("slow"); err != nil {
		t.Fatalf("DeleteTemplate: %v", err)
	}

	rendered, err := doc.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	text := string(rendered)
	for _, want := range []string{"sports", "500ms", `heartbeatInterval: "1s"`} {
		if !strings.Contains(text, want) {
			t.Errorf("the staged document does not carry %q:\n%s", want, text)
		}
	}
	for _, gone := range []string{"weather", "slow", "30s"} {
		if strings.Contains(text, gone) {
			t.Errorf("the staged document still carries %q, which was deleted:\n%s", gone, text)
		}
	}
	// What was staged has to be what loads, or the transaction validates one
	// document and writes another.
	if _, err := Load(doc.Sources()...); err != nil {
		t.Fatalf("the staged document does not load: %v", err)
	}

	// Replacing a channel's body is a replacement and not a merge: a field the
	// operator dropped has to leave the document rather than survive invisibly.
	if err := doc.StageChannel("sports", []byte(`{template: "fast"}`)); err != nil {
		t.Fatalf("StageChannel: %v", err)
	}
	rendered, err = doc.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(string(rendered), "500ms") {
		t.Errorf("a replaced channel body kept a field the replacement did not declare:\n%s", rendered)
	}

	// Deleting what is not declared is refused rather than ignored, so a caller
	// can tell "removed" from "was never here".
	if err := doc.DeleteChannel("weather"); err == nil {
		t.Error("deleting an undeclared channel was accepted")
	}
	if err := doc.DeleteTemplate("slow"); err == nil {
		t.Error("deleting an undeclared template was accepted")
	}

	// Replace is the whole-document case, and a document that does not parse is
	// refused where it is staged rather than at Load.
	if err := doc.Replace([]byte("channels: {\n")); err == nil {
		t.Error("Replace accepted a document that does not parse")
	}
	if err := doc.Replace([]byte("node: role: \"packager\"\n")); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	rendered, err = doc.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if strings.Contains(string(rendered), "channels") {
		t.Errorf("Replace left the old document behind:\n%s", rendered)
	}
}

// TestStagingIntoADocumentThatDeclaresNoChannels is the empty-file case: the
// section has to be declared before anything can go in it.
func TestStagingIntoADocumentThatDeclaresNoChannels(t *testing.T) {
	path := writeConfigFile(t, "node: role: \"packager\"\n")
	doc, err := OpenDocument(FromFile(path))
	if err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}
	if err := doc.StageChannel("news", []byte(`{heartbeatInterval: "2s"}`)); err != nil {
		t.Fatalf("StageChannel: %v", err)
	}
	if _, err := Load(doc.Sources()...); err != nil {
		t.Fatalf("the staged document does not load: %v", err)
	}

	// A channel id that is not a bare CUE identifier still has to be stageable;
	// operators name channels with hyphens.
	if err := doc.StageChannel("bbc-one", []byte(`{heartbeatInterval: "2s"}`)); err != nil {
		t.Fatalf("StageChannel with a quoted label: %v", err)
	}
	cfg, err := Load(doc.Sources()...)
	if err != nil {
		t.Fatalf("the staged document does not load: %v", err)
	}
	if _, ok := cfg.Channels["bbc-one"]; !ok {
		t.Errorf("the staged channel did not survive the round trip: %v", cfg.ChannelIDs())
	}
}

// TestSourcesValidateTheStagedDocumentThroughTheWholeChain is why Sources hands
// back the caller's chain rather than the document alone. The flag layer still
// sits above the file, so an edit a flag overrides fails at the field it would
// have failed at on a SIGHUP — and not in some later reload nobody was watching.
func TestSourcesValidateTheStagedDocumentThroughTheWholeChain(t *testing.T) {
	path := writeConfigFile(t, "node: role: \"packager\"\n")

	// The flag layer sets the same leaf the edit below sets, to a value the
	// schema's own assertion refuses.
	flags := FromFields("flags", map[string]any{
		"channels": map[string]any{"news": map[string]any{"heartbeatInterval": "0s"}},
	})

	doc, err := OpenDocument(FromFile(path), flags)
	if err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}
	if err := doc.StageChannel("news", []byte(`{heartbeatInterval: "2s"}`)); err != nil {
		t.Fatalf("StageChannel: %v", err)
	}

	// On its own the staged document is valid, which is exactly the trap: a
	// transaction that validated only the file would commit this.
	rendered, err := doc.Render()
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if _, err := Load(FromBytes("config.cue", rendered)); err != nil {
		t.Fatalf("the staged document is invalid on its own, so the test proves nothing: %v", err)
	}

	_, err = Load(doc.Sources()...)
	if err == nil {
		t.Fatal("the staged document validated even though the flag layer contradicts it")
	}
	var invalid *Error
	if !errors.As(err, &invalid) {
		t.Fatalf("want a field-level validation failure, got %T: %v", err, err)
	}
	if got := invalid.Fields[0].Path; got != "channels.news.heartbeatInterval" {
		t.Errorf("the failure is reported at %q, want the field the flag overrode", got)
	}
}

// TestASymlinkedConfigPathIsRefusedAtOpen pins the decision recorded at
// writeTarget: a Kubernetes ConfigMap mount is a symlink into a directory the
// kubelet replaces, so writing through it orphans the edit and renaming onto it
// detaches the node from the mount. Both are silent; the refusal is not.
func TestASymlinkedConfigPathIsRefusedAtOpen(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "..data", "config.cue")
	if err := os.MkdirAll(filepath.Dir(real), 0o755); err != nil {
		t.Fatalf("making the mount: %v", err)
	}
	if err := os.WriteFile(real, []byte("node: role: \"packager\"\n"), 0o644); err != nil {
		t.Fatalf("writing the mounted document: %v", err)
	}
	link := filepath.Join(dir, "config.cue")
	if err := os.Symlink(filepath.Join("..data", "config.cue"), link); err != nil {
		t.Fatalf("making the mount's symlink: %v", err)
	}

	_, err := OpenDocument(FromFile(link))
	if err == nil {
		t.Fatal("a symlinked -config path was opened for writing")
	}
	if !strings.Contains(err.Error(), "symbolic link") {
		t.Errorf("the refusal does not name the reason:\n%v", err)
	}

	// The real file behind it is writable, so the refusal is about the link and
	// not about the mount being unreachable.
	if _, err := OpenDocument(FromFile(real)); err != nil {
		t.Errorf("the file the link points at was also refused: %v", err)
	}
}

// TestAnUnwritableDirectoryIsAnAnswerAtOpen is what lets the control plane say
// "this node has no writable source" before anything has been staged, instead
// of discovering it half way through a transaction.
func TestAnUnwritableDirectoryIsAnAnswerAtOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the mode bits this test sets")
	}
	path := writeConfigFile(t, "node: role: \"packager\"\n")
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("making the directory read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	if _, err := OpenDocument(FromFile(path)); err == nil {
		t.Fatal("a document in a read-only directory was opened for writing")
	} else if !strings.Contains(err.Error(), "cannot be written") {
		t.Errorf("the refusal does not say the directory is the problem:\n%v", err)
	}
}

// TestWriteDocumentIsAtomicAndKeepsTheMode covers the ordinary path: the bytes
// land, the mode survives, and nothing is left beside the target.
func TestWriteDocumentIsAtomicAndKeepsTheMode(t *testing.T) {
	path := writeConfigFile(t, "node: role: \"packager\"\n")
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatalf("setting the starting mode: %v", err)
	}

	want := []byte("node: role: \"packager\"\nlogging: level: \"debug\"\n")
	if err := WriteDocument(path, want); err != nil {
		t.Fatalf("WriteDocument: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the written document: %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("the written document is\n%s\nwant\n%s", got, want)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	// os.CreateTemp opens at 0600; without the Chmod before the rename an
	// operator's group-readable config would quietly become owner-only.
	if got := info.Mode().Perm(); got != 0o640 {
		t.Errorf("the written document is mode %v, want the 0640 it replaced", got)
	}
	assertOnlyFile(t, filepath.Dir(path), filepath.Base(path))
}

// TestWriteDocumentLeavesTheTargetUntouchedWhenAStepFails is the property the
// whole temp-and-rename dance exists for. Each of the five steps is failed in
// turn, and after each the target is byte-identical to what it was and there is
// no half-written file beside it.
func TestWriteDocumentLeavesTheTargetUntouchedWhenAStepFails(t *testing.T) {
	const before = "node: role: \"packager\"\n"
	injected := errors.New("injected")

	for _, step := range []string{"write", "sync", "chmod", "close", "rename"} {
		t.Run(step, func(t *testing.T) {
			path := writeConfigFile(t, before)

			// Each fake performs the real call first and then reports a failure,
			// so the file descriptor is in the state the real step would have
			// left it in and the cleanup path is exercised, not bypassed.
			steps := realWriteSteps()
			switch step {
			case "write":
				real := steps.write
				steps.write = func(f *os.File, b []byte) (int, error) { n, _ := real(f, b); return n, injected }
			case "sync":
				real := steps.sync
				steps.sync = func(f *os.File) error { _ = real(f); return injected }
			case "chmod":
				real := steps.chmod
				steps.chmod = func(f *os.File, m os.FileMode) error { _ = real(f, m); return injected }
			case "close":
				real := steps.close
				steps.close = func(f *os.File) error { _ = real(f); return injected }
			case "rename":
				steps.rename = func(_, _ string) error { return injected }
			}

			err := writeDocument(path, []byte("node: role: \"origin\"\n"), steps)
			if !errors.Is(err, injected) {
				t.Fatalf("failing %s produced %v, want the injected failure", step, err)
			}
			got, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("the target is gone after %s failed: %v", step, readErr)
			}
			if string(got) != before {
				t.Errorf("failing %s changed the target:\n%s", step, got)
			}
			assertOnlyFile(t, filepath.Dir(path), filepath.Base(path))
		})
	}
}

// assertOnlyFile is the "no temporary file left behind" half. A directory
// slowly filling with half-written documents is its own outage, and it is the
// kind that only shows up on the node that has been running longest.
func assertOnlyFile(t *testing.T, dir, name string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("reading %s: %v", dir, err)
	}
	for _, e := range entries {
		if e.Name() != name {
			t.Errorf("%s was left beside %s", e.Name(), name)
		}
	}
}

// TestETagCoversBothMembersOfTheBodyTheControlAPIReturns pins what #143's
// If-Match compares against. GET /api/config sends configResponse{Generation,
// Effective}, so a tag over the effective document alone would let a reload
// that moved only the generation answer with a different body under the same
// strong tag. Both members are hashed, and both halves of that are asserted
// below.
func TestETagCoversBothMembersOfTheBodyTheControlAPIReturns(t *testing.T) {
	const document = "listeners: control: port: 9090\n"

	first, err := Load(FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	second, err := Load(FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if first.ETag(7) != second.ETag(7) {
		t.Errorf("two loads of one document at one generation disagree: %s and %s",
			first.ETag(7), second.ETag(7))
	}

	// The generation is the member the first draft of this left out. The
	// document has not changed, the body has, and a strong tag has to say so.
	if first.ETag(7) == first.ETag(8) {
		t.Errorf("the tag did not move when the generation did: %s", first.ETag(7))
	}

	// Strong, not weak: a weak tag would license a cache to answer a
	// conditional request from a body that is only semantically equivalent, and
	// "semantically equivalent configuration" is not a thing this node can judge.
	tag := first.ETag(7)
	if strings.HasPrefix(tag, "W/") || !strings.HasPrefix(tag, `"`) || !strings.HasSuffix(tag, `"`) {
		t.Errorf("ETag = %s, want a quoted strong tag", tag)
	}

	sum := sha256.New()
	var member [8]byte
	binary.BigEndian.PutUint64(member[:], 7)
	sum.Write(member[:])
	sum.Write(first.EffectiveJSON())
	if want := `"` + hex.EncodeToString(sum.Sum(nil)) + `"`; tag != want {
		t.Errorf("ETag = %s, want the hash of the generation and the effective document (%s)",
			tag, want)
	}

	edited, err := Load(FromBytes("config.cue", []byte("listeners: control: port: 9091\n")))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if edited.ETag(7) == tag {
		t.Errorf("a one-field edit did not move the tag: %s", tag)
	}
}

// TestTheETagDescribesTheLoadedGenerationAndNotTheDisk states the hole rather
// than hiding it. An out-of-band edit does not move the tag, because the tag
// describes the snapshot the process is running; Document.Original is what a
// caller compares against to close that gap.
func TestTheETagDescribesTheLoadedGenerationAndNotTheDisk(t *testing.T) {
	const opened = "listeners: control: port: 9090\n"
	path := writeConfigFile(t, opened)

	doc, err := OpenDocument(FromFile(path))
	if err != nil {
		t.Fatalf("OpenDocument: %v", err)
	}
	cfg, err := Load(doc.Sources()...)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	tag := cfg.ETag(1)

	if err := os.WriteFile(path, []byte("listeners: control: port: 9999\n"), 0o644); err != nil {
		t.Fatalf("editing the document out of band: %v", err)
	}
	if cfg.ETag(1) != tag {
		t.Error("the tag moved on an edit the process never loaded")
	}
	if string(doc.Original()) != opened {
		t.Errorf("Document.Original returned %q, want the bytes read at open", doc.Original())
	}

	// Original is a copy, so a caller cannot edit the record of what was opened.
	doc.Original()[0] = 'x'
	if string(doc.Original()) != opened {
		t.Error("Document.Original hands out the document's own slice")
	}

	// And that is the comparison #143 makes: the file on disk is no longer what
	// this document was derived from.
	current, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the document back: %v", err)
	}
	if string(current) == string(doc.Original()) {
		t.Error("the out-of-band edit did not land, so this test proves nothing")
	}
}

// TestLoadWritesNothing is the negative half of the task: giving the package a
// write direction must not give Load one. Opening the file read-only would prove
// nothing on a Unix — a reader does not exclude a writer — so the assertion is
// made with the mode bits instead: neither the file nor the directory a rename
// would need is writable for the duration of the Load.
func TestLoadWritesNothing(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the mode bits this test sets")
	}
	const document = "listeners: control: port: 9090\nchannels: news: heartbeatInterval: \"2s\"\n"
	path := writeConfigFile(t, document)
	dir := filepath.Dir(path)

	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatalf("making the document read-only: %v", err)
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("making the directory read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

	// Every shape of chain, because "Load writes nothing" has to hold for the
	// marked source too — the one the package now knows it is allowed to write.
	chains := map[string][]Source{
		"file":            {FromFile(path)},
		"file marked":     {FromFile(path).Writable()},
		"file then flags": {FromFile(path).Writable(), FromFields("flags", map[string]any{"logging": map[string]any{"level": "debug"}})},
	}
	for name, chain := range chains {
		if _, err := Load(chain...); err != nil {
			t.Fatalf("Load(%s): %v", name, err)
		}
	}

	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatalf("restoring the directory: %v", err)
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading the document back: %v", err)
	}
	if string(got) != document {
		t.Errorf("Load changed the document:\n%s", got)
	}
	if !after.ModTime().Equal(before.ModTime()) {
		t.Errorf("Load touched the document: mtime moved from %s to %s", before.ModTime(), after.ModTime())
	}
	assertOnlyFile(t, dir, filepath.Base(path))
}

// TestADeclarationReadsBackAsTheTextThatWouldStageIt is the round trip an editor
// stands on: what DeclaredChannel hands out is what StageChannel takes, so a
// form prefilled from the document and saved untouched writes the document back
// unchanged.
//
// The template case is the one that cannot be served any other way. By the time
// Load has run, every template has been merged into the channels that named it,
// so a surface reading the effective rendering has no template left to edit.
func TestADeclarationReadsBackAsTheTextThatWouldStageIt(t *testing.T) {
	const document = `templates: {
	fast: heartbeatInterval: "1h"
}

channels: {
	news: {
		// the operator's own note
		template: "fast"
		window:   "60s"
	}
}
`
	doc, err := OpenDocument(FromFile(writeConfigFile(t, document)))
	if err != nil {
		t.Fatalf("opening the document: %v", err)
	}

	body, declared, err := doc.DeclaredChannel("news")
	if err != nil || !declared {
		t.Fatalf("DeclaredChannel(news) = %q, %v, %v", body, declared, err)
	}
	if !strings.Contains(string(body), "the operator's own note") {
		t.Errorf("the declaration lost the operator's comment:\n%s", body)
	}
	if strings.Contains(string(body), "segmentDuration") {
		t.Errorf("the declaration carries a field the operator never wrote; this is the effective rendering:\n%s", body)
	}
	untouched, err := doc.Render()
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}
	if err := doc.StageChannel("news", body); err != nil {
		t.Fatalf("staging back what was read: %v", err)
	}
	rendered, err := doc.Render()
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}
	// Against Render's own output rather than against the file, because the
	// comparison being made is "staging this changed nothing" and Render
	// normalises formatting whether anything was staged or not.
	if string(rendered) != string(untouched) {
		t.Errorf("reading a declaration and staging it back changed the document:\n%s\nwant:\n%s", rendered, untouched)
	}

	template, declared, err := doc.DeclaredTemplate("fast")
	if err != nil || !declared {
		t.Fatalf("DeclaredTemplate(fast) = %q, %v, %v", template, declared, err)
	}
	if !strings.Contains(string(template), `"1h"`) {
		t.Errorf("the template's declaration is not its own text:\n%s", template)
	}

	// Absent is an answer and not a failure: a channel this node runs from
	// another layer of the chain is not declared here, and that is a sentence to
	// show rather than an error to propagate.
	if body, declared, err := doc.DeclaredChannel("sports"); declared || err != nil || body != nil {
		t.Errorf("DeclaredChannel(sports) = %q, %v, %v; an undeclared channel is not a failure", body, declared, err)
	}
	if _, declared, err := doc.DeclaredTemplate("slow"); declared || err != nil {
		t.Errorf("DeclaredTemplate(slow) = %v, %v", declared, err)
	}
}

// TestAMemberIsEditedInTheTopLevelFieldThatDeclaresIt is #1544. CUE unifies
// `channels: ladder: {...}` and `channels: cut: {...}` (the user guide's
// one-per-line style) and the loader runs both, so the editor reads, replaces and
// deletes a member in the field that holds it, adds a new one to the first field,
// and refuses only a member declared in more than one field, which has no single
// place to write: it used to find only the first field, so `cut` read as
// undeclared and a PUT of it appended a second declaration.
func TestAMemberIsEditedInTheTopLevelFieldThatDeclaresIt(t *testing.T) {
	const split = "channels: ladder: window: \"60s\"\n" +
		"// the cut channel\n" +
		"channels: cut: window: \"30s\"\n" +
		"channels: both: window: \"1s\"\n" +
		"channels: both: heartbeatInterval: \"2s\"\n" +
		"channels: {pair: window: \"2s\", mate: window: \"3s\"}\n"
	doc, err := OpenDocument(FromFile(writeConfigFile(t, split)))
	if err != nil {
		t.Fatalf("opening the document: %v", err)
	}

	// Read, in the second field.
	if body, declared, err := doc.DeclaredChannel("cut"); !declared || err != nil || !strings.Contains(string(body), `"30s"`) {
		t.Fatalf("DeclaredChannel(cut) = %q, %v, %v; want the second field's declaration", body, declared, err)
	}
	// Replace, in place: still one declaration of cut, and ladder untouched.
	if err := doc.StageChannel("cut", []byte(`{window: "10s"}`)); err != nil {
		t.Fatalf("StageChannel(cut): %v", err)
	}
	rendered, err := doc.Render()
	if err != nil {
		t.Fatalf("rendering: %v", err)
	}
	if got := strings.Count(string(rendered), "cut:"); got != 1 {
		t.Errorf("cut is declared %d times after a PUT of it, want 1 (a second declaration was appended):\n%s", got, rendered)
	}
	if body, _, _ := doc.DeclaredChannel("cut"); !strings.Contains(string(body), `"10s"`) {
		t.Errorf("the replaced cut reads %q, want window 10s", body)
	}
	if body, _, _ := doc.DeclaredChannel("ladder"); !strings.Contains(string(body), `"60s"`) {
		t.Errorf("ladder reads %q after cut was replaced, want it untouched", body)
	}

	// A new member goes into the first top-level field.
	if err := doc.StageChannel("fresh", []byte(`{window: "5s"}`)); err != nil {
		t.Fatalf("StageChannel(fresh): %v", err)
	}
	if first, _ := structAt(doc.file.Decls, "channels"); indexOfField(first.Elts, "fresh") < 0 {
		t.Errorf("a new channel was not added to the first channels field")
	}

	// Delete, in the second field.
	if err := doc.DeleteChannel("cut"); err != nil {
		t.Fatalf("DeleteChannel(cut): %v", err)
	}
	if _, declared, _ := doc.DeclaredChannel("cut"); declared {
		t.Error("cut is still declared after its delete")
	}
	// In this style the top-level field is the member's declaration, so the
	// delete takes the field and its comment with it and leaves no `channels: {}`.
	if gone, _ := doc.Render(); strings.Contains(string(gone), "channels: {}") || strings.Contains(string(gone), "the cut channel") {
		t.Errorf("deleting cut left its emptied field or its comment behind:\n%s", gone)
	}
	// A later field that still declares another member stays: deleting one of two
	// members must not take the other with it.
	if err := doc.DeleteChannel("pair"); err != nil {
		t.Fatalf("DeleteChannel(pair): %v", err)
	}
	if _, declared, _ := doc.DeclaredChannel("pair"); declared {
		t.Error("pair is still declared after its delete")
	}
	if _, declared, _ := doc.DeclaredChannel("mate"); !declared {
		t.Error("deleting pair deleted mate, which shares its top-level field")
	}

	// A member in two fields is refused in all three directions, with a sentence
	// that names the split, and nothing is staged.
	before, _ := doc.Render()
	says := func(err error) bool {
		var invalid *Error
		return errors.As(err, &invalid) && len(invalid.Fields) == 1 &&
			strings.Contains(invalid.Fields[0].Msg, "declares channels.both in 2 top-level channels fields")
	}
	if body, declared, err := doc.DeclaredChannel("both"); declared || body != nil || !says(err) {
		t.Errorf("DeclaredChannel(both) = %q, %v, %v; want the split refused", body, declared, err)
	}
	if err := doc.StageChannel("both", []byte(`{window: "9s"}`)); !says(err) {
		t.Errorf("StageChannel(both) = %v; want the split refused", err)
	}
	if err := doc.DeleteChannel("both"); !says(err) {
		t.Errorf("DeleteChannel(both) = %v; want the split refused", err)
	}
	if after, _ := doc.Render(); string(after) != string(before) {
		t.Errorf("a refused edit changed the document:\n%s\nwant:\n%s", after, before)
	}
}
