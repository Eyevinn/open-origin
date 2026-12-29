// readHeaderTimeout negative on each HTTP listener. net/http reads a negative
// value as "no header deadline" even when readTimeout is set, so the one field
// that closes a Slowloris connection would be the one field able to switch its
// neighbour off (dev-284). The bound is positive, so this and "0s" beside it are
// one rule seen from two sides.
listeners: {
	public: readHeaderTimeout:  "-1s"
	control: readHeaderTimeout: "-1s"
	cmafIngest: {port: 9000, readHeaderTimeout: "-1s"}
}
