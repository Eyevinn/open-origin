package main

import (
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// This file is #799. An operator pastes a generated key where a #SecretRef
// wants a variable name: credentialRef: {env: "K7QJ2XWZPM4RT6HBN3QF"}. The
// paste matches the name pattern, so the schema takes it as a reference, none
// of the redactions keyed on a pattern failure (#507, #575, #613, #670) apply,
// and the variable it names is unset. The resolver's refusal named the
// reference, so the secret reached every answer and log line a refusal does.
// Decided 2026-10-06 (#750 item 1 (a)): the refusal names the field, never the
// variable.

// pastedSecret is the paste: upper-case base32, as about 81% of RFC 4648 keys
// are, so it passes the variable-name pattern.
const pastedSecret = "K7QJ2XWZPM4RT6HBN3QF"

// TestAPastedSecretReachesNoAnswerLogLineOrPage takes the paste through every
// position a start reads (readAtStart, which TestEverySecretAStartReadsIs
// ReadByALiveGeneration holds to the schema, the TLS keyRefs included) and
// every way a generation reaches a running node: SIGHUP, PUT and the dry run,
// and the edit form's refusal for the positions a channel declares. Each is
// refused naming the field, and no part of the paste is in the answer, the
// node's log or the page.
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

		// The form edits one channel, so it reaches the positions a channel
		// declares; the node runs the door the channel's input needs.
		door, channel, _ := strings.Cut(declared, "channels: c: ")
		if !strings.HasPrefix(position, "channels.") {
			continue
		}
		t.Run(position+"/form", func(t *testing.T) {
			node := newReapplyNode(t, reapplyRig{document: reapplyDocument + door + "\n", burst: true})
			ifMatch := node.request(t, http.MethodGet, "/api/config", "").Header.Get("If-Match")
			form := url.Values{"document": {channel}, "if_match": {ifMatch}}
			request := httptest.NewRequest(http.MethodPost, "/config/channels/c", strings.NewReader(form.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			request.Header.Set("Sec-Fetch-Site", "same-origin")
			before := len(node.log.String())
			response := httptest.NewRecorder()
			node.control.ServeHTTP(response, request)
			if response.Code != http.StatusUnprocessableEntity {
				t.Fatalf("the form = %d, want %d: %s", response.Code, http.StatusUnprocessableEntity, response.Body)
			}
			if generation := node.configs.Generation(); generation != 1 {
				t.Fatalf("the form applied generation %d", generation)
			}
			// The textarea gives the operator back what they typed (#507), which
			// is theirs to correct; the rest of the page is the node's.
			page, typed, cut := strings.Cut(response.Body.String(), "<textarea")
			_, rest, closed := strings.Cut(typed, "</textarea>")
			if !cut || !closed || !strings.Contains(page, "Not saved") {
				t.Fatalf("the refused form has no refusal and textarea:\n%s", response.Body)
			}
			requireNamesNotValue(t, page, c.field, unsetVariable(pastedSecret))
			requireNoPartOfThePaste(t, page+rest+node.log.String()[before:])
		})
	}
}

// requireNoPartOfThePaste wants said to quote no six bytes of pastedSecret in a
// row.
func requireNoPartOfThePaste(t *testing.T, said string) {
	t.Helper()
	for i := 0; i+6 <= len(pastedSecret); i++ {
		if part := pastedSecret[i : i+6]; strings.Contains(said, part) {
			t.Errorf("%q, part of the pasted secret, reached an answer, a log line or a page (#799):\n%s", part, said)
			return
		}
	}
}
