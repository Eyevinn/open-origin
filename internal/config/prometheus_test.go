package config

import (
	"strings"
	"testing"
)

// The prometheus section (MON-16), whose one field, url, names the server the
// operator console's trends ask: what the schema and load.go's checks accept
// and refuse in it.

// TestPrometheusURLIsOptionalAndAbsolute: the operator console's trends server
// (dev-1507). Absent is a node with no trends; present, it is an absolute http or
// https URL with no credential, query or fragment in it (dev-1510), decoded into
// the generation that internal/monitor reads per request.
func TestPrometheusURLIsOptionalAndAbsolute(t *testing.T) {
	if got := requireLoads(t).Prometheus; got != nil {
		t.Errorf("the built-in document has prometheus %+v, want none", got)
	}
	for _, good := range []string{"http://prometheus:9090", "https://prom.example.com/prefix/"} {
		cfg := requireLoads(t, FromBytes("config.cue", []byte(`prometheus: url: "`+good+`"`)))
		if cfg.Prometheus == nil || cfg.Prometheus.URL != good {
			t.Errorf("prometheus.url %q decoded as %+v", good, cfg.Prometheus)
		}
	}
	for _, bad := range []string{"prometheus:9090", "/api/v1", "ftp://prometheus", "http://", "http://:9090",
		"http:// x", "http://user:s3cret@prometheus:9090", "",
		// The trends build their calls from the path, so a query or a
		// fragment would be dropped silently (dev-1510).
		"http://prometheus:9090/?x=1", "http://prometheus:9090/?", "http://prometheus:9090/#f", "http://prometheus:9090/#"} {
		got := refusals(t, FromBytes("config.cue", []byte(`prometheus: url: "`+bad+`"`)))
		msg, refused := got["prometheus.url"]
		if !refused {
			t.Errorf("prometheus.url %q was not refused at prometheus.url: got %v", bad, got)
		}
		// The refusal is logged and answered, so it never repeats the value.
		if strings.Contains(msg, "s3cret") || (bad != "" && strings.Contains(msg, bad)) {
			t.Errorf("prometheus.url %q is refused with %q, which repeats the value", bad, msg)
		}
	}
}
