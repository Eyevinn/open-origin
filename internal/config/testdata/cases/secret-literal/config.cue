// OPS-5 as a validation error: a secret may only enter by reference, so a
// literal DSN is rejected at the config boundary rather than redacted later.
node: {
	role: "packager"
	postgres: dsn: "postgres://open-origin:hunter2@db/open-origin"
}
