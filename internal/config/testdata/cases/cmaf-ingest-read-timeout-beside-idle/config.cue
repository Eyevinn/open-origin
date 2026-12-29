// A request has one read deadline, and sourceIdleTimeout re-arms it on every
// read (dev-1152), so a positive readTimeout beside the default 8 s idle bound
// would be replaced on the first byte. Refused, as RTMP's is (dev-285).
listeners: cmafIngest: {host: "127.0.0.1", port: 8091, readTimeout: "5s"}
