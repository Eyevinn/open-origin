package monitor

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
)

// The page's forms, asserted against the same fixture the API's transactions are
// asserted against (transaction_test.go's mutableNode) — a real writable
// document, a real store and a real hub — because the property this file is
// about is that the two surfaces are one transaction. A fixture of its own would
// have been a second place to be wrong about what a save does.

// post drives one form submission the way a browser does: the encoded body, the
// form content type, and the same-origin signal a browser sends with it.
func (n *mutableNode) post(t *testing.T, target string, form url.Values, headers ...string) *httptest.ResponseRecorder {
	t.Helper()
	return n.send(t, http.MethodPost, target, []byte(form.Encode()),
		append([]string{"Content-Type", "application/x-www-form-urlencoded", "Sec-Fetch-Site", "same-origin"},
			headers...)...)
}

// formOf reads the edit view and returns what the operator's browser would post
// back from it: the prefilled document and the hidden precondition.
//
// It parses the rendered bytes rather than reaching for the values behind them,
// because what is under test is that the page carries them — a test that read
// the document and the tag from the handler would pass over a form that rendered
// neither.
func formOf(t *testing.T, node *mutableNode, target string) (body string, form url.Values) {
	t.Helper()
	response := node.send(t, http.MethodGet, target, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want %d: %s", target, response.Code, http.StatusOK, response.Body)
	}
	body = response.Body.String()
	return body, url.Values{
		// Unescaped, because that is what a browser posts back: the entity tag
		// is a quoted string and html/template renders its quotes as &#34;
		// inside the attribute.
		"if_match": {unescape(between(t, body, `name="if_match" value="`, `"`))},
		"channel":  {unescape(between(t, body, `name="channel" value="`, `"`))},
		"document": {unescape(between(t, body,
			`<textarea name="document" rows="20" spellcheck="false" autocomplete="off">`, `</textarea>`))},
	}
}

func between(t *testing.T, body, prefix, suffix string) string {
	t.Helper()
	start := strings.Index(body, prefix)
	if start < 0 {
		t.Fatalf("the rendered form carries no %q:\n%s", prefix, body)
	}
	rest := body[start+len(prefix):]
	end := strings.Index(rest, suffix)
	if end < 0 {
		t.Fatalf("the rendered form's %q is never closed:\n%s", prefix, body)
	}
	return rest[:end]
}

// unescape undoes html/template's text escaping, which is what a browser does
// with a textarea's contents before it posts them.
func unescape(escaped string) string {
	for _, pair := range [][2]string{{"&lt;", "<"}, {"&gt;", ">"}, {"&#34;", `"`}, {"&#39;", "'"}, {"&amp;", "&"}} {
		escaped = strings.ReplaceAll(escaped, pair[0], pair[1])
	}
	return escaped
}

// --- the round trip --------------------------------------------------------

// TestAFormSaveRunsTheTransactionOnceAndRedirects is the whole happy path, and
// the replay at the end is the half a happy path usually leaves out.
//
// A browser that reloads the result of a POST re-submits it, which is why the
// answer is a 303 and not a rendering; and an operator who submits the same form
// twice — two tabs, a back button, a double click — must not apply it twice. The
// hidden if_match is what refuses the second one, and the refusal is 412 rather
// than a second commit.
func TestAFormSaveRunsTheTransactionOnceAndRedirects(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	_, form := formOf(t, node, "/?channel=sports&edit=channel")
	form.Set("document", `{heartbeatInterval: "1h", window: "120s"}`)

	response := node.post(t, "/config/channels/sports", form)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("the form save = %d, want %d: %s", response.Code, http.StatusSeeOther, response.Body)
	}
	if got := response.Header().Get("Location"); got != "/?channel=sports" {
		t.Errorf("the save redirected to %q, want the channel's own detail view", got)
	}
	if _, generation := node.store.Current(); generation != 2 {
		t.Errorf("the generation is %d after one save, want 2", generation)
	}
	if n := node.reconciles(); n != 1 {
		t.Errorf("one save ran %d reconciles", n)
	}
	if !strings.Contains(string(node.file(t)), `"120s"`) {
		t.Errorf("the operator's edit is not in the document:\n%s", node.file(t))
	}

	// Following the redirect is what a browser does next, and it has to answer
	// with the channel rather than with a 404 or a 405.
	followed := node.send(t, http.MethodGet, response.Header().Get("Location"), nil)
	if followed.Code != http.StatusOK {
		t.Errorf("following the redirect = %d, want %d: %s", followed.Code, http.StatusOK, followed.Body)
	}

	// The same body a second time, precondition included: refused on the
	// precondition, not applied twice.
	replay := node.post(t, "/config/channels/sports", form)
	if replay.Code != http.StatusPreconditionFailed {
		t.Errorf("replaying the same form = %d, want %d: %s", replay.Code, http.StatusPreconditionFailed, replay.Body)
	}
	if _, generation := node.store.Current(); generation != 2 {
		t.Errorf("the replay advanced the generation to %d", generation)
	}
	// And the operator can see what moved underneath them without leaving the
	// form: the declaration as this node now holds it.
	if !strings.Contains(replay.Body.String(), "what this node holds now") {
		t.Errorf("a lost race does not show the current value:\n%s", replay.Body)
	}
	if !strings.Contains(replay.Body.String(), "120s") {
		t.Errorf("the current declaration is not on the refusal:\n%s", replay.Body)
	}
}

