// mode and tokenRef are one decision written as two fields: "bearer" with no
// reference is a listener nothing can ever authenticate against. CUE cannot
// state the relation without a hidden assertion, so the loader does.
listeners: control: auth: mode: "bearer"
