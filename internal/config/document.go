package config

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"cuelang.org/go/cue/ast"
	cueformat "cuelang.org/go/cue/format"
	"cuelang.org/go/cue/parser"
)

// This file is the package's only outward direction: the one file a node may
// write, the edits it may stage into it, and the bytes that reach the disk.
//
// The distinction that governs everything here is between the *document* and
// the *effective rendering*. Effective() (config.go) is what the evaluator
// resolved — every built-in default materialised, every layer of the precedence
// chain folded in, and every template already merged into the channel it was
// applied to (applyTemplates, channel.go). It is a read-back surface and it is
// not a document: writing it back would bake the flag layer into the operator's
// file, and — because mergeDecls gives a channel's own declarations precedence
// over the template's — would sever every channel from its template forever
// after, since the channel would then carry its own copy of every field the
// template supplied and the next edit to the template would change nothing.
// Measured on testdata/cases/channel-template/config.cue: 667 bytes of operator
// text render as 2306 bytes of effective configuration.
//
// So a Document renders the writable source's *own* syntax tree. Parsing and
// re-formatting that tree is byte-identical to the operator's file, comments
// included, when nothing has been staged.

// A Document is the operator-authored file a node is allowed to write back,
// opened against the precedence chain it belongs to. It carries the file's own
// syntax tree, and staging an edit mutates that tree and nothing else: what is
// rendered is the operator's document with the edit in it, never the effective
// configuration.
//
// A Document is not safe for concurrent use. It is a transaction's scratch
// space — open, stage, validate through Sources, write, discard — and the
// serialisation that makes that safe belongs to whoever owns the transaction.
type Document struct {
	// name is the source name the operator typed, which is what error messages
	// and the replaced precedence slot are named by.
	name string

	// path is the resolved write target: name with its directory canonicalised.
	// It is separate from name because a rename must land in the real directory
	// while a message must quote the path the operator wrote.
	path string

	// original is the file's bytes exactly as they were read at open. It is kept
	// because the ETag is a fact about the loaded generation and not about the
	// disk (see Config.ETag): a caller that must detect an out-of-band edit
	// before overwriting it needs the bytes this document was derived from.
	original []byte

	// file is the parse of original, mutated in place by the staging methods.
	file *ast.File

	// sources is the caller's chain, untouched, and index is the slot the
	// writable source occupies in it. Sources() hands the chain back with that
	// slot replaced, so a staged document is validated through the whole chain —
	// flag layer included — rather than on its own.
	sources []Source
	index   int
}

// OpenDocument resolves which of the given sources the node may write and opens
// it, or explains why there is no such source.
//
// The rule is written over the *file* sources rather than over the source list,
// because a node started with -control-addr has a FromFields layer above its
// file and that node must still be writable. So: exactly one file source and no
// marker names itself; several file sources need exactly one Writable marker to
// choose between them; no file source at all is a node whose configuration
// lives only in flags and memory, and there is nothing to write.
//
// Every refusal is named, and refused *here* rather than at the first mutation,
// so that "this node has no writable source" is an answer the control plane can
// give before anything has been staged.
func OpenDocument(sources ...Source) (*Document, error) {
	index, err := writableSource(sources)
	if err != nil {
		return nil, err
	}
	source := sources[index]

	path, err := writeTarget(source.name)
	if err != nil {
		return nil, err
	}

	original, err := source.read()
	if err != nil {
		return nil, fmt.Errorf("config: %s: %w", source.name, err)
	}
	// ParseComments, because the operator's comments are part of the document
	// being edited. A save that silently deleted them would be a data loss an
	// operator only discovers by reading their own file back.
	file, err := parser.ParseFile(source.name, original, parser.ParseComments)
	if err != nil {
		return nil, validationError(err)
	}

	return &Document{
		name:     source.name,
		path:     path,
		original: original,
		file:     file,
		sources:  slices.Clone(sources),
		index:    index,
	}, nil
}

