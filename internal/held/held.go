package held

// State is where a hold stands.
type State int

const (
	// Off lets every item through to its file.
	Off State = iota
	// On keeps every item until Release or Drop.
	On
	// Dropped discards every item for good.
	Dropped
)

// Kept is a hold and the items it keeps, in order. The zero value is Off. It
// does no locking: its owner locks it as it locks the file it holds.
type Kept[T any] struct {
	state State
	items []T
}

// State reports where the hold stands.
func (k *Kept[T]) State() State {
	return k.state
}

// Hold keeps every later item. A dropped hold stays dropped.
func (k *Kept[T]) Hold() {
	if k.state == Off {
		k.state = On
	}
}

// Keep keeps item; its owner calls it only while the hold is On.
func (k *Kept[T]) Keep(item T) {
	k.items = append(k.items, item)
}

// Drop discards what is kept and holds every later item out for good.
func (k *Kept[T]) Drop() {
	k.state, k.items = Dropped, nil
}

// Release answers what was kept, in order, and lets later items through. After
// Drop it answers nothing and the hold stays dropped.
func (k *Kept[T]) Release() []T {
	if k.state == Dropped {
		return nil
	}
	items := k.items
	k.state, k.items = Off, nil
	return items
}
