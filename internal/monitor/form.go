package monitor

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"cuelang.org/go/cue/literal"
	"cuelang.org/go/cue/scanner"
	"cuelang.org/go/cue/token"
	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// MON-3's second half: the operator page can edit a channel and the template it
// was built from.
//
// Everything here is an adapter. The two handlers below decode a form and call
// Transactions.Apply — the same function the five /api routes call — so there is
// one staging path, one write, one reconcile and one audit line for both
// surfaces (AD-5, transaction.go).
//
// What submit does that handler.go's transact does not is what a browser needs
// and an API client does not: it reads a form rather than a body, it reads the
// intent out of that form, it answers a success with a redirect, and it answers
// a refusal by drawing the form again. What it does not do is the list that
// matters — it stages nothing, writes nothing, validates nothing, converges
// nothing and logs nothing. Every one of those is behind the one Apply call.
//
// Three decisions are load-bearing and none of them is style.
//
// **The forms post to page routes, not to /api.** An HTML form can issue GET and
// POST and nothing else, and this page has no script to issue the rest with
// (ui/ui.go). The alternative was a hidden _method field dispatched in front of
// the API routes, which would have put a second dispatch in front of exactly
// what auth_test.go's route-tree walk can see — the walk would have proved the
// guard over one POST while five verbs travelled inside it. So the page keeps
// its own prefix and the walk sees two POSTs it can drive (AD-5).
//
// **The delete affordance is a form and never a link.** A browser that prefetches
// a link — a preloader, a scanner, a middle-clicked tab — issues its GET with
// the operator's own credentials, and a GET that deleted a channel would be a
// channel deleted by a mouse hovering over it. The delete posts, and it posts
// with the same If-Match every other edit carries.
//
// **The edit view does not carry the meta refresh.** The page reloads itself
// every five seconds (ui.Refresh), which on a form means everything the operator
// has typed is gone five seconds after they start typing. page.html makes the
// refresh conditional rather than growing a second template set, and a
// successful save answers 303 rather than rendering: rendering the result would
// hand the browser a page whose own refresh would then GET a route that has no
// GET handler, and every successful save would turn into a 405 the operator sees
// instead of their channel.

// editParameter turns the channel detail view into an edit view, and says which
// of the two documents is being edited: the channel itself, or the template it
// names.
//
// A template is reached through a channel rather than through a listing of its
// own because that is what a template is to this node: the layer underneath the
// channels that named it. A template no channel names changes nothing this node
// runs, and the page is about what this node runs.
const editParameter = "edit"

