package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// TestTheLoggingBlockShapesTheNodesLogger is MON-1's three knobs, from a loaded
// document to the lines newLogger writes (dev-288): every handler × level × utc
// the schema admits, so a copy replaced by its default (text, info, true) fails
// the cases that moved it.
//
// The record whose time is asserted is handed to the handler directly, stamped
// in a +02:00 zone, because the one thing utc changes is the zone a timestamp is
// rendered in — and a runner whose local zone is UTC would otherwise render
// both arms alike.
func TestTheLoggingBlockShapesTheNodesLogger(t *testing.T) {
	levels := []string{"debug", "info", "warn", "error"}
	stamped := time.Date(2026, 9, 24, 14, 0, 0, 0, time.FixedZone("CEST", 2*60*60))

	for _, handler := range []string{"text", "json"} {
		for threshold, level := range levels {
			for _, utc := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/%s/utc=%v", handler, level, utc), func(t *testing.T) {
					document := fmt.Sprintf("logging: {handler: %q, level: %q, utc: %v}", handler, level, utc)
					cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
					if err != nil {
						t.Fatalf("loading %s: %v", document, err)
					}
					var out bytes.Buffer
					logger, _ := newLogger(cfg.Logging, &out)

					for _, name := range levels {
						var l slog.Level
						_ = l.UnmarshalText([]byte(name))
						logger.Log(t.Context(), l, "said-at-"+name)
					}
					for i, name := range levels {
						if said := strings.Contains(out.String(), "said-at-"+name); said != (i >= threshold) {
							t.Errorf("a %s line was written: %v, at level %s:\n%s", name, said, level, &out)
						}
					}
					if json := strings.HasPrefix(out.String(), "{"); json != (handler == "json") {
						t.Errorf("handler %s wrote:\n%s", handler, &out)
					}

					out.Reset()
					record := slog.NewRecord(stamped, slog.LevelError, "stamped", 0)
					if err := logger.Handler().Handle(context.Background(), record); err != nil {
						t.Fatalf("Handle: %v", err)
					}
					want := "T14:00:00"
					if utc {
						want = "T12:00:00"
					}
					if !strings.Contains(out.String(), want) {
						t.Errorf("utc: %v rendered 14:00+02:00 without %s:\n%s", utc, want, &out)
					}
				})
			}
		}
	}
}
