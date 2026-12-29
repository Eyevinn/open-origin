package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestTheFirstReadCarriesTheLongestSegmentOfEveryRendition is dev-1290: on
// arrival-time EXTINFs need not be equal, so the channel carries the longest
// one any selected rendition of the input lists, not the first sample. v4000
// lists 5.973 s, which alone would make k = 3 at d = 2 s; v1000 lists 6.016 s
// then 5.973, so k = 4: not the first sample, nor the last, nor the first
// rendition's. (A channel takes one hls-pull input, dev-1379, so the renditions
// are what differ.) d is written: left to the source, unequal EXTINFs are
// refused extinf-unequal (dev-2362).
func TestTheFirstReadCarriesTheLongestSegmentOfEveryRendition(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/master.m3u8" {
			_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv4000/media.m3u8\n"+
				"#EXT-X-STREAM-INF:BANDWIDTH=1000000\nv1000/media.m3u8\n")
			return
		}
		first, second := "5.973", "5.973"
		if strings.HasPrefix(r.URL.Path, "/v1000/") {
			first = "6.016"
		}
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:9\n"+
			"#EXTINF:"+first+",\n9.m4s\n#EXTINF:"+second+",\n10.m4s\n")
	}))
	t.Cleanup(origin.Close)
	document := pulledChannel(origin.URL, "arrival-time", 0, `segmentDuration: "2s"`)

	reads := newFirstReads()
	loadApplied(t, reads, document)
	if !awaitReapply(t, startReads(t, reads, nil)) {
		t.Fatal("the re-apply was refused")
	}
	cfg, err := reads.load(reads.held()...)
	if err != nil {
		t.Fatal(err)
	}
	news := cfg.Channels["news"]
	if news.AwaitingFirstRead() || news.SegmentDuration.Duration() != 2*time.Second {
		t.Fatalf("after its read: awaiting %t, d %s; want applied on its own 2s", news.AwaitingFirstRead(),
			news.SegmentDuration)
	}
	if got, want := news.SourceSegmentDuration.Duration(), 6016*time.Millisecond; got != want {
		t.Errorf("the channel carries a source segment of %s, want the longest listed, %s", got, want)
	}
}

// TestTheFirstReadCarriesTheSourcesSegmentToTheChannel is dev-1285's carrier: an
// arrival-time channel, d written as 2 s (unwritten it is the source's since
// dev-2362), on an origin of 6 s segments keeps its own d and carries the source's 6 s, which is what its
// silence threshold is sized by (k = 3). With d its own the read wrote nothing
// before, so the threshold was one segment's.
func TestTheFirstReadCarriesTheSourcesSegmentToTheChannel(t *testing.T) {
	origin, _ := firstReadOrigin(t, 6, "6.000")
	reads := newFirstReads()
	loadApplied(t, reads, pulledChannel(origin.URL, "arrival-time", 0, `segmentDuration: "2s"`))
	if !awaitReapply(t, startReads(t, reads, nil)) {
		t.Fatal("the re-apply was refused")
	}
	cfg, err := reads.load(reads.held()...)
	if err != nil {
		t.Fatal(err)
	}
	news := cfg.Channels["news"]
	if news.AwaitingFirstRead() || news.SegmentDuration.Duration() != 2*time.Second {
		t.Fatalf("after its read: awaiting %t, d %s; want applied on its own 2s", news.AwaitingFirstRead(),
			news.SegmentDuration)
	}
	if got, want := news.SourceSegmentDuration.Duration(), 6*time.Second; got != want {
		t.Errorf("the channel carries a source segment of %s, want the origin's %s", got, want)
	}
}
