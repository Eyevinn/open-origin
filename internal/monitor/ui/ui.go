package ui

import (
	"embed"
	"io/fs"
)

// App is the operator console, rooted at app/: plain ES modules, one stylesheet
// and the shell that loads them, with no build step and nothing fetched from
// anywhere but this listener (operator console FR-1). The modules' tests are
// not embedded.
//
// app/favicon.svg is the repository's images/favico.svg, copied: the open-origin
// gopher (adapted from the Go gopher by Renée French, CC BY 4.0, as its own
// comment says) on a segment badge, the tab's icon and the header's mark.
//
// app/vendor/ is the player's two libraries (player.js, #1511, #1550): hls.js
// 1.5.20's hls.min.js and its Apache-2.0 licence (LICENSE.txt), copied from
// the release test/player/package-lock.json pins, and dash.js 5.2.1's
// dist/modern/umd/dash.all.min.js with its BSD-3-Clause licence
// (dash.LICENSE.txt, the package's LICENSE.md) and the bundled notices it names
// (dash.all.min.js.LICENSE.txt). It stays flat: a Go module zip drops files in
// a subdirectory of a vendor directory.
//
// Embedded rather than read from disk because a monitoring page that stops
// rendering when somebody changes the working directory is a monitoring page
// that fails exactly when a node is being debugged.
var App, _ = fs.Sub(app, "app")

//go:embed app/index.html app/*.js app/*.css app/*.svg app/vendor/*
var app embed.FS

// AppPrefix is where internal/monitor serves App's files; index.html names its
// modules under it.
const AppPrefix = "/app/"