// TestAFormSaveAndTheApiPutAreOneTransaction is AD-5 asserted rather than
// asserted about: the same edit through the two surfaces produces the same
// document and the same plan, because there is only one thing to produce it.
func TestAFormSaveAndTheApiPutAreOneTransaction(t *testing.T) {
	const edit = `{heartbeatInterval: "1h", window: "120s"}`

	viaForm := newMutableNode(t, operatorDocument)
	_, form := formOf(t, viaForm, "/?channel=sports&edit=channel")
	form.Set("document", edit)
	if got := viaForm.post(t, "/config/channels/sports", form).Code; got != http.StatusSeeOther {
		t.Fatalf("the form save = %d", got)
	}

	viaAPI := newMutableNode(t, operatorDocument)
	response := viaAPI.send(t, http.MethodPut, "/api/config/channels/sports", []byte(edit),
		"If-Match", viaAPI.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("the API put = %d: %s", response.Code, response.Body)
	}

	if !bytes.Equal(viaForm.file(t), viaAPI.file(t)) {
		t.Errorf("the two surfaces wrote different documents:\n--- form\n%s\n--- api\n%s",
			viaForm.file(t), viaAPI.file(t))
	}
	if a, b := viaForm.reconciles(), viaAPI.reconciles(); a != b || a != 1 {
		t.Errorf("the form reconciled %d times and the API %d; each edit converges once", a, b)
	}

	// One audit line each, from the same place, differing only in the surface
	// the edit arrived on — which is the whole reason the two routes are on
	// separate prefixes (AD-5).
	for _, surface := range []struct {
		node  *mutableNode
		route string
	}{{viaForm, "/config/channels/{id}"}, {viaAPI, "/api/config/channels/{id}"}} {
		lines := transactionLines(surface.node.log.String())
		if len(lines) != 1 {
			t.Fatalf("%s left %d audit lines, want exactly one:\n%s",
				surface.route, len(lines), surface.node.log)
		}
		for _, want := range []string{`route=` + surface.route, "target=channels.sports", "outcome=applied"} {
			if !strings.Contains(lines[0], want) {
				t.Errorf("the audit line for %s does not carry %q:\n%s", surface.route, want, lines[0])
			}
		}
		if strings.Contains(lines[0], theToken) {
			t.Errorf("the audit line for %s carries the token itself:\n%s", surface.route, lines[0])
		}
	}
}

// --- refusals --------------------------------------------------------------

// TestARefusedSaveKeepsTheOperatorsTextAndNamesTheField.
//
// A refusal must cost the operator nothing but the attempt: their text comes
// back in the textarea, the loader's own field errors come back beside it, and
// the answer is 422 — not a redirect, which would lose the text, and not a 200,
// which would tell every tool between here and the browser that the edit landed.
func TestARefusedSaveKeepsTheOperatorsTextAndNamesTheField(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	before := node.file(t)

	_, form := formOf(t, node, "/?channel=sports&edit=channel")
	const rejected = `{heartbeatInterval: "1h", window: "60s", segmentDuration: 17}`
	form.Set("document", rejected)

	response := node.post(t, "/config/channels/sports", form)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a document that does not validate = %d, want %d: %s",
			response.Code, http.StatusUnprocessableEntity, response.Body)
	}
	body := response.Body.String()
	if !strings.Contains(body, "segmentDuration: 17") {
		t.Errorf("the operator's submitted text is not in the re-rendered form:\n%s", body)
	}
	if !strings.Contains(body, "channels.sports.segmentDuration") {
		t.Errorf("the refusal does not name the field it is about:\n%s", body)
	}
	if after := node.file(t); !bytes.Equal(before, after) {
		t.Errorf("a refused save wrote to the document:\n--- before\n%s\n--- after\n%s", before, after)
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Errorf("a refused save advanced the generation to %d", generation)
	}
	if n := node.reconciles(); n != 0 {
		t.Errorf("a refused save reconciled %d times", n)
	}
}

// TestAFormWithNoPreconditionIsRefusedRatherThanApplied. The hidden field is not
// decoration: it is what a cross-site poster cannot know, and a form that
// applied without it would be a form any page on the internet could submit for
// an operator whose proxy is holding their session (form.go, docs/runbook.md §10).
func TestAFormWithNoPreconditionIsRefusedRatherThanApplied(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	before := node.file(t)

	response := node.post(t, "/config/channels/sports", url.Values{
		"document": {`{heartbeatInterval: "1h", window: "120s"}`},
	})
	if response.Code != http.StatusPreconditionRequired {
		t.Errorf("a form with no if_match = %d, want %d", response.Code, http.StatusPreconditionRequired)
	}
	if after := node.file(t); !bytes.Equal(before, after) {
		t.Error("a form with no precondition wrote to the document")
	}
}

// TestACrossSiteSubmissionIsRefusedBeforeItReachesTheTransaction is the second
// lock. The first is the precondition above; this one answers the same request
// one step earlier and with a sentence, and it is checked on a header no page
// can set and no proxy can make lie.
//
// same-site is refused beside cross-site: a sibling host under one parent domain
// is exactly the origin a CSRF comes from.
func TestACrossSiteSubmissionIsRefusedBeforeItReachesTheTransaction(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	before := node.file(t)

	_, form := formOf(t, node, "/?channel=sports&edit=channel")
	form.Set("document", `{heartbeatInterval: "1h", window: "120s"}`)

	for _, site := range []string{"cross-site", "same-site", "something-else"} {
		response := node.send(t, http.MethodPost, "/config/channels/sports", []byte(form.Encode()),
			"Content-Type", "application/x-www-form-urlencoded", "Sec-Fetch-Site", site)
		if response.Code != http.StatusForbidden {
			t.Errorf("a submission with Sec-Fetch-Site: %s = %d, want %d",
				site, response.Code, http.StatusForbidden)
		}
		// A value that is not one of the four the browser chooses from was
		// written by hand, and this node does not put it in its own audit line or
		// its own page.
		if site == "something-else" && strings.Contains(response.Body.String(), site) {
			t.Errorf("an operator-supplied Sec-Fetch-Site is echoed into the page:\n%s", response.Body)
		}
	}
	if after := node.file(t); !bytes.Equal(before, after) {
		t.Error("a cross-site submission wrote to the document")
	}
	if _, generation := node.store.Current(); generation != 1 {
		t.Error("a cross-site submission advanced the generation")
	}
}

