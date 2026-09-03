// A relative file reference resolves against whatever directory the process
// happened to be started in, which is not a property any deployment manifest
// states. Secret references are absolute.
listeners: control: auth: {
	mode: "bearer"
	tokenRef: file: "secrets/control-token"
}
