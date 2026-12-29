package monitor

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
)

// /readyz on a node with a token configured (dev-798): a probe is never refused
// and gets the status and one bare word, the reason naming channels goes only
// to the token, and a wrong token is treated as no token and logged.

// TestReadyzAnswersItsStatusToAnyoneAndItsReasonOnlyWithTheToken is dev-798's
// rule on a node with a token configured: a readiness probe needs no credential
// and is told the status code and one bare word, and the reason, which names
// this node's channels, is written only for the token. A wrong token is no
// token, never a 401, so a probe cannot fail on a credential; it is the one
// case that is logged, because a header-less probe is the caller this route is
// open for and a wrong token is a misconfiguration or a guess.
func TestReadyzAnswersItsStatusToAnyoneAndItsReasonOnlyWithTheToken(t *testing.T) {
	presented := map[string][]string{
		"no token":        nil,
		"a wrong token":   {"Authorization", "Bearer " + theToken[:len(theToken)-1] + "X"},
		"the right token": {"Authorization", "Bearer " + theToken},
	}
	states := map[string]struct {
		code int
		bare string
	}{
		"ready":     {http.StatusOK, "ready\n"},
		"not ready": {http.StatusServiceUnavailable, "not ready\n"},
		"draining":  {http.StatusServiceUnavailable, "draining\n"},
	}

	for state, want := range states {
		for who, header := range presented {
			t.Run(state+", "+who, func(t *testing.T) {
				var logged bytes.Buffer
				handler := guardedNodeThatIs(t, state, &logged)

				response := do(t, handler, http.MethodGet, "/readyz", nil, header...)
				body := response.Body.String()
				if response.Code != want.code {
					t.Errorf("/readyz = %d %q, want %d", response.Code, body, want.code)
				}
				if got := response.Header().Get("WWW-Authenticate"); got != "" {
					t.Errorf("/readyz asked for a credential (WWW-Authenticate: %q); a probe is never refused", got)
				}

				switch {
				case state == "not ready" && who == "the right token":
					if !strings.HasPrefix(body, "not ready: ") || !strings.Contains(body, "ch-a is FILLER") {
						t.Errorf("/readyz with the token = %q, want the reason naming ch-a", body)
					}
				case body != want.bare:
					t.Errorf("/readyz = %q, want the bare %q: without the token the channels are not named",
						body, want.bare)
				}

				warned := strings.Contains(logged.String(), "control request rejected")
				if wantWarn := who == "a wrong token"; warned != wantWarn {
					t.Errorf("rejection logged = %v, want %v; the log:\n%s", warned, wantWarn, logged.String())
				}
			})
		}
	}
}

// guardedNodeThatIs builds a node with theToken configured and one channel,
// ch-a, put in the named readiness state under the built-in "node" policy:
// LIVE and on time is ready, FILLER is not, and a drain is draining.
func guardedNodeThatIs(t *testing.T, state string, logs io.Writer) http.Handler {
	t.Helper()
	channels := scripted{hub.State{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: stateEpoch}}
	handler, deps := controlWith(t, config.Load, channels, guardedAuth(t, logs))

	held := ChannelLive
	if state == "not ready" {
		held = ChannelFiller
	}
	producing(deps, "ch-a", held, onTime())
	if state == "draining" {
		deps.Readiness.BeginDrain()
	}
	return handler
}