// TestTheProxiedDeploymentsOwnSaveIsNotRefusedAsCrossSite is the case the check
// above must not catch, and it is the runbook's first supported way of reaching
// this UI (§10): a proxy authenticates the human and forwards upstream, and
// rewriting Host to the upstream address is nginx's proxy_pass default. So a
// legitimate save arrives carrying Origin: https://operator.example against a
// Host of 127.0.0.1:8080, and the two differ for every save an operator makes.
//
// Comparing them would refuse the one deployment the check exists to protect —
// criterion 10 of this task is that the form inherits whichever of the two ways
// delivered the GET — so Origin is not consulted at all and Sec-Fetch-Site, which
// the browser computes from the real pair and a proxy cannot alter, is the whole
// of it. The old browser that sends Origin and no Sec-Fetch-Site is the second
// case here: it is not refused either, and what refuses a genuine cross-site post
// from it is the precondition it cannot carry.
func TestTheProxiedDeploymentsOwnSaveIsNotRefusedAsCrossSite(t *testing.T) {
	for _, headers := range [][]string{
		{"Sec-Fetch-Site", "same-origin", "Origin", "https://operator.example"},
		{"Origin", "https://operator.example"},
		{"Sec-Fetch-Site", "none"},
	} {
		node := newMutableNode(t, operatorDocument)
		_, form := formOf(t, node, "/?channel=sports&edit=channel")
		form.Set("document", `{heartbeatInterval: "1h", window: "120s"}`)

		response := node.send(t, http.MethodPost, "/config/channels/sports", []byte(form.Encode()),
			append([]string{"Content-Type", "application/x-www-form-urlencoded"}, headers...)...)
		if response.Code != http.StatusSeeOther {
			t.Errorf("a save with %v = %d, want %d: %s",
				headers, response.Code, http.StatusSeeOther, response.Body)
		}
		if !strings.Contains(string(node.file(t)), `"120s"`) {
			t.Errorf("a save with %v did not reach the document", headers)
		}
	}
}

// TestAFormBodyThatIsNotAFormIsAnswered400AndNot413. ParseForm fails on the size
// bound and on malformed percent-encoding alike, and answering both 413 tells an
// operator to send less when what they have to do is send something else — in
// the audit line as well as on the connection. Two bytes are not too large.
func TestAFormBodyThatIsNotAFormIsAnswered400AndNot413(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	malformed := node.send(t, http.MethodPost, "/config/channels/sports", []byte("d=%zz"),
		"Content-Type", "application/x-www-form-urlencoded", "Sec-Fetch-Site", "same-origin")
	if malformed.Code != http.StatusBadRequest {
		t.Errorf("a five-byte malformed form = %d, want %d", malformed.Code, http.StatusBadRequest)
	}

	oversized := node.send(t, http.MethodPost, "/config/channels/sports",
		[]byte("document="+strings.Repeat("x", maxChannelDocument+1)),
		"Content-Type", "application/x-www-form-urlencoded", "Sec-Fetch-Site", "same-origin")
	if oversized.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("a form past the bound = %d, want %d", oversized.Code, http.StatusRequestEntityTooLarge)
	}

	// Both are mutating attempts and both are recorded, with the status each was
	// actually answered with rather than one status for two failures.
	lines := transactionLines(node.log.String())
	if len(lines) != 2 {
		t.Fatalf("two refused attempts left %d audit lines:\n%s", len(lines), node.log)
	}
	if !strings.Contains(lines[0], "status=400") || !strings.Contains(lines[1], "status=413") {
		t.Errorf("the audit lines do not carry the two statuses:\n%s\n%s", lines[0], lines[1])
	}
}

// TestANodeWithNoWritableDocumentOffersNoFormAndSaysWhy. Every fixture in this
// package but transaction_test.go's runs with no writable document, which is an
// ordinary shape and not a failure — a document that lives only in flags, a
// read-only ConfigMap. The page has to say so where the form would have been
// rather than drawing a form whose save can only be refused.
func TestANodeWithNoWritableDocumentOffersNoFormAndSaysWhy(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, ConfigHash: "a12f9c04", Since: pageEpoch},
	})

	response := do(t, handler, http.MethodGet, "/?channel=ch-a&edit=channel", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET the edit view = %d, want %d", response.Code, http.StatusOK)
	}
	body := response.Body.String()
	if strings.Contains(body, "<textarea") {
		t.Errorf("a node with nothing it may write drew a form anyway:\n%s", body)
	}
	if !strings.Contains(body, "no configuration document it may write") {
		t.Errorf("the page does not say why there is no form:\n%s", body)
	}
}

