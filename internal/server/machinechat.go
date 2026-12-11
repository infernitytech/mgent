package server

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"mgent/internal/proto"
)

// Scripts on an enrolled machine (deploy hooks, cron jobs) post one-line status
// messages to a project's chat with the machine's node token:
//
//	POST /api/runner/projects/{slug}/chat   (also /api/projects/{slug}/chat)
//	Authorization: Bearer mcn_…
//	{"message": "deployed X", "to": "<agent id or machine name>"}
//
// The token gains write access to the chat of the projects the machine is
// assigned to and nothing else: no reading, no issues, no admin.

const (
	machineChatMaxLen = 4000      // characters per message
	machineChatLimit  = 30        // messages per machine …
	machineChatWindow = time.Hour // … in this sliding window
	scriptKind        = "script"  // Message.Kind of these messages
	maxChatBodyBytes  = 64 << 10  // request body cap
)

var (
	machineChatMu   sync.Mutex
	machineChatSent = map[string][]time.Time{} // node id → send times within the window
)

// takeMachineChatBudget counts one message for the machine. When the machine is
// over its limit it returns false and how long until the next message is allowed.
func takeMachineChatBudget(nodeID string, at time.Time) (bool, time.Duration) {
	machineChatMu.Lock()
	defer machineChatMu.Unlock()
	cut := at.Add(-machineChatWindow)
	ts := machineChatSent[nodeID]
	for len(ts) > 0 && !ts[0].After(cut) {
		ts = ts[1:]
	}
	if len(ts) >= machineChatLimit {
		machineChatSent[nodeID] = ts
		return false, ts[0].Sub(cut)
	}
	machineChatSent[nodeID] = append(ts, at)
	return true, 0
}

// isMachineChatPath: /api/projects/<slug>/chat
func isMachineChatPath(p string) bool {
	parts := strings.Split(strings.TrimPrefix(p, "/api/projects/"), "/")
	return strings.HasPrefix(p, "/api/projects/") && len(parts) == 2 && parts[0] != "" && parts[1] == "chat"
}

func (s *Server) machineChat(w http.ResponseWriter, r *http.Request) {
	nodeID := nodeFrom(r)
	if nodeID == "" {
		unauthorized(w, "a machine token is required (Authorization: Bearer mcn_…); people post with POST /api/projects/{slug}/messages")
		return
	}
	n, err := s.node(nodeID)
	if err != nil {
		unauthorized(w, "invalid or revoked machine token")
		return
	}
	slug := r.PathValue("slug")
	p, err := s.projectBySlug(slug)
	assigned := false
	if err == nil {
		for _, id := range s.nodeProjects(n.ID) {
			assigned = assigned || id == p.ID
		}
	}
	if !assigned { // unknown projects look the same: the token can't probe for them
		httpErr(w, 403, "machine "+n.Name+" is not assigned to project "+slug)
		return
	}
	var in struct {
		Message string `json:"message"`
		To      string `json:"to"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatBodyBytes)
	if err := readJSON(r, &in); err != nil {
		httpErr(w, 400, "body must be JSON: {\"message\": \"…\", \"to\": optional agent id or machine name}")
		return
	}
	msg := strings.TrimSpace(in.Message)
	if l := utf8.RuneCountInString(msg); l == 0 || l > machineChatMaxLen {
		httpErr(w, 400, fmt.Sprintf("message must be 1 to %d characters (got %d)", machineChatMaxLen, l))
		return
	}
	if ok, wait := takeMachineChatBudget(n.ID, time.Now()); !ok {
		secs := int(wait.Seconds()) + 1
		w.Header().Set("Retry-After", strconv.Itoa(secs))
		httpErr(w, 429, fmt.Sprintf("machine %s may post %d chat messages per hour; retry in %ds", n.Name, machineChatLimit, secs))
		return
	}
	m, note, err := s.postChatFromMachine(p, n, strings.TrimSpace(in.To), msg)
	if err != nil {
		httpErr(w, 404, err.Error())
		return
	}
	s.logf("audit: chat message %d from machine %s (%s) to project %s, to=%q, %d chars, from %s",
		m.ID, n.Name, n.ID, p.Slug, in.To, utf8.RuneCountInString(msg), clientIP(r))
	w.WriteHeader(201)
	writeJSON(w, map[string]any{"id": m.ID, "delivery": note})
}

// postChatFromMachine stores a script's message under the machine's name and
// injects it into running agent sessions of the project, like post_chat does
// for an agent: everyone (to=""), one agent (to="<machine>/<id>") or one
// machine's agents (to="<machine>"). It never starts new sessions.
func (s *Server) postChatFromMachine(p *Project, n *Node, to, msg string) (Message, string, error) {
	var targets []*Run
	target, body := "", msg
	switch {
	case to == "" || to == "all" || to == "*":
		for _, r := range s.projectAgents(p.ID) {
			if r.Kind != assistantKind {
				targets = append(targets, r)
			}
		}
	case strings.Contains(to, "/"):
		t, ok := s.findAgent(p.ID, to)
		if !ok {
			return Message{}, "", fmt.Errorf("no running agent %q on project %s", to, p.Slug)
		}
		targets, target, body = []*Run{t}, t.NodeID, "@"+t.handle()+" "+msg
	default:
		tn, err := s.nodeByName(to)
		if err != nil {
			if t, ok := s.findAgent(p.ID, to); ok { // bare run id
				return s.postChatFromMachine(p, n, t.handle(), msg)
			}
			return Message{}, "", fmt.Errorf("unknown machine or agent %q", to)
		}
		target = tn.ID
		for _, r := range s.projectAgents(p.ID) {
			if r.NodeID == tn.ID && r.Kind != assistantKind {
				targets = append(targets, r)
			}
		}
	}
	m := s.postMessageKind(p.ID, n.Name, target, body, scriptKind)
	if len(targets) == 0 {
		return m, "posted; no agent of this project is running there right now", nil
	}
	live := fmt.Sprintf("[Status message from a script on machine %s — not an agent, it can't read replies]\n%s", n.Name, msg)
	var d []string
	for _, t := range targets {
		s.enqueue(t.NodeID, proto.Command{Type: "message", RunID: t.ID, Message: live})
		d = append(d, t.handle())
	}
	return m, "posted and delivered live to: " + strings.Join(d, ", "), nil
}
