package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// An edit whose stop did not finish is still answered (dev-771, dev-751), at
// the transaction level: a DELETE through a real http.Server whose writeTimeout
// equals drainTimeout gets a plan naming the unfinished stop, not an EOF.
// internal/hub's leftover_test.go (same basename) proves the hub-level half: a
// stop the reapply's deadline cut stays on the books as a leftover.

// leftoverDrain is the fixture's drainTimeout and its control writeTimeout: the
// defaults' equality (30 s each), scaled down.
const leftoverDrain = 500 * time.Millisecond

// leftoverDocument is reapplyDocument with one channel to remove, and the two
// timeouts set equal as the defaults set them.
const leftoverDocument = `templates: {
	fast: heartbeatInterval: "1h"
}

channels: slow: heartbeatInterval: "1h"

listeners: {
	public: {host: "127.0.0.1", port: 39521}
	control: {host: "127.0.0.1", port: 39522, writeTimeout: "500ms"}
	drainTimeout: "500ms"
}
`

// TestAnEditWhoseStopDidNotFinishIsAnswered is dev-771, the transaction-level probe
// of dev-751 inverted: a DELETE of a channel whose stage cannot hear its
// stop, through a real http.Server whose writeTimeout equals drainTimeout.
//
// The reconcile spends its whole drainTimeout on that stop before the
// transaction has an answer, and the server's write deadline ran from when the
// request was read. Before dev-771 the server closed the connection first: the
// client read EOF while the audit line said applied, 200. Now the route moves
// its deadline past the reconcile, and the answer's plan names the stop that did
// not finish, as do the audit line and the "channels reconciled" line.
func TestAnEditWhoseStopDidNotFinishIsAnswered(t *testing.T) {
	stall := make(chan struct{})
	var builds atomic.Int32
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source, sink := idleStages(o)
		if o.ID != "slow" || builds.Add(1) != 1 {
			return source, sink
		}
		// A write blocked on a stalled volume: deaf to the stop until it returns.
		return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			<-stall
			return nil
		}
	}
	node := newReapplyNode(t, reapplyRig{document: leftoverDocument, stages: stages})
	t.Cleanup(func() { close(stall) })

	server := httptest.NewUnstartedServer(node.control)
	server.Config.WriteTimeout = leftoverDrain
	server.Start()
	t.Cleanup(server.Close)

	route := "/api/config/channels/slow"
	staged := node.request(t, http.MethodDelete, route, "")
	request, err := http.NewRequestWithContext(t.Context(), http.MethodDelete, server.URL+route, nil)
	if err != nil {
		t.Fatalf("building the request: %v", err)
	}
	request.Header.Set("If-Match", staged.Header.Get("If-Match"))

	began := time.Now()
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("DELETE %s after %v: %v; the edit was applied and its answer was lost (log:\n%s)",
			route, time.Since(began).Round(time.Millisecond), err, node.log)
	}
	defer func() { _ = response.Body.Close() }()
	var answer monitor.TransactionResult
	if err := json.NewDecoder(response.Body).Decode(&answer); err != nil {
		t.Fatalf("decoding the answer: %v", err)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("DELETE %s = %d, want 200: %+v", route, response.StatusCode, answer)
	}
	if len(answer.Plan) != 1 {
		t.Fatalf("the plan is %+v, want one step for slow", answer.Plan)
	}
	want := monitor.PlanStep{Channel: "slow", Action: "stop", From: answer.Plan[0].From, Unfinished: hub.UnfinishedStop}
	if answer.Plan[0] != want {
		t.Errorf("the plan is %+v, want %+v", answer.Plan, want)
	}

	logged := node.log.String()
	for _, line := range []string{
		`plan="slow=stop(did not finish stopping)"`,
		`did_not_finish_stopping=slow`,
	} {
		if !strings.Contains(logged, line) {
			t.Errorf("the log does not carry %s:\n%s", line, logged)
		}
	}
}