// TestAChannelTheDocumentDoesNotDeclareIsNotEditedIntoIt. A node can perfectly
// well run a channel that reaches it from another layer of the precedence chain.
// Offering a form for it would write a second declaration into a file that never
// had one, and the operator would find their edit overridden by the layer above
// it on the next reload.
func TestAChannelTheDocumentDoesNotDeclareIsNotEditedIntoIt(t *testing.T) {
	node := newMutableNode(t, operatorDocument, config.FromFields("flags", map[string]any{
		"channels": map[string]any{"flagged": map[string]any{"window": "60s"}},
	}))

	response := node.send(t, http.MethodGet, "/?channel=flagged&edit=channel", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET the edit view = %d: %s", response.Code, response.Body)
	}
	body := response.Body.String()
	if strings.Contains(body, "<textarea") {
		t.Errorf("a channel the document does not declare was offered a form:\n%s", body)
	}
	if !strings.Contains(body, "does not declare") {
		t.Errorf("the page does not say why there is no form:\n%s", body)
	}
}

// --- the delete ------------------------------------------------------------

// TestTheDeleteAffordanceIsAFormAndNeverALink.
//
// A link that deleted a channel would be a channel deleted by a link preloader,
// a security scanner, a prefetching browser or a middle-clicked tab — every one
// of them issuing its GET with the operator's own credentials, none of them
// asking. So the assertion is over the rendered bytes: nothing on this page
// points at a mutating route with an href.
func TestTheDeleteAffordanceIsAFormAndNeverALink(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	body, form := formOf(t, node, "/?channel=sports&edit=channel")
	if strings.Contains(body, `href="/config/`) {
		t.Errorf("the page links at a mutating route:\n%s", body)
	}
	if !strings.Contains(body, `<input type="hidden" name="intent" value="delete">`) {
		t.Errorf("the delete is not a form field:\n%s", body)
	}

	form.Set("intent", "delete")
	response := node.post(t, "/config/channels/sports", form)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("the delete = %d, want %d: %s", response.Code, http.StatusSeeOther, response.Body)
	}
	// To the list, and not to the channel's detail view: the channel the
	// operator was looking at is the one they just removed.
	if got := response.Header().Get("Location"); got != "/" {
		t.Errorf("the delete redirected to %q, want the list", got)
	}
	cfg, _ := node.store.Current()
	if _, still := cfg.Channels["sports"]; still {
		t.Error("the channel is still in the generation after a delete")
	}
	if strings.Contains(string(node.file(t)), "sports") {
		t.Errorf("the channel is still in the document:\n%s", node.file(t))
	}
}

// --- prefill ---------------------------------------------------------------

// TestTheFormPrefillsFromTheDocumentAndNotFromTheEffectiveRendering is the
// property that decides whether this page can edit a template at all.
//
// Config.Effective has already merged every template into the channels that
// named it, so a form filled from it would offer a template-shaped channel with
// no template — and saving that back would give the channel its own copy of
// every field the template supplied, severing it from the template forever
// after. The document is the only source that still has a template in it.
func TestTheFormPrefillsFromTheDocumentAndNotFromTheEffectiveRendering(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	_, channel := formOf(t, node, "/?channel=news&edit=channel")
	prefilled := channel.Get("document")
	if !strings.Contains(prefilled, `template: "fast"`) {
		t.Errorf("the channel form lost the template the channel names:\n%s", prefilled)
	}
	if strings.Contains(prefilled, "heartbeatInterval") {
		t.Errorf("the channel form carries what the template supplied, which saving would sever:\n%s", prefilled)
	}
	if strings.Contains(prefilled, "segmentDuration") {
		t.Errorf("the channel form carries a built-in default the operator never wrote:\n%s", prefilled)
	}

	// And the template itself is reachable and is its own text.
	_, template := formOf(t, node, "/?channel=news&edit=template")
	if got := template.Get("document"); !strings.Contains(got, `heartbeatInterval: "1h"`) {
		t.Errorf("the template form is not the template's own declaration:\n%s", got)
	}

	// And the read-only view is where an operator finds the way in. Both links
	// are GETs onto the page itself; nothing on any reading view points at a
	// route that changes anything.
	detail := node.send(t, http.MethodGet, "/?channel=news", nil).Body.String()
	for _, want := range []string{`href="/?channel=news&amp;edit=channel"`, `href="/?channel=news&amp;edit=template"`} {
		if !strings.Contains(detail, want) {
			t.Errorf("the detail view does not offer %s:\n%s", want, detail)
		}
	}
	// The template link only where there is a template: a link to a document
	// that does not exist is a 404 an operator has to read to learn nothing.
	plain := node.send(t, http.MethodGet, "/?channel=sports", nil).Body.String()
	if strings.Contains(plain, "edit=template") {
		t.Errorf("a channel that names no template is offered a template link:\n%s", plain)
	}

	// A channel that names no template has none of its own to edit, and says so
	// rather than drawing an empty form.
	if got := node.send(t, http.MethodGet, "/?channel=sports&edit=template", nil).Code; got != http.StatusNotFound {
		t.Errorf("the template view of a channel with no template = %d, want %d", got, http.StatusNotFound)
	}
}

