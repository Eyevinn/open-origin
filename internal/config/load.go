package config

import (
	"cmp"
	"embed"
	"fmt"
	"io/fs"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"cuelang.org/go/cue"
	"cuelang.org/go/cue/ast"
	"cuelang.org/go/cue/build"
	"cuelang.org/go/cue/cuecontext"
	cueerrors "cuelang.org/go/cue/errors"
	"cuelang.org/go/cue/parser"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/pathelem"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The schema travels inside the binary. Shipping a schema/ directory beside the
// executable would give validation a runtime file to go missing or drift from
// the code that runs it, which is exactly what NFR-7's single-static-binary
// property exists to prevent.
//
//go:embed schema
var schemaFS embed.FS

const (
	schemaDir = "schema"

	// builtinFile is the built-in layer, not part of the definition package: a
	// plain data document with no `package` clause, merged underneath the
	// operator's sources. Every other file under schema/ is a definition file
	// and is picked up automatically.
	builtinFile = "defaults.cue"

	// rootDefinition is the one entry point into the schema. MON-7's "no
	// configuration outside the schema" is enforced by unifying against it:
	// definitions are closed, so an unknown field is a validation error rather
	// than a silently ignored one.
	rootDefinition = "#Config"
)

// A Source is one layer of the configuration document. Load takes them in
// ascending precedence order — ADR-0011's built-in < file < flag, with the
// built-in layer supplied by Load itself.
//
// A Source reads lazily: constructing one cannot fail, so a caller assembles the
// precedence chain in one expression and every failure, including a missing
// file, arrives from Load as a configuration error.
type Source struct {
	name string
	read func() ([]byte, error)

	// file records that this layer came from a path on disk, which is the only
	// kind of layer a node can write back (OpenDocument, document.go). It is set
	// by FromFile and by nothing else.
	file bool

	// writable marks this layer as the one to write when the chain holds more
	// than one file. It is a property of the precedence chain and deliberately
	// not of the schema: which file a node owns is not something the document
	// can say about itself without the question becoming circular.
	writable bool

	// spills is set only by RunningTier: a layer of no fields that says whether
	// the node runs with a disk tier, which defaultWindows reads (#1523).
	spills *bool
}

// Writable marks a file source as the one the node may write back, returning a
// copy so the marker composes into the same one-expression chain everything else
// here is built from. It is a method rather than a fourth constructor because
// the struct's fields stay unexported: a caller outside this package still
// builds sources only through FromFile, FromBytes and FromFields.
//
// Marking a non-file source is not refused here — a Source constructor cannot
// fail — but OpenDocument refuses it by name.
func (s Source) Writable() Source {
	s.writable = true
	return s
}

// Held is s read at most once: every read after the first hands back the first
// one's bytes or error. A chain held across a load is the chain that load read
// whatever its files hold since, which is how the first read of an hls-pull
// channel re-applies the running generation without reading the disk again
// (#1248, B7 of its review).
func (s Source) Held() Source {
	read := s.read
	var once sync.Once
	var held []byte
	var err error
	s.read = func() ([]byte, error) {
		once.Do(func() { held, err = read() })
		return held, err
	}
	return s
}

// RunningTier is the disk tier the node runs with, as a layer that sets no
// field: true when it opened a spill tier at start. defaultWindows defaults an
// unwritten window from it (#1523, the user's 2026-11-02 decision), and a chain
// without one takes the document's own node.segdir, which is the tier a node
// starting on that document opens. A running node adds it to every chain it
// loads after the start, because node.segdir takes effect only on restart: a
// reload that adds a segdir leaves its defaulted windows at "60s" until then.
func RunningTier(spills bool) Source {
	return Source{name: "running tier", spills: &spills}
}

// FromFile reads a CUE document from disk. The path is what appears in error
// messages, so it should be the path the operator typed.
func FromFile(path string) Source {
	return Source{
		name: path,
		file: true,
		read: func() ([]byte, error) {
			b, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("reading configuration file: %w", err)
			}
			return b, nil
		},
	}
}

// FromBytes takes a CUE document already in memory — the body of
// POST /api/config/validate, or a test fixture. The name appears in error
// messages and should look like a filename.
func FromBytes(name string, doc []byte) Source {
	return Source{name: name, read: func() ([]byte, error) { return doc, nil }}
}

// FromFields is the flag layer: a nested map of the paths a command line
// overrode, encoded as CUE. Only paths that were actually set belong here —
// precedence is per leaf path, so a flag that was not given must not appear.
func FromFields(name string, fields map[string]any) Source {
	return Source{
		name: name,
		read: func() ([]byte, error) {
			ctx := cuecontext.New()
			v := ctx.Encode(fields)
			if err := v.Err(); err != nil {
				return nil, fmt.Errorf("encoding overrides: %w", err)
			}
			b, err := format(v)
			if err != nil {
				return nil, fmt.Errorf("encoding overrides: %w", err)
			}
			return b, nil
		},
	}
}

// Load unifies the built-in defaults with the given sources, validates the whole
// resulting document against the embedded schema, and decodes it into an
// immutable snapshot.
//
// The three steps happen in that order and only in that order: nothing is
// decoded, and therefore nothing can be applied, until the entire resulting
// configuration validates. That ordering is ADR-0011's transactional guarantee —
// there is no partial application to roll back, because an invalid document
// never produces a Config at all.
//
// A validation failure is a *Error carrying one entry per offending field, so
// the same failure renders as a log line under SIGHUP and as a JSON body from
// POST /api/config/validate.
func Load(sources ...Source) (*Config, error) {
	ctx := cuecontext.New()

	schema, err := loadSchema(ctx)
	if err != nil {
		return nil, err
	}

	layers, err := readLayers(sources)
	if err != nil {
		return nil, err
	}

	merged := mergeLayers(layers)
	// Templates are one more precedence layer, resolved on the merged document
	// and still before validation — so a channel built from a template is one
	// finished document by the time CUE sees it, and a constraint violation
	// names the channel rather than the template.
	if err := applyTemplates(merged); err != nil {
		return nil, err
	}

	document := ctx.BuildFile(merged)
	if err := document.Err(); err != nil {
		return nil, validationError(err)
	}

	if err := checkTransportsDeclared(document); err != nil {
		return nil, err
	}

	unified := schema.Unify(defaultWindows(schema, document, spilling(sources, document)))
	if err := unified.Validate(cue.Concrete(true)); err != nil {
		return nil, validationError(selectBranches(schema, document, err))
	}

	cfg := &Config{}
	if err := unified.Decode(cfg); err != nil {
		// Reaching here means the CUE schema and the Go structs disagree about a
		// field that nonetheless validated — the drift roundtrip_test.go exists
		// to catch. It is a programming error, not an operator error.
		return nil, fmt.Errorf("config: decoding a validated document: %w", err)
	}

	if err := checkDurations(cfg, unified); err != nil {
		return nil, err
	}
	if err := checkListeners(cfg); err != nil {
		return nil, err
	}
	if err := checkNode(cfg); err != nil {
		return nil, err
	}
	if err := checkPrometheus(cfg); err != nil {
		return nil, err
	}
	if err := checkReadiness(cfg, nil); err != nil {
		return nil, err
	}
	if err := checkChannels(cfg, nil); err != nil {
		return nil, err
	}
	if err := checkListenerLatencies(cfg, unified); err != nil {
		return nil, err
	}

	if cfg.effective, err = format(unified); err != nil {
		return nil, err
	}
	if cfg.effectiveJSON, err = marshalJSON(unified); err != nil {
		return nil, err
	}
	return cfg, nil
}

// loadSchema builds the definition files into one CUE package and returns
// #Config. The files are a package, so cross-file references resolve natively
// and a later milestone's file needs no registration here.
func loadSchema(ctx *cue.Context) (cue.Value, error) {
	pkg, err := schemaPackage(ctx)
	if err != nil {
		return cue.Value{}, err
	}
	root := pkg.LookupPath(cue.ParsePath(rootDefinition))
	if err := root.Err(); err != nil {
		return cue.Value{}, fmt.Errorf("config: the embedded schema has no %s: %w", rootDefinition, err)
	}
	return root, nil
}

// schemaPackage builds the embedded definition files into one CUE package.
func schemaPackage(ctx *cue.Context) (cue.Value, error) {
	instance := build.NewContext().NewInstance(schemaDir, nil)

	names, err := definitionFiles()
	if err != nil {
		return cue.Value{}, err
	}
	for _, name := range names {
		src, readErr := schemaFS.ReadFile(path.Join(schemaDir, name))
		if readErr != nil {
			return cue.Value{}, fmt.Errorf("config: reading embedded schema %s: %w", name, readErr)
		}
		file, parseErr := parser.ParseFile(name, src)
		if parseErr != nil {
			return cue.Value{}, fmt.Errorf("config: parsing embedded schema %s: %w", name, parseErr)
		}
		if addErr := instance.AddSyntax(file); addErr != nil {
			return cue.Value{}, fmt.Errorf("config: building embedded schema %s: %w", name, addErr)
		}
	}
	if err := instance.Complete(); err != nil {
		return cue.Value{}, fmt.Errorf("config: completing the embedded schema: %w", err)
	}

	pkg := ctx.BuildInstance(instance)
	if err := pkg.Err(); err != nil {
		return cue.Value{}, fmt.Errorf("config: evaluating the embedded schema: %w", err)
	}
	return pkg, nil
}

// definitionFiles lists the schema package's files: everything under schema/
// except the built-in data layer.
func definitionFiles() ([]string, error) {
	entries, err := fs.ReadDir(schemaFS, schemaDir)
	if err != nil {
		return nil, fmt.Errorf("config: listing the embedded schema: %w", err)
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || e.Name() == builtinFile {
			continue
		}
		names = append(names, e.Name())
	}
	slices.Sort(names)
	return names, nil
}

// readLayers parses the built-in layer and every source into syntax trees, in
// ascending precedence order.
func readLayers(sources []Source) ([]*ast.File, error) {
	builtin, err := schemaFS.ReadFile(path.Join(schemaDir, builtinFile))
	if err != nil {
		return nil, fmt.Errorf("config: reading the embedded defaults: %w", err)
	}
	layers := make([]*ast.File, 0, len(sources)+1)

	parsed, err := parser.ParseFile(builtinFile, builtin)
	if err != nil {
		return nil, fmt.Errorf("config: parsing the embedded defaults: %w", err)
	}
	layers = append(layers, parsed)

	for _, s := range sources {
		if s.spills != nil {
			continue
		}
		doc, readErr := s.read()
		if readErr != nil {
			// Not a *Error: a source that cannot be read has no field to blame,
			// and calling it an invalid configuration would send an operator
			// looking for a typo in a file the process never opened.
			return nil, fmt.Errorf("config: %s: %w", s.name, readErr)
		}
		file, parseErr := parser.ParseFile(s.name, doc)
		if parseErr != nil {
			return nil, validationError(parseErr)
		}
		layers = append(layers, file)
	}
	return layers, nil
}

// mergeLayers folds the layers into one document, a later layer winning at every
// leaf path it sets.
//
// This is a document merge rather than a CUE unification, and the reason is
// structural: unification is commutative, so `port: 8080` from a file and
// `port: 9090` from a flag unify to an error rather than to the flag. Precedence
// is therefore resolved before validation, and CUE's job starts once there is a
// single document to check — which is also what keeps a constraint violation
// reporting itself plainly instead of as a conflict with the value it replaced.
func mergeLayers(layers []*ast.File) *ast.File {
	merged := &ast.File{}
	for _, layer := range layers {
		merged.Decls = mergeDecls(merged.Decls, layer.Decls)
	}
	return merged
}

func mergeDecls(low, high []ast.Decl) []ast.Decl {
	out := slices.Clone(low)

	for _, decl := range high {
		field, ok := decl.(*ast.Field)
		if !ok {
			// Comments, imports, attributes: carried through untouched. A data
			// document has nothing else that could collide.
			out = append(out, decl)
			continue
		}
		key, ok := fieldKey(field)
		if !ok {
			out = append(out, decl)
			continue
		}
		idx := indexOfField(out, key)
		if idx < 0 {
			out = append(out, field)
			continue
		}

		existing, _ := out[idx].(*ast.Field)
		lowStruct, lowIsStruct := existing.Value.(*ast.StructLit)
		highStruct, highIsStruct := field.Value.(*ast.StructLit)
		if lowIsStruct && highIsStruct {
			// Two structs describe the same subtree; recurse so that setting one
			// leaf does not discard its siblings.
			replacement := *existing
			replacement.Value = &ast.StructLit{Elts: mergeDecls(lowStruct.Elts, highStruct.Elts)}
			out[idx] = &replacement
			continue
		}
		// A scalar, a list, or a struct replacing a scalar: the higher layer wins
		// whole. Lists are replaced rather than concatenated, because "the flag
		// appends to the file's list" is not a precedence rule anyone can predict.
		out[idx] = field
	}
	return out
}

func indexOfField(decls []ast.Decl, key string) int {
	for i, d := range decls {
		f, ok := d.(*ast.Field)
		if !ok {
			continue
		}
		if k, ok := fieldKey(f); ok && k == key {
			return i
		}
	}
	return -1
}

// fieldKey reports a field's label when the label is a plain name a merge can
// match on. Anything else — an interpolation, a pattern constraint, an optional
// or definition label — is reported as unmergeable and simply carried through.
func fieldKey(f *ast.Field) (string, bool) {
	name, _, err := ast.LabelName(f.Label)
	if err != nil {
		return "", false
	}
	if _, isIdent := f.Label.(*ast.Ident); isIdent {
		return name, true
	}
	if _, isBasic := f.Label.(*ast.BasicLit); isBasic {
		return name, true
	}
	return "", false
}

// FieldError is one validation failure, named by the configuration path it
// happened at. It is the unit both the log line and the
// POST /api/config/validate body are made of, so an operator sees the same
// message on the connection that submitted the document and in the node's log.
type FieldError struct {
	// Path is the dotted configuration path, e.g. "listeners.public.port". It is
	// empty for a failure that has no path — a syntax error, or an unreadable
	// file — in which case Msg carries the position itself.
	Path string `json:"path"`
	Msg  string `json:"msg"`
}

// Error is the failure Load returns when a document does not validate.
type Error struct {
	Fields []FieldError
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("invalid configuration:")
	for _, f := range e.Fields {
		b.WriteString("\n  ")
		if f.Path != "" {
			b.WriteString(f.Path)
			b.WriteString(": ")
		}
		b.WriteString(f.Msg)
	}
	return b.String()
}

// validationError turns CUE's error list into field errors: one line per
// offending path, deduplicated and sorted so the same document always produces
// the same message — a golden fixture is only worth having if it is stable.
func validationError(err error) *Error {
	paths := make([]string, 0, 4)
	byPath := make(map[string][]string)
	seen := make(map[FieldError]bool)
	redactedAt := make(map[string]bool)

	for _, ce := range cueerrors.Errors(err) {
		msg := errorMessage(ce)
		if isDisjunctionHeader(msg) {
			// "3 errors in empty disjunction:" introduces the branch failures that
			// follow it; the branches say everything it does.
			continue
		}
		if msg == emptyList {
			// [_, ...] is how the schema says a list may not be empty (tracks,
			// domains), and CUE reports an empty one as a length mismatch with
			// that one-element pattern.
			msg = "must have at least one entry"
		}
		elements := trimRoot(ce.Path())
		path := strings.Join(elements, ".")
		if redacted, ok := redactSecretRef(elements, msg); ok {
			msg = redacted
			redactedAt[path] = true
		}
		// An unquoted secret cut by a comma leaves the rest of it beside the
		// field, as an identifier CUE cannot resolve and quotes (#670). The
		// error is at the struct the field is in, which is where it stays, and
		// it carries its line and column, since the name it no longer shows was
		// how an operator would have found it.
		if format, _ := ce.Msg(); format == referenceNotFound && holdsSecretRef(elements) {
			msg = "reference not found (its name is not shown: it is written beside a secret field such " +
				"as passphraseRef, and may be part of the secret, OPS-5)"
			if pos := ce.Position(); pos.IsValid() {
				msg = pos.String() + ": " + msg
			}
		}
		if path == "" {
			// The parser names the token it did not expect and, for a literal,
			// quotes it: the operator's own text, which for an unquoted secret
			// broken by a character CUE ends a value at is the secret's next
			// piece, and no path to redact it by (#670). The token's kind and
			// the position stay.
			if format, args := ce.Msg(); format == unexpectedLiteral && len(args) == 3 {
				msg = fmt.Sprintf(strings.TrimSuffix(unexpectedLiteral, " %s"), args[0], args[1])
			}
			// A syntax error has no configuration path, so it carries its
			// position instead: an operator still needs somewhere to look.
			if pos := ce.Position(); pos.IsValid() {
				msg = pos.String() + ": " + msg
			}
		}
		if seen[FieldError{Path: path, Msg: msg}] {
			continue
		}
		seen[FieldError{Path: path, Msg: msg}] = true
		if _, known := byPath[path]; !known {
			paths = append(paths, path)
		}
		byPath[path] = append(byPath[path], msg)
	}

	out := &Error{}
	for _, path := range paths {
		msgs := byPath[path]
		if collapsed, ok := collapseDisjunction(msgs); ok {
			msgs = []string{collapsed}
		}
		if redactedAt[path] {
			// {env: …} failing env's pattern is also reported by the file
			// branch as "env: field not allowed", which is false beside the
			// rule: env is allowed, in the branch the operator chose.
			msgs = slices.DeleteFunc(msgs, func(msg string) bool { return msg == "field not allowed" })
		}
		for _, msg := range msgs {
			out.Fields = append(out.Fields, FieldError{Path: path, Msg: msg})
		}
	}

	if len(out.Fields) == 0 {
		// CUE reported something we could not decompose. Losing it would be worse
		// than an ugly message.
		out.Fields = []FieldError{{Msg: err.Error()}}
	}
	slices.SortFunc(out.Fields, func(a, b FieldError) int {
		return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.Msg, b.Msg))
	})
	return out
}

