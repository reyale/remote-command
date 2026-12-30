package daemon

import (
	"encoding/binary"
	"slices"

	"github.com/reyale/remote-command/internal/api"
)

// A status message says how a host's agents are doing. It starts with the same
// 32 bytes as an announcement, with type 3, then:
//
//	32 revision (8) | then for each agent: name length (1), name, type, state, flags
//
// It is not signed or encrypted yet, so it is only ever used for display. An
// encrypted form can be added later as another type.
var (
	statusTypes  = []string{"claude", "codex", "agy"}
	statusStates = []string{"off", "running", "restarting", "failed", "needs setup", "stopped outside agentctl", "started outside agentctl"}

	statusActivities = []string{api.ActivityReady, api.ActivityWorking, api.ActivityWaiting, api.ActivityDone, api.ActivityError}
)

const (
	flagRemote = 1 << iota
	flagOn

	activityShift = 2 // three bits: 0, or 1 + the place in statusActivities
	activityMask  = 7

	maxStatus = 8000 // far more agents than one host can run
)

func nameOK(s string) bool { return nameRE.MatchString(s) }

func encodeStatus(id hostID, rev int64, as []api.Agent) []byte {
	p := beat{Type: typeStatus, ID: id}.encode()[:32]
	p = binary.BigEndian.AppendUint64(p, uint64(rev))
	for _, a := range as {
		if len(p)+len(a.Name)+4 > maxStatus {
			break // the rest still arrive over HTTPS
		}
		var flags byte
		if a.RemoteControl {
			flags |= flagRemote
		}
		if a.On {
			flags |= flagOn
		}
		flags |= byte(slices.Index(statusActivities, a.Activity)+1) << activityShift
		p = append(p, byte(len(a.Name)))
		p = append(p, a.Name...)
		// An unknown value becomes 255, which readers show as "unknown".
		p = append(p, byte(slices.Index(statusTypes, a.Type)), byte(slices.Index(statusStates, a.State)), flags)
	}
	binary.BigEndian.PutUint16(p[6:], uint16(len(p)))
	return p
}

func decodeStatus(p []byte) (id hostID, rev int64, as []api.Agent, ok bool) {
	if len(p) < 40 || string(p[:4]) != "AGCT" || p[4] < beatVersion || p[5] != typeStatus {
		return id, 0, nil, false
	}
	n := int(binary.BigEndian.Uint16(p[6:]))
	if n < 40 || n > len(p) {
		return id, 0, nil, false
	}
	copy(id[:], p[8:24])
	rev = int64(binary.BigEndian.Uint64(p[32:]))
	pick := func(list []string, i byte) string {
		if int(i) < len(list) {
			return list[i]
		}
		return "unknown"
	}
	for p = p[40:n]; len(p) > 0; {
		l := int(p[0])
		if len(p) < l+4 || !nameOK(string(p[1:1+l])) {
			return id, 0, nil, false
		}
		rest := p[1+l:]
		a := api.Agent{Name: string(p[1 : 1+l]), Type: pick(statusTypes, rest[0]), State: pick(statusStates, rest[1]),
			RemoteControl: rest[2]&flagRemote != 0, On: rest[2]&flagOn != 0}
		if i := int(rest[2] >> activityShift & activityMask); i > 0 && i <= len(statusActivities) {
			a.Activity = statusActivities[i-1]
		}
		as = append(as, a)
		p = rest[3:]
	}
	return id, rev, as, true
}
