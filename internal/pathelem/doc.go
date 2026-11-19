// Package pathelem owns the one function that turns an operator's channel id or
// track name into a single path element, and so the one definition of when two
// of them are the same storage key (ARC-1, OUT-2).
//
// It does not own the layout those elements are placed in: which directory a
// pack, a configuration record or a reclaim key lives in is internal/store's.
// It does not own the refusal either: internal/config decides that two ids
// folding to one element is a configuration error, and calls Component to ask.
//
// Governed by: ARC-1, OUT-2.
//
// Vocabulary (CONTEXT.md): the argument is a "channel id" or a "track name",
// never a "key" — the key is the whole {channel, configID, track} path.
//
// It is a leaf on purpose. internal/config must ask the same question the store
// answers, and internal/store's own tests load a configuration, so the loader
// cannot import the store without a cycle. Moving the function here leaves one
// definition and no new edge between the two.
package pathelem
