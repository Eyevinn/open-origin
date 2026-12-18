// keyRef's half of tls-acme-cert-unused: an ACME listener generates its own
// key, so a reference here is a key that is resolved and never used. The
// document is otherwise a complete ACME one, so the one line below is the whole
// of what is wrong with it.
listeners: public: tls: {
	mode:    "acme"
	domains: ["origin.example.com"]
	email:   "ops@example.com"
	storage: "/var/lib/open-origin/acme"
	keyRef: file: "/run/secrets/origin-key"
}
