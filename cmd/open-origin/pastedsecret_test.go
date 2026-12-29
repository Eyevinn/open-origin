package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// This file is dev-799. An operator pastes a generated key where a #SecretRef
// wants a variable name: credentialRef: {env: "K7QJ2XWZPM4RT6HBN3QF"}. The
// paste matches the name pattern, so the schema takes it as a reference, none
// of the redactions keyed on a pattern failure (dev-507, dev-575, dev-613, dev-670) apply,
// and the variable it names is unset. The resolver's refusal named the
// reference, so the secret reached every answer and log line a refusal does.
// The rule (dev-750): the refusal names the field, never the
// variable.

// pastedSecret is the paste: upper-case base32, as about 81% of RFC 4648 keys
// are, so it passes the variable-name pattern.
const pastedSecret = "K7QJ2XWZPM4RT6HBN3QF"

// readableSecret names the variable the console subtests' channel c declares
// before the paste, so the declaration it reads back is a real one.
const readableSecret = "OPEN_ORIGIN_TEST_READABLE_KEY"

// TestAPastedSecretReachesNoAnswerLogLineOrPage takes the paste through every
// position a start reads (readAtStart, which TestEverySecretAStartReadsIs
// ReadByALiveGeneration holds to the schema, the TLS keyRefs included) and
// every way a generation reaches a running node: SIGHUP, PUT and the dry run,
// and the console's save for the positions a channel declares. Each is
// refused naming the field, and no part of the paste is in the answer, the
// node's log or the declared text the console reads back.
func TestAPastedSecretReachesNoAnswerLogLineOrPage(t *testing.T) {
	t.Setenv(pastedSecret, "")
	unsetForTest(t, pastedSecret)
	reference := fmt.Sprintf("env: %q", pastedSecret)
	certPEM, _ := selfSignedPair(t)
	cert := filepath.Join(t.TempDir(), "cert.pem")
	writeFile(t, cert, certPEM)

	for _, position := range slices.Sorted(maps.Keys(readAtStart)) {
		c := readAtStart[position]
		declared := strings.ReplaceAll(fmt.Sprintf(c.document, reference), "@CERT@", cert)
		for _, arrival := range strictSecretArrivals {
			t.Run(position+"/"+arrival, func(t *testing.T) {
				// burst wires resolveGeneration, as serve does.
				node := newReapplyNode(t, reapplyRig{burst: true})
				before := len(node.log.String())
				said := node.refuseEdit(t, arrival, reapplyDocument+declared+"\n")
				requireNamesNotValue(t, said, c.field, unsetVariable(pastedSecret))
				requireNoPartOfThePaste(t, said+node.log.String()[before:])
			})
		}

		// The console edits one channel, so it reaches the positions a channel
		// declares; the node runs the door the channel's input needs, and
		// declares c with a reference it can read, so the console has a
		// declaration to read back. Its save is the PUT of that channel's own
		// text (edit.js, dev-1512), and what the operator typed stays in their
		// browser: the node answers the refusal and never the document, and the
		// declared text it reads back is still the readable reference.
		_, channel, _ := strings.Cut(declared, "channels: c: ")
		if !strings.HasPrefix(position, "channels.") {
			continue
		}
		readable := strings.ReplaceAll(fmt.Sprintf(c.document, fmt.Sprintf("env: %q", readableSecret)), "@CERT@", cert)
		t.Run(position+"/console", func(t *testing.T) {
			t.Setenv(readableSecret, "a-readable-key-0123456789")
			node := newReapplyNode(t, reapplyRig{document: reapplyDocument + readable + "\n", burst: true})
			before := len(node.log.String())
			response := httptest.NewRecorder()
			node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config/channels/c", channel))
			if response.Code != http.StatusUnprocessableEntity {
				t.Fatalf("the console's save = %d, want %d: %s", response.Code, http.StatusUnprocessableEntity, response.Body)
			}
			if generation := node.configs.Generation(); generation != 1 {
				t.Fatalf("the console's save applied generation %d", generation)
			}
			read := httptest.NewRecorder()
			node.control.ServeHTTP(read, httptest.NewRequest(http.MethodGet, "/api/config/channels/c", nil))
			if read.Code != http.StatusOK || !strings.Contains(read.Body.String(), readableSecret) {
				t.Fatalf("the console's read-back = %d, want 200 and the declared reference to %s:\n%s",
					read.Code, readableSecret, read.Body)
			}
			said := response.Body.String()
			requireNamesNotValue(t, said, c.field, unsetVariable(pastedSecret))
			requireNoPartOfThePaste(t, said+read.Body.String()+node.log.String()[before:])
		})
	}
}

// requireNoPartOfThePaste wants said to quote no six bytes of pastedSecret in a
// row.
func requireNoPartOfThePaste(t *testing.T, said string) {
	t.Helper()
	for i := 0; i+6 <= len(pastedSecret); i++ {
		if part := pastedSecret[i : i+6]; strings.Contains(said, part) {
			t.Errorf("%q, part of the pasted secret, reached an answer, a log line or a page (dev-799):\n%s", part, said)
			return
		}
	}
}
