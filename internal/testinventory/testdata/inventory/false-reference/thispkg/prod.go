package thispkg

// Thing is production code. Its own fixture note is prose, not a path this
// package depends on: see ../otherpkg/testdata/mentioned.fixture for the
// derivation this type's shape was checked against. A scanner that greps
// rather than reads the AST reports this comment as a dependency; one that
// reads string literals does not, because there is no string literal here.
type Thing struct{}
