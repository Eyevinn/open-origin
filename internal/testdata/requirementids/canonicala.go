// Package canonicala declares the real exclusion vocabulary in the same
// order the three checked files keep it in. canonicalb.go declares the same
// members in a different source order, and the pair exists to prove
// canonicalization is real: the extractor must report both files equal, not
// merely appear to because nobody wrote a fixture that would catch the
// difference.
package canonicala

var notRequirements = []string{"ADR", "AES", "CEA", "CTA", "EN", "ISO", "RFC", "SCTE"}
