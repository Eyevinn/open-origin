package config

import (
	"fmt"

	"github.com/Eyevinn/open-origin/internal/ingest"
)

// InputsBehindAnUnboundDoor is checkRouting's door-presence rule (#776), run
// against the doors a running node bound rather than the ones next declares,
// for #615's reason: a door block is restart-only (RestartRequired names it
// whole), so a door next adds is not open until the node restarts, and an input
// next adds behind it is one no encoder can reach until then. Its channel would
// wait out its input timeout and fail. The composition root, which holds the
// generation its doors were bound from, calls this for every generation a
// reload, a transaction or a dry run brings, and refuses the generation over
// what it returns. A start judges the document alone: every door it declares is
// bound by that start.
//
// bound is the listeners section the running node started on. An input whose
// door next does not declare either never gets here: Load has refused it.
func InputsBehindAnUnboundDoor(bound ListenersConfig, next *Config) []FieldError {
	var out []FieldError
	for _, id := range next.ChannelIDs() {
		channel := next.Channels[id]
		for _, name := range channel.InputNames() {
			address := channel.Inputs[name].Address
			door := doorOf(address)
			if door == "" || bound.declares(door) {
				continue
			}
			out = append(out, FieldError{
				Path: "channels." + string(id) + ".inputs." + name + ".address.transport",
				Msg: fmt.Sprintf("%s is reached only through the node's listeners.%s door, and the running "+
					"node bound none: it started without one, and a door added since takes effect only on "+
					"restart, so no encoder could reach this input until then: restart the node with "+
					"listeners.%s declared, then add the input (#776)", describeDoorInput(address), door, door),
			})
		}
	}
	return out
}

// doorOf is the listeners block a node-level door is declared by, for an input
// reached only through one — a listener-mode SRT input, an eRTMP input, a
// CMAF-Ingest input — and "" for one that binds or dials its own socket.
func doorOf(address Address) string {
	switch {
	case address.Transport == ingest.TransportSRT && address.Mode == SRTListener:
		return "srt"
	case address.Transport == ingest.TransportERTMP:
		return "rtmp"
	case address.Transport == ingest.TransportCMAFIngest:
		return "cmafIngest"
	}
	return ""
}

// declares reports whether l declares the door doorOf names.
func (l ListenersConfig) declares(door string) bool {
	switch door {
	case "srt":
		return l.SRT != nil
	case "rtmp":
		return l.RTMP != nil
	case "cmafIngest":
		return l.CMAFIngest != nil
	}
	return true
}

// describeDoorInput names an input doorOf gives a door, as a refusal states it.
func describeDoorInput(address Address) string {
	switch address.Transport {
	case ingest.TransportSRT:
		return fmt.Sprintf("a %s-mode %q input", SRTListener, address.Transport)
	case ingest.TransportERTMP:
		return fmt.Sprintf("an %q input", address.Transport)
	}
	return fmt.Sprintf("a %q input", address.Transport)
}

// InputsOnTheBoundSRTPort is #524's input-versus-door check, run against the
// SRT door a running node has bound rather than the one next declares (#615).
//
// Load checks every udp and rtp input against next's listeners.srt
// (checkListenerPorts), which is the door a start on next would bind. A running
// node binds its door once: listeners.srt.host and .port are restart-only
// (RestartRequired), so after a reload that moves them the door is still on the
// old address. An input next adds there would collide with it when the input
// starts, which Load cannot see. The composition root, which holds the door it
// bound, calls this for every generation a reload, a transaction or a dry run
// brings, and refuses the generation over what it returns.
//
// bound is the door's declaration as it was bound. Inputs are checked against
// it whatever next declares, a door elsewhere or none at all, since neither
// moves the bound one. When next declares the door where it is bound, Load has
// already refused an input on it (#524), so a generation that reaches here has
// none, and this finds nothing to say twice.
func InputsOnTheBoundSRTPort(bound ListenerConfig, next *Config) []FieldError {
	var out []FieldError
	for _, in := range udpInputs(next) {
		if in.port != bound.Port || !hostsCollide(in.host, bound.Host) {
			continue
		}
		out = append(out, FieldError{
			Path: in.path,
			Msg: fmt.Sprintf("%d on %s is the UDP port the running SRT door is bound to (listeners.srt.port "+
				"on %s, as this node started; a changed listeners.srt.port takes effect only on restart): an "+
				"input may not share it on one interface, because its bind fails when it starts (#524, #615)",
				in.port, describeHost(in.host), describeHost(bound.Host)),
		})
	}
	return out
}
