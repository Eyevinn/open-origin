package packager

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// The suffixes here stand in for what oracle.go derives from its `oracles`
// slice; passing them explicitly is what lets a test state a reader set this
// package does not otherwise know about.
var readerSuffixes = []string{".gpac.txt", ".gpac-boxes.txt", ".shaka.txt"}

func TestTheOracleFileSetRejectsOnlyOwnedExtras(t *testing.T) {
	dir := t.TempDir()
	expected := []string{
		filepath.Join(dir, "init.gpac.txt"),
		filepath.Join(dir, "init.gpac-boxes.txt"),
		filepath.Join(dir, "init.shaka.txt"),
	}
	for _, path := range append(slices.Clone(expected),
		filepath.Join(dir, "obsolete.gpac.txt"),
		filepath.Join(dir, "obsolete.gpac-boxes.txt"),
		filepath.Join(dir, "obsolete.shaka.txt"),
		filepath.Join(dir, "notes.txt"),
	) {
		if err := os.WriteFile(path, []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "nested.gpac.txt"), 0o755); err != nil {
		t.Fatal(err)
	}

	got, err := UnexpectedOracleFiles(dir, readerSuffixes, expected)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		filepath.Join(dir, "obsolete.gpac-boxes.txt"),
		filepath.Join(dir, "obsolete.gpac.txt"),
		filepath.Join(dir, "obsolete.shaka.txt"),
	}
	if !slices.Equal(got, want) {
		t.Fatalf("unexpected oracle files = %v, want %v", got, want)
	}
}

func TestTheOracleFileSetAcceptsTheExactExpectedSet(t *testing.T) {
	dir := t.TempDir()
	expected := []string{filepath.Join(dir, "segment.gpac.txt")}
	if err := os.WriteFile(expected[0], []byte("fixture"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := UnexpectedOracleFiles(dir, readerSuffixes, expected)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("unexpected oracle files = %v, want none", got)
	}
}

// The reader set is the caller's to state, which is the whole point of F3: a
// fourth reader added to oracle.go's `oracles` arrives here through the same
// derivation that produces its expected paths, so its outputs are checked from
// the first run rather than from the first time somebody remembers a list.
func TestTheOracleFileSetFollowsTheReaderSetItIsGiven(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"init.gpac.txt", "init.ffprobe.txt"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("fixture"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	withoutNewReader, err := UnexpectedOracleFiles(dir, readerSuffixes, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(withoutNewReader, []string{filepath.Join(dir, "init.gpac.txt")}) {
		t.Fatalf("a suffix outside the reader set was claimed: %v", withoutNewReader)
	}

	withNewReader, err := UnexpectedOracleFiles(dir, append(slices.Clone(readerSuffixes), ".ffprobe.txt"), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "init.ffprobe.txt"), filepath.Join(dir, "init.gpac.txt")}
	if !slices.Equal(withNewReader, want) {
		t.Fatalf("a new reader's output escaped the check = %v, want %v", withNewReader, want)
	}
}
