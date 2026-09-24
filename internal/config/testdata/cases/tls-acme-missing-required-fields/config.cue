// The three rules the acme branch inherited its optionality without inheriting.
// Two were carried here from #139's review; the third was found by a test that
// drove a real failed obtain. Every field is optional in CUE for the reason cert
// and keyRef are — a required field fails concreteness validation before the
// loader runs, and names the field without explaining it — so all three are
// stated in checkTLS instead.
//
// storage is the one that costs something later rather than at once: a node with
// no storage writes its account key under whatever directory the process started
// in, finds neither on the next deploy, and orders again. The rate limit is what
// tells the operator, weeks after the document was written.
//
// email is the one nothing else would notice: certmagic prompts for an address
// on stdin, reads EOF as a blank answer, and carries on with an account the CA
// has no contact for, so expiry and revocation notices go nowhere.
listeners: public: tls: {
	mode:      "acme"
	challenge: "http-01"
	directory: "https://acme-staging-v02.api.letsencrypt.org/directory"
}