// discriminators are the fields the schema's discriminated disjunctions are
// selected by: #Address's transport and #TLS's mode.
var discriminators = []string{"transport", "mode"}

// selectBranches reports a failed #Address or #TLS block against the one branch
// its discriminator selects, rather than against the disjunction it is written
// as (#300).
//
// CUE reports why every branch of a failed disjunction failed. The branch the
// operator meant fails on the field that is wrong and every other branch fails
// on the discriminator, so a bad field in an eRTMP address also read as
// transport "ertmp" being none of the other transports — and when the bad field
// was itself an enum, such as republish, the line naming it was dropped
// altogether. Validating the block against the selected branch alone names that
// field and nothing else. A block whose discriminator no branch accepts, or
// whose branch validates alone, keeps CUE's own report.
func selectBranches(schema, document cue.Value, err error) error {
	var out cueerrors.Error
	reported := make(map[string]bool)
	for _, ce := range cueerrors.Errors(err) {
		block, errs := branchErrors(schema, document, trimRoot(ce.Path()))
		switch {
		case len(errs) == 0:
			out = cueerrors.Append(out, ce)
		case !reported[block]:
			reported[block] = true
			for _, e := range errs {
				out = cueerrors.Append(out, e)
			}
		}
	}
	return out
}

// branchErrors finds the discriminated block path lies in, and returns its
// errors against the one branch its discriminator selects. It returns none when
// there is no such block.
func branchErrors(schema, document cue.Value, path []string) (string, []cueerrors.Error) {
	for i, element := range path {
		schema = schema.LookupPath(cue.MakePath(cue.Str(element).Optional()))
		op, branches := cue.Dereference(schema).Expr()
		if op != cue.OrOp {
			continue
		}
		at := cue.ParsePath(strings.Join(path[:i+1], "."))
		for _, discriminator := range discriminators {
			value := document.LookupPath(at).LookupPath(cue.ParsePath(discriminator))
			var selected []cue.Value
			for _, branch := range branches {
				field := branch.LookupPath(cue.ParsePath(discriminator))
				if value.Exists() && field.Exists() && field.Unify(value).Err() == nil {
					selected = append(selected, branch)
				}
			}
			if len(selected) == 1 {
				// Filled in place, so each error keeps the path it has in the
				// document.
				err := document.FillPath(at, selected[0]).LookupPath(at).Validate(cue.Concrete(true))
				return at.String(), cueerrors.Errors(err)
			}
		}
	}
	return "", nil
}

func errorMessage(err cueerrors.Error) string {
	format, args := err.Msg()
	return fmt.Sprintf(format, args...)
}

const emptyList = "incompatible list lengths (0 and 1)"

// unexpectedLiteral is the CUE parser's report of a literal it did not expect,
// the literal's text last (cue/parser's errorExpected), and referenceNotFound
// its compiler's report of an identifier that resolves to nothing, the
// identifier quoted (internal/core/compile).
const (
	unexpectedLiteral = "expected %s, found '%s' %s"
	referenceNotFound = "reference %q not found"
)

func isDisjunctionHeader(msg string) bool {
	return strings.HasSuffix(msg, "in empty disjunction:")
}

// conflictPattern matches CUE's report of one failed disjunction branch. The
// trailing parenthetical ("mismatched types int and string") is dropped: when
// several branches failed it repeats per branch and says nothing the collapsed
// message does not.
var conflictPattern = regexp.MustCompile(`^conflicting values (.+?) and (.+?)(?: \(mismatched types .*\))?$`)

// collapseDisjunction turns the branch-by-branch report of a failed disjunction
// into the sentence an operator wants. A mistyped log level otherwise produces
// one "conflicting values" line per permitted value, which buries the point:
// the value is not one of the allowed ones.
//
// It reports false, leaving the original messages alone, whenever the shape is
// anything other than a set of conflicts sharing one offending value.
func collapseDisjunction(msgs []string) (string, bool) {
	if len(msgs) < 2 {
		return "", false
	}

	pairs := make([][2]string, 0, len(msgs))
	for _, msg := range msgs {
		m := conflictPattern.FindStringSubmatch(msg)
		if m == nil {
			return "", false
		}
		pairs = append(pairs, [2]string{m[1], m[2]})
	}

	// The offending value is the one every branch conflicted with; the others
	// are the alternatives the schema permits.
	for _, offending := range pairs[0] {
		alternatives := make([]string, 0, len(pairs))
		for _, p := range pairs {
			switch offending {
			case p[0]:
				alternatives = append(alternatives, p[1])
			case p[1]:
				alternatives = append(alternatives, p[0])
			default:
				alternatives = nil
			}
			if alternatives == nil {
				break
			}
		}
		if alternatives == nil {
			continue
		}
		alternatives = slices.Compact(alternatives)
		if isSecretRef(alternatives) {
			// The fallback beside redactSecretRef: a value that failed exactly
			// #SecretRef's two branches is a literal where a reference goes,
			// wherever the position walk did or did not find it (OPS-5, DRM-8).
			return literalSecret, true
		}
		return fmt.Sprintf("invalid value %s (must be one of: %s)",
			offending, strings.Join(alternatives, ", ")), true
	}
	return "", false
}

// secretRefBranches is how CUE renders #SecretRef's two branches when it reports
// a failed unification against them: collapseDisjunction's fallback.
var secretRefBranches = []string{`{env:=~"^[A-Z_][A-Z0-9_]*$"}`, `{file:=~"^/"}`}

func isSecretRef(alternatives []string) bool {
	sorted := slices.Clone(alternatives)
	slices.Sort(sorted)
	return slices.Equal(sorted, secretRefBranches)
}

// secretRefRules is the rule each #SecretRef branch's pattern states, keyed by
// the branch's one field and by the bound as CUE renders it.
var secretRefRules = map[string][2]string{
	"env":  {`=~"^[A-Z_][A-Z0-9_]*$"`, "is not an environment variable name: must match ^[A-Z_][A-Z0-9_]*$"},
	"file": {`=~"^/"`, `is not an absolute path: must start with "/"`},
}

// anyElement stands, in a secretRefPositions path, for a key the operator
// names (a channel, a template, an input) or a list index.
const anyElement = "*"

// secretRefPositions is every path in #Config whose value is #SecretRef, found
// by walking the compiled schema rather than by reading its text, so that a
// field is found however it is written: optional or not, beside a default
// (#SecretRef | *null), behind an alias, in a list (open, fixed-length or
// beside a default), under a pattern ([string] or any other) or in a struct
// literal. A map's keys and a list's indices are anyElement.
var secretRefPositions = sync.OnceValue(func() [][]string {
	pkg, err := schemaPackage(cuecontext.New())
	if err != nil {
		panic(err)
	}
	ref := pkg.LookupPath(cue.ParsePath("#SecretRef"))
	var positions [][]string
	walkSecretRefs(ref, pkg.LookupPath(cue.ParsePath(rootDefinition)), nil, &positions, 0)
	// A field in more than one branch (keyRef in #TLS's static and acme) is
	// found once per branch.
	slices.SortFunc(positions, slices.Compare)
	return slices.CompactFunc(positions, slices.Equal)
})

// maxSchemaDepth bounds walkSecretRefs, so that a recursive definition ends
// the walk instead of the process. It is the depth of #Config's deepest value,
// one step per field, map key, list element or disjunction branch, so the walk
// cuts nothing: a field of #Address's branches (channels.*.inputs.*.address,
// five steps, then the branch and the field) or a track's field
// (channels.*.inputs.*.tracks.*.kind, seven steps) is at 7, and the branches of
// its own disjunction ("video" | "audio") at 8. At 7 the walk would still find
// today's 14 positions but cut 32 values, so a #SecretRef added one level down
// would be missed and its value echoed in a refusal.
// TestTheSchemaWalkReachesEveryValueOfConfig fails as soon as the schema grows
// a value past it.
const maxSchemaDepth = 8

// walkSecretRefs appends to positions every path under at whose value is ref,
// and returns the path of every value it left unwalked at maxSchemaDepth.
func walkSecretRefs(ref, v cue.Value, at []string, positions *[][]string, depth int) (cut [][]string) {
	if !v.Exists() {
		return nil
	}
	if depth > maxSchemaDepth {
		return [][]string{slices.Clone(at)}
	}
	if ref.Subsume(v, cue.Schema()) == nil && v.Subsume(ref, cue.Schema()) == nil {
		*positions = append(*positions, slices.Clone(at))
		return nil
	}
	op, branches := cue.Dereference(v).Expr()
	if op == cue.OrOp {
		for _, branch := range branches {
			cut = append(cut, walkSecretRefs(ref, branch, at, positions, depth+1)...)
		}
		return cut
	}
	// CUE folds a list beside its default ([...#SecretRef] | *[]) into one
	// value, which Fields would read as its empty default: walk the list.
	if _, ok := v.Default(); ok && len(branches) == 1 {
		v = branches[0]
	}
	if fields, err := v.Fields(cue.Optional(true), cue.Patterns(true)); err == nil {
		for fields.Next() {
			name := anyElement
			if fields.Selector().IsString() {
				name = fields.Selector().Unquoted()
			}
			cut = append(cut, walkSecretRefs(ref, fields.Value(), append(at, name), positions, depth+1)...)
		}
	}
	return cut
}

// secretRefAt reports how deep into path the #SecretRef position it lies at or
// under ends, or false when it lies under none.
func secretRefAt(path []string) (int, bool) {
	for _, position := range secretRefPositions() {
		if len(path) < len(position) {
			continue
		}
		matches := true
		for i, element := range position {
			if element != anyElement && element != path[i] {
				matches = false
				break
			}
		}
		if matches {
			return len(position), true
		}
	}
	return 0, false
}

// holdsSecretRef reports whether path is a struct with a #SecretRef position
// as one of its fields.
func holdsSecretRef(path []string) bool {
	for _, position := range secretRefPositions() {
		if len(position) == len(path)+1 && slices.EqualFunc(position[:len(path)], path,
			func(element, at string) bool { return element == anyElement || element == at }) {
			return true
		}
	}
	return false
}

// literalSecret is the refusal of a value written where a #SecretRef goes.
const literalSecret = "a secret must be given by reference, not as a literal (OPS-5): " +
	`use {env: "VARIABLE"} or {file: "/path/to/secret"}`

// redactSecretRef is the refusal to echo a credential (#507, #613), decided by
// where an error is and never by what CUE says about it. A value at or under a
// #SecretRef position is, as often as not, the credential the operator pasted,
// and CUE's report quotes it in more forms than a pattern can follow: out of a
// string's bound, in conflict with a number, a list or a struct, and split at an
// " and " inside the value itself. This message is logged and returned over
// HTTP, so every report there is replaced whole: by the rule the env or file
// branch states when the value is under one, and by literalSecret otherwise.
//
// Two reports are let through, because they never quote a value and replacing
// them would say something false: "field not allowed" ({evn: …}, or env beside
// file) and "incomplete value" (a required reference left out, or {}).
func redactSecretRef(path []string, msg string) (string, bool) {
	at, ok := secretRefAt(path)
	if !ok || msg == "field not allowed" || strings.HasPrefix(msg, "incomplete value") {
		return "", false
	}
	if at < len(path) {
		if rule, ok := secretRefRules[path[at]]; ok {
			return rule[1] + " (the value is not shown: a #SecretRef names where a secret is, " +
				"and a value that fails this is often the secret itself, OPS-5)", true
		}
	}
	return literalSecret, true
}

// trimRoot drops the "#Config" element CUE prefixes every path with, since the
// operator's document has no such level.
func trimRoot(p []string) []string {
	if len(p) > 0 && p[0] == rootDefinition {
		return p[1:]
	}
	return p
}

// checkDurations bounds every duration field whose zero means nothing: each one
// must be positive, and the loader says so in the operator's words. The bound
// lives here rather than in CUE because CUE cannot compare duration strings
// without a hidden `time.ParseDuration(x) & >0` assertion — and a failed
// assertion names the assertion and a nanosecond count instead of the field and
// the value the operator wrote.
//
// The consequences of a miss are stated beside each field in the schema: a
// non-positive heartbeatInterval panics time.NewTicker, a non-positive
// segmentDuration divides by zero deep in the grid, a non-positive restart
// window makes the storm limit unreachable, and a negative readHeaderTimeout
// switches off the one deadline that closes a Slowloris connection. A zero SRT
// latency is not "no delay" but the library's own default, silently.
//
// Not every duration is here. Those whose zero is meaningful are bounded
// non-negative beside their other rules (checkFiller, checkIngestDoors), and the
// listeners' readTimeout, writeTimeout and idleTimeout are bounded nowhere: zero
// is meaningful on each, and net/http reads a negative one as no timeout. The
// SRT and RTMP doors' timeouts are the exception: they are those doors' own
// connection deadlines, not net/http's (#285). The SRT door's idleTimeout is
// here, because gosrt arms it as a timer with no check and a zero drops every
// connection at once; the rest are bounded in checkIngestDoors.
func checkDurations(cfg *Config, document cue.Value) error {
	type bound struct {
		path string
		d    Duration
	}
	bounds := []bound{
		{"listeners.drainTimeout", cfg.Listeners.DrainTimeout},
		{"listeners.public.readHeaderTimeout", cfg.Listeners.Public.ReadHeaderTimeout},
		{"listeners.control.readHeaderTimeout", cfg.Listeners.Control.ReadHeaderTimeout},
		{"node.restart.base", cfg.Node.Restart.Base},
		{"node.restart.cap", cfg.Node.Restart.Cap},
		{"node.restart.stableFor", cfg.Node.Restart.StableFor},
		{"node.restart.window", cfg.Node.Restart.Window},
		{"readiness.freshnessBound", cfg.Readiness.FreshnessBound},
		{"preview.cadence", cfg.Preview.Cadence},
		{"preview.deadline", cfg.Preview.Deadline},
	}
	if cfg.Node.Postgres != nil {
		bounds = append(bounds, bound{"node.postgres.leaseTTL", cfg.Node.Postgres.LeaseTTL})
	}
	if door := cfg.Listeners.SRT; door != nil {
		bounds = append(bounds,
			bound{"listeners.srt.latency", door.Latency},
			bound{"listeners.srt.readHeaderTimeout", door.ReadHeaderTimeout},
			bound{"listeners.srt.idleTimeout", door.IdleTimeout},
		)
	}
	if door := cfg.Listeners.RTMP; door != nil {
		bounds = append(bounds, bound{"listeners.rtmp.readHeaderTimeout", door.ReadHeaderTimeout})
	}
	if door := cfg.Listeners.CMAFIngest; door != nil {
		bounds = append(bounds, bound{"listeners.cmafIngest.readHeaderTimeout", door.ReadHeaderTimeout})
	}
	perChannel := func(prefix string, at cue.Path, channel ChannelConfig) {
		written := func(field ...string) bool {
			selectors := at.Selectors()
			for _, f := range field {
				selectors = append(selectors, cue.Str(f))
			}
			return document.LookupPath(cue.MakePath(selectors...)).Exists()
		}
		bounds = append(bounds, bound{prefix + "heartbeatInterval", channel.HeartbeatInterval})
		// An hls-program-date-time channel, or an arrival-time one with an
		// hls-pull input, may leave segmentDuration to its source (ADR-0015,
		// #2362): absent, it is resolved at the first playlist read,
		// and the layer that writes it is bounded here then.
		unresolved := channel.SegmentDurationUnresolved() && !written("segmentDuration")
		if !unresolved {
			bounds = append(bounds, bound{prefix + "segmentDuration", channel.SegmentDuration})
		}
		bounds = append(bounds,
			bound{prefix + "chunkDuration", channel.ChunkDuration},
			bound{prefix + "window", channel.Window},
		)
		// hlsWindow is optional (#1018): absent, it is derived, and a value
		// written is bounded like window. The decoded field cannot tell a
		// written "0s" from an absent one, so presence is read off the unified
		// document, as checkListenerLatencies reads it.
		if channel.HLSWindow != 0 || written("hlsWindow") {
			bounds = append(bounds, bound{prefix + "hlsWindow", channel.HLSWindow})
		}
		// presentationDelay likewise: absent, it is derived.
		if channel.PresentationDelay != 0 || written("presentationDelay") {
			bounds = append(bounds, bound{prefix + "presentationDelay", channel.PresentationDelay})
		}
		// filler.lossTimeout is bounded here too, but only once the field it is
		// derived from is sound: its default is twice segmentDuration, so a zero
		// grid makes it zero as well, and reporting both would tell an operator
		// that a timeout they never wrote is wrong. Its two siblings —
		// hysteresis and maxDuration — are bounded in checkFiller instead,
		// because zero is meaningful for both and the positive bound here would
		// refuse the defaults. On an unresolved grid it has no default, so it
		// is there only when written, and is bounded then.
		if channel.SegmentDuration > 0 || unresolved && written("filler", "lossTimeout") {
			bounds = append(bounds, bound{prefix + "filler.lossTimeout", channel.Filler.LossTimeout})
		}
		// A converter that rewrites its file every 0s states no age the
		// schedule's staleness could be judged against.
		if s := channel.Schedule; s != nil {
			bounds = append(bounds, bound{prefix + "schedule.xmltv.refresh", s.XMLTV.Refresh})
		}
		for _, name := range channel.InputNames() {
			// A caller's alone: a listener input's latency is refused where it
			// is written (checkListenerLatencies), and absent it decodes as 0.
			if address := channel.Inputs[name].Address; address.Transport == ingest.TransportSRT && address.Mode == SRTCaller {
				bounds = append(bounds, bound{prefix + "inputs." + name + ".address.latency", address.Latency})
			}
		}
	}
	for _, id := range cfg.ChannelIDs() {
		perChannel("channels."+string(id)+".", cue.MakePath(cue.Str("channels"), cue.Str(string(id))), cfg.Channels[id])
	}
	// Templates are bounded too, used or not: a template is a document an
	// operator will build a channel from later, and it validated as a
	// #ChannelTemplate — accepting a zero in it now would move this failure to
	// the day the first channel names it.
	for _, name := range slices.Sorted(maps.Keys(cfg.Templates)) {
		perChannel("templates."+name+".", cue.MakePath(cue.Str("templates"), cue.Str(name)), cfg.Templates[name])
	}

	out := &Error{}
	for _, b := range bounds {
		if b.d <= 0 {
			out.Fields = append(out.Fields, FieldError{
				Path: b.path,
				Msg:  fmt.Sprintf("must be a positive duration, got %s", b.d),
			})
		}
	}
	if len(out.Fields) == 0 {
		return nil
	}
	return out
}

