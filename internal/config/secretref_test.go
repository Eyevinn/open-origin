package config

import (
	"slices"
	"strings"
	"testing"
)

// Every #SecretRef position refuses a credential pasted into it without quoting
// it back, in all three shapes a paste takes: the bare literal where the
// reference goes, and the value written as the variable name or as the path
// (dev-507). The last two fail the branch's pattern rather than the disjunction,
// and CUE's own report of a pattern failure quotes the value, so it is the
// loader's rewrite and not the schema that keeps the credential out of a message
// that is logged and returned by /api/config/validate and the PUT (OPS-5).
//
// The positions are every one the schema has, and the two guards after the
// table hold that: against the loader's own walk of the compiled schema, and
// against a count of #SecretRef in the schema's text that does not depend on
// the walk. Four sit inside #Address, whose errors selectBranches re-derives
// against the branch the transport selects, so they are here to prove the
// rewrite survives that path too.
func TestACredentialPastedIntoAnySecretRefPositionIsNeverEchoed(t *testing.T) {
	const track = `tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]`
	positions := []struct {
		name string
		path string
		// document places ref, a CUE value, in the position.
		document func(ref string) string
	}{
		{"control tokenRef", "listeners.control.auth.tokenRef", func(ref string) string {
			return `listeners: control: auth: {mode: "bearer", tokenRef: ` + ref + `}`
		}},
		{"static TLS keyRef", "listeners.public.tls.keyRef", func(ref string) string {
			return `listeners: public: tls: {mode: "static", cert: "/etc/open-origin/tls/origin.pem", keyRef: ` + ref + `}`
		}},
		{"ACME TLS keyRef", "listeners.public.tls.keyRef", func(ref string) string {
			return `listeners: public: tls: {mode: "acme", domains: ["origin.example.com"], ` +
				`email: "ops@example.com", storage: "/var/lib/open-origin/acme", keyRef: ` + ref + `}`
		}},
		{"control TLS keyRef", "listeners.control.tls.keyRef", func(ref string) string {
			return `listeners: control: tls: {mode: "static", cert: "/etc/open-origin/tls/control.pem", keyRef: ` + ref + `}`
		}},
		{"SRT door TLS keyRef", "listeners.srt.tls.keyRef", func(ref string) string {
			return `listeners: srt: {port: 6000, tls: {mode: "static", cert: "/etc/open-origin/tls/srt.pem", keyRef: ` + ref + `}}`
		}},
		{"RTMP door TLS keyRef", "listeners.rtmp.tls.keyRef", func(ref string) string {
			return `listeners: rtmp: {port: 1935, tls: {mode: "static", cert: "/etc/open-origin/tls/rtmp.pem", keyRef: ` + ref + `}}`
		}},
		{"CMAF-Ingest door TLS keyRef", "listeners.cmafIngest.tls.keyRef", func(ref string) string {
			return `listeners: cmafIngest: {port: 9000, tls: {mode: "static", cert: "/etc/open-origin/tls/ingest.pem", keyRef: ` + ref + `}}`
		}},
		{"template SRT input passphraseRef", "templates.t.inputs.main.address.passphraseRef", func(ref string) string {
			return `templates: t: inputs: main: {
	address: {transport: "srt", mode: "listener", streamid: "c/main", passphraseRef: ` + ref + `}
	` + track + `
}`
		}},
		{"template eRTMP input streamKeyRef", "templates.t.inputs.main.address.streamKeyRef", func(ref string) string {
			return `templates: t: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: ` + ref + `}
	` + track + `
}`
		}},
		{"SRT door passphraseRef", "listeners.srt.passphraseRef", func(ref string) string {
			return `listeners: srt: {port: 6000, passphraseRef: ` + ref + `}`
		}},
		{"RTMP door streamKeyRef", "listeners.rtmp.streamKeyRef", func(ref string) string {
			return `listeners: rtmp: {port: 1935, streamKeyRef: ` + ref + `}`
		}},
		{"CMAF-Ingest door credentialRef", "listeners.cmafIngest.auth.credentialRef", func(ref string) string {
			return `listeners: cmafIngest: {port: 9000, auth: {mode: "bearer", credentialRef: ` + ref + `}}`
		}},
		{"Postgres dsn", "node.postgres.dsn", func(ref string) string {
			return `node: {role: "packager", postgres: dsn: ` + ref + `}`
		}},
		{"SRT input passphraseRef", "channels.c.inputs.main.address.passphraseRef", func(ref string) string {
			return `listeners: srt: port: 6000
channels: c: inputs: main: {
	address: {transport: "srt", mode: "listener", streamid: "c/main", passphraseRef: ` + ref + `}
	` + track + `
}`
		}},
		{"eRTMP input streamKeyRef", "channels.c.inputs.main.address.streamKeyRef", func(ref string) string {
			return `channels: c: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: ` + ref + `}
	` + track + `
}`
		}},
	}
	// The table is every position the loader's walk of the compiled schema
	// finds, with a channel's, template's or input's name as the walk's "*".
	var tabled []string
	asPattern := strings.NewReplacer("channels.c.", "channels.*.", "templates.t.", "templates.*.",
		"inputs.main.", "inputs.*.")
	for _, position := range positions {
		tabled = append(tabled, asPattern.Replace(position.path))
	}
	var walked []string
	for _, position := range secretRefPositions() {
		walked = append(walked, strings.Join(position, "."))
	}
	slices.Sort(tabled)
	if tabled = slices.Compact(tabled); !slices.Equal(tabled, walked) {
		t.Errorf("the schema's #SecretRef positions are\n%v\nand this test's table covers\n%v", walked, tabled)
	}

	// And the walk is held against the schema's text, which it does not read:
	// every use of #SecretRef outside a comment and its own definition. Nine
	// uses make the fourteen positions above, since #TLS is used by five
	// listeners and #Input by channels and templates. A field added in any
	// form, a list of them, a default beside one, an alias, a struct literal,
	// changes the count and fails here, whatever the walk found.
	uses := 0
	names, err := definitionFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		src, err := schemaFS.ReadFile("schema/" + name)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(src), "\n") {
			code, _, _ := strings.Cut(line, "//")
			if !strings.HasPrefix(strings.TrimSpace(code), "#SecretRef:") {
				uses += strings.Count(code, "#SecretRef")
			}
		}
	}
	if uses != 9 {
		t.Errorf("the schema uses #SecretRef %d times, and this test accounts for 9: "+
			"add the new position to the table above and the count here", uses)
	}

	const secret = "s3cr3t-pasted-credential"
	const numericSecret = "98765432109876"
	// A passphrase with " and " in it is split there by CUE's own
	// "conflicting values A and B", which no reading of the message can undo:
	// the redaction is by position, and these are why (dev-613).
	const andSecret = "s3cr3t and more"
	shapes := []struct {
		name  string
		ref   string
		wants string
	}{
		{"a bare literal", `"` + secret + `"`, "a secret must be given by reference"},
		{"a value pasted as the variable name", `{env: "` + secret + `"}`, "is not an environment variable name"},
		{"a value pasted as the path", `{file: "` + secret + `"}`, "is not an absolute path"},
		// A numeric credential, a stream key or a PIN, pasted without quotes is
		// not a string, so CUE reports it as a conflict with the pattern rather
		// than as a string out of its bound, and quotes it all the same (dev-613).
		{"a bare number", numericSecret, "a secret must be given by reference"},
		{"a number pasted as the variable name", `{env: ` + numericSecret + `}`, "is not an environment variable name"},
		{"a number pasted as the path", `{file: ` + numericSecret + `}`, "is not an absolute path"},
		{"a bare string holding ' and '", `"` + andSecret + `"`, "a secret must be given by reference"},
		{"a string holding ' and ' as the variable name", `{env: "` + andSecret + `"}`, "is not an environment variable name"},
		{"a string holding ' and ' as the path", `{file: "` + andSecret + `"}`, "is not an absolute path"},
		{"a list as the variable name", `{env: ["` + andSecret + `"]}`, "is not an environment variable name"},
		{"a struct as the path", `{file: {k: "` + andSecret + `"}}`, "is not an absolute path"},
		{"a list in the reference's place", `["` + andSecret + `"]`, "a secret must be given by reference"},
		{"a struct in the reference's place", `{k: "` + andSecret + `"}`, "field not allowed"},
	}

	for _, position := range positions {
		for _, shape := range shapes {
			t.Run(position.name+"/"+shape.name, func(t *testing.T) {
				_, err := Load(FromBytes("config.cue", []byte(position.document(shape.ref)+"\n")))
				if err == nil {
					t.Fatal("a pasted credential was accepted")
				}
				if strings.Contains(err.Error(), "s3cr3t") || strings.Contains(err.Error(), numericSecret) {
					t.Fatalf("the message echoes the pasted credential:\n%v", err)
				}
				if !strings.Contains(err.Error(), position.path) || !strings.Contains(err.Error(), shape.wants) {
					t.Errorf("the message does not name %s with %q:\n%v", position.path, shape.wants, err)
				}
			})
		}
	}
}

