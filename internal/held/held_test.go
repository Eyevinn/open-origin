package held

import (
	"slices"
	"testing"
)

// TestAHoldKeepsInOrderAndADropSticks walks the three states a takeover's hold
// runs (dev-2264, dev-2387): Release answers what was kept, in order, and turns it
// off; Drop discards and sticks, so neither a later Hold nor a Release undoes
// it, and a Release after it answers nothing.
func TestAHoldKeepsInOrderAndADropSticks(t *testing.T) {
	var k Kept[int]
	if k.State() != Off || k.Release() != nil {
		t.Fatalf("a zero hold is %v and releases items, want Off and none", k.State())
	}

	k.Hold()
	k.Keep(1)
	k.Keep(2)
	k.Hold()
	if k.State() != On {
		t.Fatalf("a hold held twice is %v, want On", k.State())
	}
	if got := k.Release(); !slices.Equal(got, []int{1, 2}) || k.State() != Off {
		t.Fatalf("Release answered %v and left %v, want [1 2] and Off", got, k.State())
	}

	k.Hold()
	k.Keep(3)
	k.Drop()
	k.Hold()
	if k.State() != Dropped {
		t.Fatalf("a dropped hold held again is %v, want Dropped", k.State())
	}
	if got := k.Release(); got != nil || k.State() != Dropped {
		t.Fatalf("Release after Drop answered %v and left %v, want nothing and Dropped", got, k.State())
	}
}
