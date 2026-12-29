package main

import (
	"os"
	"strings"
	"testing"
)

// This file is dev-639's reload half: dev-613's #SecretRef redaction asserted on the
// "configuration rejected" lines a refused SIGHUP logs. The 422 half, for the
// dry run and the transactions, is the file of the same name in package
// internal/monitor.

// TestACredentialPastedIntoASecretRefNeverReachesTheReloadLog is dev-639's SIGHUP
// half. A reload that Load refuses logs one "configuration rejected" line per
// field, with Load's message as it is (supervision.reload), so a credential
// pasted into a #SecretRef position must be absent from the node's log and
// dev-625's placeholder must be in its place.
func TestACredentialPastedIntoASecretRefNeverReachesTheReloadLog(t *testing.T) {
	const numeric = "98765432109876"
	for _, ref := range []string{`{env: ["s3cr3t and more"]}`, `{env: ` + numeric + `}`, `"s3cr3t and more"`} {
		t.Run(ref, func(t *testing.T) {
			node := newReapplyNode(t, reapplyRig{})
			edited := reapplyDocument + `
templates: t: inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: ` + ref + `}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}
`
			if err := os.WriteFile(node.path, []byte(edited), 0o600); err != nil {
				t.Fatalf("editing the document: %v", err)
			}
			node.supervision.reapply()
			logged := node.log.String()
			if !strings.Contains(logged, "configuration rejected") || node.configs.Generation() != 1 {
				t.Fatalf("the reload was not refused:\n%s", logged)
			}
			for _, secret := range []string{"s3cr3t", numeric} {
				if strings.Contains(logged, secret) {
					t.Errorf("the reload's log quotes the credential %q (OPS-5, dev-613):\n%s", secret, logged)
				}
			}
			if !strings.Contains(logged, "the value is not shown") &&
				!strings.Contains(logged, "a secret must be given by reference") {
				t.Errorf("the reload's log does not carry the redaction's placeholder:\n%s", logged)
			}
		})
	}
}
