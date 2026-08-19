package packager

import (
	"context"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// Null returns the M0 packaging stage: a transform that forwards nothing and
// closes its output when its input closes.
//
// The return type is written out rather than named hub.Transform because
// internal/hub imports this package; the two are the same function type at the
// call site.
//
// It exists so the supervised chain has the shape M1 drops CMAF fragmentation
// into — same signature, same ownership contract, same place in the pipeline —
// and so the supervisor never learns what a packager is.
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
				}
			}
		}()

		return out, nil
	}
}
