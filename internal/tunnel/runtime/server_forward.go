package runtime

import (
	"fmt"
	"io"
	"time"
)

// handleForward serves one port-forward management request after hello. The
// owner, not the CLI, binds the TCP listeners. A foreground add keeps this
// local control connection open and owns its mappings until it ends.
func (d *daemon) handleForward(sc *serverConn) {
	f, err := readFrame(sc.conn)
	if err != nil {
		return
	}
	if f.typ != frameForwardRequest {
		_ = sc.writeError(fmt.Errorf("%w: expected forward request, got type %d", ErrProtocol, f.typ))
		return
	}
	var req forwardRequest
	if err := decodeJSONFrame(f, &req); err != nil {
		_ = sc.writeError(err)
		return
	}
	if d.forwards == nil {
		_ = sc.writeError(fmt.Errorf("%w: port forwarding is unavailable", ErrUnsupported))
		return
	}
	switch req.Action {
	case forwardActionList:
		mappings, telemetry := d.forwards.listWithTelemetry(time.Now())
		if err := sc.writeJSON(frameForwardOK, forwardResponse{Mappings: mappings, Telemetry: telemetry}); err != nil {
			return
		}
	case forwardActionAdd:
		var added []ForwardMapping
		added, err = d.forwards.add(req.Mappings, req.Foreground, sc)
		if err != nil {
			_ = sc.writeError(err)
			return
		}
		if err := sc.writeJSON(frameForwardOK, forwardResponse{Mappings: added}); err != nil {
			if req.Foreground {
				d.cleanupForegroundMappings(mappingIDs(added), sc)
			}
			return
		}
		if !req.Foreground {
			return
		}
		ids := mappingIDs(added)
		// No frames follow. EOF (CLI exit or owner shutdown) removes only the
		// mappings created by this attachment.
		_, _ = io.Copy(io.Discard, sc.conn)
		d.cleanupForegroundMappings(ids, sc)
	case forwardActionRemove:
		remaining, owners, _, err := d.forwards.remove(req.IDs, req.All, sc)
		if err != nil {
			_ = sc.writeError(err)
			return
		}
		_ = sc.writeJSON(frameForwardOK, forwardResponse{Mappings: remaining})
		for _, owner := range owners {
			owner.close()
		}
	default:
		_ = sc.writeError(fmt.Errorf("%w: unknown forward action %q", ErrProtocol, req.Action))
	}
}

// cleanupForegroundMappings removes whichever of this attachment's mappings
// still exist. An external single-mapping removal may already have removed one
// and closed the control session; the remaining mappings must not be orphaned.
func (d *daemon) cleanupForegroundMappings(ids []string, requester *serverConn) {
	wanted := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		wanted[id] = struct{}{}
	}
	existing := make([]string, 0, len(ids))
	for _, mapping := range d.forwards.list() {
		if _, ok := wanted[mapping.ID]; ok {
			existing = append(existing, mapping.ID)
		}
	}
	if len(existing) == 0 {
		return
	}
	_, owners, _, _ := d.forwards.remove(existing, false, requester)
	for _, owner := range owners {
		owner.close()
	}
}

func mappingIDs(mappings []ForwardMapping) []string {
	ids := make([]string, 0, len(mappings))
	for _, mapping := range mappings {
		ids = append(ids, mapping.ID)
	}
	return ids
}