// writableSource applies ADR-0011's rule and names every refusal by source.
func writableSource(sources []Source) (int, error) {
	var files, marked []int
	for i, s := range sources {
		if s.file {
			files = append(files, i)
		}
		if s.writable {
			marked = append(marked, i)
		}
	}

	// A marked layer that is not a file is a caller error rather than an
	// operator one, and saying which layer it was is the only useful thing to
	// say about it: bytes in memory and a flag map have no file to rename onto.
	for _, i := range marked {
		if !sources[i].file {
			return 0, fmt.Errorf("config: %s is not a file source, so it cannot be the writable one", sources[i].name)
		}
	}

	switch {
	case len(files) == 0:
		return 0, fmt.Errorf("config: no configuration file in the precedence chain, so this node has no document it may write")
	case len(files) == 1:
		// One file, marked or not: there is nothing to choose between.
		return files[0], nil
	case len(marked) == 1:
		return marked[0], nil
	case len(marked) == 0:
		return 0, fmt.Errorf("config: %d configuration files are in the precedence chain (%s) and none is marked writable",
			len(files), sourceNames(sources, files))
	default:
		return 0, fmt.Errorf("config: %d configuration files in the precedence chain are marked writable (%s), and only one may be",
			len(marked), sourceNames(sources, marked))
	}
}

func sourceNames(sources []Source, indices []int) string {
	names := make([]string, 0, len(indices))
	for _, i := range indices {
		names = append(names, sources[i].name)
	}
	return strings.Join(names, ", ")
}

// writeTarget resolves the path a rename will land on and refuses the paths a
// rename would quietly damage.
//
// Decision — a -config path whose last element is a symlink is REFUSED, not
// written through to its target. The case that forces the decision is a
// Kubernetes ConfigMap mount, where config.cue is a symlink into a ..data/
// directory the kubelet replaces wholesale on every update. Writing through to
// the resolved target puts the operator's edit inside a directory that is
// deleted at the next ConfigMap update — the edit is silently orphaned, and the
// mount is usually read-only in the first place. Renaming onto the symlink
// itself is worse: it detaches the file from the mount, so the node stops
// seeing ConfigMap updates at all and nothing says so. Both failure modes are
// silent and neither is recoverable; a refusal is loud and an operator can
// answer it by pointing -config at a real file. That asymmetry is the whole
// argument.
//
// A symlinked *parent directory* is resolved rather than refused, because it is
// not the same hazard: a rename into a symlinked directory lands in the real
// directory and the file keeps its identity. It also has to be resolved —
// /tmp and /var are symlinks on macOS, so refusing on any symlink in the path
// would refuse most temporary directories.
func writeTarget(name string) (string, error) {
	dir, err := filepath.EvalSymlinks(filepath.Dir(name))
	if err != nil {
		return "", fmt.Errorf("config: %s: resolving its directory: %w", name, err)
	}
	path := filepath.Join(dir, filepath.Base(name))

	// Lstat, not Stat: the question is whether this last element *is* a link,
	// not what it points at.
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("config: %s: %w", name, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		target, readErr := os.Readlink(path)
		if readErr != nil {
			target = "another path"
		}
		return "", fmt.Errorf("config: %s is a symbolic link to %s and will not be written through: "+
			"replacing it would detach it from whatever maintains it (a Kubernetes ConfigMap mount is the usual case); "+
			"point -config at the file itself if this node should own it", name, target)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("config: %s is not a regular file, so it cannot be written", name)
	}

	// The directory is what a rename needs permission on, not the file: an
	// unwritable file in a writable directory is still replaceable, which is
	// exactly the 0444-config-in-my-own-directory case. Probing by creating and
	// removing a temporary file is the only answer that holds on a read-only
	// mount, where the mode bits describe the file and the mount describes the
	// truth.
	probe, err := os.CreateTemp(dir, ".open-origin-writable-*")
	if err != nil {
		return "", fmt.Errorf("config: %s: its directory cannot be written, so no edit could be saved: %w", name, err)
	}
	_ = probe.Close()
	_ = os.Remove(probe.Name())

	return path, nil
}

