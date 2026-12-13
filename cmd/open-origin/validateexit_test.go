package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestValidateExitsWithTheIntegersTheGuideStates pins the three statuses a
// supervisor or a config repository's CI reads, as integers. user-guide.md says
// validate exits "0 if accepted, 1 with the refusal"; 2 is Go's flag.ExitOnError
// status for a usage error. The tests beside this one compare the code with the
// exitOK, exitFailure and exitUsage symbols, so a constant moved to 3 agrees with
// itself and every one of them passes (milestone #7 constants audit, #2674).
func TestValidateExitsWithTheIntegersTheGuideStates(t *testing.T) {
	refused := filepath.Join(t.TempDir(), "bad.cue")
	if err := os.WriteFile(refused, []byte("channels: demo: segmentDuration: \"banana\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		what string
		args []string
		want int
	}{
		{"a document the loader accepts", []string{"validate", "-config", "testdata/slate-node.cue"}, 0},
		{"a document the loader refuses", []string{"validate", "-config", refused}, 1},
		{"no -config", []string{"validate"}, 2},
	} {
		if _, _, code := invoke(t, c.args...); code != c.want {
			t.Errorf("validate on %s exits %d, want %d", c.what, code, c.want)
		}
	}
}