// checkListeners holds the control listener's two cross-field rules, here for
// checkNode's reason: CUE can only state a relation between two fields of one
// struct as a hidden assertion, and a failed assertion names the assertion
// instead of the field the operator wrote.
//
// mode and tokenRef are one decision written as two fields, and either one
// alone is a document whose author believes something the node will not do.
// "bearer" with no reference is a listener nothing can authenticate against; a
// reference under "none" is a token that is read at startup and then never
// compared, which is the worse of the two because it looks guarded.
//
// The third rule — a non-loopback bind needs a token — is deliberately *not*
// here. It is a property of the socket this process is about to open rather
// than of the document: POST /api/config/validate must not reject a document
// that is perfectly sound for a node bound on 127.0.0.1, and the flag layer can
// still move the address after the file was written. It lives in
// cmd/open-origin's startup path (MON-10).
//
// #TLS's rules joined them for the same reason (MON-8). They are a relation
// between mode and the fields the mode needs, and stating them in CUE means
// making cert and keyRef required in the static branch — which fails
// concreteness validation as "incomplete value string" before this function is
// reached, naming the field and then explaining nothing.
func checkListeners(cfg *Config) error {
	out := &Error{}

	// Unreachable nil through Load — the schema makes control.auth required —
	// but a zero Config reaches here from a test, and a nil dereference is a
	// worse answer than none.
	if auth := cfg.Listeners.Control.Auth; auth != nil {
		switch {
		case auth.Mode == AuthModeBearer && auth.TokenRef == nil:
			out.Fields = append(out.Fields, FieldError{
				Path: "listeners.control.auth.tokenRef",
				Msg: `mode is "bearer" but no token reference is given: ` +
					`add {env: "VARIABLE"} or {file: "/path/to/secret"} (OPS-5)`,
			})
		case auth.Mode != AuthModeBearer && auth.TokenRef != nil:
			out.Fields = append(out.Fields, FieldError{
				Path: "listeners.control.auth.mode",
				Msg: fmt.Sprintf("a tokenRef is set but mode is %q, so the token would be resolved and never compared: "+
					"set mode to %q, or drop the reference", auth.Mode, AuthModeBearer),
			})
		}
	}

	// Both listeners, because #TLS hangs off #Listener: an operator terminates
	// TLS on the origin, on the control plane, or on either one alone.
	out.Fields = append(out.Fields, checkTLS("listeners.public.tls", cfg.Listeners.Public.TLS)...)
	out.Fields = append(out.Fields, checkTLS("listeners.control.tls", cfg.Listeners.Control.TLS)...)

	out.Fields = append(out.Fields, checkIngestDoors(cfg.Listeners, unkeyedSRTListenerInputs(cfg))...)
	out.Fields = append(out.Fields, checkListenerPorts(cfg.Listeners, udpInputs(cfg))...)

	if len(out.Fields) == 0 {
		return nil
	}
	return out
}

// socket is one socket a node may bind, by the field that declares its port.
type socket struct {
	path    string
	network string
	host    string
	port    int
}

// acmeDefaultChallengePort is where certmagic's HTTP-01 solver binds when
// challengePort is unset: RFC 8555's port for http-01.
const acmeDefaultChallengePort = 80

// checkListenerPorts is what makes SEC-1's "no two listeners share a port" a
// fact rather than a claim (#506): every socket the document asks this node to
// bind — the pair, each declared door, and the HTTP-01 solver of each ACME
// listener — is pairwise distinct, so a collision is refused at load instead of
// failing at bind, or, for the solver, not failing at all: certmagic reads a
// port already in use as someone else answering the challenge, and nothing here
// does.
//
// Two sockets collide when they share a network, a port and an interface. The
// SRT door is UDP and every other socket is TCP, so the door may take a TCP
// listener's port number: the kernel keys the two apart. Every interface — the
// empty host, 0.0.0.0 or :: — collides with every host on its port, and two
// specific addresses collide only when they are the same address; a name other
// than localhost is compared as written, because the loader resolves nothing.
// The solver binds every interface, and ACME listeners with one challengePort
// share one solver, so only the first of them is a socket.
//
// inputs are the udp and rtp inputs' binds, a multicast one on every interface
// (#529), and each is checked against the SRT door alone (#524): both are UDP, and the door sets SO_REUSEADDR but
// not SO_REUSEPORT, so on one address the second bind fails at start. A door on
// the empty host binds a dual-stack socket, which the kernel does let in after
// an input on 0.0.0.0 — and then the input takes every IPv4 datagram and the
// door answers no IPv4 caller (measured on macOS, #524). Inputs are never
// checked against each other or against a TCP listener — they share a port on
// purpose (ING-3), and a TCP socket is keyed apart.
func checkListenerPorts(l ListenersConfig, inputs []socket) []FieldError {
	sockets := []socket{
		{"listeners.public.port", "tcp", l.Public.Host, l.Public.Port},
		{"listeners.control.port", "tcp", l.Control.Host, l.Control.Port},
	}
	type block struct {
		path string
		tls  *TLSConfig
	}
	tls := []block{{"listeners.public.tls", l.Public.TLS}, {"listeners.control.tls", l.Control.TLS}}
	if door := l.SRT; door != nil {
		sockets = append(sockets, socket{"listeners.srt.port", "udp", door.Host, door.Port})
	}
	if door := l.RTMP; door != nil {
		sockets = append(sockets, socket{"listeners.rtmp.port", "tcp", door.Host, door.Port})
		tls = append(tls, block{"listeners.rtmp.tls", door.TLS})
	}
	if door := l.CMAFIngest; door != nil {
		sockets = append(sockets, socket{"listeners.cmafIngest.port", "tcp", door.Host, door.Port})
		tls = append(tls, block{"listeners.cmafIngest.tls", door.TLS})
	}
	solvers := map[int]bool{}
	for _, each := range tls {
		if each.tls == nil || each.tls.Mode != TLSModeACME {
			continue
		}
		port := cmp.Or(each.tls.ChallengePort, acmeDefaultChallengePort)
		if !solvers[port] {
			solvers[port] = true
			sockets = append(sockets, socket{each.path + ".challengePort", "tcp", "", port})
		}
	}

	var out []FieldError
	for i, b := range sockets {
		for _, a := range sockets[:i] {
			if a.network != b.network || a.port != b.port || !hostsCollide(a.host, b.host) {
				continue
			}
			out = append(out, FieldError{
				Path: b.path,
				Msg: fmt.Sprintf("%d on %s is already bound by %s on %s: no two listeners may share a port "+
					"on one interface (SEC-1)", b.port, describeHost(b.host), a.path, describeHost(a.host)),
			})
			break
		}
	}
	if door := l.SRT; door != nil {
		for _, in := range inputs {
			if in.port != door.Port || !hostsCollide(in.host, door.Host) {
				continue
			}
			out = append(out, FieldError{
				Path: in.path,
				Msg: fmt.Sprintf("%d on %s is the SRT door's UDP port (listeners.srt.port on %s): an input "+
					"may not share it on one interface, because the second of the two binds fails at "+
					"start, or, for a door on every interface bound after the input, the input takes "+
					"the port's IPv4 datagrams and the door answers no caller (#524)",
					in.port, describeHost(in.host), describeHost(door.Host)),
			})
		}
	}
	return out
}

// udpInputs is every udp and rtp input's socket as the kernel sees it: a
// unicast input binds host:port, and a multicast input binds the group's port
// on every interface before it joins the group (internal/ingest's listen), so
// against the door it is an every-interface bind (#529).
func udpInputs(cfg *Config) []socket {
	var out []socket
	for _, id := range cfg.ChannelIDs() {
		channel := cfg.Channels[id]
		for _, name := range channel.InputNames() {
			address := channel.Inputs[name].Address
			if address.Transport != ingest.TransportUDP && address.Transport != ingest.TransportRTP {
				continue
			}
			host := address.Host
			if ip := net.ParseIP(host); ip != nil && ip.IsMulticast() {
				host = ""
			}
			path := "channels." + string(id) + ".inputs." + name + ".address.port"
			out = append(out, socket{path, "udp", host, address.Port})
		}
	}
	return out
}

// hostsCollide reports whether two bind hosts can be the same interface.
func hostsCollide(a, b string) bool {
	a, b = canonicalHost(a), canonicalHost(b)
	return a == "" || b == "" || a == b
}

// canonicalHost is a bind host with every interface as "" and an address in
// its one textual form; localhost is 127.0.0.1, the address net.Listen takes
// for it.
func canonicalHost(host string) string {
	if host == "localhost" {
		return "127.0.0.1"
	}
	addr, err := netip.ParseAddr(host)
	switch {
	case err != nil:
		return host
	case addr.IsUnspecified():
		return ""
	}
	return addr.Unmap().String()
}

func describeHost(host string) string {
	if canonicalHost(host) == "" {
		return "every interface"
	}
	return host
}

// checkIngestDoors is the three contribution doors' own rules
// (m3-contribution AD-4).
//
// Each door takes the same #TLS the pair takes, so each gets the same check —
// with one exception stated as a refusal rather than as an absent field. SRT
// terminates no TLS: its encryption is AES with a pre-shared key negotiated in
// the handshake, so a tls block on that door would be a setting the node accepts
// and ignores, which is the failure #ControlListener's own comment refuses for
// auth on the public origin. The field reaches here rather than being removed
// from the shape so the refusal is in the operator's words instead of CUE's
// "field not allowed" from inside a failed disjunction — the same argument
// #TLS's acme branch makes for accepting cert and keyRef.
func checkIngestDoors(l ListenersConfig, unkeyedSRT []string) []FieldError {
	var out []FieldError

	if door := l.SRT; door != nil {
		// CMAF-Ingest's "none" rule, on the same Loopback, so the two doors
		// cannot disagree about which binds make an open door defensible (#509,
		// #364, MON-10). A door with no key admits unencrypted connections, so
		// off loopback it is defensible only where no route through it takes
		// one: every listener-mode input carries a key of its own.
		if door.PassphraseRef == nil && !door.Loopback() && len(unkeyedSRT) > 0 {
			out = append(out, FieldError{
				Path: "listeners.srt.passphraseRef",
				Msg: fmt.Sprintf("is absent but the door binds %s, which is not loopback, so anyone who "+
					"can reach it can publish unencrypted into a channel through %s: set a "+
					"passphraseRef here, give each of those inputs a passphraseRef of its own, or "+
					"bind this door on 127.0.0.1 (MON-10)",
					door.Address(), strings.Join(unkeyedSRT, ", ")),
			})
		}
		if door.TLS != nil {
			out = append(out, FieldError{
				Path: "listeners.srt.tls",
				Msg: "is not this door's: SRT carries its own encryption, negotiated in the " +
					"handshake from passphraseRef, and terminates no TLS — so a tls block here " +
					"would be accepted and ignored",
			})
		}
		// The door reads and never writes: a listener input's connection
		// carries no payload back to its peer, and gosrt's SetWriteDeadline is
		// a no-op (connection.go) over control traffic that is the library's.
		if door.WriteTimeout != 0 {
			out = append(out, FieldError{
				Path: "listeners.srt.writeTimeout",
				Msg: fmt.Sprintf(`is %s, but this door writes nothing to a peer for it to bound: `+
					`leave it at "0s"`, door.WriteTimeout),
			})
		}
		// "0s" switches the payload clock off; a negative one would arm it in
		// the past and end every connection at its first read.
		if door.ReadTimeout != nil && *door.ReadTimeout < 0 {
			out = append(out, FieldError{
				Path: "listeners.srt.readTimeout",
				Msg: fmt.Sprintf(`must not be negative, got %s: use "0s" to switch this door's `+
					"payload clock off", *door.ReadTimeout),
			})
		}
	}

	if door := l.RTMP; door != nil {
		out = append(out, checkTLS("listeners.rtmp.tls", door.TLS)...)

		// A TCP connection has one read deadline and idleTimeout is it, re-armed
		// on every read (#236), so a second value on it would either never fire
		// or silently replace the one the operator tunes.
		if door.ReadTimeout != 0 {
			out = append(out, FieldError{
				Path: "listeners.rtmp.readTimeout",
				Msg: fmt.Sprintf(`is %s, but this door's read deadline is idleTimeout: set that, `+
					`and leave this at "0s"`, door.ReadTimeout),
			})
		}
		// "0s" is no write deadline; a negative one would fail every write.
		if door.WriteTimeout < 0 {
			out = append(out, FieldError{
				Path: "listeners.rtmp.writeTimeout",
				Msg: fmt.Sprintf(`must not be negative, got %s: use "0s" for no write deadline`,
					door.WriteTimeout),
			})
		}

		// "0s" switches this door's idle clock off, and the door reads a
		// negative one the same way — so a minus sign would switch it off
		// without the document saying so.
		if door.IdleTimeout < 0 {
			out = append(out, FieldError{
				Path: "listeners.rtmp.idleTimeout",
				Msg: fmt.Sprintf(`must not be negative, got %s: use "0s" to switch this door's `+
					"idle clock off", door.IdleTimeout),
			})
		}
	}

	if door := l.CMAFIngest; door != nil {
		out = append(out, checkTLS("listeners.cmafIngest.tls", door.TLS)...)

		// Zero is meaningful on this field — it is "this door keeps no clock of
		// its own" — so it is not in checkDurations' positive bound. A negative
		// one is not meaningful at all: it would arm a deadline in the past on
		// every read and report every healthy encoder gone at once.
		if door.SourceIdleTimeout < 0 {
			out = append(out, FieldError{
				Path: "listeners.cmafIngest.sourceIdleTimeout",
				Msg: fmt.Sprintf(`must not be negative, got %s: use "0s" to leave this door `+
					"without an idle clock", door.SourceIdleTimeout),
			})
		}

		// A request has one read deadline and sourceIdleTimeout re-arms it on
		// every read (#1152), so a second value on it would be replaced on the
		// first byte, and the request would not end where readTimeout says.
		if door.ReadTimeout != 0 && door.SourceIdleTimeout > 0 {
			out = append(out, FieldError{
				Path: "listeners.cmafIngest.readTimeout",
				Msg: fmt.Sprintf(`is %s, but while sourceIdleTimeout is set this door's read `+
					`deadline is sourceIdleTimeout: set that, and leave this at "0s"`,
					door.ReadTimeout),
			})
		}

		// A source's tracks are one request each, and those whose first
		// requests arrive together are each charged an attempt, so a bound of 1
		// admits the first track of every source and refuses the rest (#514).
		if door.Limits.AttemptsPerMinute == 1 {
			out = append(out, FieldError{
				Path: "listeners.cmafIngest.limits.attemptsPerMinute",
				Msg: "is 1, which refuses the second track of every source: this door takes one " +
					"request per track, and tracks whose first requests arrive together are each " +
					"charged an attempt; set at least 2, or 0 for no bound",
			})
		}

		// The same relation the control listener's auth has, and it is stated
		// here for the same reason: it is a rule between two fields of one
		// struct, which CUE can only express as a hidden assertion that reports
		// its own name instead of the operator's field.
		switch auth := door.Auth; {
		case auth.Mode != IngestAuthNone && auth.CredentialRef == nil:
			out = append(out, FieldError{
				Path: "listeners.cmafIngest.auth.credentialRef",
				Msg: fmt.Sprintf("mode is %q but no credential reference is given: "+
					`add {env: "VARIABLE"} or {file: "/path/to/secret"} (OPS-5)`, auth.Mode),
			})
		case auth.Mode == IngestAuthNone && auth.CredentialRef != nil:
			out = append(out, FieldError{
				Path: "listeners.cmafIngest.auth.mode",
				Msg: fmt.Sprintf("a credentialRef is set but mode is %q, so the credential would be "+
					"resolved and never compared: set mode to %q or %q, or drop the reference",
					IngestAuthNone, ingestAuthBearer, ingestAuthBasic),
			})

		// And the control listener's third rule, on the same Loopback, so the
		// two doors cannot disagree about which binds make "none" defensible
		// (#364, MON-10). The control listener states it at startup because a
		// flag can move that address after the document was written; nothing
		// moves this one, so the address validated here is the one bound.
		case auth.Mode == IngestAuthNone && !door.Loopback():
			out = append(out, FieldError{
				Path: "listeners.cmafIngest.auth.mode",
				Msg: fmt.Sprintf("is %q but the door binds %s, which is not loopback, so anyone who "+
					"can reach it can POST media into a channel: set mode to %q or %q with a "+
					"credentialRef, or bind this door on 127.0.0.1 (MON-10)",
					IngestAuthNone, door.Address(), ingestAuthBearer, ingestAuthBasic),
			})
		}
	}
	return out
}