// TestAReportThatQuotesNoValueIsNotRedacted is the other half of the redaction
// (dev-613): at a #SecretRef position, CUE's "field not allowed" and "incomplete
// value" quote no value of the operator's, and replacing them with the
// literal-secret refusal would say something false: that a misspelt branch, a
// reference left out, or a reference naming both branches was a literal.
func TestAReportThatQuotesNoValueIsNotRedacted(t *testing.T) {
	for _, each := range []struct {
		name, document string
		wants          []string
	}{
		{"a misspelt branch", `listeners: control: auth: {mode: "bearer", tokenRef: {evn: "T"}}`,
			[]string{"listeners.control.auth.tokenRef.evn: field not allowed"}},
		{"both branches", `listeners: control: auth: {mode: "bearer", tokenRef: {env: "TOKEN", file: "/x"}}`,
			[]string{"listeners.control.auth.tokenRef.env: field not allowed",
				"listeners.control.auth.tokenRef.file: field not allowed"}},
		{"an empty reference", `listeners: control: auth: {mode: "bearer", tokenRef: {}}`,
			[]string{"listeners.control.auth.tokenRef: incomplete value"}},
		{"a required reference left out", `node: {role: "packager", postgres: {}}`,
			[]string{"node.postgres.dsn: incomplete value"}},
	} {
		t.Run(each.name, func(t *testing.T) {
			_, err := Load(FromBytes("config.cue", []byte(each.document+"\n")))
			if err == nil {
				t.Fatal("the document was accepted")
			}
			for _, want := range each.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the message does not say %q:\n%v", want, err)
				}
			}
			if strings.Contains(err.Error(), "not as a literal") {
				t.Errorf("the message calls it a literal:\n%v", err)
			}
		})
	}
}

