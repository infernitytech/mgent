package server

import (
	"testing"

	"multiclaude/internal/proto"
)

// The project assistant must reach a machine whose slots are all taken,
// must not take a slot itself, must be the only session a message addressed
// to it reaches, and must resume its conversation on the next message.
func TestAssistantOutsideConcurrency(t *testing.T) {
	s, err := New(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	mustExec := func(q string, args ...any) {
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	mustExec(`INSERT INTO projects(slug,name,description,default_branch,review_mode,instructions,created_at) VALUES('p','P','','main','agent','',?)`, now())
	var pid int64
	s.db.QueryRow(`SELECT id FROM projects WHERE slug='p'`).Scan(&pid)
	mustExec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen) VALUES('n1','box','["worker"]',1,?)`, now())
	mustExec(`INSERT INTO node_projects(node_id,project_id) VALUES('n1',?)`, pid)
	s.insertRun("r-work", pid, nil, "n1", "work", &proto.Assignment{}, nil) // the only slot is busy
	p, _ := s.projectByID(pid)

	s.messageAssistant(p, "human", "what is left to do?")
	cmds := s.drain("n1")
	if len(cmds) != 1 || cmds[0].Type != "assign" || cmds[0].Assignment.Kind != "chat" || cmds[0].Assignment.Workspace != "assistant" {
		t.Fatalf("expected one assistant assignment (as a chat session), got %+v", cmds)
	}
	a := cmds[0].Assignment
	if got := s.runningCount("n1"); got != 1 {
		t.Fatalf("the assistant must not take a slot: running count %d, want 1", got)
	}
	if run := s.runningAssistant(pid); run == nil || run.ID != a.RunID {
		t.Fatalf("assistant run not found")
	}

	// A second message goes into the running turn, not to the work session.
	s.messageAssistant(p, "human", "and also this")
	cmds = s.drain("n1")
	if len(cmds) != 1 || cmds[0].Type != "message" || cmds[0].RunID != a.RunID {
		t.Fatalf("expected the message injected into the assistant only, got %+v", cmds)
	}

	mustExec(`UPDATE runs SET session_id='sess-1' WHERE id=?`, a.RunID)
	s.finishRun(a.RunID, proto.RunFinish{Status: "succeeded", SessionID: "sess-1"})
	s.messageAssistant(p, "human", "next question")
	cmds = s.drain("n1")
	if len(cmds) != 1 || cmds[0].Assignment == nil || cmds[0].Assignment.ResumeSession != "sess-1" {
		t.Fatalf("next turn must resume the conversation, got %+v", cmds)
	}

	// After a reset the running turn must not bring the old conversation back.
	next := cmds[0].Assignment.RunID
	s.resetAssistant(pid)
	s.finishRun(next, proto.RunFinish{Status: "succeeded", SessionID: "sess-1"})
	s.messageAssistant(p, "human", "fresh start")
	cmds = s.drain("n1")
	if len(cmds) != 1 || cmds[0].Assignment == nil || cmds[0].Assignment.ResumeSession != "" {
		t.Fatalf("after a reset the conversation must start fresh, got %+v", cmds)
	}
}
