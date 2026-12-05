package monitor

import (
	"errors"
	"mime"
	"net/http"
	"time"
)

// Restarter is the console's Restart (user, 2026-11-25, #2397): a press starts
// serve --takeover with the node's own arguments, which takes this node over as
// ADR-0017 states; the node exits once the successor answers.
type Restarter interface {
	// Restart starts the successor and returns once it is started, without
	// waiting on it. An error wrapping ErrRestartRefused is a node that cannot
	// be taken over, or one a takeover is already under way on; any other
	// error is the start's own. Neither drains nor stops anything.
	Restart() error
	// Last is the last press's outcome, nil before the first.
	Last() *RestartOutcome
}

// ErrRestartRefused is a press a node refuses, with the node running on.
var ErrRestartRefused = errors.New("the restart is refused")

// RestartOutcome is the last press's outcome: "taking-over" once the successor
// is started, "refused" with the reason once a press ends and the node runs on.
type RestartOutcome struct {
	State  string
	At     time.Time
	Reason string
}

// The two states node.restart.state takes (user, 2026-11-25).
const (
	RestartTakingOver = "taking-over"
	RestartRefused    = "refused"
)

// restart is POST /api/node/restart: 202 once the successor is started, 409
// with the reason for a node that cannot be taken over, 500 with the error for
// a successor that could not be started. Nothing drains on any of them.
//
// The body must be JSON, though it is not read. A page on any site can POST a
// form, or a no-cors fetch, to a control port on localhost without the browser
// asking first; it cannot send Content-Type: application/json without a CORS
// preflight this listener never answers, so a site the operator visits cannot
// restart their node.
func (h *controlHandler) restart(w http.ResponseWriter, r *http.Request) {
	if h.restartNode == nil {
		writeText(w, http.StatusNotImplemented, "this node was started with no way to restart\n")
		return
	}
	if media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); media != "application/json" {
		writeText(w, http.StatusUnsupportedMediaType, "a restart is asked for with Content-Type: application/json\n")
		return
	}
	switch err := h.restartNode.Restart(); {
	case errors.Is(err, ErrRestartRefused):
		writeText(w, http.StatusConflict, err.Error()+"\n")
	case err != nil:
		writeText(w, http.StatusInternalServerError, err.Error()+"\n")
	default:
		writeText(w, http.StatusAccepted, "taking over: serve --takeover is started and takes this node over\n")
	}
}
