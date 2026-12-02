package server

import (
	"net/http"
	"sync"
	"time"

	"mgent/internal/proto"
)

// Machine load: runners report utilisation every 10 s. It is kept in memory
// only and pushed to the web UI as "load" events.

var (
	loadMu sync.Mutex
	loads  = map[string]*proto.Load{}
)

// loadOf returns the last report of a machine, or nil if it is stale.
func loadOf(nodeID string) *proto.Load {
	loadMu.Lock()
	defer loadMu.Unlock()
	l := loads[nodeID]
	if l == nil || time.Since(time.UnixMilli(l.TS)) > time.Minute {
		return nil
	}
	c := *l
	return &c
}

func (s *Server) runnerLoad(w http.ResponseWriter, r *http.Request) {
	var l proto.Load
	if err := readJSON(r, &l); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	id := nodeFrom(r)
	if id == "" {
		httpErr(w, 401, "machine token required")
		return
	}
	l.TS = now() // server clock: machines' clocks may differ
	loadMu.Lock()
	loads[id] = &l
	loadMu.Unlock()
	if l.Account != "" {
		if res, _ := s.db.Exec(`UPDATE nodes SET claude_account=? WHERE id=? AND claude_account<>?`, l.Account, id, l.Account); res != nil {
			if n, _ := res.RowsAffected(); n > 0 {
				s.emit(event{Type: "nodes"})
			}
		}
	}
	s.emit(event{Type: "load", Data: map[string]any{"node_id": id, "load": l}})
	w.WriteHeader(204)
}

// Draining runners: they wait for their sessions to end before updating.
var (
	draining   = map[string]string{}    // node id → version (guarded by loadMu)
	drainStart = map[string]time.Time{} // node id → start of the current drain window
)

// A drain only holds back new work for a while: a machine with long sessions
// would otherwise leave its free slots idle for hours after every server
// update. After drainHold it gets work again (it updates whenever it happens to
// be idle) and after drainPause the next drain window starts. Applies to old
// runners too, which accept assignments while they wait to update.
const (
	drainHold  = 15 * time.Minute
	drainPause = 2 * time.Hour
)

func setDraining(nodeID, version string) {
	loadMu.Lock()
	defer loadMu.Unlock()
	if version == "" {
		delete(draining, nodeID)
		delete(drainStart, nodeID)
	} else {
		draining[nodeID] = version
		if _, ok := drainStart[nodeID]; !ok {
			drainStart[nodeID] = time.Now()
		}
	}
}

// selfUpdate: what each runner last said about following server updates.
var selfUpdate = map[string]bool{} // node id → follows updates (guarded by loadMu)

func setSelfUpdate(nodeID string, req proto.PollRequest) {
	v := req.AutoUpdate // older runners: the best we know
	if req.SelfUpdate != nil {
		v = *req.SelfUpdate
	}
	loadMu.Lock()
	selfUpdate[nodeID] = v
	loadMu.Unlock()
}

func selfUpdateOf(nodeID string) *bool {
	loadMu.Lock()
	defer loadMu.Unlock()
	if v, ok := selfUpdate[nodeID]; ok {
		return &v
	}
	return nil
}

func drainingTo(nodeID string) string {
	loadMu.Lock()
	defer loadMu.Unlock()
	return draining[nodeID]
}

// drainHoldsWork: the machine is draining for an update and should get no new work right now.
func drainHoldsWork(nodeID string) bool {
	loadMu.Lock()
	defer loadMu.Unlock()
	if draining[nodeID] == "" {
		return false
	}
	t := drainStart[nodeID]
	if since := time.Since(t); since > drainHold+drainPause {
		drainStart[nodeID] = time.Now() // next window
		return true
	} else {
		return since < drainHold
	}
}
