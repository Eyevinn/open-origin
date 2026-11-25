package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The resumption record, and why this tier keeps one at all.
//
// HighestConfigID reads the one durable fact the directory names already carry:
// how far a channel's numbering got. It is enough to keep two runs out of
// one namespace and it is not enough to put a restart back into its own, because
// "the same Configuration continuing" is a comparison — the grid, the track set
// and every track's parameter sets (internal/channel's `matches`) — and a
// directory name carries none of that. In the standalone profile there is
// nowhere else to read it from: internal/timeline's log lives in the process, so
// a restarted node projects an empty log and every restart is a mint. The whole
// of the previous window then sits under a ConfigID no manifest mentions again
// (#116).
//
// So this file persists the one event that answers the comparison: the latest
// api.ConfigurationOpened for the channel, beside its namespaces at
// segdir/{channel}/.configuration. It is the record and not a hash of one,
// because the comparison already exists and takes an event — api.TimingLockAt
// over this single row yields exactly the `prior` the in-process projection
// would have yielded, so the restart runs the same comparison on the same shape
// rather than a second, weaker one written for disk.
//
// **The guard is as durable as the hazard, and no more**, which is the sentence
// HighestConfigID's own doc comment ends on. Without segdir there is no record
// and no bytes to resume. With the timeline's database under segdir (HA-1,
// #2259) the projection answers for itself, and the record is read only when the
// log holds no Configuration for the channel: a segdir written before the
// database, a database that would not open or was set aside after a failed
// write, or a channel the log has never seen. It is still written on every open, so such a start has it. The record
// exists precisely where the problem does.
//
// It is deliberately *not* an index of what is on the volume, and it does not
// need to be one. This record answers which namespace the run continues in; the
// positions under that namespace answer for themselves, because every committed
// pack carries its own index and CommittedPositions reads it (#119). Those are
// two different questions with two different durable answers, and keeping them
// apart is what lets a record that is missing or corrupt cost one resumption
// rather than a window advertised over media nobody can name.

// configurationRecordName is the record's file name. It sits at the ConfigID
// level — a sibling of the namespace directories rather than a child of one,
// because it describes the channel's numbering and not one number's contents —
// and it is hidden, for the reason .open-origin-segdir is: an operator listing
// segdir is looking for media.
const configurationRecordName = ".configuration"

// configurationRecord is the record's framing on disk: the event's wire
// discriminator beside its payload.
//
// The discriminator is stored rather than assumed, even though this file only
// ever holds one event type. api.UnmarshalEvent takes a type and refuses one it
// does not know, and that refusal is the check that makes a file written by a
// future binary — or by something else entirely — read as "nothing to resume"
// instead of as a payload decoded against the wrong struct. The alternative,
// storing the bare payload and naming the type here, would make this file a
// second place the taxonomy is written down.
type configurationRecord struct {
	Type  api.EventType   `json:"type"`
	Event json.RawMessage `json:"event"`
}

// ErrRecordCorrupt reports a resumption record that is on the volume and does
// not decode: truncated, framed in something this binary does not recognise, or
// holding an event that is not a ConfigurationOpened.
//
// It is returned *with* an absent answer rather than instead of one, and that
// pairing is the whole point. The caller's behaviour is the same as for a volume
// with no record at all — mint above the namespaces, which is what every run did
// before the record existed — but the two are not the same thing to an operator.
// A missing record is a first start. A corrupt one is a file that will go on
// being corrupt at every start, producing exactly the symptom the operator is
// looking at (a new namespace every restart) with nothing anywhere saying why,
// until somebody thinks to delete it.
var ErrRecordCorrupt = errors.New("store: the resumption record does not decode")

// RecordConfiguration writes the Configuration a run has just opened for one
// channel, replacing whatever the channel's previous Configuration left.
//
// Replacing and not appending: the record describes the *highest* namespace on
// the volume, which is the only one a restart may resume into. A reconfiguration
// mid-run mints above the floor, so the newest event is also the highest number,
// and a record still naming the one before it would describe a namespace lower
// than the directory names show — which the reader is obliged to refuse.
//
// Temp file plus rename, so a reader never sees half a record: a crash between
// the two leaves the previous run's record intact, which is a resumption
// decision made on older but complete evidence rather than on a truncated file.
// The file is synced before the rename because the point of the record is to
// survive the process that wrote it, and an unsynced rename can leave the name
// pointing at a file whose bytes never reached the volume.
//
// It takes no lock, for HighestConfigID's reason rather than by omission: s.dir
// is fixed at construction and this writes one file beside the layout, so there
// is nothing here that s.mu — which owns this tier's books — protects.
func (s *Spill) RecordConfiguration(channel api.ChannelID, opened api.ConfigurationOpened) error {
	// The grid first and whatever the volume does next: the packs this
	// Configuration cuts are cut on it, write or no write of the record.
	s.grids.record(channel, opened)
	write := func() error { return s.writeConfiguration(channel, opened) }
	return s.unlessHeld(heldWrite{write: write}, write)
}

