package config

import (
	"strings"
	"testing"
)

// Every #SecretRef position refuses a credential pasted into it without quoting
// it back, in all three shapes a paste takes: the bare literal where the
// reference goes, and the value written as the variable name or as the path
// (#507). The last two fail the branch's pattern rather than the disjunction,
// and CUE's own report of a pattern failure quotes the value, so it is the
// loader's rewrite and not the schema that keeps the credential out of a message
// that is logged and returned by /api/config/validate and the PUT (OPS-5).
//
// The nine positions are every field typed #SecretRef in the schema. Two of
// them sit inside #Address, whose errors selectBranches re-derives against the
// branch the transport selects, so they are here to prove the rewrite survives
// that path too.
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
			return `listeners: public: tls: {mode: "static", cert: "/etc/fluxpackr/tls/origin.pem", keyRef: ` + ref + `}`
		}},
		{"ACME TLS keyRef", "listeners.public.tls.keyRef", func(ref string) string {
			return `listeners: public: tls: {mode: "acme", domains: ["origin.example.com"], ` +
				`email: "ops@example.com", storage: "/var/lib/fluxpackr/acme", keyRef: ` + ref + `}`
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
	const secret = "s3cr3t-pasted-credential"
	shapes := []struct {
		name  string
		ref   string
		wants string
	}{
		{"a bare literal", `"` + secret + `"`, "a secret must be given by reference"},
		{"a value pasted as the variable name", `{env: "` + secret + `"}`, "is not an environment variable name"},
		{"a value pasted as the path", `{file: "` + secret + `"}`, "is not an absolute path"},
	}
	for _, position := range positions {
		for _, shape := range shapes {
			t.Run(position.name+"/"+shape.name, func(t *testing.T) {
				_, err := Load(FromBytes("config.cue", []byte(position.document(shape.ref)+"\n")))
				if err == nil {
					t.Fatal("a pasted credential was accepted")
				}
				if strings.Contains(err.Error(), secret) {
					t.Fatalf("the message echoes the pasted credential:\n%v", err)
				}
				if !strings.Contains(err.Error(), position.path) || !strings.Contains(err.Error(), shape.wants) {
					t.Errorf("the message does not name %s with %q:\n%v", position.path, shape.wants, err)
				}
			})
		}
	}
}
