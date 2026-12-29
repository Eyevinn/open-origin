package live

import (
	"fmt"
	"strings"
	"testing"
)

// trackSeries is one channel's count on one track of a per-track counter
// family, summed over every other label the family carries. An exact-key read
// of name{channel,track} reads 0 once the family grows a label, which turns a
// "!= 0" check vacuous and a "> 0" wait into a timeout:
// open_origin_units_unanchorable_total grew reason in dev-1640. A scrape sorts the
// labels, so channel comes first and track last for every family read here.
func trackSeries(values map[string]float64, name, channel, track string) float64 {
	prefix, suffix := fmt.Sprintf("%s{channel=%q,", name, channel), fmt.Sprintf("track=%q}", track)
	var sum float64
	for key, value := range values {
		if strings.HasPrefix(key, prefix) && strings.HasSuffix(key, suffix) {
			sum += value
		}
	}
	return sum
}

// TestTrackSeriesSumsEveryReason holds trackSeries on a synthetic scrape: the
// unanchorable counter's reasons add up on their channel and track, a family
// with no third label still reads, and another channel or track does not leak in.
func TestTrackSeriesSumsEveryReason(t *testing.T) {
	values := ParseMetrics([]byte(`
open_origin_units_unanchorable_total{channel="ladder",reason="off-map",track="v720"} 3
open_origin_units_unanchorable_total{channel="ladder",reason="gop-off-grid",track="v720"} 1
open_origin_units_unanchorable_total{channel="ladder",reason="off-map",track="v1080"} 5
open_origin_units_unanchorable_total{channel="other",reason="off-map",track="v720"} 7
open_origin_segments_filled_total{channel="ladder",track="v720"} 2
`))
	for _, row := range []struct {
		name, channel, track string
		want                 float64
	}{
		{"open_origin_units_unanchorable_total", "ladder", "v720", 4},
		{"open_origin_units_unanchorable_total", "ladder", "v1080", 5},
		{"open_origin_units_unanchorable_total", "ladder", "a-main", 0},
		{"open_origin_segments_filled_total", "ladder", "v720", 2},
	} {
		if got := trackSeries(values, row.name, row.channel, row.track); got != row.want {
			t.Errorf("trackSeries(%s, %s, %s) = %v, want %v", row.name, row.channel, row.track, got, row.want)
		}
	}
}
