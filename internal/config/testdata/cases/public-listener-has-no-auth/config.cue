// SEC-1 as a type: only the control listener has an auth block, so asking for a
// credential on the delivery origin is a validation error rather than a setting
// the node accepts and ignores.
listeners: public: auth: mode: "bearer"
