package monitor

import "net/http"

// originRoute is GET and HEAD /origin/*, the delivery origin h.origin through
// the control port, for the console's player (operator console FR-5). The page
// and the public listener are different origins and the origin sends no CORS
// headers, so the player reaches the channel here, same-origin and behind the
// control port's guard. The origin answers as on its own listener: its routes,
// its refusals and its delivery metrics, so console playback counts like any
// viewer.
//
// The prefix is stripped and the origin's router routes on what is left: the
// route is registered on a Group and not under Mount, so chi has set no
// RoutePath for the origin's router to resume from, and it reads the stripped
// URL path.
func (h *controlHandler) originRoute(w http.ResponseWriter, r *http.Request) {
	if h.origin == nil {
		writeText(w, http.StatusNotFound, "this control port serves no delivery origin\n")
		return
	}
	http.StripPrefix("/origin", h.origin).ServeHTTP(w, r)
}