// editForm is the edit view: one textarea holding the operator's own CUE, the
// precondition it is pinned against, and whatever the last attempt was refused
// with.
//
// The body is CUE text and not a field per schema key, and that is the same
// decision StageChannel made one layer down (config/document.go): what is being
// edited is the operator's declaration, comments and inheritance included, and a
// form of typed inputs would have to render every field the schema has — so a
// channel built from a template would come back carrying its own copy of
// everything the template supplied, and saving it would sever the link. The
// bytes in the textarea are the bytes PUT /api/config/channels/{id} takes, which
// is what makes this an adapter and lets the two surfaces be compared by
// submitting the same body to both.
type editForm struct {
	// Section is the form's own route segment — "channels" or "templates" — and
	// the section of the document it edits. The two are one word on purpose.
	Section string

	// ID is the channel id or template name in the POST's path.
	ID string

	// Channel is the channel the operator navigated from, for the link back.
	// For a channel form it is ID; for a template form it is the channel that
	// named the template.
	Channel string

	// Document is what the textarea holds: the declaration as the document has
	// it, or — after a refusal — what the operator submitted, so a rejected save
	// does not cost them their typing.
	Document string

	// IfMatch is the current entity tag, in a hidden field.
	//
	// It is also this form's CSRF defence, and it is the one that costs nothing.
	// The supported deployment authenticates the human at a proxy that sets
	// Authorization on the way through (docs/runbook.md §10), so that proxy's
	// own session cookie is ambient and a cross-site POST from the operator's
	// browser arrives with the bearer header on it, exactly like a real one.
	// What such a request cannot carry is this value: an attacker who cannot
	// read the page cannot know the tag, and Apply refuses every transaction
	// whose precondition is absent or stale. Sec-Fetch-Site is checked too, in
	// submit, as the second lock rather than the first.
	IfMatch string

	// Cut is whether Document lost more than a value to redaction: an unquoted
	// secret's line, removed to its end with it (redactedLine, #670). The form
	// says so above the textarea, so the operator re-enters the line rather
	// than saving a document shorter than the one they wrote.
	Cut bool

	// Current is the declaration as the node holds it now, rendered only when a
	// transaction lost a race — so an operator who was refused on the
	// precondition can see what moved underneath them without leaving the form.
	Current string

	// Errors are config.Load's own, in the shape the API answers with: one entry
	// per offending path. Rendered beside the form rather than instead of it.
	Errors []config.FieldError

	// Refusal is the sentence for a refusal with no field to point at, and is
	// also what stands where the form would have been when there is nothing to
	// edit: no writable document on this node, or a channel this file does not
	// declare.
	Refusal string

	// Editable is whether there is a form at all. False renders Refusal and no
	// textarea, because a form whose save can only be refused is worse than a
	// sentence saying why.
	Editable bool

	// Status is the HTTP status this render is being answered with, shown to the
	// operator because it is the vocabulary their other tools use — the same
	// argument previewState carries a code.
	Status int
}

// form builds the edit view for a GET that asked for one, or nil when the query
// named something this page does not edit.
func (h *controlHandler) form(which string, channel *channelState) *editForm {
	action, id := PutChannel, channel.ID
	if which == "template" {
		cfg, _ := h.store.Current()
		action, id = PutTemplate, cfg.Channels[api.ChannelID(channel.ID)].Template
		if id == "" {
			return nil
		}
	} else if which != "channel" {
		return nil
	}

	edit := &editForm{Section: sectionOf(action), ID: id, Channel: channel.ID, Status: http.StatusOK}
	// A second reading of the store than the snapshot's, and deliberately so:
	// what this field has to carry is the tag a save will be pinned against,
	// which is the current one. A tag that went stale between this render and
	// the save is the case If-Match exists for and is answered with a 412 that
	// says what moved.
	cfg, generation := h.store.Current()
	edit.IfMatch = cfg.ETag(generation)

	body, refusal := h.transactions.Declared(action, id)
	if refusal != "" {
		edit.Refusal = refusal
		return edit
	}
	edit.Document, edit.Editable = string(body), true
	return edit
}

// saveChannel and saveTemplate are POST /config/channels/{id} and
// POST /config/templates/{id}: a form decode and a call to the one transaction.
func (h *controlHandler) saveChannel(w http.ResponseWriter, r *http.Request) {
	h.submit(w, r, PutChannel, DeleteChannel)
}

func (h *controlHandler) saveTemplate(w http.ResponseWriter, r *http.Request) {
	h.submit(w, r, PutTemplate, DeleteTemplate)
}

