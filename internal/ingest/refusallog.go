package ingest

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// refusalLogEvery is how often a refusal reason that keeps recurring may speak
// again: the decision's minute, which is also internal/channel's
// refusalAnnounceEvery for an archive refusal. A scan is one line a minute.
const refusalLogEvery = time.Minute

// undeclaredRoute is the placeholder a door's log line names an undeclared route
// by (dev-734, OPS-5).
const undeclaredRoute = "(not a declared route)"

// refusalLog is the one rule the SRT, eRTMP and CMAF-Ingest doors log a
// refusal under (dev-1153, decision ING-Q2): the first refusal of each (reason,
// route) pair is logged, so a second misconfigured encoder is named even when
// the first one already spoke; after that a reason speaks at most once a
// refusalLogEvery, carrying sinceLast (refusals of that reason since its last
// line, this one included) and total. open_origin_ingest_refusals_total carries
// every refusal it counts; a line no counter backs (an eRTMP handshake) keeps
// its count in total.
//
// Nothing in it grows with run time. reason is one of a closed set of
// constants, and route is a declared route or a placeholder for an undeclared
// one, never a string the peer chose, so the map holds at most the reasons
// times the routes the documents ever declared.
//
// A nil refusalLog logs every line: a test that drives a producer with no door
// behind it.
type refusalLog struct {
	clock timing.Clock

	mu      sync.Mutex
	said    map[refusalPair]bool
	reasons map[string]*refusalTally
}

type refusalPair struct{ reason, route string }

// refusalTally is one reason's account: when it last spoke, how many refusals
// it has folded since, and how many it has seen in all.
type refusalTally struct {
	spoke     time.Time
	sinceLast int
	total     int
}

func newRefusalLog(clock timing.Clock) *refusalLog {
	return &refusalLog{clock: clock, said: map[refusalPair]bool{}, reasons: map[string]*refusalTally{}}
}

// warn logs message at WARN if the rule lets this refusal speak.
func (r *refusalLog) warn(log *slog.Logger, reason, route, message string, args ...any) {
	r.say(log, slog.LevelWarn, reason, route, message, args...)
}

func (r *refusalLog) say(log *slog.Logger, level slog.Level, reason, route, message string, args ...any) {
	if r == nil {
		log.Log(context.Background(), level, message, args...)
		return
	}
	now := r.clock.Now()

	r.mu.Lock()
	count := r.reasons[reason]
	if count == nil {
		count = &refusalTally{}
		r.reasons[reason] = count
	}
	count.sinceLast++
	count.total++
	pair := refusalPair{reason, route}
	speak := !r.said[pair] || !now.Before(count.spoke.Add(refusalLogEvery))
	r.said[pair] = true
	sinceLast, total := count.sinceLast, count.total
	if speak {
		count.spoke, count.sinceLast = now, 0
	}
	r.mu.Unlock()

	if speak {
		log.Log(context.Background(), level, message, append(args, "sinceLast", sinceLast, "total", total)...)
	}
}
