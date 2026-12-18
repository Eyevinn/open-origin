package main

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/channel"
	"github.com/Eyevinn/open-origin/internal/config"
)

// TestAWrittenPresentationDelayIsReadLivePerChannel: the origin's delay past
// 2·d is a written presentationDelay less 2·d, read from the live snapshot per
// request, so a reload that changes it reaches the next manifest with no
// restart (it is a live field); unwritten, it is the Frontier's, zero on a
// channel with none.
func TestAWrittenPresentationDelayIsReadLivePerChannel(t *testing.T) {
	load := func(document string) *config.Config {
		t.Helper()
		cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return cfg
	}
	configs := config.NewStore(load(`channels: c: {segmentDuration: "2s"}` + "\n"))
	delay := channelPresentationDelay(configs, channel.NewFrontiers())
	if got := delay("c"); got != 0 {
		t.Errorf("an unwritten delay on a channel with no Frontier is %v past 2·d, want 0", got)
	}
	configs.Swap(load(`channels: c: {segmentDuration: "2s", presentationDelay: "10.4s"}` + "\n"))
	if got, want := delay("c"), 6400*time.Millisecond; got != want {
		t.Errorf("a written 10.4s at d = 2s is %v past 2·d, want %v", got, want)
	}
}
