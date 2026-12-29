package config

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest"
)

// The three contribution doors are optional and absent by default, which is
// what makes them additive: a document written before they existed renders
// exactly as it did, and a node keeps binding the pair it bound before.
func TestADocumentThatDeclaresNoContributionDoorHasNone(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`channels: {}`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if l := cfg.Listeners; l.SRT != nil || l.RTMP != nil || l.CMAFIngest != nil {
		t.Fatalf("a document with no doors got srt=%v rtmp=%v cmafIngest=%v",
			l.SRT, l.RTMP, l.CMAFIngest)
	}
}

// A declared door needs a port and nothing else: the timeouts default inside the
// door definition, because defaults.cue cannot default a field inside a block
// that may be absent. And the limiter's bounds default to zero, which means "no
// limit" rather than "refuse everything" — declaring a door must not be a way to
// break it. The one exception is the CMAF-Ingest door on every interface, which
// also needs a credential (dev-364); TestAnUnguardedCMAFIngestDoorIsAdmittedOnlyOnLoopback
// is that rule and its default.
func TestADeclaredDoorNeedsAPortAndNothingElse(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`
listeners: {
	srt: port:        6000
	rtmp: port:       1935
	cmafIngest: {port: 9000, auth: {mode: "bearer", credentialRef: env: "CMAF_TOKEN"}}
}
channels: {}
`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	for _, each := range []struct {
		name string
		door IngestDoorConfig
		port int
	}{
		{name: "srt", door: cfg.Listeners.SRT.IngestDoorConfig, port: 6000},
		{name: "rtmp", door: cfg.Listeners.RTMP.IngestDoorConfig, port: 1935},
		{name: "cmafIngest", door: cfg.Listeners.CMAFIngest.IngestDoorConfig, port: 9000},
	} {
		t.Run(each.name, func(t *testing.T) {
			if each.door.Port != each.port {
				t.Errorf("port = %d, want %d", each.door.Port, each.port)
			}
			if each.door.Host != "" {
				t.Errorf("host = %q, want every interface", each.door.Host)
			}
			if got := each.door.ReadHeaderTimeout.Duration(); got == 0 {
				t.Error("readHeaderTimeout defaulted to zero, which inherits readTimeout")
			}
			if l := each.door.Limits; l.Connections != 0 || l.AttemptsPerMinute != 0 || l.BytesPerSecond != 0 {
				t.Errorf("limits = %+v, want the zeros that mean no limit", l)
			}
			if each.door.TLS != nil {
				t.Errorf("tls = %+v, want plaintext until an operator asks", each.door.TLS)
			}
		})
	}
}

// An unguarded CMAF-Ingest door is admitted exactly where an unguarded control
// listener starts (dev-364, MON-10): "none" is a door on a closed network, and only
// a loopback bind proves one. The hosts are internal/monitor/auth_test.go's own,
// so the two doors cannot come to disagree about what loopback is — the empty
// host binds every interface, and a name is not resolved.
func TestAnUnguardedCMAFIngestDoorIsAdmittedOnlyOnLoopback(t *testing.T) {
	load := func(host string) (*Config, error) {
		return Load(FromBytes("config.cue", []byte(fmt.Sprintf(
			"listeners: cmafIngest: {host: %q, port: 9000}\nchannels: {}\n", host))))
	}
	for _, host := range []string{"", "0.0.0.0", "10.1.2.3", "::", "example.internal"} {
		if _, err := load(host); err == nil || !strings.Contains(err.Error(), "listeners.cmafIngest.auth.mode") {
			t.Errorf("an unguarded door on host %q: err = %v, want a refusal naming "+
				"listeners.cmafIngest.auth.mode", host, err)
		}
	}
	for _, host := range []string{"127.0.0.1", "::1", "localhost"} {
		cfg, err := load(host)
		if err != nil {
			t.Errorf("an unguarded door on loopback host %q was refused: %v", host, err)
			continue
		}
		if got := cfg.Listeners.CMAFIngest.Auth.Mode; got != IngestAuthNone {
			t.Errorf("host %q: the door's auth mode = %q, want the default %q", host, got, IngestAuthNone)
		}
	}
}

