package config

import (
	"fmt"
	"strings"
	"testing"
)

// TestInputsOnTheBoundSRTPortJudgesTheDoorThatIsBound is dev-615's function on its
// own, over the rows the reload test in cmd/open-origin does not reach: when it
// stays silent, and that a generation with no SRT door at all is still checked
// against the one the node bound. A node that bound no door never calls it
// (resolveGeneration, cmd/open-origin's reloadsrtport_test.go).
func TestInputsOnTheBoundSRTPortJudgesTheDoorThatIsBound(t *testing.T) {
	const boundPort, movedPort = 6000, 6001
	bound := ListenerConfig{Host: "127.0.0.1", Port: boundPort}
	input := func(port int) string {
		return fmt.Sprintf(`channels: c: inputs: hi: {
	address: {transport: "udp", host: "127.0.0.1", port: %d}
	tracks: [{name: "v1", kind: "video", bandwidth: 1000000, pid: 256}]
}
`, port)
	}
	door := func(port int) string {
		return fmt.Sprintf("listeners: srt: {host: \"127.0.0.1\", port: %d}\n", port)
	}

	for _, c := range []struct {
		name string
		next string
		want bool // a field error on the input
	}{
		{"the door moved and an input took its old port", door(movedPort) + input(boundPort), true},
		{"the generation drops the door and an input takes its port", input(boundPort), true},
		{"the door moved and the input is elsewhere", door(movedPort) + input(7000), false},
		{"the door is where it is bound and the input is elsewhere", door(boundPort) + input(7000), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			next, err := Load(FromBytes("config.cue", []byte(c.next)))
			if err != nil {
				t.Fatalf("the next generation does not load, so this is not the case under test: %v", err)
			}
			fields := InputsOnTheBoundSRTPort(bound, next)
			if got := len(fields) > 0; got != c.want {
				t.Fatalf("InputsOnTheBoundSRTPort = %+v, want a refusal: %t", fields, c.want)
			}
			if c.want && (fields[0].Path != "channels.c.inputs.hi.address.port" ||
				!strings.Contains(fields[0].Msg, fmt.Sprint(boundPort)) ||
				!strings.Contains(fields[0].Msg, "running SRT door")) {
				t.Errorf("the refusal does not name the input's path and the bound port: %+v", fields[0])
			}
		})
	}

	// The door moved back to its bound port: bound and next agree, and an
	// input on it never reaches the function, because Load's own check
	// refuses it first, in words of its own.
	t.Run("the door moved back to its bound port", func(t *testing.T) {
		_, err := Load(FromBytes("config.cue", []byte(door(boundPort)+input(boundPort))))
		if err == nil || !strings.Contains(err.Error(), "the second of the two binds fails at start") {
			t.Fatalf("Load did not refuse an input on the declared door's port with its own message: %v", err)
		}
	})
}
