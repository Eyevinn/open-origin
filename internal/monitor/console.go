package monitor

import (
	"io/fs"
	"mime"
	"net/http"
	"path"

	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/open-origin/internal/monitor/ui"
)

// console serves the operator console's shell at / (operator console FR-1).
// The page is a client of this listener's own JSON routes: it renders nothing
// server-side, so this is the one embedded file and nothing else.
func (h *controlHandler) console(w http.ResponseWriter, _ *http.Request) {
	serveApp(w, "index.html")
}

// consoleAsset serves one of the console's modules or its stylesheet from the
// binary, under ui.AppPrefix. A name the binary does not hold, a directory
// included, is a 404: nothing here lists the tree or reads the disk.
func (h *controlHandler) consoleAsset(w http.ResponseWriter, r *http.Request) {
	serveApp(w, chi.URLParam(r, "*"))
}

func serveApp(w http.ResponseWriter, name string) {
	body, err := fs.ReadFile(ui.App, name)
	if err != nil {
		writeText(w, http.StatusNotFound, "the console has no file called "+name+"\n")
		return
	}
	w.Header().Set("Content-Type", mime.TypeByExtension(path.Ext(name)))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}