// unkeyedSRTListenerInputs is every listener-mode SRT input with no
// passphraseRef of its own, by path: the routes an unkeyed srt door would admit
// unencrypted connections on (#509).
func unkeyedSRTListenerInputs(cfg *Config) []string {
	var out []string
	for _, id := range cfg.ChannelIDs() {
		channel := cfg.Channels[id]
		for _, name := range channel.InputNames() {
			address := channel.Inputs[name].Address
			if address.Transport == ingest.TransportSRT && address.Mode == SRTListener && address.PassphraseRef == nil {
				out = append(out, "channels."+string(id)+".inputs."+name)
			}
		}
	}
	return out
}

// checkTLS is one listener's tls block against its own mode. The messages name
// the operator's path and never a value: keyRef is by construction where a
// pasted private key would be, and this error is logged and returned over HTTP
// (OPS-5, DRM-8).
func checkTLS(path string, tls *TLSConfig) []FieldError {
	if tls == nil {
		// MON-8 (a): no block is plaintext, which is what a CDN-fronted origin
		// wants and what every listener did before #TLS existed.
		return nil
	}

	var out []FieldError
	switch tls.Mode {
	case TLSModeStatic:
		// mode and the pair are one decision written as three fields. Either
		// half alone is a listener that cannot complete a handshake, and it
		// would fail at bind — after the node has been declared started.
		if tls.Cert == "" {
			out = append(out, FieldError{
				Path: path + ".cert",
				Msg: fmt.Sprintf("is required when mode is %q: a listener with no certificate "+
					"cannot complete a handshake", TLSModeStatic),
			})
		}
		if tls.KeyRef == nil {
			out = append(out, FieldError{
				Path: path + ".keyRef",
				Msg: fmt.Sprintf("is required when mode is %q: "+
					`add {env: "VARIABLE"} or {file: "/path/to/key"} (OPS-5)`, TLSModeStatic),
			})
		}

	case TLSModeACME:
		// The schema accepts cert and keyRef under acme so that this is the
		// message an operator gets, rather than "field not allowed" from inside
		// a failed disjunction — and so that a key pasted here still fails as a
		// #SecretRef failure, whose message drops the value.
		if tls.Cert != "" {
			out = append(out, FieldError{
				Path: path + ".cert",
				Msg: fmt.Sprintf("is not used when mode is %q, which obtains its own certificate: "+
					"drop it, or set mode to %q", TLSModeACME, TLSModeStatic),
			})
		}
		if tls.KeyRef != nil {
			out = append(out, FieldError{
				Path: path + ".keyRef",
				Msg: fmt.Sprintf("is not used when mode is %q, which generates its own key: "+
					"drop it, or set mode to %q", TLSModeACME, TLSModeStatic),
			})
		}
		// The two the schema leaves optional for checkListeners to state, for
		// the reason cert and keyRef are optional under static: a required
		// field fails concreteness validation as "incomplete value string"
		// before this function runs, so the message an operator reads would
		// name the field and explain nothing.
		//
		// Neither is a preference. An order with no identifiers is an order
		// for nothing, and a listener with no storage writes its account key
		// and its certificate under whatever directory the process was started
		// in — so the next deploy has neither, and asks the CA again. That is
		// how a node walks into a rate limit, and it is invisible until the
		// limit is reached.
		if len(tls.Domains) == 0 {
			out = append(out, FieldError{
				Path: path + ".domains",
				Msg: fmt.Sprintf("is required when mode is %q: a certificate order with no names "+
					"is an order for nothing", TLSModeACME),
			})
		}
		if tls.Storage == "" {
			out = append(out, FieldError{
				Path: path + ".storage",
				Msg: fmt.Sprintf("is required when mode is %q: a certificate that does not survive "+
					"a restart is a rate-limited CA reissuing on every deploy", TLSModeACME),
			})
		}
		// email is the ACME account's contact, the address the CA sends expiry
		// and revocation notices to, which is A24's out-of-band half. It is
		// refused rather than recommended because nothing else would notice its
		// absence: certmagic prompts for an address on stdin when there is none,
		// but it reads EOF as a blank answer, so under a supervisor it carries
		// on with a contactless account and says nothing.
		if tls.Email == "" {
			out = append(out, FieldError{
				Path: path + ".email",
				Msg: fmt.Sprintf("is required when mode is %q: without it the ACME account has "+
					"no contact for expiry and revocation notices", TLSModeACME),
			})
		}
	}
	return out
}

// checkNode holds the node constraint that is a relation between two fields, so
// CUE is the wrong place for it for checkChannels' reason: a hidden assertion
// bounding one optional field against another reports the assertion's own name,
// and it cascades a second error out of any document where the first field is
// already wrong.
//
// segdir and segdirQuota are one decision written as two fields, and either one
// alone is a document whose author believes something the node will not do. A
// directory with no ceiling is a volume that fills; a ceiling with no directory
// is a number with nothing to bound. Defaulting either from the other was the
// alternative and it is worse in both directions: a default quota is a fraction
// of a volume this process cannot measure, and a default directory is a path
// under /tmp that a container fills its own overlay with.
func checkNode(cfg *Config) error {
	out := &Error{}
	switch {
	case cfg.Node.SegDir != "" && cfg.Node.SegDirQuota <= 0:
		out.Fields = append(out.Fields, FieldError{
			Path: "node.segdirQuota",
			Msg:  "is required when node.segdir is set: a spill directory with no ceiling is a volume that fills",
		})
	case cfg.Node.SegDir == "" && cfg.Node.SegDirQuota > 0:
		out.Fields = append(out.Fields, FieldError{
			Path: "node.segdir",
			Msg: fmt.Sprintf("is required when node.segdirQuota is set: %s bounds nothing without a directory to spill into",
				cfg.Node.SegDirQuota),
		})
	}
	if len(out.Fields) == 0 {
		return nil
	}
	return out
}

// checkPrometheus refuses a prometheus.url that is not an absolute http or https
// URL with a host, or that carries a user or password, a query or a fragment.
// The refusal names the field and never the value: a SIGHUP's refusal is logged
// and a transaction's is answered, and a credential in either would leave the
// node. The console's trends build each call from the URL's path (a prefix is
// kept), so a query or fragment would be dropped silently and the document
// would say something the node does not do (lead decision, #1510).
func checkPrometheus(cfg *Config) error {
	if cfg.Prometheus == nil {
		return nil
	}
	u, err := url.Parse(cfg.Prometheus.URL)
	if err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil &&
		!strings.ContainsAny(cfg.Prometheus.URL, "?#") {
		return nil
	}
	return &Error{Fields: []FieldError{{
		Path: "prometheus.url",
		Msg:  "must be an absolute http or https URL naming a host, with no user or password, query or fragment in it",
	}}}
}

// checkReadiness bounds the readiness policy against the grids it will be applied
// to. It runs after checkDurations for filler.lossTimeout's reason: both fields
// are already known positive here, so the message below is about the relation an
// operator got wrong and never about a zero they have already been told about.
//
// The relation is that a freshness bound at or below a channel's segmentDuration
// is a bound no channel can ever satisfy — a track completes a segment once per
// grid period, so its freshness sweeps from zero to one segment duration in
// ordinary operation and the probe would see it out of bound on every scrape it
// caught late. The node would never be ready, which is a rolling deploy that
// never completes: the loudest possible failure expressed as the quietest
// possible symptom. The bound is node-scoped and segmentDuration is per channel,
// so the check is against the longest grid on the node.
//
// It reads every channel's d, so it skips an unresolved one through skipped.
func checkReadiness(cfg *Config, skipped skips) error {
	bound := cfg.Readiness.FreshnessBound
	if bound <= 0 {
		// Already reported by checkDurations; a second message about the same
		// field would be noise.
		return nil
	}

	out := &Error{}
	for _, id := range cfg.ChannelIDs() {
		grid := cfg.Channels[id].SegmentDuration
		if skipped.readsD(cfg, id, "readiness.freshnessBound") && grid > 0 && bound <= grid {
			out.Fields = append(out.Fields, FieldError{
				Path: "readiness.freshnessBound",
				Msg: fmt.Sprintf("is %s, which is not longer than channels.%s.segmentDuration (%s): "+
					"a track's freshness reaches one segment duration between every pair of segments, "+
					"so this node could never report itself ready", bound, id, grid),
			})
			break
		}
	}
	if len(out.Fields) == 0 {
		return nil
	}
	return out
}

// checkChannels holds the two channel constraints CUE is the wrong place for, and
// it renders them as FieldErrors so an operator cannot tell where a message came
// from.
//
// The first is "ship the vocabulary, implement one branch". The schema carries
// ADR-0002's whole AnchorSource hierarchy so a later source needs no schema
// change, but a channel that asked for TEMI and got arrival-time anchoring would
// be a channel whose determinism claim is false. That is a property of this build
// rather than of the configuration language: when TEMI lands, one constant moves
// and the schema is untouched.
//
// The second is a relation between two fields. A hidden CUE assertion can bound a
// field against a constant and report it in the operator's words; bounding one
// field against another reports the assertion's own name and two nanosecond
// counts, and cascades a second error out of every document whose first field is
// already wrong.
//
// Its rules that read d skip an unresolved one through skipped (readsD).
func checkChannels(cfg *Config, skipped skips) error {
	// minSegmentDuration is the floor under segmentDuration (#567), whose
	// reason timing.MinSegmentDuration states.
	const minSegmentDuration = timing.MinSegmentDuration
	out := &Error{}
	// paths is every CMAF-Ingest path declared so far, across channels: the
	// door is node-level, so two channels' inputs overlap on it exactly as two
	// of one channel's do (checkRouting).
	paths := map[string]string{}
	// pairs is every eRTMP routing pair declared so far, across channels, by
	// reference: the door is node-level too (checkRouting).
	pairs := map[ertmpPair]ertmpHolder{}
	// elements is the first channel id for each path element the store folds an
	// id to (#2192): the fold is not injective, so two ids with one element would
	// share a configuration record and a pack directory. checkChannels is the
	// check of load and of reload alike, since a reload is a Load.
	elements := map[string]api.ChannelID{}
	for _, id := range cfg.ChannelIDs() {
		channel := cfg.Channels[id]
		prefix := "channels." + string(id) + "."
		element := pathelem.Component(string(id))
		if first, folds := elements[element]; folds {
			out.Fields = append(out.Fields, FieldError{
				Path: "channels." + string(id),
				Msg: fmt.Sprintf(
					"%q and %q fold to the same path element %q: a channel id is a storage-key component, "+
						"so two ids with one element would share one configuration record and one "+
						"pack directory",
					first, id, element),
			})
		} else {
			elements[element] = id
		}
		readsD := func(fields ...string) bool {
			paths := make([]string, len(fields))
			for i, field := range fields {
				paths[i] = prefix + field
			}
			return skipped.readsD(cfg, id, paths...)
		}

		switch {
		case !slices.Contains(SupportedAnchorSources, channel.AnchorSource):
			out.Fields = append(out.Fields, FieldError{
				Path: prefix + "anchorSource",
				Msg: fmt.Sprintf("%q is a declared anchor source that this build does not implement; "+
					"use one of: %s", channel.AnchorSource, strings.Join(SupportedAnchorSources, ", ")),
			})
		case channel.AnchorSource == AnchorHLSProgramDateTime &&
			(pulledInputs(channel) == 0 || pulledInputs(channel) != len(channel.Inputs)):
			// The anchor reads each segment's EXT-X-PROGRAM-DATE-TIME, which only
			// a pulled playlist carries (PRD F5, F8): a pushed input cannot
			// supply one, and a channel with no input has nothing to read it from.
			out.Fields = append(out.Fields, FieldError{
				Path: prefix + "anchorSource",
				Msg: fmt.Sprintf("%q places each segment by its playlist's EXT-X-PROGRAM-DATE-TIME, "+
					"which only an %q input reads, so every input of this channel must be one and "+
					"there must be at least one; make every input %q, or use %q",
					channel.AnchorSource, ingest.TransportHLSPull, ingest.TransportHLSPull, AnchorArrivalTime),
			})
		case channel.AnchorSource == AnchorCMAFIngestTfdt && pulledInputs(channel) > 0:
			// #1247 (lead, auto-accepted): this anchor is a CMAF-Ingest door's
			// own tfdt, and a pulled source's raw tfdt is not wall-clock.
			out.Fields = append(out.Fields, FieldError{
				Path: prefix + "anchorSource",
				Msg: fmt.Sprintf("%q anchors on a CMAF-Ingest encoder's own tfdt, and an %q input's "+
					"tfdt is its origin's, shifted to wall-clock only by the playlist's "+
					"EXT-X-PROGRAM-DATE-TIME; use %q, or %q",
					channel.AnchorSource, ingest.TransportHLSPull, AnchorHLSProgramDateTime, AnchorArrivalTime),
			})
		case (channel.AnchorSource == AnchorCMAFIngestTfdt || channel.AnchorSource == AnchorHLSProgramDateTime) &&
			!channel.DeclaresFormat():
			// The grid of a channel on the inherited timeline is built from
			// frameRate before its first fragment arrives, and nothing on that
			// path estimates a rate from the stream (ING-14). So the rate has to
			// come from the document — and because the format declaration is all
			// or nothing (checkColdStart), asking for the rate asks for the whole
			// of it. Both ways out are named: declare it, or take the anchor that
			// needs no declaration.
			out.Fields = append(out.Fields, FieldError{
				Path: prefix + "anchorSource",
				Msg: fmt.Sprintf("%q builds the channel's grid from frameRate before the first "+
					"fragment arrives and estimates nothing from the stream, so this channel must "+
					"declare the whole of its media format — frameRate, and every track's "+
					"resolution or channels, which is all or nothing; declare it, or use %q",
					channel.AnchorSource, AnchorArrivalTime),
			})
		}
		// The rules below that read d skip an unresolved one through readsD.
		if readsD("chunkDuration") && channel.ChunkDuration > channel.SegmentDuration {
			out.Fields = append(out.Fields, FieldError{
				Path: prefix + "chunkDuration",
				Msg: fmt.Sprintf("must not be longer than segmentDuration, got %s against %s",
					channel.ChunkDuration, channel.SegmentDuration),
			})
		}
		if d := time.Duration(channel.SegmentDuration); readsD("segmentDuration") && d > 0 && d < minSegmentDuration {
			out.Fields = append(out.Fields, FieldError{
				Path: prefix + "segmentDuration",
				Msg: fmt.Sprintf("must be at least %s, got %s: DASH @startNumber is a 32-bit "+
					"unsigned integer and $Number$ is the grid position since 1970, so at %s it "+
					"lasts until 2106 and below about 0.42s it has already run out",
					minSegmentDuration, channel.SegmentDuration, minSegmentDuration),
			})
		}
		// RFC 8216 §6.2.2: a server MUST NOT remove a segment from a live
		// playlist if that leaves it shorter than three target durations, and
		// the window is what an HLS playlist with no shorter hlsWindow drops segments at (#514).
		// See timing.MinimumWindow for the bound (#523, #607, #662). A d below the floor
		// above is refused already, and one mistake earns one message.
		//
		// hlsWindow is what the HLS media playlist lists when it is written
		// (#1018), so it takes the same bound, and it lists no more than the
		// node keeps, so it is refused above window too. Unset, it is derived
		// (ChannelConfig.EffectiveHLSWindow) and clears the bound by itself.
		if d := time.Duration(channel.SegmentDuration); readsD("window", "hlsWindow", "presentationDelay") &&
			d >= minSegmentDuration {
			least := timing.MinimumWindow(d)
			short := func(field, noun string, got Duration) {
				out.Fields = append(out.Fields, FieldError{
					Path: prefix + field,
					Msg: fmt.Sprintf("must be at least %s, got %s: a live HLS playlist must not be left "+
						"shorter than three target durations (RFC 8216 §6.2.2), here 3 × %s, and it "+
						"lists whole segments, so at every instant %s must hold the %d "+
						"segments of %s that span them, plus the %d the newest listed segment may "+
						"trail the clock by while the packager waits for it; the target duration is "+
						"segmentDuration rounded to the nearest second, as EXT-X-TARGETDURATION states it",
						least, got, timing.TargetDuration(d), noun, int64(least/d)-timing.DeadlineGraceSegments,
						channel.SegmentDuration, timing.DeadlineGraceSegments),
				})
			}
			// A thumbnails channel's image playlist lists whole sheets of the
			// window (#1018), so its window takes the same bound on the sheet
			// grid (#1162); unset, defaultWindows wrote that minimum already.
			sheets := timing.MinimumThumbnailWindow(d)
			if time.Duration(channel.Window) < least {
				short("window", "the window", channel.Window)
			} else if channel.Thumbnails && time.Duration(channel.Window) < sheets {
				out.Fields = append(out.Fields, FieldError{
					Path: prefix + "window",
					Msg: fmt.Sprintf("must be at least %s with thumbnails on, got %s: the image playlist "+
						"must not be left shorter than three target durations (RFC 8216 §6.2.2), its "+
						"target being a thumbnail sheet's span rounded to the second, and it lists whole "+
						"sheets of the window, so at every instant the window must hold the %s of whole "+
						"sheets that span them, plus the %d segments the newest sheet may trail the "+
						"clock by while the packager waits for it; unset, window is this minimum",
						sheets, channel.Window, sheets-time.Duration(timing.DeadlineGraceSegments)*d,
						timing.DeadlineGraceSegments),
				})
			}
			if hls := time.Duration(channel.HLSWindow); hls > 0 && hls < least {
				short("hlsWindow", "hlsWindow", channel.HLSWindow)
			}
			if delay := time.Duration(channel.PresentationDelay); delay > 0 && delay < 2*d {
				out.Fields = append(out.Fields, FieldError{
					Path: prefix + "presentationDelay",
					Msg: fmt.Sprintf("must be at least %s, twice segmentDuration, got %s: a position is "+
						"closed up to 2·d after it starts, and a $Number$ client told to sit closer asks "+
						"for positions that do not exist yet", 2*d, channel.PresentationDelay),
				})
			}
		}
		// A $Number$ document's timeShiftBufferDepth is the window cut down to
		// whole segments, and it is never raised to the delay as the timeline
		// document's is (#39), so the delay stops one segment short of window.
		// On an unresolved d the bound is window until the first read writes d.
		if most := channel.Window - channel.SegmentDuration; channel.PresentationDelay > most {
			out.Fields = append(out.Fields, FieldError{
				Path: prefix + "presentationDelay",
				Msg: fmt.Sprintf("must be at most window less one segmentDuration, %s, got %s: a "+
					"$Number$ document's timeShiftBufferDepth is the window cut down to whole segments, "+
					"and dash.js sits at whichever of the delay and that depth is shorter",
					most, channel.PresentationDelay),
			})
		}
		if channel.HLSWindow > channel.Window {
			out.Fields = append(out.Fields, FieldError{
				Path: prefix + "hlsWindow",
				Msg: fmt.Sprintf("must not be longer than window, got %s against %s: window is "+
					"the depth the node keeps, and a playlist must not list a segment it no longer holds",
					channel.HLSWindow, channel.Window),
			})
		}
		// The floor reads no d, so it runs on an unresolved one too; a refused
		// rate is the one thing worth saying, so the grid is not judged on it.
		// readsD comes first: it names segmentDuration either way.
		rate := checkFrameRate(channel, prefix)
		out.Fields = append(out.Fields, rate...)
		if readsD("segmentDuration") && len(rate) == 0 {
			out.Fields = append(out.Fields, checkGrid(channel, prefix)...)
		}
		// maxDuration is bounded by lossTimeout, whose default is 2·d: with d
		// unresolved and lossTimeout unwritten it is zero, and the bound waits
		// for the read like the rules above.
		if channel.Filler.LossTimeout == 0 {
			readsD("filler.maxDuration")
		}
		out.Fields = append(out.Fields, checkFiller(channel.Filler, prefix)...)
		out.Fields = append(out.Fields, checkArrivalSilence(channel, prefix)...)
		out.Fields = append(out.Fields, checkColdStart(channel, prefix)...)
		out.Fields = append(out.Fields, checkTracks(channel, prefix)...)
		out.Fields = append(out.Fields, checkReference(channel, prefix)...)
		out.Fields = append(out.Fields, checkTrackNames(channel, prefix)...)
		out.Fields = append(out.Fields, checkAddresses(channel, prefix)...)
		out.Fields = append(out.Fields, checkPull(channel, prefix)...)
		out.Fields = append(out.Fields, checkRouting(channel, string(id), prefix, paths, pairs, cfg.Listeners)...)
		out.Fields = append(out.Fields, checkTransports(channel, prefix)...)
		out.Fields = append(out.Fields, checkTimescales(channel, prefix, ingest.SourceTimescale)...)
		out.Fields = append(out.Fields, checkRateNaming(channel, prefix)...)
	}
	if len(out.Fields) == 0 {
		return nil
	}
	return out
}