// Each door binds its own port, so SEC-1's separation from the delivery origin
// and the control plane is structural: there is no way to write a configuration
// that gives a contribution door either of their ports, because the bind address
// is a field of the door.
func TestEachDoorCarriesItsOwnBindAddress(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`
listeners: {
	srt: {host: "10.0.0.1", port: 6000}
	rtmp: {host: "10.0.0.2", port: 1935}
	cmafIngest: {host: "10.0.0.3", port: 9000, auth: {mode: "bearer", credentialRef: env: "CMAF_TOKEN"}}
}
channels: {}
`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	addresses := map[string]string{
		"srt":        cfg.Listeners.SRT.Address(),
		"rtmp":       cfg.Listeners.RTMP.Address(),
		"cmafIngest": cfg.Listeners.CMAFIngest.Address(),
		"public":     cfg.Listeners.Public.Address(),
		"control":    cfg.Listeners.Control.Address(),
	}
	seen := map[string]string{}
	for name, address := range addresses {
		if other, taken := seen[address]; taken {
			t.Errorf("%s and %s both bind %s", name, other, address)
		}
		seen[address] = name
	}
}

// A tls block on the SRT door is refused in the operator's words. SRT carries
// its own encryption, negotiated in the handshake from passphraseRef, and
// terminates no TLS — so a tls block there would be accepted and ignored, which
// is exactly the failure this file's #ControlListener comment refuses for auth
// on the public origin. The field reaches the loader rather than being removed
// from the shape so that the message is this one and not CUE's "field not
// allowed" from inside a failed disjunction.
func TestATLSBlockOnTheSRTDoorIsRefusedByName(t *testing.T) {
	_, err := Load(FromBytes("config.cue", []byte(`
listeners: srt: {
	port: 6000
	tls: {mode: "static", cert: "/tls/cert.pem", keyRef: {file: "/tls/key.pem"}}
}
channels: {}
`)))
	if err == nil {
		t.Fatal("a tls block on the SRT door was accepted")
	}
	for _, want := range []string{"listeners.srt.tls", "own encryption", "accepted and ignored"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not contain %q:\n%v", want, err)
		}
	}
}

// The RTMP and CMAF-Ingest doors take the same #TLS the pair takes, and the same
// check: half a static block is a door that cannot complete a handshake and
// would fail at bind, after the node has been declared started.
func TestTheHTTPAndTCPDoorsTakeTheSameTLSCheckAsThePair(t *testing.T) {
	for _, door := range []string{"rtmp", "cmafIngest"} {
		t.Run(door, func(t *testing.T) {
			_, err := Load(FromBytes("config.cue", []byte(`
listeners: `+door+`: {
	port: 1935
	tls: {mode: "static", cert: "/tls/cert.pem"}
}
channels: {}
`)))
			if err == nil {
				t.Fatal("a static tls block with no key was accepted")
			}
			if want := "listeners." + door + ".tls.keyRef"; !strings.Contains(err.Error(), want) {
				t.Errorf("the refusal does not name %q:\n%v", want, err)
			}
		})
	}
}

// The CMAF-Ingest door's auth has the relation the control listener's has, and
// the loader states it for the same reason: it is a rule between two fields of
// one struct, which CUE can only express as a hidden assertion that reports its
// own name.
func TestTheCMAFIngestDoorsAuthModeAndCredentialAgree(t *testing.T) {
	for _, each := range []struct {
		name  string
		auth  string
		wants string
	}{
		{
			name:  "a mode with no credential",
			auth:  `auth: mode: "bearer"`,
			wants: "listeners.cmafIngest.auth.credentialRef",
		},
		{
			name:  "a credential with no mode",
			auth:  `auth: credentialRef: {env: "CMAF_TOKEN"}`,
			wants: "listeners.cmafIngest.auth.mode",
		},
	} {
		t.Run(each.name, func(t *testing.T) {
			_, err := Load(FromBytes("config.cue", []byte(`
listeners: cmafIngest: {
	port: 9000
	`+each.auth+`
}
channels: {}
`)))
			if err == nil {
				t.Fatal("the half-set auth block was accepted")
			}
			if !strings.Contains(err.Error(), each.wants) {
				t.Errorf("the refusal does not name %q:\n%v", each.wants, err)
			}
		})
	}
}

