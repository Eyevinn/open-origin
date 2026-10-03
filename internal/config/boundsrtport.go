package config

import "fmt"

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
