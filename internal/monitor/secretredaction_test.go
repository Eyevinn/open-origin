package monitor

import (
	"net/http"
	"strings"
	"testing"
)

// This file is dev-639's control-plane half: dev-613's #SecretRef redaction asserted
// on the 422 a refused document gets from the dry run and the transactions. The
// SIGHUP log half is the file of the same name in package cmd/open-origin.

// TestACredentialPastedIntoASecretRefNeverLeavesInA422 is dev-639: dev-613's
// redaction asserted where it leaves the process, not only on config.Load's
// error. A 422 from the dry run and from the transactions carries Load's fields
// as they are (validateResponse, TransactionResult.Errors), so a credential
// pasted into a #SecretRef position must be absent from the body, and the
// placeholder dev-625's redactSecretRef writes must be there in its place.
func TestACredentialPastedIntoASecretRefNeverLeavesInA422(t *testing.T) {
	const words = "s3cr3t and more"  // CUE splits a conflict at " and " (dev-613)
	const numeric = "98765432109876" // a number, which CUE quotes in a conflict
	input := func(ref string) string {
		return `inputs: main: {
	address: {transport: "ertmp", app: "live", streamKeyRef: ` + ref + `}
	tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
}`
	}
	for _, ref := range []string{`{env: ["` + words + `"]}`, `{env: ` + numeric + `}`, `"` + words + `"`} {
		for _, route := range []struct {
			name, method, target, body string
		}{
			{"dry run", http.MethodPost, "/api/config/validate",
				operatorDocument + "templates: t: " + input(ref) + "\n"},
			{"whole document", http.MethodPut, "/api/config",
				operatorDocument + "templates: t: " + input(ref) + "\n"},
			{"one template", http.MethodPut, "/api/config/templates/t", "{" + input(ref) + "}"},
		} {
			t.Run(ref+"/"+route.name, func(t *testing.T) {
				node := newMutableNode(t, operatorDocument)
				var headers []string
				if route.method == http.MethodPut {
					headers = []string{"If-Match", node.etag(t)}
				}
				response := node.send(t, route.method, route.target, []byte(route.body), headers...)
				// The dry run names the file it replaced (dev-778), and this
				// fixture's file sits in a directory named after the subtest,
				// which carries the credential: the path is not the leak.
				body := strings.ReplaceAll(response.Body.String(), node.path, "<config.cue>")
				if response.Code != http.StatusUnprocessableEntity {
					t.Fatalf("%s = %d, want %d: %s", route.name, response.Code, http.StatusUnprocessableEntity, body)
				}
				for _, secret := range []string{"s3cr3t", numeric} {
					if strings.Contains(body, secret) {
						t.Errorf("the 422 quotes the credential %q (OPS-5, dev-613):\n%s", secret, body)
					}
				}
				if !strings.Contains(body, "the value is not shown") &&
					!strings.Contains(body, "a secret must be given by reference") {
					t.Errorf("the 422 does not carry the redaction's placeholder:\n%s", body)
				}
				if !strings.Contains(body, "streamKeyRef") {
					t.Errorf("the 422 does not name the field it refuses:\n%s", body)
				}
			})
		}
	}
}