// A literal credential anywhere a #SecretRef belongs is a validation error whose
// message does not echo the value: a literal in that position is, by
// construction, the operator having pasted a real credential, and the message is
// about to be logged and returned over HTTP (OPS-5, DRM-8).
func TestALiteralCredentialOnADoorIsRefusedWithoutEchoingIt(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		secret   string
	}{
		{
			name:     "the SRT door's passphrase",
			document: `listeners: srt: {port: 6000, passphraseRef: "hunter2-the-real-one"}`,
			secret:   "hunter2-the-real-one",
		},
		{
			name:     "the RTMP door's stream key",
			document: `listeners: rtmp: {port: 1935, streamKeyRef: "live_9f3-secret-key"}`,
			secret:   "live_9f3-secret-key",
		},
		{
			name: "the CMAF-Ingest door's credential",
			document: `listeners: cmafIngest: {port: 9000, ` +
				`auth: {mode: "bearer", credentialRef: "Bearer-abc-123-secret"}}`,
			secret: "Bearer-abc-123-secret",
		},
	} {
		t.Run(each.name, func(t *testing.T) {
			_, err := Load(FromBytes("config.cue", []byte(each.document+"\n")))
			if err == nil {
				t.Fatal("a literal credential was accepted")
			}
			if strings.Contains(err.Error(), each.secret) {
				t.Fatalf("the message echoes the pasted credential:\n%v", err)
			}
			if !strings.Contains(err.Error(), "by reference") {
				t.Errorf("the message is not the #SecretRef one:\n%v", err)
			}
		})
	}
}

// The same rule holds for a credential pasted into an *input* address, and the
// message names the field.
//
// #Address is a disjunction discriminated on transport, and streamKeyRef exists
// only in the eRTMP branch. A literal there eliminates that branch, and CUE's
// own report is that no branch matched — about transport, naming the four
// transports whose branches are still standing, which the verification record
// kept as a known sharp edge. The loader reports the block against the branch
// its transport selects instead (dev-300), so the refusal is the #SecretRef one,
// at the field the operator wrote.
func TestALiteralCredentialOnAnInputIsRefusedWithoutEchoingItAndNamesTheField(t *testing.T) {
	const secret = "per-input-secret-key"
	_, err := Load(FromBytes("config.cue", []byte(`
channels: c: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: "`+secret+`"}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}
`)))
	if err == nil {
		t.Fatal("a literal stream key on an input was accepted")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("the message echoes the pasted credential:\n%v", err)
	}
	if !strings.Contains(err.Error(), "address.streamKeyRef: a secret must be given by reference") ||
		strings.Contains(err.Error(), "address.transport") {
		t.Errorf("the message does not name streamKeyRef alone:\n%v", err)
	}
}

// The routing rules CUE cannot state: relations between two fields of one
// struct, and between two inputs.
func TestTheRoutingRulesCUECannotStateAreRefusedByName(t *testing.T) {
	for _, each := range []struct {
		name   string
		inputs string
		wants  []string
	}{
		{
			name: "an SRT caller with no peer",
			inputs: `main: {
	address: {transport: "srt", mode: "caller"}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}`,
			wants: []string{"inputs.main.address.host", "dials out"},
		},
		{
			name: "an SRT listener with a peer",
			inputs: `main: {
	address: {transport: "srt", mode: "listener", streamid: "ch1", host: "10.0.0.9", port: 6000}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}`,
			wants: []string{"inputs.main.address.host", "carried and never used"},
		},
		{
			name: "an SRT listener with no streamid",
			inputs: `main: {
	address: {transport: "srt", mode: "listener"}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}`,
			wants: []string{"inputs.main.address.streamid", "routes a connection"},
		},
		{
			name: "an SRT caller with a source allowlist",
			inputs: `main: {
	address: {transport: "srt", mode: "caller", host: "10.0.0.9", port: 6000, allowSources: ["10.0.0.4"]}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}`,
			wants: []string{"inputs.main.address.allowSources", "accepts nothing", "carried and never used"},
		},
		{
			name: "two CMAF-Ingest paths that are prefixes of one another",
			inputs: `hi: {
	address: {transport: "cmaf-ingest", path: "/live/ch1"}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}
lo: {
	address: {transport: "cmaf-ingest", path: "/live/ch1/lo"}
	tracks: [{name: "v540", kind: "video", bandwidth: 1000000}]
}`,
			wants: []string{"address.path", "prefixes of one another"},
		},
	} {
		t.Run(each.name, func(t *testing.T) {
			_, err := Load(FromBytes("config.cue", []byte("channels: c: inputs: {\n"+each.inputs+"\n}\n")))
			if err == nil {
				t.Fatal("the document was accepted")
			}
			for _, want := range each.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not contain %q:\n%v", want, err)
				}
			}
		})
	}
}

