// The CMAF-Ingest door takes the two credentials Interface 1 names, bearer and
// basic, or none. "digest" is neither, and an encoder configured for it would
// be refused on every POST.
listeners: cmafIngest: {port: 9000, auth: mode: "digest"}
