package monitor

import (
	"mime"
	"net/http"
)

// restart is the console's Restart (user, 2026-11-04): POST /api/node/restart
// asks the node to drain as a SIGTERM drains it and exit with the status that
// tells whatever supervises it to start the binary on disk again — the laptop
// rig's loop, systemd's Restart=, a container's restart policy. With nothing
// supervising it, the node stays stopped, as after a SIGTERM.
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
	h.logger.Info("a restart was asked for on the control listener; the node drains and exits for its supervisor to start it again")
	h.restartNode()
	writeText(w, http.StatusAccepted, "restarting: the node drains and exits for its supervisor to start it again\n")
}
