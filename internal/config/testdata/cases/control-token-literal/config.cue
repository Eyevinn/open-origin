// OPS-5 on the control token: a literal here is the operator having pasted the
// credential into the document, so the rejection must name the rule and must
// not echo the value — this message is logged and returned over HTTP.
listeners: control: auth: {
	mode:     "bearer"
	tokenRef: "s3cr3t-control-token"
}