// skips is, per channel whose d is still the source's (ADR-0015), the path of
// each rule reading d that a load skipped for it: what only the load of its
// first playlist read checks. Load passes nil and names nothing.
type skips map[api.ChannelID][]string

// readsD gates a rule at paths that reads channel id's d: it runs on a resolved
// d, and on an unresolved one it is skipped and its paths are named. Every rule
// that reads d goes through it, so the rules name themselves (FirstReadChecks).
func (s skips) readsD(cfg *Config, id api.ChannelID, paths ...string) bool {
	if !cfg.Channels[id].SegmentDurationUnresolved() {
		return true
	}
	for _, path := range paths {
		if s != nil && !slices.Contains(s[id], path) {
			s[id] = append(s[id], path)
		}
	}
	return false
}

// FirstReadChecks is, for each channel of c whose d is still the source's
// (ChannelConfig.SegmentDurationUnresolved), the paths of the rules Load
// skipped for it: what only the load of its first playlist read checks
// (ADR-0015), as the rules' own gate (skips.readsD) names them, in one pass.
// A channel whose d is resolved has no entry. c is a configuration Load
// returned.
func (c *Config) FirstReadChecks() map[api.ChannelID][]string {
	skipped := skips{}
	_ = checkChannels(c, skipped)
	_ = checkReadiness(c, skipped)
	return skipped
}

// checkFrameRate refuses a declared frame rate below minFrameRate, and one whose
// numbers overflow int64 (#1738: the schema's pattern admits any digits, and Rate
// reads such a rate as undeclared). Only the declared rate: an undeclared
// channel's rate is the stream's, which the loader never sees. CUE cannot hold
// it, since the field is a ratio string.
func checkFrameRate(channel ChannelConfig, prefix string) []FieldError {
	// minFrameRate is the user's floor (decision 2026-11-03, #1623), not derived:
	// below about 3.12 fps the residual arithmetic overflows int64
	// (timing.Grid.residual), and the node supports no rate under 20 fps.
	const minFrameRate = 20
	rate, declared := channel.Rate()
	if !declared && channel.FrameRate != "" {
		return []FieldError{{
			Path: prefix + "frameRate",
			Msg:  fmt.Sprintf("must be a ratio of whole numbers that each fit in a signed 64-bit integer, got %s", channel.FrameRate),
		}}
	}
	if !declared || rate.Num/minFrameRate >= rate.Den { // Num ≥ 20·Den, without overflow
		return nil
	}
	return []FieldError{{
		Path: prefix + "frameRate",
		Msg:  fmt.Sprintf("must be at least %d fps, got %s", minFrameRate, channel.FrameRate),
	}}
}

// checkGrid refuses a segmentDuration that is not a whole number of frames of the
// rate the document declares.
//
// It is here and not in CUE for checkChannels' second reason: the rule relates two
// fields, and it relates them through arithmetic — a frame duration in the grid's
// timescale — that a hidden assertion would report as a failed unification between
// two tick counts the operator never wrote.
//
// It is a refusal rather than a warning because of what such a channel does at
// start. A channel that declares its frame rate is a channel that may open a
// Configuration before its first ingest and be on air on slate (GEN-5), and a grid
// whose segment is not a whole number of frames is one internal/slate can fill with
// nothing at all — so this document describes a channel that would go on air in
// order to serve an empty ladder. Nor is the filler the only casualty: the same
// arithmetic means no encoder cadence can ever land on every segment boundary, so
// the live media this channel is waiting for cannot be packaged on this grid
// either (PKG-6). The reason internal/timing returns says both, and names the
// segmentDuration to type instead.
//
// A channel that declares no rate reaches none of this: its Configuration is what
// the stream said it was, and there is nothing to judge until the rate is locked.
// What happens then changed with #189 — timing.NewGrid now refuses such a grid, so
// a discovered rate that does not fit d builds no grid and the channel never opens
// a Configuration on it, where before it opened one and warned.
//
// That is also why this check stays rather than deferring to the constructor. It
// is the only one of the two that runs against the operator's document: it names
// the field (channels.X.segmentDuration), it answers before the process has a
// stream or a port, and it refuses the file rather than failing a channel at
// runtime. The constructor's refusal is the floor under every other entry point,
// not a replacement for reading the document. The two cannot drift apart, because
// both are timing.SegmentHoldsWholeFrames — and, for a channel with audio,
// timing.SegmentHoldsWholeTicks at timing.AudioTimescale (#744) — and each
// sentence is one string.
func checkGrid(channel ChannelConfig, prefix string) []FieldError {
	rate, declared := channel.Rate()
	if !declared || channel.SegmentDuration <= 0 {
		// Either nothing to judge, or checkDurations has already said the one
		// thing worth saying about this field.
		return nil
	}
	grid := api.GridConfig{
		SegmentDuration: timing.TicksIn(time.Duration(channel.SegmentDuration), timing.VideoTimescale),
		Timescale:       timing.VideoTimescale,
		FrameRate:       rate,
	}
	var others []int64
	if declaresAudio(channel) {
		// A channel with audio also has a track at 48000, so the d the whole-frames
		// refusal offers has to be whole there too (#881).
		others = []int64{timing.AudioTimescale}
	}
	err := timing.SegmentHoldsWholeFrames(grid, others...)
	if err == nil && len(others) > 0 {
		// #744: a d of whole frames can still be no whole number of 48000 ticks —
		// at 30000/1001 only every fifth frame count is — and the node's
		// restatement of the grid for its audio tracks refuses it with this same
		// sentence, so the channel would fail rather than go on air.
		err = timing.SegmentHoldsWholeTicks(grid, timing.AudioTimescale)
	}
	if err == nil {
		// #1239: TicksIn floors, so a d typed inexactly — 2.083334 s at 24 fps —
		// can land on whole frames and whole 48000 ticks yet no whole nanosecond,
		// and NewGrid refuses it with this same sentence.
		err = timing.SegmentHoldsWholeNanoseconds(grid, others...)
	}
	if err == nil {
		return nil
	}
	return []FieldError{{Path: prefix + "segmentDuration", Msg: err.Error()}}
}

// declaresAudio reports whether any of a channel's inputs declares an audio track,
// which is what puts a track at timing.AudioTimescale on its grid.
func declaresAudio(channel ChannelConfig) bool {
	for _, name := range channel.InputNames() {
		for _, track := range channel.Inputs[name].Tracks {
			if track.Kind == "audio" {
				return true
			}
		}
	}
	return false
}

// hexColour is a six-digit RGB triple, the one form the appearance block accepts.
// It is checked here rather than in the schema because the field carries a
// default, and a CUE constraint on a defaulted field reports a typo twice — once
// as a conflict with the default the operator was replacing, once as the failed
// match — where this says it once, in the operator's words.
var hexColour = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)

// checkFiller holds the filler constraints CUE cannot state: two duration bounds
// whose zero is meaningful, one relation between two durations, and the colour
// syntax.
//
// The zero values are the reason the first two are not in checkDurations. A
// hysteresis of zero is "end the fill on the first real unit", which is a
// legitimate — if test-shaped — request; a maxDuration of zero is "never declare
// this channel dead", which is the default and the whole point of a 24/7 channel.
// Negative is a different thing entirely: time.ParseDuration accepts "-1s"
// happily, and a negative debounce or deadline is a comparison that is already
// true on the tick it is first evaluated, so the fill would end, or the channel
// would be declared dead, before anything had happened.
//
// The relation is maxDuration against lossTimeout. A deadline shorter than the
// wait that precedes it fires before the first filler segment is ever published,
// so the channel is declared dead having never gone to slate — which is not a
// tighter deadline but a different feature, and one nobody asked for.
func checkFiller(filler Filler, prefix string) []FieldError {
	var out []FieldError
	prefix += "filler."

	if filler.Hysteresis < 0 {
		out = append(out, FieldError{
			Path: prefix + "hysteresis",
			Msg:  fmt.Sprintf("must not be negative, got %s (0 is no debounce)", filler.Hysteresis),
		})
	}
	switch {
	case filler.MaxDuration < 0:
		out = append(out, FieldError{
			Path: prefix + "maxDuration",
			Msg: fmt.Sprintf("must not be negative, got %s (0 never declares the channel dead)",
				filler.MaxDuration),
		})
	case filler.MaxDuration > 0 && filler.MaxDuration < filler.LossTimeout:
		out = append(out, FieldError{
			Path: prefix + "maxDuration",
			Msg: fmt.Sprintf("must not be shorter than lossTimeout, got %s against %s: "+
				"the channel would be declared dead before its first filler segment",
				filler.MaxDuration, filler.LossTimeout),
		})
	}
	if !hexColour.MatchString(filler.Appearance.Color) {
		out = append(out, FieldError{
			Path: prefix + "appearance.color",
			Msg: fmt.Sprintf("must be a six-digit RGB hex triple such as %q, got %q",
				"#1a2b3c", filler.Appearance.Color),
		})
	}
	return out
}

// checkArrivalSilence refuses a lossTimeout at or under the transport-stream
// demux's arrival-silence bound, demux.MaxArrivalSilence, on a channel with a
// UDP, RTP or SRT input (#2677 row 12). The demux stamps a tear on the media
// that resumes after that silence; a loss timeout no longer than it declares
// the input lost first, and the session the tear belonged to is rebuilt before
// it can be stamped. No default reaches it: lossTimeout defaults to 2·d, and d
// is at least 1 s. A CMAF-Ingest, Enhanced RTMP or hls-pull input never meets
// the clause, so a channel of those alone may write any positive value.
//
// Zero is an unresolved d with lossTimeout unwritten, judged once the first
// read resolves it, as checkFiller's maxDuration bound waits.
func checkArrivalSilence(channel ChannelConfig, prefix string) []FieldError {
	loss := channel.Filler.LossTimeout
	if loss <= 0 || loss.Duration() > demux.MaxArrivalSilence {
		return nil
	}
	for _, name := range channel.InputNames() {
		switch transport := channel.Inputs[name].Address.Transport; transport {
		case ingest.TransportUDP, ingest.TransportRTP, ingest.TransportSRT:
			return []FieldError{{
				Path: prefix + "filler.lossTimeout",
				Msg: fmt.Sprintf("must be longer than %s on a channel with a transport-stream input, got %s: "+
					"input %s is %s, whose demux marks a tear only after %s of silence, and a loss "+
					"timeout no longer than that declares the input lost first",
					demux.MaxArrivalSilence, loss, name, transport, demux.MaxArrivalSilence),
			}}
		}
	}
	return nil
}