// writeConfiguration is RecordConfiguration's write, once the tier is not held.
func (s *Spill) writeConfiguration(channel api.ChannelID, opened api.ConfigurationOpened) error {
	eventType, payload, err := api.MarshalEvent(opened)
	if err != nil {
		return fmt.Errorf("store: encoding %s's resumption record: %w", channel, err)
	}
	body, err := json.Marshal(configurationRecord{Type: eventType, Event: payload})
	if err != nil {
		return fmt.Errorf("store: framing %s's resumption record: %w", channel, err)
	}

	dir := filepath.Join(s.dir, pathComponent(string(channel)))
	if err = os.MkdirAll(dir, spillDirMode); err != nil {
		return fmt.Errorf("store: making %s for the resumption record: %w", dir, err)
	}

	temp, err := os.CreateTemp(dir, configurationRecordName+".*")
	if err != nil {
		return fmt.Errorf("store: opening a temporary file for %s's resumption record: %w", channel, err)
	}
	path := temp.Name()
	if err = writeAndSync(temp, body); err != nil {
		_ = temp.Close()
		_ = os.Remove(path)
		return fmt.Errorf("store: writing %s: %w", path, err)
	}
	// The mode before the rename, because os.CreateTemp opens at 0600 and every
	// other file this tier leaves on the volume is readable the same way.
	if err = temp.Chmod(spillFileMode); err != nil {
		_ = temp.Close()
		_ = os.Remove(path)
		return fmt.Errorf("store: setting the mode of %s: %w", path, err)
	}
	if err = temp.Close(); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("store: closing %s: %w", path, err)
	}
	if err = os.Rename(path, filepath.Join(dir, configurationRecordName)); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("store: putting %s's resumption record in place: %w", channel, err)
	}
	return nil
}

// ConfigurationRecord reads back the Configuration the previous run of this
// channel last opened, or reports that there is none.
//
// **Absent is an answer and not a failure**, and that is the opposite posture
// from HighestConfigID's a few hundred lines away. The floor is an invariant: a
// segdir it could not read would let this run mint into a namespace whose
// contents it cannot see, which is the collision ADR-0004's numbering exists to
// close, so it reports the failure. This record only ever *saves* a mint. A
// record that is missing, truncated, framed in something this binary does not
// recognise, or holding some other event costs one resumption and leaves the run
// minting above the volume — which is exactly what every run did before the
// record existed. So all of those answer the same way: nothing to resume.
//
// **The bool and the error are two different questions**, and both are answered.
// The bool is "may this run resume", and it is false for every failure here. The
// error is "is there something on this volume somebody should look at", and it
// separates the two cases that look identical from the outside: a volume with no
// record answers no error, because that is a first start; a record that is there
// and does not decode answers ErrRecordCorrupt, and a volume that refused the
// read answers the read's own error. Both are logged by internal/channel and
// neither refuses the open.
func (s *Spill) ConfigurationRecord(channel api.ChannelID) (api.ConfigurationOpened, bool, error) {
	return ReadConfigurationRecord(s.dir, channel)
}

// ReadConfigurationRecord is ConfigurationRecord over a segdir named by path,
// for a reader that holds no Spill: it reads the one file and opens nothing
// else, where NewSpill would create the directory (hack/packextract, #1538).
func ReadConfigurationRecord(segdir string, channel api.ChannelID) (api.ConfigurationOpened, bool, error) {
	path := filepath.Join(segdir, pathComponent(string(channel)), configurationRecordName)
	body, err := os.ReadFile(path) //nolint:gosec // the path is the segdir plus a sanitised channel id, not request input
	switch {
	case errors.Is(err, os.ErrNotExist):
		return api.ConfigurationOpened{}, false, nil
	case err != nil:
		return api.ConfigurationOpened{}, false,
			fmt.Errorf("store: reading %s for the Configuration it last opened: %w", path, err)
	}

	var framed configurationRecord
	if err = json.Unmarshal(body, &framed); err != nil {
		return api.ConfigurationOpened{}, false, fmt.Errorf("%w: %s: %w", ErrRecordCorrupt, path, err)
	}
	if framed.Type == "" || len(framed.Event) == 0 {
		return api.ConfigurationOpened{}, false,
			fmt.Errorf("%w: %s carries no event", ErrRecordCorrupt, path)
	}
	event, err := api.UnmarshalEvent(framed.Type, framed.Event)
	if err != nil {
		return api.ConfigurationOpened{}, false, fmt.Errorf("%w: %s: %w", ErrRecordCorrupt, path, err)
	}
	opened, isConfiguration := event.(api.ConfigurationOpened)
	if !isConfiguration {
		return api.ConfigurationOpened{}, false, fmt.Errorf(
			"%w: %s holds a %s and not a Configuration", ErrRecordCorrupt, path, framed.Type)
	}
	return opened, true, nil
}

// isConfigurationRecord reports whether one entry at the ConfigID level is this
// tier's resumption record: the exact name, and a regular file.
//
// Regular for isPackFile's reason — a symlink named .configuration is not
// something this tier wrote, and unlinking one under a removed channel would
// reach outside segdir — and a *directory* of that name is left to the ordinary
// rule, which counts it Foreign and leaves it strictly alone.
func isConfigurationRecord(entry os.DirEntry) bool {
	return entry.Type().IsRegular() && entry.Name() == configurationRecordName
}

// isConfigurationRecordTemp reports whether one entry at the ConfigID level is
// the half-written side of a RecordConfiguration that never reached its rename.
//
// The write is temp file plus rename precisely so a reader never sees half a
// record, and the price of that is a file the process may die holding:
// os.CreateTemp turns the pattern below into `.configuration.` plus a random
// suffix, which is a sibling of the namespaces and of the record itself. Left
// unrecognised it is counted Foreign at every start for the life of the volume,
// and — because the sweep's `emptied` is what lets removeDir run — it pins the
// directory of a channel an operator has removed, which is the exact failure
// sweep.record exists to prevent. So the sweep knows this name too, and unlinks
// it under *any* channel: a temp is by construction not the record, nothing
// reads it, and no run will ever come back to finish it.
//
// The record itself is excluded by the prefix carrying the separator, so
// ".configuration" is never matched here.
func isConfigurationRecordTemp(entry os.DirEntry) bool {
	return entry.Type().IsRegular() &&
		strings.HasPrefix(entry.Name(), configurationRecordName+".")
}
