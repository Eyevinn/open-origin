package demux

import (
	"context"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Null returns the M0 demux stage: a transform that forwards nothing and closes
// its output when its input closes.
//
// The return type is written out rather than named hub.Transform because
// internal/hub imports this package; the two are the same function type at the
// call site.
//
// What it is here to hold is the close discipline, not the demuxing: the stage
// creates the channel it returns and is the only thing that closes it, and it
// cannot close its input because it received a receive-only channel. That is
// NFR-4's single-owner rule as a compile-time fact rather than a convention, and
// M1's real PAT/PMT/PES demuxer inherits it by keeping the same signature.
func Null() func(context.Context, <-chan api.MediaUnit) (<-chan api.MediaUnit, error) {
	return func(ctx context.Context, in <-chan api.MediaUnit) (<-chan api.MediaUnit, error) {
		out := make(chan api.MediaUnit)

		go func() {
			defer close(out)
			for {
				select {
				case <-ctx.Done():
					return
				case _, ok := <-in:
					if !ok {
						return
					}
					// Forwards nothing: the null pipeline carries no media, and
					// a stage that quietly passed units through would make the
					// M1 swap look like a no-op when it is not.
				}
			}
		}()

		return out, nil
	}
}