// Path is the file a rename will land on: the -config path with its directory
// canonicalised. It is what WriteDocument should be given.
func (d *Document) Path() string { return d.path }

// Original returns the writable file's bytes exactly as they were read at open.
//
// It exists because Config.ETag is a fact about the generation the process
// loaded and not about the bytes on disk: an out-of-band edit that has not been
// reapplied does not move the tag. A caller that must not overwrite such an
// edit compares the file's current bytes against these before renaming.
func (d *Document) Original() []byte { return slices.Clone(d.original) }

// Render returns the writable source's own document text with whatever has been
// staged applied to it — never the effective rendering. With nothing staged it
// reproduces the operator's file, comments and all.
func (d *Document) Render() ([]byte, error) {
	out, err := cueformat.Node(d.file, cueformat.Simplify())
	if err != nil {
		return nil, fmt.Errorf("config: rendering %s: %w", d.name, err)
	}
	return out, nil
}

// Sources returns the caller's precedence chain with the writable slot replaced
// by the rendered document.
//
// This is what makes a staged edit validate the way a SIGHUP would: the flag
// layer is still above the document, so a staged value a flag overrides fails —
// or does not fail — at exactly the field it would on a reload, instead of
// passing a validation that only ever saw the file.
//
// The replacement is FromBytes(name, rendered) in everything but the moment of
// rendering, which stays lazy so that Sources keeps this package's rule that
// constructing a Source cannot fail and every failure arrives from Load.
func (d *Document) Sources() []Source { return d.chain(d.Render) }

// CandidateChain is a node's precedence chain with one file source read from
// candidate instead: what a reload would load had that file held candidate, flag
// layer included, for the dry run (POST /api/config/validate, dev-497). It returns
// the name of the file the candidate replaced.
//
// path names that file. Empty takes the slot OpenDocument would write, chosen by
// writableSource's rule and whatever the file's writability, so a ConfigMap
// symlink or a read-only file is judged in its own place under the flags (dev-778).
// A chain whose files that rule cannot choose between, or a path that is not one
// of its files, is refused naming the files. A chain with no file at all, a node
// configured by flags alone, takes the candidate as the file layer it lacks.
//
// It reads nothing from disk, so it is safe beside a transaction staging into
// this node's document.
func CandidateChain(sources []Source, path string, candidate []byte) ([]Source, string, error) {
	var files []int
	for i, s := range sources {
		if s.file {
			files = append(files, i)
		}
	}
	read := func() ([]byte, error) { return candidate, nil }

	var index int
	switch {
	case path != "":
		index = slices.IndexFunc(sources, func(s Source) bool { return s.file && s.name == path })
		if index < 0 && len(files) == 0 {
			return nil, "", fmt.Errorf("config: %s is not a configuration file of this node, which loads no file", path)
		}
		if index < 0 {
			return nil, "", fmt.Errorf("config: %s is not one of the configuration files this node loads (%s)",
				path, sourceNames(sources, files))
		}
	case len(files) == 0:
		return append([]Source{{name: "candidate.cue", read: read}}, sources...), "", nil
	default:
		var err error
		if index, err = writableSource(sources); err != nil {
			return nil, "", err
		}
	}
	out := slices.Clone(sources)
	out[index] = Source{name: sources[index].name, read: read, file: true}
	return out, sources[index].name, nil
}

// chain is the caller's precedence chain with the writable slot read by read.
func (d *Document) chain(read func() ([]byte, error)) []Source {
	out := slices.Clone(d.sources)
	out[d.index] = Source{name: d.name, read: read, file: true, writable: true}
	return out
}

