package monitor

import (
	"bytes"
	"io"
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/monitor/ui"
)

// TestTheConsoleIsServedWholeFromTheBinary is #1507's first criterion: / is the
// console's shell, every file it names is served from the binary under
// ui.AppPrefix, and it names nothing anywhere else.
func TestTheConsoleIsServedWholeFromTheBinary(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	shell := do(t, handler, http.MethodGet, "/", nil)
	if shell.Code != http.StatusOK || !strings.HasPrefix(shell.Header().Get("Content-Type"), "text/html") {
		t.Fatalf("GET / = %d %q, want 200 text/html", shell.Code, shell.Header().Get("Content-Type"))
	}
	if index, _ := fs.ReadFile(ui.App, "index.html"); !bytes.Equal(shell.Body.Bytes(), index) {
		t.Errorf("GET / is not the embedded index.html:\n%s", shell.Body)
	}

	named := regexp.MustCompile(`(?:src|href)="([^"#][^"]*)"`).FindAllStringSubmatch(shell.Body.String(), -1)
	for _, m := range named {
		if !strings.HasPrefix(m[1], ui.AppPrefix) {
			t.Errorf("the shell names %s, which is not one of the binary's console files", m[1])
		} else if got := do(t, handler, http.MethodGet, m[1], nil).Code; got != http.StatusOK {
			t.Errorf("the shell names %s, which GET answers %d: it is not embedded", m[1], got)
		}
	}

	served := 0
	err := fs.WalkDir(ui.App, ".", func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		served++
		embedded, _ := fs.ReadFile(ui.App, name)
		response := do(t, handler, http.MethodGet, ui.AppPrefix+name, nil)
		if response.Code != http.StatusOK || !bytes.Equal(response.Body.Bytes(), embedded) {
			t.Errorf("GET %s%s = %d, want 200 and the embedded bytes", ui.AppPrefix, name, response.Code)
		}
		if response.Header().Get("Content-Type") == "" {
			t.Errorf("GET %s%s has no Content-Type; a module is refused without one", ui.AppPrefix, name)
		}
		return nil
	})
	if err != nil || served < len(named) {
		t.Fatalf("walked %d embedded files (%v); the shell names %d", served, err, len(named))
	}

	for _, missing := range []string{ui.AppPrefix, ui.AppPrefix + "overview.test.mjs", ui.AppPrefix + "../ui.go"} {
		if got := do(t, handler, http.MethodGet, missing, nil).Code; got != http.StatusNotFound {
			t.Errorf("GET %s = %d, want %d: only the console's own files are served", missing, got, http.StatusNotFound)
		}
	}
}

// TestTheConsoleAnswers401Unauthenticated: the whole of what the console
// publishes — which channels this node runs, what they are called, what is on
// air, and their declarations — is the control plane's inventory, and SEC-1
// puts it behind the guard on a listener of its own. auth_test.go asserts this
// over every route; it is asserted here by name as well, because these are the
// routes somebody would be tempted to leave open so a browser could reach them
// without a credential.
func TestTheConsoleAnswers401Unauthenticated(t *testing.T) {
	handler, _ := guardedControl(t, io.Discard)

	for _, target := range []string{"/", "/app/app.js", "/app/edit.js", "/api/config/channels/ch-a"} {
		if got := do(t, handler, http.MethodGet, target, nil).Code; got != http.StatusUnauthorized {
			t.Errorf("GET %s unauthenticated = %d, want %d", target, got, http.StatusUnauthorized)
		}
	}
}

// TestTheVendoredPlayersAreThePinnedReleases: ui.go says app/vendor holds hls.js
// 1.5.20 and dash.js 5.2.1, the first the release hack/player/package-lock.json
// pins. Each library carries its version in its own source, as a string its API
// returns, so a file replaced by another release (a bump that took the wrong
// dist, or half of one) is a bundle the page loads and the licence file beside it
// no longer describes.
func TestTheVendoredPlayersAreThePinnedReleases(t *testing.T) {
	for file, version := range map[string]string{
		"vendor/hls.min.js":      `"1.5.20"`,
		"vendor/dash.all.min.js": `"5.2.1"`,
	} {
		source, err := fs.ReadFile(ui.App, file)
		if err != nil {
			t.Errorf("reading %s: %v", file, err)
			continue
		}
		if !bytes.Contains(source, []byte(version)) {
			t.Errorf("%s does not carry its version string %s; ui.go names the release it holds", file, version)
		}
	}
}