// checkColdStart holds the declared-format rule: a channel declares the whole of
// its media format or none of it (GEN-5).
//
// It is a relation across the document — the channel's frameRate against a field
// on every track of every input — so CUE cannot state it without a hidden
// assertion whose failure names the assertion instead of the field an operator
// forgot.
//
// The rule earns its strictness from what the declaration buys. A channel that
// declares its format opens a Configuration and goes on air on slate before its
// first ingest, which is exactly what README's Quickstart argues against for a
// channel that has *not*: "a node started before media arrives fails the channel
// by name rather than going on air with a ladder nobody knows is thin". A ladder
// half-declared is a ladder nobody knows is thin. So half a declaration is
// refused, and every leaf that would complete it is named, because an operator
// who declared a rate and two of three renditions wants one edit rather than
// three restarts.
//
// The second clause is the codec. Slate has to be coded as something, and this
// build codes AVC video, HEVC video and AAC audio (internal/slate); a channel
// that declared AC-3 and got an AAC slate under its own Configuration would be
// serving bytes no client can decode, so the declaration is refused where the
// operator can read why.
//
// The third clause is a coded size the HEVC encoder cannot code. It is the one
// place this function holds a fact about an encoder, and it is here rather than
// left to the channel because of where the two failures land: the encoder's own
// refusal arrives as a channel defect one loss timeout after the node came up,
// while this arrives in the same report as every other mistake in the document,
// before anything has started. hi265 states the rule and this restates it —
// pic_width_in_luma_samples and pic_height_in_luma_samples must each be a
// multiple of MinCbSizeY, whose smallest legal value is 8 (ISO/IEC 23008-2
// 7.4.3.2.1), and hi265's generator emits no conformance window to make up the
// difference. TestTheLoaderAndTheEncoderRefuseTheSameHEVCSizes holds the two
// together, because a restated rule that drifts is worse than no rule.
//
// There is deliberately no such clause for AVC. hi264 crops a size that is not a
// multiple of a macroblock rather than refusing it, so an AVC declaration has no
// size a loader could reject; the asymmetry is the two libraries', not this
// function's.
//
// What has no clause at all is bit depth, and the reason is that the declaration
// cannot express one. The schema's track fields are a kind, a codec from a fixed
// vocabulary, a coded size, a channel count, a bandwidth, a language and a PID —
// there is no bit depth, no profile and no transfer characteristic, so there is
// no such thing as a declared 10-bit or HDR cold start to refuse. What a channel
// declaring `codec: hevc` gets is 8-bit 4:2:0 BT.709, always; a 10-bit HDR
// encoder joining it is an ordinary Configuration boundary, and the guide's
// section 6.5 says so rather than a field being invented here to refuse.
func checkColdStart(channel ChannelConfig, prefix string) []FieldError {
	stated, missing := channel.formatLeaves(prefix)
	if len(stated) == 0 {
		// The ordinary channel: nothing declared, discovery and the start
		// deadline exactly as before.
		return nil
	}

	var out []FieldError
	for _, path := range missing {
		out = append(out, FieldError{
			Path: path,
			Msg: fmt.Sprintf("must be set: %s declares part of this channel's media format, and a "+
				"channel goes on air before its first ingest only when all of it is declared; "+
				"declare this too, or drop the format fields to keep the start deadline's failure "+
				"by name", stated[0]),
		})
	}
	if len(out) > 0 {
		return out
	}

	synthesisable := ColdStartCodecs()
	for _, name := range channel.InputNames() {
		for i, track := range channel.Inputs[name].Tracks {
			path := fmt.Sprintf("%sinputs.%s.tracks[%d]", prefix, name, i)
			if track.Codec != "" && !slices.Contains(synthesisable[track.Kind], track.Codec) {
				out = append(out, FieldError{
					Path: path + ".codec",
					Msg: fmt.Sprintf("this build cannot synthesise %s slate, so a channel declaring its "+
						"format cannot declare %q; %s the %s %s it can", track.Codec, track.Codec,
						quotedList(synthesisable[track.Kind]), track.Kind,
						plural(len(synthesisable[track.Kind]), "codec", "codecs")),
				})
				continue
			}
			if track.Codec == hevcCodec {
				if err := hevcCodedSize(track.Resolution); err != "" {
					out = append(out, FieldError{Path: path + ".resolution", Msg: err})
				}
			}
		}
	}
	return out
}

// checkReference refuses a `reference: true` the stage could not honour (#1664):
// one on an audio track, since only a video IDR opens an Interval (TIME-8), and
// one on a second track name, since a channel has one timing map. A standby
// input redeclares the actives' tracks, so the same name marked twice is one
// reference. An unknown name cannot arise: the flag sits on the track it names.
func checkReference(channel ChannelConfig, prefix string) []FieldError {
	var out []FieldError
	first := ""
	for _, name := range channel.InputNames() {
		for i, track := range channel.Inputs[name].Tracks {
			if !track.Reference {
				continue
			}
			path := fmt.Sprintf("%sinputs.%s.tracks[%d].reference", prefix, name, i)
			switch {
			case track.Kind != "video":
				out = append(out, FieldError{
					Path: path,
					Msg: fmt.Sprintf("marks track %s, which is %s: only a video track's IDR opens an "+
						"Interval, so the reference is a video track", track.Name, track.Kind),
				})
			case first == "":
				first = track.Name
			case track.Name != first:
				out = append(out, FieldError{
					Path: path,
					Msg: fmt.Sprintf("marks track %s, but track %s is already the reference: a channel "+
						"has one timing map, so mark one video track", track.Name, first),
				})
			}
		}
	}
	return out
}

// hevcCodec is the schema's spelling of the codec whose coded size the clause
// above constrains. It is a constant so the rule and the schema cannot drift by
// a typo that reads as "no HEVC track was ever declared".
const hevcCodec = "hevc"

// hevcCoding is the smallest legal MinCbSizeY, and so the granularity every HEVC
// coded dimension is a multiple of (ISO/IEC 23008-2 7.4.3.2.1).
const hevcCoding = 8

// hevcCodedSize reports why a declared resolution cannot be coded as HEVC, or ""
// when it can. It names the nearest usable size, because an operator who typed a
// panel resolution wants the number to type instead and not a lecture about
// coding block sizes.
//
// A resolution that does not parse gets nothing to say here: the schema's own
// pattern has already refused it, and a second message about the same field
// would be this function guessing at which half was mistyped.
func hevcCodedSize(resolution string) string {
	w, h, sized := strings.Cut(resolution, "x")
	width, widthErr := strconv.Atoi(w)
	height, heightErr := strconv.Atoi(h)
	if !sized || widthErr != nil || heightErr != nil || width <= 0 || height <= 0 {
		return ""
	}
	if width%hevcCoding == 0 && height%hevcCoding == 0 {
		return ""
	}
	return fmt.Sprintf("an HEVC coded size is a multiple of %d in both dimensions, and %dx%d is not; "+
		"the nearest usable size is %dx%d, or declare no format and keep the start deadline's "+
		"failure by name", hevcCoding, width, height,
		roundUp(width, hevcCoding), roundUp(height, hevcCoding))
}

// roundUp is the next multiple of step at or above v.
func roundUp(v, step int) int {
	return (v + step - 1) / step * step
}

// quotedList renders a codec list the way a message offers alternatives.
func quotedList(items []string) string {
	quoted := make([]string, 0, len(items))
	for _, item := range items {
		quoted = append(quoted, strconv.Quote(item))
	}
	switch len(quoted) {
	case 0:
		return "there is no"
	case 1:
		return quoted[0] + " is"
	default:
		return strings.Join(quoted[:len(quoted)-1], ", ") + " and " + quoted[len(quoted)-1] + " are"
	}
}

// plural picks the singular or the plural for a count.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// checkTracks holds the two track constraints that are relations rather than
// bounds, so CUE is the wrong place for both.
//
// The first is a contradiction inside one track. A track declares a kind, which is
// how demuxed PIDs are matched to it, and optionally a codec, which is an
// expectation to be alarmed on rather than a value to be used. When the two
// disagree — kind "video" with codec "aac" — nothing downstream can do anything
// sensible: the track is matched to a video PID and then alarms about the codec
// forever, on a document that already contradicts itself. CUE could express this as
// a disjunction of two closed shapes, at the cost of reporting a mistyped track name
// as a failure against both branches.
//
// The second is a relation between two tracks. An input carrying two streams of one
// kind is how a muxed ladder arrives, and matching by kind alone then pairs the
// declarations against the PMT's PIDs in order. That is deterministic and it is also
// arbitrary: which of two video PIDs is the 1080p rendition and which is the 540p
// one is decided by PID ordering, so the bandwidth an operator declared for one can
// end up attached to the other. The manifest is then wrong in the way a player acts
// on — it switches *down* to the higher bitrate — while every signal the node
// exports stays green. The pid selector makes it unambiguous, and demanding it here
// is cheaper than discovering it in a bandwidth graph.
func checkTracks(channel ChannelConfig, prefix string) []FieldError {
	var out []FieldError
	codecs := Codecs()

	for _, name := range channel.InputNames() {
		input := channel.Inputs[name]

		kinds := map[string]int{}
		for _, track := range input.Tracks {
			kinds[track.Kind]++
		}

		pulled := input.Address.Transport == ingest.TransportHLSPull
		for i, track := range input.Tracks {
			path := fmt.Sprintf("%sinputs.%s.tracks[%d]", prefix, name, i)

			switch {
			case pulled && track.Rendition == "":
				out = append(out, FieldError{
					Path: path + ".rendition",
					Msg: fmt.Sprintf("must be set: input %s is %s, which binds each declared track to the "+
						"rendition whose URI contains this substring", name, ingest.TransportHLSPull),
				})
			case !pulled && track.Rendition != "":
				out = append(out, FieldError{
					Path: path + ".rendition",
					Msg: fmt.Sprintf("is an %s input's alone, and input %s is %s, which binds its tracks "+
						"otherwise, so nothing would read it", ingest.TransportHLSPull, name, input.Address.Transport),
				})
			}
			if carries, known := codecs[track.Codec]; track.Codec != "" && known && carries != track.Kind {
				out = append(out, FieldError{
					Path: path + ".codec",
					Msg: fmt.Sprintf("%q is %s codec, but this track declares kind %q",
						track.Codec, article(carries), track.Kind),
				})
			}
			// A transport that binds its tracks by name never reads a pid:
			// CMAF-Ingest by the POST's path, hls-pull by the rendition's URI
			// (#1247, the decision posted from #1245).
			bindsByName := input.Address.Transport == ingest.TransportCMAFIngest || pulled
			if kinds[track.Kind] > 1 && track.PID == nil && !bindsByName {
				out = append(out, FieldError{
					Path: path + ".pid",
					Msg: fmt.Sprintf(
						"must be set: input %s declares %d %s tracks, and without a pid selector "+
							"which elementary stream each one names is decided by PMT order",
						name, kinds[track.Kind], track.Kind),
				})
			}
		}
	}
	return out
}

// article is the indefinite article for a track kind, so the message reads as a
// sentence. Two kinds, one of which starts with a vowel; a general solution would be
// longer than the set it serves.
func article(kind string) string {
	if kind == "audio" {
		return "an " + kind
	}
	return "a " + kind
}

// checkTrackNames refuses one track name declared on two inputs, and any name a
// derived track already claims.
//
// A track name is a storage-key component: it appears in every segment URL and
// every store key for that track. The same name on two inputs is therefore two
// streams of bytes competing for one key, and the archive's own idempotence rule
// turns that into a refusal per segment — the second input's bytes differ from the
// first's, so the store rejects the rewrite and the packager drops the span. That
// is the right behaviour for a corrupt timestamp and a terrible way to learn about
// a copy-pasted input block, because it is one counter climbing on a channel that
// otherwise looks healthy.
//
// PKG-12's I-frame track is the second writer that can arrive on one key, and it
// arrives without an operator having typed it (AD-3) — see derivedName.
//
// It is checked across the whole channel rather than per input, which is why it is
// separate from checkTracks: the duplicate is invisible from inside either input.
//
// # The one pairing the storage-key argument admits
//
// A standby input is the exception, and it is the only one (ING-13,
// m3-contribution AD-5). Its whole purpose is to carry the same tracks as the
// active it stands in for, and it is not two writers on one key because only
// one of the two is ever forwarded: the arbiter inside internal/ingest's merge
// discards the inactive leg's units, so at every instant exactly one stream of
// bytes is competing for the key. The pairing is admitted here and nowhere
// else, because a track name is the only thing that says which active a standby
// is a standby *for* — there is no pairing field, and a pairing field would be
// a second spelling of a fact the track set already states.
//
// Five pairings are refused by name, and the fourth is the interesting one. The
// fifth is a shared name declared with another kind (#2736), or with another
// bandwidth, language, codec, resolution or channel count (#2740): it is one
// track, and internal/channel's declaredTracks keeps the first declaration it
// sees, so a standby sorting first would make the active's reference video an
// audio track on the timing stage, state its own bandwidth and language in the
// manifests, and code a cold start's slate in its own format. An attribute one
// side omits differs too, since the omission is what the first would carry; a
// one-sided resolution or channels, on the kind it applies to, is left to
// checkColdStart, which refuses it. A language is compared as written, case
// included, since each spelling reaches the manifests verbatim.
//
// A standby that declares only *some* of the video track set the actives
// declare between them is refused, because a per-leg switch cannot be made. The
// re-anchor a switch needs goes through internal/timing's canBreakAnchor, which
// returns false while any *other* video track still agreed with the anchor in
// force: on a three-rung ladder from three inputs, a standby for one rung would
// fail over that leg alone, the suspect run would be refused, every unit in it
// dropped, and open_origin_segments_refused_total would climb — one rung producing
// nothing, the channel DEGRADED, and no Interval opened. So the rule is not "a
// standby declares the same names as an active": it is "a standby declares the
// whole video track set the channel's actives declare between them", which
// switches every video track at once and leaves that arm of canBreakAnchor with
// nothing to refuse. A document that gets it half right is told so here rather
// than discovered later as a refusal counter.
func checkTrackNames(channel ChannelConfig, prefix string) []FieldError {
	var out []FieldError

	// folded is the first track name declared for each path element, across every
	// input of the channel (#2192). A standby repeats an active's name on purpose
	// and is the same name; two different names with one element are two tracks
	// in one directory.
	folded := map[string]string{}
	for _, name := range channel.InputNames() {
		for i, track := range channel.Inputs[name].Tracks {
			element := pathelem.Component(track.Name)
			first, seen := folded[element]
			if !seen {
				folded[element] = track.Name
			} else if first != track.Name {
				out = append(out, FieldError{
					Path: fmt.Sprintf("%sinputs.%s.tracks[%d].name", prefix, name, i),
					Msg: fmt.Sprintf(
						"%q and %q fold to the same path element %q: a track name is a storage-key component, "+
							"so two names with one element would be two tracks in one directory",
						first, track.Name, element),
				})
			}
		}
	}

	// activeOn is which active input declares a name, and video is the video
	// half of that set — the whole a standby has to declare. Two passes and not
	// one, because a standby is judged against the actives and input order is
	// the operator's key order: a standby declared first must not be judged
	// against an empty set.
	activeOn := map[string]string{}
	declaredOn := map[string]Track{}
	video := map[string]struct{}{}
	standbyOn := map[string]string{}

	for _, name := range channel.InputNames() {
		input := channel.Inputs[name]
		if input.Standby() {
			continue
		}
		for i, track := range input.Tracks {
			if refusal, bad := derivedName(track, prefix, name, i); bad {
				out = append(out, refusal)
				continue
			}
			if first, duplicate := activeOn[track.Name]; duplicate {
				out = append(out, FieldError{
					Path: fmt.Sprintf("%sinputs.%s.tracks[%d].name", prefix, name, i),
					Msg: fmt.Sprintf(
						"%q is already declared on input %s: a track name is a storage-key component, "+
							"so two inputs claiming one name would be two streams of bytes competing for one key",
						track.Name, first),
				})
				continue
			}
			activeOn[track.Name] = name
			declaredOn[track.Name] = track
			if track.Kind == "video" {
				video[track.Name] = struct{}{}
			}
		}
	}

	for _, name := range channel.InputNames() {
		input := channel.Inputs[name]
		if !input.Standby() {
			continue
		}
		matched, covered := 0, 0
		for i, track := range input.Tracks {
			if refusal, bad := derivedName(track, prefix, name, i); bad {
				out = append(out, refusal)
				continue
			}
			if active, paired := activeOn[track.Name]; paired {
				// One name is one track (#2736): a standby sorting first would
				// otherwise hand the timing stage its kind for the active's track.
				declared := declaredOn[track.Name]
				if kind := declared.Kind; track.Kind != kind {
					out = append(out, FieldError{
						Path: fmt.Sprintf("%sinputs.%s.tracks[%d].kind", prefix, name, i),
						Msg: fmt.Sprintf(
							"track %q is %s on input %s and %s on standby input %s: a standby carries "+
								"the tracks of the active it stands in for, so a name the two share is "+
								"one track of one kind",
							track.Name, kind, active, track.Kind, name),
					})
				}
				// The rest of the declaration is the same one track (#2740): the
				// first declaration states its bandwidth and language in the
				// manifests and its format in a cold start's slate. A resolution
				// or channels declared on one side only, on the kind it applies
				// to, is checkColdStart's to refuse already (formatLeaves counts
				// every input's tracks), so it is compared only where both sides
				// declare it. A language is compared case included (user
				// 2026-12-11): "en" and "EN" would each reach the manifests as
				// written.
				named := func(s string) string {
					if s == "" {
						return "none"
					}
					return strconv.Quote(s)
				}
				counted := func(n int) string {
					if n == 0 {
						return "none"
					}
					return strconv.Itoa(n)
				}
				for _, attribute := range []struct {
					field, on, standby string
					same, format       bool
				}{
					{"bandwidth", counted(declared.Bandwidth), counted(track.Bandwidth),
						declared.Bandwidth == track.Bandwidth, false},
					{"language", named(declared.Language), named(track.Language),
						declared.Language == track.Language, false},
					{"codec", named(declared.Codec), named(track.Codec), declared.Codec == track.Codec, false},
					{"resolution", named(declared.Resolution), named(track.Resolution),
						declared.Resolution == track.Resolution, true},
					{"channels", counted(declared.Channels), counted(track.Channels),
						declared.Channels == track.Channels, true},
				} {
					coldStarts := attribute.format && (attribute.on == "none" || attribute.standby == "none")
					if !attribute.same && !coldStarts {
						out = append(out, FieldError{
							Path: fmt.Sprintf("%sinputs.%s.tracks[%d].%s", prefix, name, i, attribute.field),
							Msg: fmt.Sprintf(
								"track %q declares %s %s on input %s and %s on standby input %s: a standby "+
									"carries the tracks of the active it stands in for, so a name the two "+
									"share is one track, declared alike on both",
								track.Name, attribute.field, attribute.on, active, attribute.standby, name),
						})
					}
				}
				matched++
				if _, isVideo := video[track.Name]; isVideo {
					covered++
				}
				continue
			}
			// A name no active declares is an ordinary name, and two standbys
			// claiming it is the same two-writers problem one level along: a
			// standby's units reach the store under this key the moment the
			// arbiter switches to it.
			if first, duplicate := standbyOn[track.Name]; duplicate {
				out = append(out, FieldError{
					Path: fmt.Sprintf("%sinputs.%s.tracks[%d].name", prefix, name, i),
					Msg: fmt.Sprintf(
						"%q is already declared on standby input %s and on no active input: a track "+
							"name is a storage-key component, and two standbys are two streams of "+
							"bytes competing for one key the moment either is switched to",
						track.Name, first),
				})
				continue
			}
			standbyOn[track.Name] = name
		}
		switch {
		case matched == 0:
			out = append(out, FieldError{
				Path: fmt.Sprintf("%sinputs.%s.role", prefix, name),
				Msg: fmt.Sprintf(
					"input %s is declared %q but none of its track names is declared on an active "+
						"input, so there is nothing for it to stand in for: a standby is paired with "+
						"the active it shares track names with, and there is no other pairing field",
					name, InputStandby),
			})
		case covered < len(video):
			out = append(out, FieldError{
				Path: fmt.Sprintf("%sinputs.%s.tracks", prefix, name),
				Msg: fmt.Sprintf(
					"standby input %s declares %d of the %d video tracks this channel's active "+
						"inputs declare between them (%s), and a standby must declare the whole set: "+
						"a switch re-anchors every video track at once, and one that moved only some "+
						"of them would be refused while the rest still agreed with the anchor in "+
						"force — one rendition producing nothing rather than a failover",
					name, covered, len(video), strings.Join(sortedNames(video), ", ")),
			})
		}
	}
	return out
}

