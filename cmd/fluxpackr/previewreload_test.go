package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/preview"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// These are #534. preview.cadence, preview.deadline and preview.maxPixels are
// set by every generation's install, as logging.level is (#532), so a reload or
// a transaction that changes one bounds the node's decoder from then on, and is
// not named as taking effect on restart. A refused generation and a dry run
// install nothing and leave the decoder's bounds as they were.

// previewReloadArm is one knob: the document the node starts on, the edit that
// moves the knob, and a probe that answers whether the edited bound is the one
// the decoder holds. Each probe reads a channel of its own, so the cadence
// window of an earlier probe cannot answer it.
type previewReloadArm struct {
	name, from, to string
	probe          func(t *testing.T, node *reapplyNode, channel api.ChannelID) bool
}

var previewReloadArms = []previewReloadArm{
	{
		// 80x64 is 5120 luma samples, past a 4096 budget and far inside the
		// default one.
		name: "maxPixels",
		to:   `preview: maxPixels: 4096`,
		probe: func(t *testing.T, node *reapplyNode, channel api.ChannelID) bool {
			records, payload := previewTestIDR(t, 80, 64)
			node.previews.For(channel).Put(api.CodecAVC, records, payload, node.previewClock.Now())
			_, err := node.preview.JPEG(t.Context(), channel)
			var failure *preview.Failure
			return errors.As(err, &failure) && failure.Reason == preview.ReasonBudget &&
				strings.Contains(err.Error(), "4096-sample budget")
		},
	},
	{
		// A picture, then bytes that cannot decode: 20s later the cached picture
		// is still the answer under a 30s cadence, where the 10s default has
		// already decoded the garbage.
		name: "cadence",
		to:   `preview: cadence: "30s"`,
		probe: func(t *testing.T, node *reapplyNode, channel api.ChannelID) bool {
			records, payload := previewTestIDR(t, 64, 64)
			cell := node.previews.For(channel)
			cell.Put(api.CodecAVC, records, payload, node.previewClock.Now())
			if _, err := node.preview.JPEG(t.Context(), channel); err != nil {
				t.Fatalf("the first decode on %s: %v", channel, err)
			}
			cell.Put(api.CodecAVC, records, []byte{0xff, 0xff, 0xff, 0xff}, node.previewClock.Now())
			node.previewClock.Advance(20 * time.Second)
			_, err := node.preview.JPEG(t.Context(), channel)
			return err == nil
		},
	},
	{
		// From a deadline no 1080p decode finishes inside (71 ms measured,
		// internal/preview/budget.go) to one every decode does, so neither side
		// of the probe is a race against the machine.
		name: "deadline",
		from: `preview: deadline: "1ms"`,
		to:   `preview: deadline: "30s"`,
		probe: func(t *testing.T, node *reapplyNode, channel api.ChannelID) bool {
			records, payload := previewTestIDR(t, 1920, 1088)
			node.previews.For(channel).Put(api.CodecAVC, records, payload, node.previewClock.Now())
			_, err := node.preview.JPEG(t.Context(), channel)
			// A decode that overran 1ms keeps the node's permit until it returns,
			// so the next probe under 1ms may be refused for the permit instead:
			// either way the refusal names the 1ms budget.
			if err != nil && !strings.Contains(err.Error(), "1ms budget") {
				t.Fatalf("a 1080p decode on %s answered %v, want a picture or the 1ms deadline's refusal",
					channel, err)
			}
			return err == nil
		},
	},
}

func (arm previewReloadArm) node(t *testing.T) *reapplyNode {
	t.Helper()
	node := newReapplyNode(t, reapplyRig{document: reapplyDocument + arm.from + "\n", preview: true})
	if arm.probe(t, node, "before") {
		t.Fatalf("the fixture's decoder already holds %s before any reload", arm.to)
	}
	return node
}

func (arm previewReloadArm) edited() string { return reapplyDocument + arm.to + "\n" }

