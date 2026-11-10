package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Concern: where node.timingInvariants is on (#1678, criteria 3 and 4): in
// every live lane's template and every field-trial document, and nowhere a
// release or the demo reads, the default included.

// TestTimingInvariantsAreOnInTheLanesAndTrialsAndOffInReleaseAndTheDemo reads
// each document: the default and every shipped example load with it off, the
// demo rig writes no such field, every field-trial document loads with it on,
// and every live template sets it (a template's tokens keep it from loading
// here; internal/live renders and loads each).
func TestTimingInvariantsAreOnInTheLanesAndTrialsAndOffInReleaseAndTheDemo(t *testing.T) {
	root := filepath.Join("..", "..")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Node.TimingInvariants {
		t.Error("node.timingInvariants is on by default")
	}

	glob := func(pattern string) []string {
		paths, err := filepath.Glob(filepath.Join(root, pattern))
		if err != nil || len(paths) == 0 {
			t.Fatalf("%s matches nothing (%v)", pattern, err)
		}
		return paths
	}
	for pattern, want := range map[string]bool{"examples/*.cue": false, "hack/fieldtrial/*.cue": true} {
		for _, path := range glob(pattern) {
			cfg, err := Load(FromFile(path))
			if err != nil {
				t.Errorf("%s: %v", path, err)
			} else if cfg.Node.TimingInvariants != want {
				t.Errorf("%s: node.timingInvariants is %v, want %v", path, cfg.Node.TimingInvariants, want)
			}
		}
	}

	on := regexp.MustCompile(`(?m)^\s*(node: )?timingInvariants: true$`)
	for _, path := range glob("hack/live/*.cue.tmpl") {
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !on.Match(body) {
			t.Errorf("%s does not set node.timingInvariants: true", path)
		}
	}

	rig, err := os.ReadFile(filepath.Join(root, "hack", "viewer", "rig.py"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rig), "timingInvariants") {
		t.Error("the demo rig (hack/viewer/rig.py) writes node.timingInvariants")
	}
}
