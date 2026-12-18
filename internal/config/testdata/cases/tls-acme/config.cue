// MON-8 (c) on the delivery origin: the node obtains and renews its own
// certificate. The effective rendering beside this file is what the case is
// for — an ACME block carries no secret at all, so unlike the static one it
// comes back whole, and challengePort and trustedRoots are absent because the
// document did not set them.
listeners: public: tls: {
	mode:      "acme"
	domains:   ["origin.example.com", "backup.example.com"]
	email:     "ops@example.com"
	challenge: "http-01"
	storage:   "/var/lib/open-origin/acme"
	directory: "https://acme-staging-v02.api.letsencrypt.org/directory"
}