// submit decodes one form and renders whatever Apply answers.
//
// The two intents are one route because they are one form's two buttons and one
// transaction's two actions; an empty intent is the save, which is what makes
// auth_test.go's route walk harmless here for the reason it is harmless on the
// API routes. The walk posts an empty body against every registered route with a
// valid token, so this handler builds a put of nothing with no If-Match — and
// Apply refuses that on the precondition before it stages anything (428, which
// is not 401, so the walk passes and the document is untouched).
func (h *controlHandler) submit(w http.ResponseWriter, r *http.Request, put, remove TransactionAction) {
	request := TransactionRequest{
		Action: put,
		ID:     chi.URLParam(r, "id"),
		Actor:  h.auth.TokenName(),
		Method: r.Method,
		Route:  chi.RouteContext(r.Context()).RoutePattern(),
	}

	// The same bound the API's per-member routes are under: a channel is not a
	// document. ParseForm reads the body through it, so an oversized form is
	// refused rather than read.
	r.Body = http.MaxBytesReader(w, r.Body, maxChannelDocument)
	if err := r.ParseForm(); err != nil {
		// Two failures, two answers. ParseForm fails on the bound above *and* on
		// a body that is not a form at all — `d=%zz` is two bytes and malformed
		// percent-encoding — and answering both 413 tells an operator to send
		// less when what they have to do is send something else. The status also
		// reaches the audit line, so the wrong one is recorded as well as
		// returned. This is the shape #143 corrected once already: a status
		// chosen by where the failure happened rather than by what failed.
		//
		// Both go through Refuse rather than being answered here, so a mutating
		// attempt that never became a transaction still leaves the one audit line
		// every other one leaves (transaction.go).
		status, refusal := http.StatusBadRequest, "the submitted form could not be read: "+err.Error()
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
			refusal = "the submitted form is larger than this route accepts: " + err.Error()
		}
		h.refused(w, r, put, h.transactions.Refuse(r.Context(), request, status, refusal))
		return
	}
	if refusal := crossSite(r); refusal != "" {
		h.refused(w, r, put, h.transactions.Refuse(r.Context(), request, http.StatusForbidden, refusal))
		return
	}

	request.IfMatch = r.PostForm.Get("if_match")
	if r.PostForm.Get("intent") == "delete" {
		request.Action = remove
	} else {
		request.Document = []byte(r.PostForm.Get("document"))
	}

	result := h.transactions.Apply(r.Context(), request)
	if result.Status != http.StatusOK {
		h.refused(w, r, put, result)
		return
	}

	// 303 and not 200: a rendered result would carry the shared shell's meta
	// refresh, whose next GET lands on a route with no GET handler. The redirect
	// also makes a browser reload a re-read rather than a re-submission.
	//
	// A delete returns to the list, because the channel the operator was looking
	// at is the one they just removed and its detail view would 404. A template
	// save returns to the channel the operator came from, which is where the
	// change they just made is visible.
	target := "/"
	if request.Action != remove {
		if from := r.PostForm.Get("channel"); from != "" {
			target = "/?" + previewChannelParameter + "=" + url.QueryEscape(from)
		}
	}
	w.Header().Set("Location", target)
	w.WriteHeader(http.StatusSeeOther)
}

// refused re-renders the form the operator submitted, with what they typed still
// in it and the refusal beside it, under the status the transaction answered
// with — 422 for a document that did not validate, 428 or 412 for a
// precondition, 404 for a member that is not there, 409 for a file edited behind
// this node's back, 503 for a node with nothing it may write.
//
// Not a redirect, and not a 200. A redirect would lose the operator's text,
// which is the one thing a refusal must not cost them; a 200 would tell every
// tool between here and the browser that the edit was applied.
func (h *controlHandler) refused(
	w http.ResponseWriter, r *http.Request, put TransactionAction, result TransactionResult,
) {
	id := chi.URLParam(r, "id")
	edit := &editForm{
		Section:  sectionOf(put),
		ID:       id,
		Channel:  r.PostForm.Get("channel"),
		Document: redactSecrets(r.PostForm.Get("document")),
		IfMatch:  result.ETag,
		Errors:   result.Errors,
		Refusal:  result.Refusal,
		Editable: true,
		Status:   result.Status,
	}
	edit.Cut = strings.Contains(edit.Document, redactedLine)
	// What the node holds now, for a refusal the operator has to reconcile
	// against rather than merely correct. Declared is the read direction of the
	// same document the transaction just refused to write.
	if result.Status == http.StatusPreconditionFailed || result.Status == http.StatusPreconditionRequired ||
		result.Status == http.StatusConflict {
		if current, refusal := h.transactions.Declared(put, id); refusal == "" {
			edit.Current = redactSecrets(string(current))
		}
	}
	if result.Status == http.StatusServiceUnavailable {
		edit.Editable = false
	}
	h.render(w, r, pageData{Snapshot: h.snapshot(), Edit: edit}, result.Status)
}