// TestAFailedSecretRefIsRedactedByItsShapeWhereverItIs is the fallback beside
// the position walk (dev-613): a value that failed exactly #SecretRef's two
// branches is refused without being quoted even at a path the walk did not
// find, which is how the loader recognised a literal before the walk existed.
func TestAFailedSecretRefIsRedactedByItsShapeWhereverItIs(t *testing.T) {
	const secret = `"s3cr3t-pasted-credential"`
	got, ok := collapseDisjunction([]string{
		`conflicting values ` + secret + ` and {env:=~"^[A-Z_][A-Z0-9_]*$"} (mismatched types string and struct)`,
		`conflicting values ` + secret + ` and {file:=~"^/"} (mismatched types string and struct)`,
	})
	if !ok || got != literalSecret {
		t.Errorf("collapseDisjunction = %q, %v; want the literal-secret refusal", got, ok)
	}
}

// TestAnUnquotedSecretBrokenAcrossTokensIsNeverEchoed is dev-670. A paste written
// without quotes, whose own punctuation ends a CUE value, is not a value at a
// #SecretRef position any more: it breaks the document's syntax, and the
// parser quoted the token after the break, or it leaves its tail beside the
// field as an identifier the compiler quoted as not found. Neither error is at
// the position, so the position rule never saw them. No piece of the paste is
// in the error, and each keeps the position or path an operator looks at.
func TestAnUnquotedSecretBrokenAcrossTokensIsNeverEchoed(t *testing.T) {
	for _, secret := range []string{
		"tr0ub4dor!Horse9battery", "pa$$w0rd@Example", "k3y#Fragment2", "aB3+dE/fGh==", "x?Secretpart",
		"Pass.word.Two", "Sup3rS3cret horse", "Sup3rS3cret!xyzw", "ab,Sup3rS3cret", "ab}Sup3rS3cret",
		"ab)Sup3rS3cret", "ab]Sup3rS3cret", "ab//Sup3rS3cret", "1234 Sup3rS3cret",
	} {
		t.Run(secret, func(t *testing.T) {
			document := `listeners: srt: {host: "127.0.0.1", port: 6000}
channels: news: inputs: keyed: {
	address: {transport: "srt", mode: "listener", streamid: "news/keyed"
		passphraseRef: ` + secret + `
	}
	tracks: [{name: "v1", kind: "video", bandwidth: 5_000_000}]
}
`
			_, err := Load(FromBytes("candidate.cue", []byte(document)))
			if err == nil {
				t.Fatal("the document was accepted")
			}
			for _, piece := range strings.FieldsFunc(secret, func(r rune) bool {
				return strings.ContainsRune("!$@#+/=?.,})] ", r)
			}) {
				if len(piece) >= 4 && strings.Contains(err.Error(), piece) {
					t.Errorf("the error quotes %q, a piece of the pasted secret:\n%v", piece, err)
				}
			}
			if !strings.Contains(err.Error(), "candidate.cue:") && !strings.Contains(err.Error(), "channels.news") {
				t.Errorf("the error lost the position and the path an operator looks at:\n%v", err)
			}
			// A reference whose name is not shown is found by its line instead.
			if strings.Contains(err.Error(), "reference not found") && !strings.Contains(err.Error(), "candidate.cue:4:") {
				t.Errorf("a reference not found whose name is not shown carries no line and column:\n%v", err)
			}
		})
	}
}
