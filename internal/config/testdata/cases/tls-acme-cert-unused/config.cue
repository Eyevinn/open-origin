// The schema accepts cert and keyRef under acme so that the message about them
// is the loader's, naming the operator's own path, rather than CUE's "field not
// allowed" from inside a failed disjunction (MON-8 (c)).
//
// The document is otherwise a complete ACME one, so the single error below is
// the whole of what is wrong with it — which is the point of the case: the
// refusal is about the unused field and not about the mode.
listeners: public: tls: {
	mode:      "acme"
	domains:   ["origin.example.com"]
	email:     "ops@example.com"
	challenge: "http-01"
	storage:   "/var/lib/open-origin/acme"
	directory: "https://acme-staging-v02.api.letsencrypt.org/directory"
	cert:      "/etc/open-origin/tls/origin.pem"
}
