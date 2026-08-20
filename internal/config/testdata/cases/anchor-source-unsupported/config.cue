// ADR-0002's whole AnchorSource hierarchy is in the schema, so a later source
// needs no schema change. Only arrival-time is implemented, and a channel that
// asked for TEMI and silently got arrival-time anchoring would be a channel whose
// determinism claim is false — so the declared-but-unimplemented branches are
// refused by name.
channels: news: anchorSource: "temi"