// derivedName is the derived-track refusal, lifted out so both passes state it
// once.
//
// PKG-12's I-frame track is the second writer that can arrive on one key, and it
// arrives without an operator having typed it: the packager writes a sibling of
// every video track under the parent's name plus iframe.Suffix. A declared name
// ending in that suffix would be that sibling's key, so it is refused here
// rather than discovered later as the same silent per-segment refusal. It is
// refused on every track and not only on video ones, because a declaration is
// judged by the name it claims and not by what the stream turns out to carry.
// ADR-0010's thumbnail track is a second such sibling, under
// iframe.ThumbnailSuffix, and is refused for the same reason.
func derivedName(track Track, prefix, input string, i int) (FieldError, bool) {
	var names string
	kind := iframe.KindOf(api.TrackID(track.Name))
	switch kind {
	case iframe.KindNone:
		return FieldError{}, false
	case iframe.KindIFrame:
		names = "the I-frame track this packager derives from every video rendition (PKG-12)"
	case iframe.KindThumbnail:
		names = "the thumbnail track a channel's sink derives from a video rendition (ADR-0010)"
	}
	return FieldError{
		Path: fmt.Sprintf("%sinputs.%s.tracks[%d].name", prefix, input, i),
		Msg: fmt.Sprintf(
			"%q ends in %q, which names %s: a track name is a storage-key component, so a "+
				"declared track spelt this way would be two writers on one key",
			track.Name, kind.Suffix(), names),
	}, true
}

// routesTo reports whether a listener-mode input's streamid routes to that
// input, by the parse the door keys its route table with.
func routesTo(streamID string, want ingest.SRTRoute) bool {
	route, err := ingest.ParseStreamID(streamID)
	return err == nil && route == want
}

// sortedNames is a name set in a stable order, so a refusal message reads the
// same on every run.
func sortedNames(set map[string]struct{}) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// ertmpPair is an eRTMP input's routing pair as the document declares it: its
// app, and the reference its stream key is read from.
type ertmpPair struct{ app, key string }

// ertmpHolder is the input that declared an ertmpPair first, and whether its
// key is the door-wide one.
type ertmpHolder struct {
	input string
	door  bool
}

// keyField is the field the holder's stream key is declared at.
func (h ertmpHolder) keyField() string {
	if h.door {
		return "listeners.rtmp.streamKeyRef"
	}
	return h.input + ".address.streamKeyRef"
}

// checkRouting holds the per-transport address rules CUE cannot state: the ones
// that are relations between two fields of one struct, or between two inputs.
//
// A hidden CUE assertion can bound a field against a constant and report it in
// the operator's words; it cannot say "a caller needs a peer" without reporting
// the assertion's own name, and it cannot compare two inputs at all.
//
// It says nothing about a transport this build does not implement — that
// refusal is checkTransports's, and one mistake earns one message. These rules
// are here rather than with the readers because they are true of the document
// whichever build reads it: an SRT listener input with a host is a document its
// author misunderstood, in this build and in the one that lands the reader.
//
// doors is the document's listeners section. pairs and paths are what earlier
// channels declared, for the rules between two inputs on one door.
func checkRouting(channel ChannelConfig, id, prefix string, paths map[string]string,
	pairs map[ertmpPair]ertmpHolder, doors ListenersConfig) []FieldError {
	var out []FieldError
	var doorKey *SecretRef
	if doors.RTMP != nil {
		doorKey = doors.RTMP.StreamKeyRef
	}

	for _, name := range channel.InputNames() {
		address := channel.Inputs[name].Address
		at := prefix + "inputs." + name + ".address."

		// A listener-mode SRT, eRTMP or CMAF-Ingest input has no socket of its
		// own: it is reached through a node-level door, so one whose door the
		// document does not declare is an input nothing can ever deliver to.
		// Its channel would wait out its input timeout and fail, naming no
		// door (#776). A running node's doors are judged against the ones it
		// bound by InputsBehindAnUnboundDoor; the dial refusal is the floor.
		if door := doorOf(address); door != "" && !doors.declares(door) {
			out = append(out, FieldError{
				Path: at + "transport",
				Msg: fmt.Sprintf("%s is reached only through the node's listeners.%s door, which this "+
					"document does not declare, so no encoder could ever reach it: add a listeners.%s "+
					"block (#776)", describeDoorInput(address), door, door),
			})
		}

		switch address.Transport {
		case ingest.TransportUDP, ingest.TransportRTP:
			// The socket binds the address it is given and resolves nothing
			// (internal/ingest's listen), so a host name validates here and is
			// refused at start. Said here instead, with the rest of the document.
			if net.ParseIP(address.Host) == nil {
				out = append(out, FieldError{
					Path: at + "host",
					Msg: fmt.Sprintf("%q is not an IP address: a %s input binds the address it names "+
						"and resolves no host name", address.Host, address.Transport),
				})
			}

		case ingest.TransportSRT:
			// The two directions are opposite deployments, and the fields that
			// mean something differ between them. A caller with no peer would
			// dial nothing; a listener with a peer names an address the socket
			// it arrives on does not belong to (listeners.srt is node-level),
			// so the value would be carried and never used.
			switch address.Mode {
			case SRTCaller:
				if address.Host == "" || address.Port == 0 {
					out = append(out, FieldError{
						Path: at + "host",
						Msg: fmt.Sprintf("a %q input dials out, so it needs a host and a port: "+
							"got %q and %d", SRTCaller, address.Host, address.Port),
					})
				}
				if len(address.AllowSources) > 0 {
					// The allowlist is a peer comparison the accept path
					// makes, and a caller has no accept path: it has one peer,
					// the one it dials. A list here would be addresses nothing
					// ever compares anything against.
					out = append(out, FieldError{
						Path: at + "allowSources",
						Msg: fmt.Sprintf("names sources on a %q input, which dials one peer and "+
							"accepts nothing: the allowlist is a comparison made on connections "+
							"arriving at the node's srt listener, so here it would be carried and "+
							"never used", SRTCaller),
					})
				}
			case SRTListener:
				if address.Host != "" || address.Port != 0 {
					out = append(out, FieldError{
						Path: at + "host",
						Msg: fmt.Sprintf("a %q input has no address of its own — connections arrive "+
							"on the node's srt listener and are routed by streamid — so a host and "+
							"a port here would be carried and never used", SRTListener),
					})
				}
				want := ingest.SRTRoute{Channel: id, Input: name}
				if strings.Contains(name, "/") || strings.Contains(id, "/") {
					// The door splits a streamid at its one '/', so an input
					// or channel whose name holds one is a route no streamid
					// reaches, the one the streamid rule below would ask for
					// included: it would tell the operator to write what they
					// wrote. The name is what is refused (#616).
					slashedName, unreachable := "name", fmt.Sprintf("%q", name)
					if !strings.Contains(name, "/") {
						slashedName, unreachable = "channel's name", fmt.Sprintf("an input on channel %q", id)
					}
					out = append(out, FieldError{
						Path: prefix + "inputs." + name,
						Msg: fmt.Sprintf("an SRT %q input's %s cannot contain '/': it is reached by the "+
							"streamid <channel>/<input>, which the srt listener splits at its one '/', "+
							"so no streamid reaches %s", SRTListener, slashedName, unreachable),
					})
				} else if address.StreamID == "" {
					out = append(out, FieldError{
						Path: at + "streamid",
						Msg: fmt.Sprintf("is required on a %q input: it is the whole of what routes "+
							"a connection to this input", SRTListener),
					})
				} else if !routesTo(address.StreamID, want) {
					// The door keys its route table by the parsed streamid, and
					// the input registers its own <channel>/<input>, so one
					// that parses to anything else is an input no connection
					// can reach — refused here, with the document, rather than
					// by every redial of a channel that loaded (#505). The
					// parse is the door's own (ingest.ParseStreamID).
					out = append(out, FieldError{
						Path: at + "streamid",
						Msg: fmt.Sprintf("is %q, which does not route to this input: a %q input is "+
							"reached by the streamid <channel>/<input>, so this one must be %q",
							address.StreamID, SRTListener, want.String()),
					})
				}
				// The accept path compares parsed addresses (ingest.PeerAddr),
				// so an entry that does not parse as one is an entry that
				// matches no peer and refuses the encoder it was written for
				// (#513). Exact addresses only: no prefixes, no host names.
				for i, entry := range address.AllowSources {
					if _, err := ingest.PeerAddr(entry); err != nil {
						out = append(out, FieldError{
							Path: fmt.Sprintf("%sallowSources[%d]", at, i),
							Msg: fmt.Sprintf("%q is not an IP address: the allowlist names exact "+
								"addresses, with or without a port — no prefixes and no host "+
								"names — and each is compared with the address a connection "+
								"arrives from", entry),
						})
					}
				}
			}

		case ingest.TransportERTMP:
			// A publish is admitted by its stream key, the input's own or else
			// the door-wide one, so an input with neither is one nothing can
			// ever feed.
			key, door := address.StreamKeyRef, address.StreamKeyRef == nil
			if door {
				key = doorKey
			}
			if key == nil {
				out = append(out, FieldError{
					Path: at + "streamKeyRef",
					Msg: "is absent and listeners.rtmp declares no streamKeyRef either, so no publish " +
						"could ever match this input: declare a key here, or a door-wide one",
				})
				break
			}
			// The door routes a publish by its app and key to the first input
			// that holds them (internal/ingest's routeForKey), so a second input
			// holding the same pair is one no publish reaches (#733). Here the
			// pair is compared by reference; two references to one value are
			// refused when the node resolves them (cmd/open-origin's
			// ertmpCollisions).
			pair := ertmpPair{app: address.App, key: key.String()}
			holder := ertmpHolder{input: prefix + "inputs." + name, door: door}
			earlier, taken := pairs[pair]
			if !taken {
				pairs[pair] = holder
				break
			}
			from := "listeners.rtmp.streamKeyRef"
			if !earlier.door || !door {
				// Named by the fields that declare it and never by the
				// reference: nothing has resolved it yet, and an env name may
				// be a credential pasted where the field wants one (#799).
				from = "the one reference " + earlier.keyField() + " and " + holder.keyField() + " declare"
			}
			out = append(out, FieldError{
				Path: at + "app",
				Msg: fmt.Sprintf("%q is also the app of %s, and both inputs take their stream key from %s, "+
					"so every publish to either reaches %s alone: give each its own app or its own "+
					"streamKeyRef", address.App, earlier.input, from, earlier.input),
			})

		case ingest.TransportCMAFIngest:
			// Interface 1 appends the track and the fragment to the declared
			// path, so the match is a prefix match — and two inputs whose paths
			// are prefixes of one another would have the receiver choose
			// between them per request. Refused here rather than raced there.
			//
			// A prefix of a path is one ending at a "/": /live/ch1 and
			// /live/ch10 are two publishing points. That is the door's rule,
			// restated from internal/ingest's attach and normaliseIngestPath so
			// the two refuse the same pairs.
			path := "/" + strings.Trim(address.Path, "/")
			for held, other := range paths {
				if held == path || strings.HasPrefix(path, held+"/") || strings.HasPrefix(held, path+"/") {
					out = append(out, FieldError{
						Path: at + "path",
						Msg: fmt.Sprintf("%q and %s's %q are prefixes of one another: "+
							"CMAF-Ingest appends the track and the fragment to the declared path, "+
							"so the match is a prefix match and a fragment could reach either input",
							address.Path, other, held),
					})
					break
				}
			}
			paths[path] = prefix + "inputs." + name
		}
	}
	return out
}

// checkTransportsDeclared refuses an input address that does not write its
// transport (#311). #Address is a disjunction discriminated on transport, and
// CUE fills the discriminator in when the address's other fields fit one branch
// alone, so without this the schema's "declared and never sniffed" would be the
// loader sniffing it from the rest of the address.
//
// It reads the document before the schema is unified with it, for the reason
// checkListenerLatencies reads presence: once unified, an inferred transport and
// a written one are the same value. And it runs before validation, so an
// omitted transport is this one line rather than CUE's report of every branch
// the address fails (selectBranches has no discriminator to select by).
func checkTransportsDeclared(document cue.Value) error {
	out := &Error{}
	channels, _ := document.LookupPath(cue.ParsePath("channels")).Fields()
	for channels.Next() {
		inputs, _ := channels.Value().LookupPath(cue.ParsePath("inputs")).Fields()
		for inputs.Next() {
			address := inputs.Value().LookupPath(cue.ParsePath("address"))
			if address.Kind() != cue.StructKind || address.LookupPath(cue.ParsePath("transport")).Exists() {
				continue
			}
			out.Fields = append(out.Fields, FieldError{
				Path: "channels." + channels.Selector().Unquoted() + ".inputs." +
					inputs.Selector().Unquoted() + ".address.transport",
				Msg: "is required: an address's transport is declared, and the loader does not infer one from its other fields",
			})
		}
	}
	if len(out.Fields) == 0 {
		return nil
	}
	return out
}

// diskTierWindow is window on a channel or template that leaves it unwritten on
// a node running with a disk tier (#1523, decided by the user 2026-11-02): an
// hourly programme stays playable from its start for four hours. RAM holds the
// same two-partition hot tail whatever window is (store/partition.go), so only
// the spill tier and what manifests advertise grow with it. A RAM-only node keeps
// the schema's "60s", since its ring is the whole window.
const diskTierWindow = 4 * time.Hour

// spilling reports whether the node this chain is loaded for runs with a disk
// tier: the last RunningTier layer's word, else the document's node.segdir,
// which checkNode keeps paired with segdirQuota.
func spilling(sources []Source, document cue.Value) bool {
	for _, s := range slices.Backward(sources) {
		if s.spills != nil {
			return *s.spills
		}
	}
	return document.LookupPath(cue.ParsePath("node.segdir")).Exists()
}

