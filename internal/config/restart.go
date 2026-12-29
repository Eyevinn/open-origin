package config

import (
	"reflect"
	"strings"
)

// A listener is configured when it binds, and a node binds its listeners once:
// the delivery origin and the control listener in internal/output, the three
// contribution doors and the control credential in cmd/open-origin's serve. A
// reload or a control transaction that changes one of those fields validates,
// applies the rest of the document and answers with a plan, and the listener
// goes on running with what it bound (dev-494). RestartRequired is how the node
// says so instead of reporting a change it did not make.
//
// logging and node are read at startup the same way (dev-532): serve builds the
// logger's handler and time zone once, and opens the spill tier once, on the
// directory and quota the node started with.

// reloadedFields are the listeners.*, logging.* and node.* fields a running
// node does read again for every generation it applies. The list is of
// exceptions on purpose: every other field under those three sections — one
// added tomorrow included — is reported as taking effect on restart until
// somebody shows that it is re-read and names it here. The failure that
// direction risks is a warning an operator did not need, where the other would
// be a change the node reports and ignores.
var reloadedFields = map[string]bool{
	// The reconcile and the drain read it off the generation they run under
	// (cmd/open-origin's reconcileGeneration and drain).
	"listeners.drainTimeout": true,

	// The eRTMP keyring resolves the fallback key for every generation, beside
	// each input's own (dev-456, cmd/open-origin's ertmpKeys).
	"listeners.rtmp.streamKeyRef": true,

	// The logger's level is a slog.LevelVar, and every generation's install
	// sets it (dev-532, cmd/open-origin's resolveGeneration).
	"logging.level": true,

	// Admission: every reconcile weighs every channel, changed or not, against
	// the generation's own role and gates (internal/hub's plan).
	"node.role":        true,
	"node.maxChannels": true,
	"node.maxUnits":    true,

	// The hub builds a channel's supervision policy from the generation it
	// holds when it installs that channel (internal/hub's installChannel). An
	// edit reaches every channel a reload starts or restarts, and not a channel
	// the reload leaves running unchanged.
	"node.restart": true,

	// Inert until HA is built: what it changes is what the node says about
	// itself, and /api/streams reads ha_profile off the current generation.
	"node.postgres": true,
}

// readLive is the sections of Config RestartRequired does not walk, each with
// what answers for it. Every other exported section is walked, one added
// tomorrow included, so a section nobody classified is reported as taking effect
// on restart (dev-773), the direction reloadedFields takes inside a section.
var readLive = map[string]string{
	// Moved by every generation's install (cmd/open-origin's resolveGeneration,
	// previewLimits, dev-534).
	"preview": "cmd/open-origin's resolveGeneration",
	// Read per request off the current snapshot (internal/monitor's /readyz and
	// /api/streams, MON-14).
	"readiness": "internal/monitor's /readyz",
	// Read per request off the current generation (internal/monitor's series
	// route, dev-1510), so an operator repoints trends without a restart.
	"prometheus": "internal/monitor's series route",
	// A channel is compared by ChannelConfig.Hash and RestartHash, per channel
	// (internal/hub's plan), and a template is already applied to the channels.
	"channels":  "ChannelConfig.RestartHash",
	"templates": "ChannelConfig.Hash, through the channels",
}

// RestartRequired names, in document order, each field of every section of
// Config but the readLive ones on which next differs from bound — the generation this node
// started on, which its listeners were bound from and its logger built from —
// and which only a restart applies. A door declared or removed is named whole.
// The names are document paths: the json tags, which roundtrip_test.go holds
// equal to the schema's field names.
//
// It compares against the bound generation and not the one before next, so a
// change the operator made two reloads ago and never restarted for is still
// named on the third, and a field put back to what the node started with is
// not. Either nil bound or next is a caller with nothing to compare, and gets
// nil.
func RestartRequired(bound, next *Config) []string {
	if bound == nil || next == nil {
		return nil
	}
	var fields []string
	for i := range reflect.TypeFor[Config]().NumField() {
		field := reflect.TypeFor[Config]().Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if !field.IsExported() || readLive[name] != "" {
			continue
		}
		changes(name, reflect.ValueOf(*bound).Field(i), reflect.ValueOf(*next).Field(i), &fields)
	}
	return fields
}

// changes walks two values of one type field by field, the way encoding/json
// names them: an embedded struct with no tag contributes its fields to the
// enclosing path. A SecretRef is one field and not two — it is the reference an
// operator replaces, whichever of env and file it names.
func changes(path string, bound, next reflect.Value, fields *[]string) {
	if reloadedFields[path] {
		return
	}
	if bound.Kind() == reflect.Pointer {
		if bound.IsNil() || next.IsNil() {
			if bound.IsNil() != next.IsNil() {
				*fields = append(*fields, path)
			}
			return
		}
		bound, next = bound.Elem(), next.Elem()
	}
	if bound.Kind() != reflect.Struct || bound.Type() == reflect.TypeFor[SecretRef]() {
		if !reflect.DeepEqual(bound.Interface(), next.Interface()) {
			*fields = append(*fields, path)
		}
		return
	}
	for i := range bound.NumField() {
		field := bound.Type().Field(i)
		if !field.IsExported() {
			continue
		}
		child := path
		if name, _, _ := strings.Cut(field.Tag.Get("json"), ","); !field.Anonymous || name != "" {
			child = path + "." + name
		}
		changes(child, bound.Field(i), next.Field(i), fields)
	}
}
