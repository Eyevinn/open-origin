// The other half of the same rule, and the worse half: a token resolved at
// startup and then never compared is a control plane that looks guarded.
listeners: control: auth: tokenRef: env: "OPEN_ORIGIN_CONTROL_TOKEN"
