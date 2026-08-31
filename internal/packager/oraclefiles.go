package packager

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// UnexpectedOracleFiles returns oracle-owned files in dir that are not in the
// exact expected set. Other files and directories are outside the generator's
// scope, so what counts as "oracle-owned" is the whole question, and the answer
// is a parameter rather than a list kept here: the caller derives suffixes from
// the same `oracles` slice it derives expected from, so neither adding nor
// removing a reader can desynchronise the two.
//
// That symmetry is the point. A hardcoded list here would keep the removal
// direction honest -- a deleted reader's committed output goes stale rather than
// becoming invisible -- while silently failing the addition direction: a new
// reader whose suffix nobody added would have its outputs exempt from this check
// forever, with no failure to notice. docs/developer-guide.md records this repository
// learning that exact lesson once already, from three notRequirements lists
// whose comments all said they must agree while two of them did not.
//
// Duplicate suffixes are harmless -- two readers may share one -- so the caller
// need not deduplicate.
func UnexpectedOracleFiles(dir string, suffixes, expected []string) ([]string, error) {
	expectedSet := make(map[string]struct{}, len(expected))
	for _, path := range expected {
		expectedSet[filepath.Clean(path)] = struct{}{}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var unexpected []string
	for _, entry := range entries {
		if entry.IsDir() || !isOracleFile(entry.Name(), suffixes) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		if _, ok := expectedSet[filepath.Clean(path)]; !ok {
			unexpected = append(unexpected, path)
		}
	}
	sort.Strings(unexpected)
	return unexpected, nil
}

func isOracleFile(name string, suffixes []string) bool {
	for _, suffix := range suffixes {
		if strings.HasSuffix(name, suffix) {
			return true
		}
	}
	return false
}
