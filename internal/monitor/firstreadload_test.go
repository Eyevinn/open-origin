package monitor

import (
	"net/http"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
)

// TestATransactionLoadsItsGenerationThroughOptionsLoad: the composition root
// applies the first reads of hls-pull channels in its load (#1248,
// review-1274 Q1 item 2), so a transaction's generation must be loaded through
// it, as a SIGHUP's is, or a channel resolved before the edit would be loaded
// unresolved again by it.
func TestATransactionLoadsItsGenerationThroughOptionsLoad(t *testing.T) {
	node := newMutableNode(t, operatorDocument)
	var loaded int
	node.options.Load = func(sources ...config.Source) (*config.Config, error) {
		loaded++
		cfg, err := config.Load(sources...)
		if err == nil {
			news := cfg.Channels["news"]
			news.FirstRead = true
			cfg.Channels["news"] = news
		}
		return cfg, err
	}

	response := node.send(t, http.MethodPut, "/api/config/channels/news",
		[]byte(`{template: "fast", window: "30m"}`), "If-Match", node.etag(t))
	if response.Code != http.StatusOK {
		t.Fatalf("PUT = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	if cfg, _ := node.store.Current(); loaded != 1 || !cfg.Channels["news"].FirstRead {
		t.Errorf("Options.Load ran %d times and the generation applied carries its result %t; want once and true",
			loaded, cfg.Channels["news"].FirstRead)
	}
}