// StageChannel sets one channel's declaration to the given body. The body is
// CUE text — a braced struct or a bare field list — because keeping cuelang's
// types out of this signature is what keeps cuelang inside this package
// (doc.go): a caller hands over the operator's text and gets the operator's
// text back.
//
// The channel's body is replaced rather than merged. A merge cannot express a
// removal, and what is being edited is the operator's own declaration: a field
// they dropped from the body has to disappear from the document, not survive in
// it invisibly. Inheritance still works, because it is the template layer that
// supplies what the body does not say.
func (d *Document) StageChannel(id string, partial []byte) error {
	return d.stage("channels", id, partial)
}

// DeleteChannel removes a channel's declaration. A channel the document does
// not declare is refused rather than ignored, so a caller can tell "removed" from
// "was never here" — the difference between a 200 and a 404.
func (d *Document) DeleteChannel(id string) error { return d.remove("channels", id) }

// StageTemplate sets one template's declaration, on the same terms as
// StageChannel. Editing a template is the case the effective rendering cannot
// serve at all: by the time Load has run, every template has already been
// merged into the channels that named it.
func (d *Document) StageTemplate(name string, partial []byte) error {
	return d.stage("templates", name, partial)
}

// DeleteTemplate removes a template's declaration. It does not check whether a
// channel still names it — that is a validation failure the whole chain reports
// through Sources, at the channel, which is where an operator would look.
func (d *Document) DeleteTemplate(name string) error { return d.remove("templates", name) }

// Replace sets the whole document, for the case where an operator edits the
// file as a file rather than a channel at a time. The new text must parse; that
// it is *valid* is Load's answer, through Sources.
func (d *Document) Replace(document []byte) error {
	file, err := parser.ParseFile(d.name, document, parser.ParseComments)
	if err != nil {
		return validationError(err)
	}
	d.file = file
	return nil
}

// DeclaredChannel returns one channel's declaration as the operator wrote it,
// and whether the document declares it at all.
//
// It is the read direction of StageChannel and it renders the same text: the
// channel's own body, comments included, never the effective rendering. That is
// what makes it the only honest prefill for an editor — a form filled from
// Effective() would show a template-built channel carrying its own copy of every
// field the template supplied, and saving it back would sever the channel from
// the template forever after (see this file's opening comment).
//
// A channel the document does not declare is (nil, false, nil) rather than an
// error: a node can perfectly well run a channel that arrived from another layer
// of the precedence chain, and "this node runs it but this file does not declare
// it" is a sentence to show an operator rather than a failure.
func (d *Document) DeclaredChannel(id string) ([]byte, bool, error) {
	return d.declared("channels", id)
}

// DeclaredTemplate returns one template's declaration, on the same terms.
func (d *Document) DeclaredTemplate(name string) ([]byte, bool, error) {
	return d.declared("templates", name)
}

// declared renders one member of a top-level section.
//
// It renders the field's *value* and not the field, so what comes back is a body
// StageChannel accepts back unchanged — the two are one round trip, which is
// what an editor needs and what roundtrip_test asserts.
func (d *Document) declared(section, name string) ([]byte, bool, error) {
	parent, idx, err := d.locate(section, name)
	if err != nil {
		return nil, false, err
	}
	if idx < 0 {
		return nil, false, nil
	}
	field, ok := parent.Elts[idx].(*ast.Field)
	if !ok {
		return nil, false, nil
	}
	out, err := cueformat.Node(field.Value, cueformat.Simplify())
	if err != nil {
		return nil, false, fmt.Errorf("config: rendering %s.%s of %s: %w", section, name, d.name, err)
	}
	return out, true, nil
}

func (d *Document) stage(section, name string, partial []byte) error {
	body, err := parseBody(section+"."+name, partial)
	if err != nil {
		return err
	}
	parent, idx, err := d.locate(section, name)
	if err != nil {
		return err
	}
	field := &ast.Field{Label: ast.NewStringLabel(name), Value: body}
	if idx >= 0 {
		parent.Elts[idx] = field
		return nil
	}
	// A new member goes into the first top-level field of the section.
	parent, err = d.section(section)
	if err != nil {
		return err
	}
	parent.Elts = append(parent.Elts, field)
	return nil
}