// Every transport the schema carries now has a reader, so the refusal this file
// used to demonstrate at the document level has no reachable subject left.
//
// That is the retirement the previous version of this test and its testdata case
// both anticipated in writing: "when dev-158's reader lands, the schema's whole
// vocabulary is implemented and this case has no reachable subject left — the
// rule is then only reachable from a hand-built Address, which internal/ingest's
// own registry test already covers with a name outside the vocabulary." So the
// testdata case is gone and this is the opposite assertion, which is the half
// worth keeping: the loader admits every transport the document may declare, so
// an operator cannot write a valid address this build refuses at load.
//
// The refusal itself is not untested. internal/ingest's
// TestAnUnimplementedTransportIsRefusedInOneWording mints it for a name outside
// the vocabulary and checks the wording and the alternatives, and
// CompositeOptions.validate refuses the same thing at the moment a source is
// built. What is gone is only the document-level path to it, because CUE refuses
// an unknown transport before any Go rule runs — which is the stronger guarantee
// and the reason the vocabulary is a closed disjunction.
func TestEveryTransportTheSchemaCarriesNowHasAReader(t *testing.T) {
	for _, address := range []string{
		`{transport: "udp", host: "239.0.0.1", port: 5000}`,
		`{transport: "rtp", host: "239.0.0.2", port: 5000}`,
		`{transport: "srt", mode: "listener", streamid: "c/main"}`,
		`{transport: "ertmp", app: "live", streamKeyRef: {env: "KEY"}}`,
		`{transport: "cmaf-ingest", path: "/ch1"}`,
	} {
		// Each door block, since a listener-mode SRT, eRTMP or CMAF-Ingest
		// input with none is refused (dev-776).
		document := "listeners: {srt: {host: \"127.0.0.1\", port: 6000}, rtmp: {host: \"127.0.0.1\", port: 1935}, " +
			"cmafIngest: {host: \"127.0.0.1\", port: 9000}}\n" +
			"channels: c: inputs: main: {\n\taddress: " + address +
			"\n\ttracks: [{name: \"v1080\", kind: \"video\", bandwidth: 6000000}]\n}\n"
		if _, err := Load(FromBytes("config.cue", []byte(document))); err != nil {
			t.Errorf("a channel declaring %s did not load: %v", address, err)
		}
	}

	// And the registry says the same thing from the other side, so a transport
	// added to the schema with no reader behind it fails here rather than at a
	// channel somebody started.
	// hls-pull is the sixth, and its document needs a rendition per track, so
	// it is loaded in pull_test.go (TestAPulledInputIsValidatedAndAdmitted).
	if implemented := len(ingest.ImplementedTransports()); implemented != 6 {
		t.Errorf("this build implements %d transports and the schema carries 6", implemented)
	}
}

// TestAnSRTListenerInputMayNameItsPeers is the positive half of ING-4's
// allowlist.
//
// The same field name means a different mechanism per transport. On a multicast
// group allowSources is a source-specific join and the kernel filters senders;
// on a unicast UDP or RTP input it is a comparison the read makes (dev-826). On an
// SRT listener there is no join at all — the door is one UDP socket the node
// binds — so it is a comparison internal/ingest makes in the accept path, before
// a connection is admitted and before a payload byte is read, and a
// listener-mode input has no host at all.
func TestAnSRTListenerInputMayNameItsPeers(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`
listeners: srt: {host: "127.0.0.1", port: 6000}
channels: c: inputs: main: {
	address: {
		transport: "srt", mode: "listener", streamid: "c/main"
		allowSources: ["10.0.0.4", "10.0.0.5"]
	}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}
`)))
	if err != nil {
		t.Fatalf("an SRT listener input naming its peers was refused: %v", err)
	}
	// And it is carried, not merely accepted: a field the loader admitted and
	// dropped would filter nothing while the document said it did.
	got := cfg.Channels["c"].Inputs["main"].Address.AllowSources
	if len(got) != 2 || got[0] != "10.0.0.4" || got[1] != "10.0.0.5" {
		t.Fatalf("the allowlist reached the decoded document as %#v, want both peers in order", got)
	}
}