// secretFields are the schema's #SecretRef positions, by field name: the last
// element of each config.SecretRefPositions, the walk of the compiled schema the
// loader's own redaction is held to, so a #SecretRef added under a new name is
// redacted here without this list being told (#672).
//
// It is a match on the *field name* and not on the value, because the value is
// by construction unrecognisable: a pasted credential is an arbitrary string. The
// two that these forms can actually reach are passphraseRef and streamKeyRef — an
// SRT input's pre-shared key and an eRTMP input's stream key, which
// m3-contribution put inside #Input and so inside the two documents this form
// edits. The others are listener- and node-scoped and unreachable from here;
// they are matched anyway, because a redaction rule that only covered today's
// reachable set would be a rule that silently stopped covering when a schema
// moved.
var secretFields = sync.OnceValue(func() map[string]bool {
	fields := map[string]bool{}
	for _, position := range config.SecretRefPositions() {
		fields[position[strings.LastIndex(position, ".")+1:]] = true
	}
	return fields
})

// redactedSecret is what a value is replaced by. It is deliberately not
// valid-looking: an operator who sees it has to retype the field as a reference,
// which is the correction the refusal is asking for.
const redactedSecret = `"«redacted: give a secret by reference, not as a literal»"`

// redactedLine is what an unquoted value is replaced by when the rest of its
// line went with it (#670): whatever followed it there may be the secret's
// tail. It is unquoted and not CUE, so a document still holding it is refused
// rather than saved without the fields the line held, and refused tells the
// operator beside the form (editForm.Cut).
const redactedLine = "‹redacted to the end of the line: it may hold the secret. Re-enter this line's " +
	"other fields, and the secret by reference›"

// redactSecrets replaces the value of every #SecretRef field that is not a
// reference with a placeholder.
//
// It exists because of what refused does above: a refused save re-renders the
// document the operator submitted, with what they typed still in it, and that is
// the one thing a refusal must not cost them. The moment #Input gained a
// #SecretRef position, that promise and OPS-5 became opposite promises about the
// same bytes — a pasted passphrase would be echoed into the response body, the
// browser's history and anything between them.
//
// So the text comes back and the value does not. It goes by position rather than
// by the shape of a literal, because CUE spells a string five ways — quoted, raw
// #"…"#, bytes '…', multi-line """…""", interpolated — and a rule that knew one
// of them echoed the other four (#575). A field's whole value is replaced, unless
// it is written as a reference, {env: …} or {file: …}. Then each value in it is
// replaced unless it passes its branch's pattern (config.IsSecretReference): a
// valid reference is untouched, because it is not a secret and losing it would
// be losing the operator's work, and a value that fails the pattern is as likely
// to be the pasted credential as a literal is (#507).
//
// It is applied on the refusal path and not on the accepted one, because an
// accepted save answers 303 and renders no document at all, and applying it to a
// document on the way *in* would write the placeholder to the file.
func redactSecrets(document string) string {
	tokens := cueTokens(document)
	var out strings.Builder
	last := 0
	replace := func(t cueToken) {
		out.WriteString(document[last:t.start])
		out.WriteString(redactedSecret)
		last = t.end
	}
	for i := 0; i < len(tokens); i++ {
		value, ok := fieldValue(tokens, i)
		if !ok || tokens[i].start < last || !secretFields()[labelName(tokens[i])] {
			continue
		}
		end := valueEnd(tokens, value)
		i = end - 1
		if value == end {
			continue
		}
		if !isReference(tokens, value) {
			// A value written without a quote or a bracket is ended by
			// whatever CUE ends one with, and a pasted credential's own , } )
			// ] or // ends it partway: the rest of its line is the rest of the
			// paste (#670).
			// When that removes more than the value, the placeholder says so
			// and is not CUE, so the shortened line cannot be saved as it is.
			stop := tokens[end-1].end
			if first := tokens[value].tok; first != token.STRING && first != token.LBRACK && first != token.LPAREN {
				line := tokens[value].start + strings.IndexByte(document[tokens[value].start:]+"\n", '\n')
				if line > stop && strings.TrimSpace(document[stop:line]) != "" {
					out.WriteString(document[last:tokens[value].start])
					out.WriteString(redactedLine)
					last = line
					continue
				}
			}
			replace(cueToken{start: tokens[value].start, end: stop})
			continue
		}
		for k := value; k < end; k++ {
			switch t := tokens[k]; {
			case !isLiteral(t.tok):
			case k+1 < end && tokens[k+1].tok == token.COLON:
				// A label. A quoted one other than the two a reference has is
				// as arbitrary as a value.
				if name := labelName(t); t.tok == token.STRING && name != "env" && name != "file" {
					replace(t)
				}
			case k >= 2 && tokens[k-1].tok == token.COLON && t.tok == token.STRING &&
				config.IsSecretReference(labelName(tokens[k-2]), unquoted(t.lit)):
			default:
				replace(t)
			}
		}
	}
	out.WriteString(document[last:])
	return out.String()
}