// TestATemplateEditedThroughTheFormReachesEveryChannelBuiltFromIt closes the
// loop the prefill test opens: the template is still a template after a save,
// which is only true because what was saved was the document and not the
// effective rendering.
func TestATemplateEditedThroughTheFormReachesEveryChannelBuiltFromIt(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	_, form := formOf(t, node, "/?channel=news&edit=template")
	form.Set("document", `{heartbeatInterval: "2h"}`)

	response := node.post(t, "/config/templates/fast", form)
	if response.Code != http.StatusSeeOther {
		t.Fatalf("the template save = %d, want %d: %s", response.Code, http.StatusSeeOther, response.Body)
	}
	// Back to the channel the operator came from, which is where the change is
	// visible.
	if got := response.Header().Get("Location"); got != "/?channel=news" {
		t.Errorf("the template save redirected to %q", got)
	}
	cfg, _ := node.store.Current()
	if got := cfg.Channels["news"].HeartbeatInterval.String(); got != "2h0m0s" {
		t.Errorf("the channel built from the template reads %s, want the edited 2h", got)
	}
	if !strings.Contains(string(node.file(t)), `"2h"`) {
		t.Errorf("the template edit is not in the document:\n%s", node.file(t))
	}
}

// --- what the rendered form must not carry ---------------------------------

// TestTheFormPagesCarryNoCredentialAndNoExternalReference is two negatives that
// hold over the form views exactly as they hold over the reading ones.
//
// The credential never reaches the page: no hidden token field, no ?token=, no
// cookie, no session. A browser reaches this UI through a proxy that sets the
// header or through a control listener with no token at all, and both of the
// runbook's two supported ways deliver the POST the same way they delivered the
// GET (docs/runbook.md §10).
//
// And nothing on the page points anywhere but at this node: no CDN, no font, no
// script, and every action a relative path.
func TestTheFormPagesCarryNoCredentialAndNoExternalReference(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	for _, target := range []string{"/?channel=news&edit=channel", "/?channel=news&edit=template"} {
		body := node.send(t, http.MethodGet, target, nil).Body.String()
		if strings.Contains(body, theToken) {
			t.Errorf("GET %s carries the control-plane token in its bytes:\n%s", target, body)
		}
		for _, forbidden := range []string{"http://", "https://", "//cdn", "<script", "token"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("GET %s carries %q:\n%s", target, forbidden, body)
			}
		}
		for _, action := range []string{`action="/config/`} {
			if !strings.Contains(body, action) {
				t.Errorf("GET %s has no form posting to a relative path:\n%s", target, body)
			}
		}
	}
}

// TestAChannelIdCarryingMarkupRendersInertInTheForm extends
// TestAServiceNameCarryingMarkupRendersInert to a context the page did not have
// until this task: a value="…" attribute and a form action, both built from a
// channel id, which is operator free text and reaches this page from a document
// rather than from a sanitising ingress.
func TestAChannelIdCarryingMarkupRendersInertInTheForm(t *testing.T) {
	const hostile = `a"><script>alert(1)</script>&x`

	// The label is written escaped because CUE's own quoting says so; what
	// reaches the page is the id above, which is the point.
	node := newMutableNode(t, `channels: {
	"a\"><script>alert(1)</script>&x": {
		heartbeatInterval: "1h"
		window:            "60s"
	}
}
`)
	body := node.send(t, http.MethodGet,
		"/?channel="+url.QueryEscape(hostile)+"&edit=channel", nil).Body.String()

	for _, live := range []string{"<script", `a"><`, `value="a"`} {
		if strings.Contains(body, live) {
			t.Errorf("the form carries %q as markup; a channel id can script this page:\n%s", live, body)
		}
	}
	// The other half: an id escaped into nothing would be a form an operator
	// cannot tell apart from another channel's.
	if !strings.Contains(body, "&lt;script&gt;") && !strings.Contains(body, "%3Cscript%3E") {
		t.Errorf("the channel id is not on the page at all, escaped or otherwise:\n%s", body)
	}
}

// TestTheEditViewDoesNotRefreshItselfAndTheReadingViewsStillDo.
//
// The meta refresh is what makes the reading views a picture of now, and it is
// what would make a form unusable: everything typed into it is gone five seconds
// later. The conditional has to fall the right way in both directions, and the
// half that is easy to break by accident is the reading half.
func TestTheEditViewDoesNotRefreshItselfAndTheReadingViewsStillDo(t *testing.T) {
	node := newMutableNode(t, operatorDocument)

	for _, refreshing := range []string{"/", "/?channel=news"} {
		if body := node.send(t, http.MethodGet, refreshing, nil).Body.String(); !strings.Contains(
			body, `<meta http-equiv="refresh"`) {
			t.Errorf("GET %s stopped refreshing itself:\n%s", refreshing, body)
		}
	}
	for _, editing := range []string{"/?channel=news&edit=channel", "/?channel=news&edit=template"} {
		if body := node.send(t, http.MethodGet, editing, nil).Body.String(); strings.Contains(
			body, `<meta http-equiv="refresh"`) {
			t.Errorf("GET %s refreshes itself, which loses everything typed into it every five seconds:\n%s",
				editing, body)
		}
	}
}

