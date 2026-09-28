package ingest

import "testing"

// TestEachRefusedFourCCIsRefusedAtConnectByItself is gate one's list, one entry
// at a time. The only committed fixture that reaches this gate is gortmplib's
// player connect, whose fourCcList names all four refused codecs at once
// (TestAPlayersDeclaredCodecListNamesTheFourRefusedOnes) — so any one of them
// dropped from refusedFourCCs still left that connect refused by the other three,
// and the M3 close-out audit's probe A1, which dropped AV1, survived every test.
//
// Each refused name is declared alone and among the codecs this build carries,
// in the spelling the connect command carries, because a publisher that means
// to send AV1 alongside AAC declares both. The carried codecs are the other half:
// a list that names only what this packager can package is admitted, and so is
// an absent one, which is every ffmpeg publish.
func TestEachRefusedFourCCIsRefusedAtConnectByItself(t *testing.T) {
	for _, refused := range []string{"av01", "vp09", "Opus", "fLaC"} {
		for name, declared := range map[string][]any{
			"alone":                {refused},
			"among carried codecs": {"avc1", refused, "mp4a"},
		} {
			if got := refusedInDeclaredList(declared); got != refused {
				t.Errorf("%s %s: a publisher declaring %v is refused for %q, want %q",
					refused, name, declared, got, refused)
			}
		}
	}

	for name, declared := range map[string][]any{
		"no list at all":      nil,
		"every carried codec": {"avc1", "hvc1", "mp4a", "ac-3"},
	} {
		if got := refusedInDeclaredList(declared); got != "" {
			t.Errorf("%s: a publisher declaring %v is refused for %q, want it admitted", name, declared, got)
		}
	}
}