// cueToken is one token of an operator's document, with its byte span. An
// interpolated string is one token, of kind STRING, spanning all of it.
type cueToken struct {
	tok        token.Token
	lit        string
	start, end int
}

// cueTokens tokenizes document the way the loader will, and tolerates what the
// loader will refuse: the document being redacted is the one a refusal is about.
func cueTokens(document string) []cueToken {
	src := []byte(document)
	var s scanner.Scanner
	s.Init(token.NewFile("", 0, len(src)), src, nil, 0)
	var tokens []cueToken
	// open counts the parentheses open in each interpolation being read,
	// innermost last, the \( that opened it included: the scanner returns that
	// one as a token of its own, and the ) that closes it is where the string
	// resumes. start is where the outermost one began.
	var open []int
	start := 0
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			if len(open) > 0 {
				tokens = append(tokens, cueToken{token.STRING, document[start:], start, len(document)})
			}
			return tokens
		}
		offset := pos.Offset()
		switch {
		case tok == token.INTERPOLATION:
			if len(open) == 0 {
				start = offset
			}
			open = append(open, 0)
			continue
		case len(open) > 0 && tok == token.LPAREN:
			open[len(open)-1]++
			continue
		case len(open) > 0 && tok == token.RPAREN && open[len(open)-1] > 1:
			open[len(open)-1]--
			continue
		case len(open) > 0 && tok == token.RPAREN:
			open[len(open)-1] = 0
			segment := s.ResumeInterpolation()
			if !strings.HasSuffix(segment, "(") {
				open = open[:len(open)-1]
			}
			if len(open) == 0 {
				end := min(offset+len(segment), len(document))
				tokens = append(tokens, cueToken{token.STRING, document[start:end], start, end})
			}
			continue
		case len(open) > 0:
			continue
		}
		end := offset + len(lit)
		if lit == "" {
			end = offset + len(tok.String())
		}
		tokens = append(tokens, cueToken{tok, lit, offset, min(end, len(document))})
	}
}

// fieldValue reports whether tokens[i] is a field's label, and where its value
// begins: past the colon, and past a ? or ! marker before it.
func fieldValue(tokens []cueToken, i int) (int, bool) {
	if t := tokens[i].tok; t != token.IDENT && t != token.STRING {
		return 0, false
	}
	j := i + 1
	if j < len(tokens) && (tokens[j].tok == token.OPTION || tokens[j].tok == token.NOT) {
		j++
	}
	if j >= len(tokens) || tokens[j].tok != token.COLON {
		return 0, false
	}
	return j + 1, true
}