// TestTheRunningGenerationsWarningsStayOnThePageAndInTheConfig is #671. A form
// save that commits answers 303, so the warning it was applied with (#648) was
// only a log line. The node holds the running generation's warnings: the page
// shows them in a banner and GET /api/config returns them, until a generation
// applied without any — by a save or by a reload — clears both, and a reload
// applied with one sets them too.
func TestTheRunningGenerationsWarningsStayOnThePageAndInTheConfig(t *testing.T) {
	const message = "the reference file:/run/keys/door cannot be read; the next start will refuse it"
	warning := []config.FieldError{{Path: "listeners.srt.passphraseRef", Msg: message}}
	var warn []config.FieldError
	node := newMutableNode(t, operatorDocument)
	node.options.Resolve = func(*config.Config) (install, settle func(), warnings []config.FieldError,
		restart []string, err error) {
		return func() {}, func() {}, warn, nil, nil
	}
	held := func(when string, want bool) {
		t.Helper()
		page := node.send(t, http.MethodGet, "/", nil).Body.String()
		if got := strings.Contains(page, "listeners.srt.passphraseRef") && strings.Contains(page, message); got != want {
			t.Errorf("%s: the page shows the warning = %t, want %t:\n%s", when, got, want, page)
		}
		read := node.send(t, http.MethodGet, "/api/config", nil).Body.String()
		if got := strings.Contains(read, `"warnings"`) && strings.Contains(read, message); got != want {
			t.Errorf("%s: GET /api/config returns the warning = %t, want %t:\n%s", when, got, want, read)
		}
	}
	save := func(window string) {
		t.Helper()
		_, form := formOf(t, node, "/?channel=sports&edit=channel")
		form.Set("document", `{heartbeatInterval: "1h", window: "`+window+`"}`)
		if response := node.post(t, "/config/channels/sports", form); response.Code != http.StatusSeeOther {
			t.Fatalf("the form save = %d, want %d: %s", response.Code, http.StatusSeeOther, response.Body)
		}
	}

	held("at start", false)
	warn = warning
	save("120s")
	held("after a save applied with a warning", true)
	// Neither a refused transaction nor a dry run applies a generation, so
	// neither moves what the running one was applied with, even when the
	// resolve they ran has no warning to give.
	warn = nil
	if refused := node.send(t, http.MethodPut, "/api/config/channels/sports",
		[]byte(`{heartbeatInterval: "0s"}`), "If-Match", node.etag(t)); refused.Code != http.StatusUnprocessableEntity {
		t.Fatalf("the refused PUT = %d, want %d: %s", refused.Code, http.StatusUnprocessableEntity, refused.Body)
	}
	held("after a refused PUT", true)
	if dry := node.send(t, http.MethodPost, "/api/config/validate", node.file(t)); dry.Code != http.StatusOK {
		t.Fatalf("the dry run = %d, want %d: %s", dry.Code, http.StatusOK, dry.Body)
	}
	held("after a dry run with no warning", true)
	save("90s")
	held("after a save applied without any", false)

	node.plane(t).Reload(func(adopt func(*config.Document, error)) ([]config.FieldError, []string) {
		next, err := config.Load(node.sources...)
		if err != nil {
			t.Fatalf("the reload did not load the document: %v", err)
		}
		node.store.Swap(next)
		adopt(config.OpenDocument(node.sources...))
		return warning, nil
	})
	held("after a reload applied with a warning", true)
	node.reload(t)
	held("after a reload applied without any", false)
}

// --- secrets ---------------------------------------------------------------

// TestARefusedSaveNeverEchoesALiteralSecret is what #144's acceptance criterion
// asked for and could not have until m3-contribution moved.
//
// 144.md asked for "a form field in a #SecretRef position" and for a test that
// submits a literal and asserts the 422's rendered body does not contain it.
// There was no such position: the schema's #SecretRef positions were
// listeners.*.auth.tokenRef, listeners.*.tls.keyRef and node.database.dsn, none
// of them inside the four definitions these two forms reach — #ChannelConfig,
// #ChannelTemplate, #Input and #Track. This test therefore asserted the stronger
// property that *was* available, that the forms could not carry a secret at all,
// and said in so many words what would have to happen if that stopped being
// true: "the first channel-scoped credential, an SRT passphrase — this test fails
// on the commit that adds it, and whoever adds it has to give the re-render a
// redaction rule before the form can carry the field."
//
// #155 added exactly that. #Address now carries an SRT input's passphraseRef and
// an eRTMP input's streamKeyRef, so input.cue declares two #SecretRef positions
// inside a document this form edits, and the grep this test used to be went red
// on that commit. The redaction rule is form.go's redactSecrets, and this is the
// assertion #144 wrote down.
//
// The property is narrow on purpose. A *reference* comes back untouched, because
// it is not a secret and losing it would be losing the operator's work; only a
// literal is replaced, and a literal in that position is by construction the
// mistake the refusal is about.
func TestARefusedSaveNeverEchoesALiteralSecret(t *testing.T) {
	// The positions these forms can reach, so the test fails if the schema
	// grows one this rule was not told about.
	source, err := os.ReadFile("../config/schema/input.cue")
	if err != nil {
		t.Fatalf("reading the schema: %v", err)
	}
	for _, position := range []string{"passphraseRef?: #SecretRef", "streamKeyRef?: #SecretRef"} {
		if !bytes.Contains(source, []byte(position)) {
			t.Errorf("input.cue no longer declares %q; if a #SecretRef position moved, "+
				"redactSecrets in form.go has to move with it", position)
		}
	}

	const literal = "a-real-srt-passphrase-nobody-should-see"
	node := newMutableNode(t, operatorDocument)
	before := node.file(t)
	_, form := formOf(t, node, "/?channel=sports&edit=channel")
	// A whole channel declaration whose one fault is the pasted credential, so
	// the refusal is the #SecretRef one and the re-render is the path under
	// test.
	form.Set("document", `{inputs: main: {`+
		`address: {transport: "srt", mode: "listener", streamid: "sports", `+
		`passphraseRef: "`+literal+`"}, `+
		`tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]}}`)

	response := node.post(t, "/config/channels/sports", form)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a pasted credential = %d, want %d: %s",
			response.Code, http.StatusUnprocessableEntity, response.Body)
	}
	if body := response.Body.String(); strings.Contains(body, literal) {
		t.Fatalf("the re-rendered form echoes the pasted credential:\n%s", body)
	}
	if body := response.Body.String(); !strings.Contains(body, "redacted") {
		t.Errorf("the re-render dropped the field rather than redacting it, so the operator "+
			"cannot see which line to correct:\n%s", body)
	}
	if after := node.file(t); !bytes.Equal(before, after) {
		t.Error("a refused save wrote to the document")
	}
}