func (d *Document) remove(section, name string) error {
	parent, idx, err := d.locate(section, name)
	if err != nil {
		return err
	}
	if idx < 0 {
		if _, ok := structAt(d.file.Decls, section); !ok {
			return fmt.Errorf("config: %s declares no %s", d.name, section)
		}
		return fmt.Errorf("config: %s declares no %s.%s", d.name, section, name)
	}
	parent.Elts = slices.Delete(parent.Elts, idx, idx+1)
	if len(parent.Elts) > 0 {
		return nil
	}
	// In the one-per-line style the top-level field is the member's declaration,
	// so an emptied field goes, with its comment, when the section has another
	// one. The only field of a section stays as `channels: {}`: that is the
	// section emptied, not debris.
	fields, at := 0, -1
	for i, decl := range d.file.Decls {
		if f, ok := decl.(*ast.Field); ok {
			if key, ok := fieldKey(f); ok && key == section {
				fields++
				if f.Value == ast.Expr(parent) {
					at = i
				}
			}
		}
	}
	if fields > 1 && at >= 0 {
		d.file.Decls = slices.Delete(d.file.Decls, at, at+1)
	}
	return nil
}

// locate finds the struct, among the document's top-level fields named section,
// that declares the member, and the member's index in it; idx is -1 when none
// does. CUE unifies a section written as several top-level fields
// (`channels: a: {...}` then `channels: b: {...}`) and the loader runs it, so the
// editor must find a member wherever it is, not only in the first field, or a
// PUT of a later member would append a second declaration of it (dev-1544). A
// member declared in more than one of them has no single place to read or
// replace and is refused: a *Error, which the transaction answers at 422.
func (d *Document) locate(section, name string) (parent *ast.StructLit, idx int, err error) {
	idx, in := -1, 0
	for _, decl := range d.file.Decls {
		f, ok := decl.(*ast.Field)
		if !ok {
			continue
		}
		if key, ok := fieldKey(f); !ok || key != section {
			continue
		}
		body, ok := f.Value.(*ast.StructLit)
		if !ok {
			continue
		}
		if i := indexOfField(body.Elts, name); i >= 0 {
			parent, idx = body, i
			in++
		}
	}
	if in > 1 {
		return nil, -1, &Error{Fields: []FieldError{{Path: section + "." + name, Msg: fmt.Sprintf(
			"%s declares %s.%s in %d top-level %s fields, and the editor edits one declaration: "+
				"merge them into one to edit here", d.path, section, name, in, section)}}}
	}
	return parent, idx, nil
}

// section returns the named top-level struct, declaring it if the document has
// not. A document that declares the name as something other than a struct is
// refused rather than shadowed by a second declaration of the same name.
func (d *Document) section(name string) (*ast.StructLit, error) {
	if body, ok := structAt(d.file.Decls, name); ok {
		return body, nil
	}
	if indexOfField(d.file.Decls, name) >= 0 {
		return nil, fmt.Errorf("config: %s declares %s as something other than a struct", d.name, name)
	}
	body := &ast.StructLit{}
	d.file.Decls = append(d.file.Decls, &ast.Field{Label: ast.NewIdent(name), Value: body})
	return body, nil
}

// parseBody reads a staged body, accepting both of the two ways an operator or
// an API body writes one: `{heartbeatInterval: "2s"}` and `heartbeatInterval: "2s"`.
// The first parses as a file holding one embedded struct, the second as a file
// of fields, and the two mean the same thing.
func parseBody(where string, partial []byte) (*ast.StructLit, error) {
	file, err := parser.ParseFile(where, partial, parser.ParseComments)
	if err != nil {
		return nil, validationError(err)
	}
	if len(file.Decls) == 1 {
		if embedded, ok := file.Decls[0].(*ast.EmbedDecl); ok {
			if body, ok := embedded.Expr.(*ast.StructLit); ok {
				return body, nil
			}
		}
	}
	return &ast.StructLit{Elts: file.Decls}, nil
}

