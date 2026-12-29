package ingest

import (
	"crypto/sha256"
	"crypto/subtle"
)

// CredentialDigest is a credential as the doors compare it: its SHA-256 digest,
// which never leaves the process and is never logged (OPS-5). It is the node's
// one digest function: the composition root's secretDigest (dev-733) is this, so
// the digest it computes for an eRTMP key at install (ERTMPKey.Digest) is the
// one the door compares a presented key's with.
//
// A configured credential is digested once — the CMAF-Ingest door's when the
// door is built, each eRTMP key when its generation's table is installed — and
// a presented one once per request or publish, as monitor.Auth does for the
// control token (dev-777).
func CredentialDigest(value []byte) [sha256.Size]byte { return sha256.Sum256(value) }

// credentialMatches compares a presented credential's digest with a configured
// one's, as the control token is compared (internal/monitor/auth.go,
// Auth.Verify), and in constant time.
//
// It takes digests and hashes nothing. subtle.ConstantTimeCompare is
// constant-time only across inputs of one length: it returns 0 at once when
// the lengths differ, so over the raw values the time a refusal takes tells a
// peer the configured credential's length. Two digests are always 32 bytes
// (dev-504). And the configured digest is computed once, not per call, so a
// refusal no longer takes time per 64-byte block of the configured credential
// (dev-777): what is left is the presented value's own hashing, which the peer
// already knows the length of.
func credentialMatches(presented, configured [sha256.Size]byte) bool {
	return subtle.ConstantTimeCompare(presented[:], configured[:]) == 1
}