// TestAUnicastUDPInputMayNameItsSourcesAndAnEntryThatDoesNotParseIsRefused is
// dev-826's loader half. On a unicast UDP or RTP input the allowlist is a
// comparison the read makes, so the field loads and is carried, and an entry
// ingest.PeerAddr does not parse is refused by index: the read would compare it
// with no sender and drop the encoder it was written for. It is asserted here as
// well as in the testdata case beside it, because the case is one document and
// this is the rule, on both transports.
func TestAUnicastUDPInputMayNameItsSourcesAndAnEntryThatDoesNotParseIsRefused(t *testing.T) {
	document := func(transport, entry string) []byte {
		return []byte(`
channels: c: inputs: main: {
	address: {transport: "` + transport + `", host: "10.0.0.9", port: 5000, allowSources: ["10.0.0.1:5004", "` + entry + `"]}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}
`)
	}
	for _, transport := range []string{"udp", "rtp"} {
		t.Run(transport, func(t *testing.T) {
			cfg, err := Load(FromBytes("config.cue", document(transport, "10.0.0.2")))
			if err != nil {
				t.Fatalf("a unicast input naming its sources was refused: %v", err)
			}
			if got := cfg.Channels["c"].Inputs["main"].Address.AllowSources; len(got) != 2 {
				t.Fatalf("the allowlist reached the decoded document as %#v, want both entries", got)
			}

			_, err = Load(FromBytes("config.cue", document(transport, "10.0.0.0/24")))
			if err == nil {
				t.Fatal("a unicast input naming a CIDR prefix as a source was accepted")
			}
			for _, want := range []string{
				"inputs.main.address.allowSources[1]",
				`"10.0.0.0/24" is not an IP address`,
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not contain %q:\n%v", want, err)
				}
			}
		})
	}
}

// The CMAF-Ingest door's idle bound has a default a document need not write, and
// zero is a value rather than an omission (dev-235, dev-237).
//
// The pair is asserted together because the default is what makes the fix reach
// a node nobody reconfigured, and the zero is what makes "this door keeps no
// clock" expressible at all — which is why the field is out of checkDurations'
// positive bound and has a rule of its own.
func TestTheCMAFIngestDoorsIdleBoundDefaultsAndAcceptsZero(t *testing.T) {
	for _, each := range []struct {
		name  string
		door  string
		wants time.Duration
	}{
		{"unwritten", `cmafIngest: {host: "127.0.0.1", port: 9000}`, 8 * time.Second},
		{"written", `cmafIngest: {host: "127.0.0.1", port: 9000, sourceIdleTimeout: "30s"}`, 30 * time.Second},
		{"switched off", `cmafIngest: {host: "127.0.0.1", port: 9000, sourceIdleTimeout: "0s"}`, 0},
	} {
		t.Run(each.name, func(t *testing.T) {
			cfg, err := Load(FromBytes("config.cue",
				[]byte("listeners: "+each.door+"\nchannels: {}\n")))
			if err != nil {
				t.Fatalf("loading: %v", err)
			}
			if got := cfg.Listeners.CMAFIngest.SourceIdleTimeout.Duration(); got != each.wants {
				t.Errorf("sourceIdleTimeout = %s, want %s", got, each.wants)
			}
		})
	}
}

// A negative idle bound is refused by name: it would arm a deadline in the past
// on every read and report every healthy encoder gone at once.
func TestANegativeCMAFIngestIdleBoundIsRefused(t *testing.T) {
	_, err := Load(FromBytes("config.cue", []byte(
		"listeners: cmafIngest: {host: \"127.0.0.1\", port: 9000, sourceIdleTimeout: \"-5s\"}\nchannels: {}\n")))
	if err == nil {
		t.Fatal("a negative sourceIdleTimeout was accepted")
	}
	if !strings.Contains(err.Error(), "listeners.cmafIngest.sourceIdleTimeout") {
		t.Errorf("the refusal does not name the field:\n%v", err)
	}
}