// writeSteps are the calls between the temporary file and the rename. They are
// a struct of functions rather than five statements because the property worth
// testing is that *every* one of them leaves the target file untouched when it
// fails, and there is no other way to make a Sync or a Chmod fail on demand.
type writeSteps struct {
	write  func(*os.File, []byte) (int, error)
	sync   func(*os.File) error
	chmod  func(*os.File, os.FileMode) error
	close  func(*os.File) error
	rename func(from, to string) error
}

func realWriteSteps() writeSteps {
	return writeSteps{
		write:  (*os.File).Write,
		sync:   (*os.File).Sync,
		chmod:  (*os.File).Chmod,
		close:  (*os.File).Close,
		rename: os.Rename,
	}
}

// WriteDocument puts doc at path atomically: a reader of path sees either every
// byte of the old document or every byte of the new one, never a mixture and
// never a truncated file.
//
// The temporary file is created in path's own directory, not in $TMPDIR, because
// a rename across devices fails with EXDEV and $TMPDIR is a different filesystem
// often enough that the bug would be a deployment's rather than a test's. The
// mode is copied from the file being replaced before the rename, because
// os.CreateTemp opens at 0600 and an operator's config file is usually readable
// by more than its owner. Every failure path removes the temporary file: a
// directory slowly filling with half-written configuration is its own outage.
func WriteDocument(path string, doc []byte) error {
	return writeDocument(path, doc, realWriteSteps())
}

func writeDocument(path string, doc []byte, steps writeSteps) error {
	dir := filepath.Dir(path)

	// The mode of the file being replaced, or 0644 if there is none: a document
	// written where none existed should be readable, and 0600 would make a
	// config file that the next operator cannot read.
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}

	temp, err := os.CreateTemp(dir, filepath.Base(path)+".*")
	if err != nil {
		return fmt.Errorf("config: opening a temporary file beside %s: %w", path, err)
	}
	name := temp.Name()

	if _, err = steps.write(temp, doc); err != nil {
		return abandon(temp, name, steps, fmt.Errorf("config: writing %s: %w", name, err))
	}
	if err = steps.sync(temp); err != nil {
		return abandon(temp, name, steps, fmt.Errorf("config: putting %s on the volume: %w", name, err))
	}
	if err = steps.chmod(temp, mode); err != nil {
		return abandon(temp, name, steps, fmt.Errorf("config: setting the mode of %s: %w", name, err))
	}
	if err = steps.close(temp); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("config: closing %s: %w", name, err)
	}
	if err = steps.rename(name, path); err != nil {
		_ = os.Remove(name)
		return fmt.Errorf("config: putting %s in place: %w", path, err)
	}

	syncDirectory(dir)
	return nil
}

// abandon closes and removes the temporary file, returning the failure that
// caused it. Close's own error is dropped: the file is being thrown away, and
// replacing the reason the write failed with the reason the discard failed would
// hide the useful half.
func abandon(temp *os.File, name string, steps writeSteps, cause error) error {
	_ = steps.close(temp)
	_ = os.Remove(name)
	return cause
}

// syncDirectory makes the rename itself durable.
//
// Decision — this package syncs the parent directory; internal/store does not
// (writeAndSync, spill.go, syncs the file only). The difference is deliberate
// rather than inherited. A spill pack is written thousands of times a minute on
// the media path and a lost one is recoverable from the archive, so the fsync is
// not worth its cost there. A configuration transaction happens when an operator
// asks for it, and losing one to a power cut means the node restarts on the old
// document after the control plane already answered that the change was
// committed — an unrecoverable loss reported as a success. One fsync on a rare
// path buys that away.
//
// It runs after the rename and its failure is ignored, because by then the
// rename has already happened: reporting a completed write as a failure would
// make a caller retry or roll back an edit that is on disk. Opening a directory
// is also not portable to every platform Go builds for, and a durability
// improvement must not become a portability failure.
func syncDirectory(dir string) {
	handle, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = handle.Sync()
	_ = handle.Close()
}
