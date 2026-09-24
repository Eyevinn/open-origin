// The rest of the acme branch's field constraints, one fault per block as in
// tls-acme-fields-malformed. A relative trustedRoots resolves against wherever
// the process was started; a directory over http:// hands the account's
// requests to anyone on the path; and a challengePort outside the TCP range is
// a port nothing can bind.
listeners: {
	public: tls: {mode: "acme", trustedRoots: "roots.pem"}
	control: tls: {mode: "acme", directory: "http://acme.example.com/directory"}
	rtmp: {port: 1935, tls: {mode: "acme", challengePort: 65536}}
}
