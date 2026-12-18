package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// "Which protocols does this build answer for" is a question about the binary, not
// about a package. A renderer reaches api.RenderManifest by registering itself from
// init(), so the answer is decided by the blank imports in serve.go — and this is
// the only test in the tree that links them all.
//
// It is a golden rather than a list in the assertion because both directions matter.
// A document that stopped being served is a delivery regression an operator sees as
// a 404 from a URL that worked yesterday; a document that started being served
// without anyone deciding to is a public surface nobody reviewed (SEC-1's habit,
// applied to protocols rather than to ports). Either way the diff names it.

func TestTheBuildAnswersForTheProtocolsItLinks(t *testing.T) {
	// RegisteredProtocols reports in no particular order, by contract — it reads a
	// map — so the golden is sorted here. Sorting is the test's job and not the
	// registry's: a caller that needed an order would be relying on one the
	// registry never promised.
	protocols := api.RegisteredProtocols()
	names := make([]string, 0, len(protocols))
	for _, protocol := range protocols {
		names = append(names, string(protocol))
	}
	slices.Sort(names)

	testgolden.Assert(t, "protocols", []byte(strings.Join(names, "\n")+"\n"))
}