// defaultWindows writes window on every channel and template that leaves it
// unwritten and whose default the schema's "60s" is not: diskTierWindow on a
// node that spills (#1523), and with thumbnails on at least
// timing.MinimumThumbnailWindow of its segmentDuration, the least window whose
// image playlist lists three target durations, which checkChannels would refuse
// "60s" below (#1162, decided 2026-10-19). A written window is kept, and refused
// there when it is below the minimum.
//
// It reads the document before the schema is unified with it, for the reason
// checkListenerLatencies reads presence: once unified, the default and a written
// "60s" are the same value. thumbnails and segmentDuration are read unified, so
// their own defaults count; one that does not decode leaves the thumbnail
// minimum out, for validation to report.
func defaultWindows(schema, document cue.Value, spills bool) cue.Value {
	defaulted := schema.Unify(document)
	for _, kind := range []string{"templates", "channels"} {
		entries, _ := document.LookupPath(cue.ParsePath(kind)).Fields()
		for entries.Next() {
			at := cue.MakePath(cue.Str(kind), cue.Str(entries.Selector().Unquoted()))
			window := cue.MakePath(append(at.Selectors(), cue.Str("window"))...)
			if document.LookupPath(window).Exists() {
				continue
			}
			var least time.Duration
			if spills {
				least = diskTierWindow
			}
			on, _ := defaulted.LookupPath(at).LookupPath(cue.ParsePath("thumbnails")).Bool()
			written, _ := defaulted.LookupPath(at).LookupPath(cue.ParsePath("segmentDuration")).String()
			if d, err := time.ParseDuration(written); on && err == nil && d > 0 {
				least = max(least, timing.MinimumThumbnailWindow(d))
			}
			if least > 0 {
				document = document.FillPath(window, least.String())
			}
		}
	}
	return document
}

// checkListenerLatencies refuses a latency written on a listener-mode SRT input
// (#285). Every connection arriving at listeners.srt negotiates the door's
// latency: gosrt's ConnRequest has no per-connection setting, and Accept takes
// the delay off the listener's own config (conn_request.go). So the input's
// value would be carried into the effective document and applied to nothing.
//
// It reads the unified document rather than cfg, because the decoded field
// cannot tell a written "0s" from an absent one. The schema defaults latency in
// caller mode only, so on a listener input the field exists exactly when an
// operator wrote it.
func checkListenerLatencies(cfg *Config, document cue.Value) error {
	out := &Error{}
	for _, id := range cfg.ChannelIDs() {
		channel := cfg.Channels[id]
		for _, name := range channel.InputNames() {
			address := channel.Inputs[name].Address
			if address.Transport != ingest.TransportSRT || address.Mode != SRTListener {
				continue
			}
			written := document.LookupPath(cue.MakePath(cue.Str("channels"), cue.Str(string(id)),
				cue.Str("inputs"), cue.Str(name), cue.Str("address"), cue.Str("latency")))
			if !written.Exists() {
				continue
			}
			out.Fields = append(out.Fields, FieldError{
				Path: "channels." + string(id) + ".inputs." + name + ".address.latency",
				Msg: fmt.Sprintf("a %q input negotiates listeners.srt.latency, because the door's "+
					"connections take their delay from the door and gosrt has no per-connection "+
					"setting: set it there, or on a %q input", SRTListener, SRTCaller),
			})
		}
	}
	if len(out.Fields) == 0 {
		return nil
	}
	return out
}

// checkTransports refuses an input whose transport this build has no reader
// for — "declared, not built", the same rule the anchor-source check above
// states, for the same reason and in the same wording.
//
// The schema declares five transports so that SRT, Enhanced RTMP and
// CMAF-Ingest need no schema change when they land, and a channel that asked
// for one of them before its reader existed would be a channel that binds
// nothing and reports nothing about it. When a reader lands, one init() in
// internal/ingest registers it and neither this function nor the schema is
// touched.
//
// It is a registry lookup and not a list of supported transports beside
// SupportedAnchorSource. A list here would be the shared line three parallel
// tasks would queue on, and worse, it could disagree with what the binary can
// actually build: a transport could be listed and have no constructor. The
// lookup cannot — it is the constructor table itself. The import that makes it
// answer correctly is this package's direct one on internal/ingest: a registry
// in a leaf package both imported would be empty in a test binary that links
// only this one, and would refuse every transport including the two that work.
func checkTransports(channel ChannelConfig, prefix string) []FieldError {
	var out []FieldError
	for _, name := range channel.InputNames() {
		transport := channel.Inputs[name].Address.Transport
		if ingest.Implemented(transport) {
			continue
		}
		out = append(out, FieldError{
			Path: prefix + "inputs." + name + ".address.transport",
			Msg:  ingest.UnimplementedTransport(transport),
		})
	}
	return out
}

// checkTimescales refuses a channel whose inputs count their timestamps in
// different timescales.
//
// The anchoring stage holds one SourceTimescale for the whole channel
// (internal/timing's StageOptions), because inbound timestamps are rescaled onto
// one grid and a grid has one origin. An MPEG-2 transport stream counts in
// 90 kHz and an Enhanced RTMP publisher counts in milliseconds, so a channel
// binding one of each is a channel asking for one number to be two — and the
// input that loses the argument would be placed ninety times too far along the
// timeline. Which is why this is a refusal at load and not a warning: there is
// no degraded behaviour to fall back to.
//
// The lookup is a parameter rather than a direct call so the rule was provable
// before a transport existed that could break it. One does now: eRTMP counts in
// milliseconds, so ingest.SourceTimescale answers 1000 for it while the
// transport-stream transports and CMAF-Ingest all answer 90 kHz, and a channel
// naming an eRTMP input beside any of the others reaches this refusal. The
// parameter is what still lets the test reach every branch of the rule without
// a document that happens to have two clocks in it.
//
// A zero is "this build has no reader for that transport" and is skipped rather
// than compared. Such a document is refused, but by the registry lookup and in
// the registry's words: two refusals for one mistake would leave an operator
// changing the wrong field.
func checkTimescales(channel ChannelConfig, prefix string, timescale func(transport string) int64) []FieldError {
	var out []FieldError
	agreed, agreedOn := int64(0), ""
	for _, name := range channel.InputNames() {
		transport := channel.Inputs[name].Address.Transport
		scale := timescale(transport)
		if scale == 0 {
			continue
		}
		if agreed == 0 {
			agreed, agreedOn = scale, name
			continue
		}
		if scale == agreed {
			continue
		}
		out = append(out, FieldError{
			Path: prefix + "inputs." + name + ".address.transport",
			Msg: fmt.Sprintf(
				"%q counts its timestamps in %d units per second and input %s counts in %d: a channel "+
					"has one anchoring stage and the stage holds one source timescale, so two inputs "+
					"on different clocks cannot both be placed on its grid",
				transport, scale, agreedOn, agreed),
		})
	}
	return out
}

// checkRateNaming refuses a channel on a millisecond clock whose stage would
// hold DefaultMaxHeld units before it could name its frame rate, and so would
// stop at every start with nothing placed (#1873; user 2026-11-11, option (b),
// with DefaultMaxHeld kept at 512). A 1 kHz clock names only 25 and 50 fps in
// two steps and waits maxRateSteps frames for the rest, holding every unit;
// the declaration does not say which rate a feed carries, so the channel is
// judged at the slowest it waits for, which holds the most audio frames to a
// picture (timing.HeldToNameRate). Its tracks are counted once by name, as
// the stage is given them, and an audio track at AAC's 1024-sample frame
// unless it declares ac3, whose 1536-sample frame the stage holds fewer of:
// the declaration is the only place the loader can learn the codec, and an
// undeclared AC-3 track is refused rather than assumed (user 2026-11-11,
// "Count as AAC, refuse"). A declared frameRate is the grid's at once
// (TIME-3), so such a channel waits for nothing; half a declaration is
// checkColdStart's to refuse. A channel whose inputs mix clocks is
// checkTimescales'.
func checkRateNaming(channel ChannelConfig, prefix string) []FieldError {
	if _, declared := channel.Rate(); declared {
		return nil
	}
	millisecond, counted := false, map[string]bool{}
	video, aac, ac3 := 0, 0, 0
	for _, name := range channel.InputNames() {
		input := channel.Inputs[name]
		switch ingest.SourceTimescale(input.Address.Transport) {
		case timing.FLVTimescale:
			millisecond = true
		case 0:
		default:
			return nil
		}
		for _, track := range input.Tracks {
			if counted[track.Name] {
				continue
			}
			counted[track.Name] = true
			switch {
			case track.Kind == "video":
				video++
			case track.Kind == "audio" && track.Codec == "ac3":
				ac3++
			case track.Kind == "audio":
				aac++
			}
		}
	}
	if !millisecond {
		return nil
	}
	held, rate, ok := timing.HeldToNameRate(timing.FLVTimescale, video, aac, ac3)
	if !ok || held < timing.DefaultMaxHeld {
		return nil
	}
	codec := ""
	if aac > 0 {
		codec = `, declare codec: "ac3" on an AC-3 track, which is counted at AAC's shorter frame until it does`
	}
	return []FieldError{{
		Path: prefix + "inputs",
		Msg: fmt.Sprintf("%d video and %d audio tracks on a millisecond clock "+
			"cannot start at %d/%d fps: the stage holds every unit until it names the rate, %d of them, "+
			"and it stops the channel at %d; declare the channel's format "+
			"(frameRate, each video resolution and each audio channels), which names the rate at "+
			"once%s, or carry fewer tracks (rate-naming-past-held, #1873)",
			video, aac+ac3, rate.Num, rate.Den, held, timing.DefaultMaxHeld, codec),
	}}
}

// pulledInputs counts a channel's hls-pull inputs, which the anchor rules in
// checkChannels compare with its input count.
func pulledInputs(channel ChannelConfig) int {
	n := 0
	for _, input := range channel.Inputs {
		if input.Address.Transport == ingest.TransportHLSPull {
			n++
		}
	}
	return n
}

// checkPull refuses an hls-pull address the puller could not use (ING-15,
// ADR-0015): a master playlist URL that is not absolute http or https, and an
// allowHosts entry that is not a bare host. An entry is matched on the master's
// scheme at any port, so a scheme, a port, a path or a wildcard in it is a rule
// the operator believes in and the puller would not apply.
//
// An allowHosts entry with one leading dot, ".example.com", is a domain: the
// puller admits its subdomains and not the domain itself, as NO_PROXY reads it
// (user, 2026-11-25, #2357). A lone "." or a second leading dot names no
// domain and is refused; a wildcard stays refused.
//
// A URL carrying userinfo is refused too (#1247, lead, auto-accepted): the URL
// is folded into the config hash and may reach a log line as written, so a
// credential in it would leave the process. No refusal of the URL repeats one,
// malformed or not: it shows the URL with its user part removed, or, when the
// URL did not parse or parsed as opaque ("user:pw@host" with no scheme reads
// as scheme "user"), it shows none of it.
//
// An allowHosts entry may also be an IPv6 literal in brackets, "[::1]" (#1247,
// lead, auto-accepted), matched against the URL's host without them.
func checkPull(channel ChannelConfig, prefix string) []FieldError {
	var out []FieldError
	// ADR-0015 puts failover across two hls-pull inputs out of scope (ING-13;
	// user, 2026-10-27, #1379): a channel takes at most one.
	if pulledInputs(channel) > 1 {
		out = append(out, FieldError{
			Path: prefix + "inputs",
			Msg: fmt.Sprintf("a channel takes at most one %q input, got %d: failover across two pulled "+
				"origins is not implemented; keep one",
				ingest.TransportHLSPull, pulledInputs(channel)),
		})
	}
	for _, name := range channel.InputNames() {
		address := channel.Inputs[name].Address
		if address.Transport != ingest.TransportHLSPull {
			continue
		}
		at := prefix + "inputs." + name + ".address."
		switch u, err := url.Parse(address.URL); {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "":
			shown := ""
			if err == nil && u.Opaque == "" {
				// No user part, query or fragment, where a credential or an
				// origin's token would ride (#2538).
				u.User, u.RawQuery, u.Fragment = nil, "", ""
				shown = fmt.Sprintf(", got %q", u.String())
			}
			out = append(out, FieldError{
				Path: at + "url",
				Msg:  "must be an absolute http or https URL naming the master playlist" + shown,
			})
		case u.User != nil:
			u.User, u.RawQuery, u.Fragment = nil, "", ""
			out = append(out, FieldError{
				Path: at + "url",
				Msg: fmt.Sprintf("must not carry credentials, got %q with a user part: the URL is part of the "+
					"config hash and may be logged, so a user or password in it would leave the node", u.String()),
			})
		}
		for i, entry := range address.AllowHosts {
			u, err := url.Parse("//" + entry)
			domain, _ := strings.CutPrefix(entry, ".")
			bare := err == nil && domain != "" && !strings.HasPrefix(domain, ".") && u.Host == entry &&
				!strings.Contains(entry, "*")
			if bare && u.Hostname() != entry {
				// Only a bracketed IPv6 literal, with nothing after the bracket.
				addr, parseErr := netip.ParseAddr(u.Hostname())
				bare = parseErr == nil && addr.Is6() && entry == "["+u.Hostname()+"]"
			}
			if !bare {
				out = append(out, FieldError{
					Path: fmt.Sprintf("%sallowHosts[%d]", at, i),
					Msg: fmt.Sprintf("must be a bare host name, a domain with one leading dot (\".example.com\", "+
						"its subdomains) or a bracketed IPv6 literal, got %q: an entry is matched on the master "+
						"playlist's scheme at any port, so it carries no scheme, port, path or wildcard", entry),
				})
			}
		}
	}
	return out
}

// checkAddresses refuses a source allowlist entry the socket could not apply,
// and an interface on a unicast input.
//
// On these two transports the allowlist is a comparison internal/ingest makes
// at the read (#826): a datagram from an address the list does not name is
// dropped and counted, and the entry is parsed by ingest.PeerAddr, SRT's parser.
// On a multicast group it is also a source-specific join (ING-3), which takes an
// exact address with no port; on a unicast input an entry may carry a port the
// comparison ignores. Either way an entry that does not parse would match no sender and
// refuse the encoder it was written for, so it is refused here by entry (#513).
//
// The interface is the join's other argument and is refused on a unicast input (#285).
// A unicast socket binds host, which already names the address it receives on;
// binding to a device instead is SO_BINDTODEVICE on Linux, privileged there, and
// IP_BOUND_IF on Darwin — not one mechanism this build could promise.
func checkAddresses(channel ChannelConfig, prefix string) []FieldError {
	var out []FieldError
	for _, name := range channel.InputNames() {
		address := channel.Inputs[name].Address
		if address.Transport != ingest.TransportUDP && address.Transport != ingest.TransportRTP {
			// The rules below are about a datagram socket, and only these two
			// transports read one. An SRT listener's allowlist is checked with
			// its routing (checkRouting). Naming the transports the rule is
			// *about* rather than the one it must skip keeps it correct for the
			// transports still to land.
			continue
		}
		// The socket is IPv4 (internal/ingest's listen), so every datagram it
		// reads arrives from an IPv4 address: an IPv6 entry, zoned or not,
		// would match no sender and drop the encoder it was written for.
		for i, entry := range address.AllowSources {
			if addr, err := ingest.PeerAddr(entry); err == nil && !addr.Is4() {
				out = append(out, FieldError{
					Path: fmt.Sprintf("%sinputs.%s.address.allowSources[%d]", prefix, name, i),
					Msg: fmt.Sprintf("%q is not an IPv4 address: a %s input reads an IPv4 socket, so "+
						"every datagram arrives from an IPv4 address and this entry would match no "+
						"sender", entry, address.Transport),
				})
			}
		}
		if ip := net.ParseIP(address.Host); ip != nil && ip.IsMulticast() {
			// Each source becomes a source-specific join, which takes an
			// address and no port, and the join refuses at start an entry
			// that is not one (internal/ingest's join). Said here instead,
			// with the rest of the document (#513).
			for i, source := range address.AllowSources {
				if net.ParseIP(source) == nil {
					out = append(out, FieldError{
						Path: fmt.Sprintf("%sinputs.%s.address.allowSources[%d]", prefix, name, i),
						Msg: fmt.Sprintf("%q is not an IP address: each source is a source-specific "+
							"join, which names the sender's exact address with no port, no prefix "+
							"and no host name", source),
					})
				}
			}
			continue
		}
		// The read compares parsed addresses (ingest.PeerAddr), as SRT's
		// accept path does, so the entry is refused in SRT's words.
		for i, entry := range address.AllowSources {
			if _, err := ingest.PeerAddr(entry); err != nil {
				out = append(out, FieldError{
					Path: fmt.Sprintf("%sinputs.%s.address.allowSources[%d]", prefix, name, i),
					Msg: fmt.Sprintf("%q is not an IP address: the allowlist names exact addresses, "+
						"with or without a port — no prefixes and no host names — and each is "+
						"compared with the address a datagram arrives from", entry),
				})
			}
		}
		if address.Interface != "" {
			out = append(out, FieldError{
				Path: prefix + "inputs." + name + ".address.interface",
				Msg: fmt.Sprintf("names %q for %q, which is not a multicast group: the interface is "+
					"where the IGMP join happens, a unicast input joins nothing, and its host already "+
					"names the address it receives on", address.Interface, address.Host),
			})
		}
	}
	return out
}