func assertNoPreviewRestartWarning(t *testing.T, node *reapplyNode) {
	t.Helper()
	for _, warning := range restartWarnings(node.log.String()) {
		if strings.Contains(warning, "preview.") {
			t.Errorf("changing the preview block logged a restart warning:\n%s", warning)
		}
	}
}

func TestASIGHUPThatChangesThePreviewBlockAppliesIt(t *testing.T) {
	for _, arm := range previewReloadArms {
		t.Run(arm.name, func(t *testing.T) {
			node := arm.node(t)
			if err := os.WriteFile(node.path, []byte(arm.edited()), 0o600); err != nil {
				t.Fatalf("editing the document: %v", err)
			}
			node.supervision.reapply()

			if generation := node.configs.Generation(); generation != 2 {
				t.Fatalf("the reload did not apply: generation %d\n%s", generation, node.log)
			}
			if !arm.probe(t, node, "after-the-reload") {
				t.Errorf("a reload set %s and the decoder does not hold it", arm.to)
			}
			assertNoPreviewRestartWarning(t, node)
		})
	}
}

func TestAPUTThatChangesThePreviewBlockAppliesIt(t *testing.T) {
	for _, arm := range previewReloadArms {
		t.Run(arm.name, func(t *testing.T) {
			node := arm.node(t)
			response := httptest.NewRecorder()
			node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", arm.edited()))
			if response.Code != http.StatusOK {
				t.Fatalf("PUT /api/config = %d: %s", response.Code, response.Body)
			}

			if !arm.probe(t, node, "after-the-put") {
				t.Errorf("a PUT set %s and the decoder does not hold it", arm.to)
			}
			if strings.Contains(response.Body.String(), "takes_effect_on_restart") {
				t.Errorf("setting %s is listed as taking effect on restart:\n%s", arm.to, response.Body)
			}
			assertNoPreviewRestartWarning(t, node)
		})
	}
}

// TestARefusedGenerationLeavesThePreviewBlockAsItWas: a dry run resolves a valid
// edit and installs nothing; a document that moves the knob and fails to load
// installs nothing, by SIGHUP or by PUT.
func TestARefusedGenerationLeavesThePreviewBlockAsItWas(t *testing.T) {
	for _, arm := range previewReloadArms {
		t.Run(arm.name, func(t *testing.T) {
			node := arm.node(t)

			dryRun := httptest.NewRecorder()
			node.control.ServeHTTP(dryRun, httptest.NewRequest(http.MethodPost, "/api/config/validate",
				strings.NewReader(arm.edited())))
			if dryRun.Code != http.StatusOK {
				t.Fatalf("POST /api/config/validate = %d: %s", dryRun.Code, dryRun.Body)
			}
			if arm.probe(t, node, "after-the-dry-run") {
				t.Errorf("a dry run of %s changed the decoder", arm.to)
			}

			broken := arm.edited() + "\ntemplates: fast: heartbeatInterval: \"every other tuesday\"\n"
			if err := os.WriteFile(node.path, []byte(broken), 0o600); err != nil {
				t.Fatalf("editing the document: %v", err)
			}
			node.supervision.reapply()
			if arm.probe(t, node, "after-the-refused-reload") {
				t.Errorf("a refused reload of %s changed the decoder", arm.to)
			}

			if err := os.WriteFile(node.path, []byte(reapplyDocument+arm.from+"\n"), 0o600); err != nil {
				t.Fatalf("restoring the document: %v", err)
			}
			response := httptest.NewRecorder()
			node.control.ServeHTTP(response, node.request(t, http.MethodPut, "/api/config", broken))
			if response.Code != http.StatusUnprocessableEntity {
				t.Fatalf("PUT /api/config of an invalid document = %d: %s", response.Code, response.Body)
			}
			if arm.probe(t, node, "after-the-refused-put") {
				t.Errorf("a refused PUT of %s changed the decoder", arm.to)
			}
			if generation := node.configs.Generation(); generation != 1 {
				t.Errorf("a refused generation was applied: generation %d", generation)
			}
		})
	}
}