// valueEnd is the index one past a field value starting at tokens[value]: the
// comma or closing bracket that ends it at its own depth.
func valueEnd(tokens []cueToken, value int) int {
	depth := 0
	for k := value; k < len(tokens); k++ {
		switch tokens[k].tok {
		case token.LBRACE, token.LBRACK, token.LPAREN:
			depth++
		case token.RBRACE, token.RBRACK, token.RPAREN:
			if depth == 0 {
				return k
			}
			depth--
		case token.COMMA:
			if depth == 0 {
				return k
			}
		}
	}
	return len(tokens)
}

// isReference reports whether the value at tokens[value] is written as a
// #SecretRef reference: a struct, or env: or file: given directly.
func isReference(tokens []cueToken, value int) bool {
	if tokens[value].tok == token.LBRACE {
		return true
	}
	_, ok := fieldValue(tokens, value)
	name := labelName(tokens[value])
	return ok && (name == "env" || name == "file")
}

// isLiteral reports whether a token can carry a value an operator typed: a
// string, a number, or a bare identifier.
func isLiteral(tok token.Token) bool {
	return tok == token.STRING || tok == token.INT || tok == token.FLOAT || tok == token.IDENT
}

// labelName is a label's name, quoted or not.
func labelName(t cueToken) string {
	if t.tok == token.STRING {
		return unquoted(t.lit)
	}
	return t.lit
}

// unquoted is a string token's value, or "" for one that does not unquote.
func unquoted(lit string) string {
	value, err := literal.Unquote(lit)
	if err != nil {
		return ""
	}
	return value
}

// crossSite is the second lock on this form, and it is deliberately the second
// one: the hidden If-Match is the defence that holds, because a cross-site
// poster cannot know the current entity tag and Apply refuses every transaction
// without a matching one. This catches the same request one step earlier and
// with a sentence an operator can read.
//
// It is Sec-Fetch-Site and nothing else, and the header it deliberately does not
// consult is Origin.
//
// Comparing Origin's host against r.Host is the textbook check and it is wrong
// *here*, because r.Host is not this node's identity in the deployment the
// runbook supports (§10): a proxy authenticates the human and forwards upstream,
// and rewriting Host to the upstream address is nginx's proxy_pass default. So
// the browser sends Origin: https://operator.example while this node reads Host:
// 127.0.0.1:8080, the two differ for every legitimate save, and the check refuses
// the one deployment it exists to protect. This node has no configured public
// origin to compare against instead — adding one would be a new configuration
// field for a lock that is already the second one.
//
// Sec-Fetch-Site has no such problem: the browser computes it from the two
// origins itself and this node only reads the verdict, so a proxy in the middle
// cannot make it lie. A script cannot set it either — it is a forbidden header
// name. Absent is fail-open, which is the only honest reading: a browser old
// enough not to send it is not an attacker, curl does not send it at all, and a
// request that is genuinely cross-site is refused by the precondition it cannot
// carry. same-site is refused beside cross-site, because a sibling host under one
// parent domain is exactly the origin a CSRF comes from.
func crossSite(r *http.Request) string {
	switch site := r.Header.Get("Sec-Fetch-Site"); site {
	case "", "same-origin", "none":
		return ""
	case "same-site", "cross-site":
		return "this form was posted " + site + "; the operator page accepts its own forms only"
	default:
		// Never echoed. Every value above is one the browser chose from a fixed
		// vocabulary; anything else was written by hand, and it would be written
		// into this node's audit line and its rendered page.
		return "this form carried a Sec-Fetch-Site this node does not recognise; " +
			"the operator page accepts its own forms only"
	}
}

// sectionOf is the one mapping between a transaction and the route segment the
// form's action attribute names, and it is one direction because the handler
// already holds the action: a refusal is rendered from the action its route was
// registered with rather than from the route pattern read back out of the
// request, which would be a second spelling of the same pair and a second chance
// to disagree with it.
func sectionOf(action TransactionAction) string {
	if action == PutTemplate || action == DeleteTemplate {
		return "templates"
	}
	return "channels"
}