// TestARefusedSaveEchoesNoPartOfAnUnquotedSecret is #670: an unquoted paste
// whose own punctuation ends a CUE value early — , } ) ] or // — was redacted
// up to that character and the rest of it re-rendered, and the loader's
// syntax error quoted the next piece. Neither the re-rendered form nor its
// error list carries any part of it, and the lines around it survive.
func TestARefusedSaveEchoesNoPartOfAnUnquotedSecret(t *testing.T) {
	const tail = "Sup3rS3cretTail"
	for _, cut := range []string{",", "}", ")", "]", "//", "!"} {
		t.Run(cut, func(t *testing.T) {
			node := newMutableNode(t, operatorDocument)
			_, form := formOf(t, node, "/?channel=sports&edit=channel")
			form.Set("document", "{inputs: main: {\n"+
				"\taddress: {transport: \"srt\", mode: \"listener\", streamid: \"keep-this-streamid\"\n"+
				"\t\tpassphraseRef: ab"+cut+tail+"\n"+
				"\t}\n"+
				"\ttracks: [{name: \"keep-this-track\", kind: \"video\", bandwidth: 6000000}]\n"+
				"}}")

			response := node.post(t, "/config/channels/sports", form)
			if response.Code != http.StatusUnprocessableEntity {
				t.Fatalf("an unquoted paste = %d, want %d: %s",
					response.Code, http.StatusUnprocessableEntity, response.Body)
			}
			body := response.Body.String()
			if strings.Contains(body, tail) {
				t.Errorf("the refusal echoes part of the pasted credential:\n%s", body)
			}
			for _, want := range []string{"redacted", "keep-this-streamid", "keep-this-track"} {
				if !strings.Contains(body, want) {
					t.Errorf("the refusal lost %q:\n%s", want, body)
				}
			}
			// "!" does not end a CUE value, so nothing past the value was
			// removed and nothing has to be said about it.
			lineCut := cut != "!"
			if got := strings.Contains(body, "redacted to the end of the line"); got != lineCut {
				t.Errorf("the placeholder says the rest of the line was removed = %t, want %t:\n%s", got, lineCut, body)
			}
			if got := strings.Contains(body, "Part of what you submitted is not shown"); got != lineCut {
				t.Errorf("the page tells the operator the line was cut = %t, want %t:\n%s", got, lineCut, body)
			}
		})
	}
}

// TestALineCutWithASecretIsSaidToBeCut is #670's cost stated: a value cut to
// the end of its line takes the fields after it on that line with it. The
// page says so, and the placeholder that stands for the line says so too.
func TestALineCutWithASecretIsSaidToBeCut(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	_, form := formOf(t, node, "/?channel=sports&edit=channel")
	form.Set("document", "{inputs: main: {\n"+
		"\taddress: {transport: \"srt\", mode: \"listener\", streamid: \"sports\", passphraseRef: abc, latency: \"200ms\"}\n"+
		"\ttracks: [{name: \"v1080\", kind: \"video\", bandwidth: 6000000}]\n"+
		"}}")
	refused := node.post(t, "/config/channels/sports", form)
	if refused.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a pasted secret = %d, want %d: %s", refused.Code, http.StatusUnprocessableEntity, refused.Body)
	}
	body := refused.Body.String()
	if !strings.Contains(body, "Part of what you submitted is not shown") ||
		!strings.Contains(body, "redacted to the end of the line") {
		t.Fatalf("the page does not say the line holding latency was cut:\n%s", body)
	}
	shown := unescape(between(t, body,
		`<textarea name="document" rows="20" spellcheck="false" autocomplete="off">`, `</textarea>`))
	if !strings.Contains(shown, `streamid: "sports", passphraseRef: ‹redacted to the end of the line`) ||
		!strings.Contains(shown, "v1080") {
		t.Errorf("the form does not mark the cut line in place, or lost the line after it:\n%s", shown)
	}
}

// A reference is not a secret and comes back untouched: losing it would be
// losing the operator's work, and every other field of the document has to
// survive a refusal too.
func TestARefusedSaveKeepsASecretReferenceAndEverythingElse(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	_, form := formOf(t, node, "/?channel=sports&edit=channel")
	// heartbeatInterval is the fault; the reference and the streamid are the
	// work that must survive it.
	form.Set("document", `{heartbeatInterval: "0s", inputs: main: {`+
		`address: {transport: "srt", mode: "listener", streamid: "keep-this-streamid", `+
		`passphraseRef: {env: "KEEP_THIS_REFERENCE"}}, `+
		`tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]}}`)

	response := node.post(t, "/config/channels/sports", form)
	if response.Code == http.StatusSeeOther {
		t.Fatal("the document was accepted; this test needs a refusal")
	}
	body := response.Body.String()
	for _, want := range []string{"KEEP_THIS_REFERENCE", "keep-this-streamid"} {
		if !strings.Contains(body, want) {
			t.Errorf("a refusal lost %q, which is the operator's work:\n%s", want, body)
		}
	}
	if strings.Contains(body, "redacted") {
		t.Errorf("a #SecretRef given as a reference was redacted:\n%s", body)
	}
}

