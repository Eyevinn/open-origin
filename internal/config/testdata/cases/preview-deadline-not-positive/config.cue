// A zero decode deadline abandons every preview decode before it starts, so the
// endpoint would answer with the budget refusal on every request and look
// broken rather than misconfigured (MON-4).
preview: deadline: "0s"
