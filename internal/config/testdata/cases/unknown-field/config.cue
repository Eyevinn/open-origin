// MON-7's invariant from the other side: configuration that is not in the schema
// is not configuration. A misspelled field is rejected rather than ignored.
listeners: {
	control: port: 8080
	metricsPort: 9100
}
