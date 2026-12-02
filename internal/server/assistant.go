package server

import (
	"fmt"
	"net/http"

	"multiclaude/internal/proto"
)

// The project assistant: one conversation per project for free-form
// instructions, project-wide questions and housekeeping (creating issues,
// grooming the board) that are not issue work. Chat messages addressed to it
// reach exactly this one session instead of every agent of the project.
//
// It is started on demand and resumes the same agent session every time, so
// it remembers the conversation while costing nothing between messages. It
// does not count toward a machine's parallel-agent limit (runningCount skips
// it) and never holds GPUs. To runners it is an ordinary "chat" session in a
// dedicated workspace, so older runners handle it too.

const assistantKind = "assistant"

const assistantSchema = `
CREATE TABLE IF NOT EXISTS assistants(
  project_id INTEGER PRIMARY KEY,
  node_id TEXT NOT NULL DEFAULT '',
  session_id TEXT NOT NULL DEFAULT ''
);`

// AssistantTarget is the message target that addresses the project assistant.
const AssistantTarget = "assistant"

func assistantAuthor(nodeName string) string { return "assistant@" + nodeName }

// runningAssistant returns the project's live assistant session, if any.
func (s *Server) runningAssistant(pid int64) *Run {
	r, err := scanRun(s.db.QueryRow(runSelect+`WHERE r.project_id=? AND r.kind=? AND r.status='running' ORDER BY r.started_at DESC LIMIT 1`, pid, assistantKind))
	if err != nil {
		return nil
	}
	return r
}

// assistantHost picks the machine for a new assistant turn: the one that
// holds the conversation if it can take it (so the session can be resumed),
// otherwise the least busy online, unpaused machine assigned to the project.
func (s *Server) assistantHost(p *Project) (n *Node, agent agentChoice, session string, moved bool) {
	var prevNode string
	s.db.QueryRow(`SELECT node_id, session_id FROM assistants WHERE project_id=?`, p.ID).Scan(&prevNode, &session)
	prev, _ := sessionBackend(session)
	var best *Node
	bestLoad := 0
	for _, m := range s.projectMachines(p.ID) {
		if !m.Online || m.Paused {
			continue
		}
		c, ok := chooseAgent(m, agentSpec(assistantKind, p, nil), prev)
		if !ok {
			continue
		}
		if m.ID == prevNode {
			return m, c, session, prev != "" && c.Backend != prev
		}
		if l := s.runningCount(m.ID); best == nil || l < bestLoad {
			best, bestLoad, agent = m, l, c
		}
	}
	if best == nil {
		return nil, agent, "", false
	}
	return best, agent, "", prevNode != "" && session != ""
}

// messageAssistant delivers a message to the project assistant: injected into
// its running turn, or a new turn resuming the conversation.
func (s *Server) messageAssistant(p *Project, author, body string) string {
	if r := s.runningAssistant(p.ID); r != nil {
		s.injectIntoRun(r, fmt.Sprintf("[Project chat message from %s]\n%s", author, body))
		return "the project assistant (" + r.NodeName + ") has it"
	}
	n, agent, session, moved := s.assistantHost(p)
	if n == nil {
		return "No machine of this project with an agent it may use is online for the assistant — the message stays in the chat; send it again once a machine is online."
	}
	runID := newID()
	a := s.buildAssignment(runID, assistantKind, p, nil, n, agent, assistantPrompt(author, body))
	resume(a, session)
	s.gpuSetup(a, n, nil, false) // sees the free GPUs, reserves none
	s.insertRun(runID, p.ID, nil, n.ID, assistantKind, a, nil)
	s.db.Exec(`INSERT INTO assistants(project_id,node_id,session_id) VALUES(?,?,?)
		ON CONFLICT(project_id) DO UPDATE SET node_id=excluded.node_id, session_id=CASE WHEN assistants.node_id=excluded.node_id THEN assistants.session_id ELSE '' END`,
		p.ID, n.ID, session)
	s.expectReply(runID)
	s.enqueue(n.ID, proto.Command{Type: "assign", Assignment: a})
	s.emit(event{Type: "nodes"})
	note := "the project assistant is on it (" + n.Name + ")"
	if moved {
		note += " — its previous machine or agent is unavailable, so it starts a fresh conversation there"
	}
	return note
}

// assistantFinished remembers the session so the next turn resumes it.
func (s *Server) assistantFinished(run *Run, fin proto.RunFinish) {
	if run.SessionID != "" && fin.Status == "succeeded" {
		// The row was written when the turn started; after a reset it is gone
		// and stays gone (the reset wins over a turn that was still running).
		s.db.Exec(`UPDATE assistants SET session_id=? WHERE project_id=? AND node_id=?`, sessionRef(run.Backend, run.SessionID), run.ProjectID, run.NodeID)
	}
	if fin.Status != "succeeded" && fin.Status != "cancelled" {
		s.postMessage(run.ProjectID, assistantAuthor(run.NodeName), "reply:"+run.ID, "⚠️ the assistant's turn failed: "+firstNonEmpty(fin.Error, fin.Result))
	}
}

// resetAssistant forgets the conversation: the next message starts fresh.
func (s *Server) resetAssistant(pid int64) {
	s.db.Exec(`DELETE FROM assistants WHERE project_id=?`, pid)
}

func assistantPrompt(author, text string) string {
	return fmt.Sprintf(`[Project chat message from %s]
%s

(You are this project's assistant: the one conversation the humans use for project-wide questions, free-form instructions and housekeeping that is not an issue of its own. You are in a checkout of the project's default branch, and the conversation continues across messages, so remember standing instructions you are given. Typical jobs: answer questions about the code, the board or the agents (list_issues, get_issue, list_agents, read_chat); turn requests into well-described issues with create_issue (priority, requires, depends_on) so the swarm works on them in parallel; update, comment on or re-prioritise issues; pass instructions on to running agents with post_chat when the humans ask for that. Don't implement features yourself — that is what issues are for — unless you are explicitly asked to change code directly: then commit and push to the default branch (git pull --rebase first). Your final answer is posted to the project chat and ends this turn, so keep it concise.)`, author, text)
}

// apiAssistant tells the UI where the assistant lives and whether it is busy.
func (s *Server) apiAssistant(w http.ResponseWriter, r *http.Request) {
	p := s.projectFromReq(w, r)
	if p == nil {
		return
	}
	var nodeID, session string
	s.db.QueryRow(`SELECT node_id, session_id FROM assistants WHERE project_id=?`, p.ID).Scan(&nodeID, &session)
	out := map[string]any{"node_id": nodeID, "has_conversation": session != "", "run_id": ""}
	if nodeID != "" {
		if n, err := s.node(nodeID); err == nil {
			out["node_name"] = n.Name
		}
	}
	if run := s.runningAssistant(p.ID); run != nil {
		out["run_id"], out["node_name"] = run.ID, run.NodeName
	}
	writeJSON(w, out)
}

// apiResetAssistant starts the next assistant message in a fresh conversation.
func (s *Server) apiResetAssistant(w http.ResponseWriter, r *http.Request) {
	p := s.projectFromReq(w, r)
	if p == nil {
		return
	}
	s.resetAssistant(p.ID)
	s.postMessage(p.ID, "system", "", "↳ the project assistant's conversation was reset — the next message starts a fresh one")
	w.WriteHeader(204)
}
