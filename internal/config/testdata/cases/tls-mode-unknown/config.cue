// A tls block is static or acme. A third mode is neither branch of #TLS, and
// what an operator reading "self-signed" into it expects the node to do is
// nothing either branch does.
listeners: public: tls: mode: "self-signed"
