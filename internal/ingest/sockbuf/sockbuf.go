package sockbuf

import "runtime"

// UDP is the kernel receive buffer asked for on each datagram input's socket. It
// is large deliberately: a 6 Mbps feed overruns the default within a scheduling
// hiccup, and the loss that produces looks exactly like encoder artifacts —
// which is the failure docs/internal/ffmpeg-references.md warns about on the
// receive side. The hand-off asks for as much per socket it forwards from
// (internal/ingest/handoff), so its connection holds as long a wait.
const UDP = 4 << 20

// Took is the buffer the kernel took, from what it read back as granted: half
// of it on Linux, which reports double what it took (socket(7)), and all of it
// on darwin, which reports what it took.
func Took(granted int) int {
	if runtime.GOOS == "linux" {
		return granted / 2
	}
	return granted
}
