package ingest

// inQueue asks a UDP socket for the bytes waiting in its queue, zero when none
// waits (queued): FIONREAD, _IOR('f', 127, int) in <sys/filio.h>, which neither
// syscall nor golang.org/x/sys/unix defines for darwin.
const inQueue = 0x4004667f