// The unit the two tests above exercise through HTTP, at its own level: which
// shapes are replaced and which are not.
func TestRedactSecretsReplacesOnlyALiteralInASecretPosition(t *testing.T) {
	for _, each := range []struct {
		name     string
		document string
		keep     []string
		gone     []string
	}{
		{
			name:     "a literal passphrase",
			document: `{passphraseRef: "hunter2"}`,
			gone:     []string{"hunter2"},
		},
		{
			name:     "a literal stream key with escapes in it",
			document: `{streamKeyRef: "live\"key\\9f3"}`,
			gone:     []string{"9f3"},
		},
		{
			name:     "spacing an operator might use",
			document: `{tokenRef :   "a-token"}`,
			gone:     []string{"a-token"},
		},
		{
			name:     "a reference",
			document: `{passphraseRef: {env: "SRT_PASSPHRASE"}}`,
			keep:     []string{"SRT_PASSPHRASE"},
		},
		{
			name:     "a field that only looks like one",
			document: `{name: "passphraseRefreshInterval", note: "passphraseRef is elsewhere"}`,
			keep:     []string{"passphraseRefreshInterval", "passphraseRef is elsewhere"},
		},
		{
			name:     "everything else",
			document: `{heartbeatInterval: "2s", inputs: main: address: streamid: "sports"}`,
			keep:     []string{`"2s"`, `"sports"`},
		},
	} {
		t.Run(each.name, func(t *testing.T) {
			got := redactSecrets(each.document)
			for _, want := range each.keep {
				if !strings.Contains(got, want) {
					t.Errorf("redactSecrets dropped %q: %s", want, got)
				}
			}
			for _, want := range each.gone {
				if strings.Contains(got, want) {
					t.Errorf("redactSecrets kept %q: %s", want, got)
				}
			}
		})
	}
	if got := redactSecrets(""); got != "" {
		t.Errorf("redactSecrets(\"\") = %q", got)
	}

	// #575: by position, whatever CUE spelling the value takes. Every secret
	// field, every string form, and a value pasted where a reference's name or
	// path goes; and the two references that are what they claim to be.
	const secret = "s3cr3t-value"
	shapes := map[string]string{
		"double-quoted":           `"` + secret + `"`,
		"raw":                     `#"` + secret + `"#`,
		"bytes":                   `'` + secret + `'`,
		"multi-line":              "\"\"\"\n\t\t" + secret + "\n\t\t\"\"\"",
		"interpolated":            `"` + secret + `\(1 + (2))-tail"`,
		"pasted into env":         `{env: "` + secret + `"}`,
		"pasted into file":        `{file: "` + secret + `"}`,
		"pasted into env, inline": `env: "` + secret + `"`,
		"beside a valid env":      `{env: "SRT_KEY", other: "` + secret + `"}`,
	}
	references := []string{`{env: "SRT_PASSPHRASE"}`, `{file: "/run/secrets/srt"}`, `env: "SRT_PASSPHRASE"`}
	for field := range secretFields() {
		for shape, value := range shapes {
			document := "{\n\t" + field + ": " + value + "\n\tafter: \"kept\"\n}"
			got := redactSecrets(document)
			if strings.Contains(got, secret) || strings.Contains(got, "tail") {
				t.Errorf("%s, %s: the secret came back:\n%s", field, shape, got)
			}
			if !strings.Contains(got, `after: "kept"`) {
				t.Errorf("%s, %s: the field after the secret was lost:\n%s", field, shape, got)
			}
		}
		for _, reference := range references {
			document := "{" + field + ": " + reference + "}"
			if got := redactSecrets(document); got != document {
				t.Errorf("%s: a valid reference was changed: %s -> %s", field, document, got)
			}
		}
	}
}

// TestEverySecretRefPositionIsRedactedByTheForm is #672: the form's redaction
// is held to the compiled schema's own #SecretRef positions, the walk the
// loader's redaction and the composition root's live rule are held to, so a
// #SecretRef added under a new field name is redacted by a refused form too.
func TestEverySecretRefPositionIsRedactedByTheForm(t *testing.T) {
	const secret = "Sup3rS3cretValue"
	positions := config.SecretRefPositions()
	if len(positions) == 0 {
		t.Fatal("the schema walk found no #SecretRef position, so this guard is guarding nothing")
	}
	for _, position := range positions {
		field := position[strings.LastIndex(position, ".")+1:]
		if got := redactSecrets("{" + field + `: "` + secret + `"}`); strings.Contains(got, secret) {
			t.Errorf("#SecretRef position %s: a refused form echoes a literal %s: %s", position, field, got)
		}
	}
}

// The half that is not about secrets: whatever an operator types is validated by
// the same config.Load the API's transaction runs, so a field the schema does
// not have is refused whole rather than written.
func TestAFieldTheSchemaDoesNotHaveIsRefusedWhole(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	before := node.file(t)
	_, form := formOf(t, node, "/?channel=sports&edit=channel")
	form.Set("document", `{heartbeatInterval: "1h", window: "60s", tokenRef: "a-literal-credential"}`)

	response := node.post(t, "/config/channels/sports", form)
	if response.Code != http.StatusUnprocessableEntity {
		t.Fatalf("a field the channel schema does not have = %d, want %d: %s",
			response.Code, http.StatusUnprocessableEntity, response.Body)
	}
	if after := node.file(t); !bytes.Equal(before, after) {
		t.Error("a refused save wrote to the document")
	}
}
