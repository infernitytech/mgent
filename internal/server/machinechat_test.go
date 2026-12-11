package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"mgent/internal/proto"
)

// machineWithToken enrolls a machine with a node token, assigned to the given projects.
func machineWithToken(t *testing.T, s *Server, id, name string, projects ...string) string {
	t.Helper()
	tok := "mcn_test_" + id
	if _, err := s.db.Exec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen,token_hash) VALUES(?,?,'["worker"]',2,?,?)`, id, name, now(), tokenHash(tok)); err != nil {
		t.Fatal(err)
	}
	for _, slug := range projects {
		p, err := s.projectBySlug(slug)
		if err != nil {
			t.Fatal(err)
		}
		s.db.Exec(`INSERT INTO node_projects(node_id,project_id) VALUES(?,?)`, id, p.ID)
	}
	return tok
}

func (s *Server) queued(nodeID string) []proto.Command {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]proto.Command(nil), s.queues[nodeID]...)
}

func TestMachineChat(t *testing.T) {
	machineChatMu.Lock()
	machineChatSent = map[string][]time.Time{}
	machineChatMu.Unlock()
	s, srv := accessServer(t)
	root := caller{t: t, srv: srv, user: "root", pw: "rootpassword"}
	s.db.Exec(`INSERT INTO projects(slug,name,description,default_branch,review_mode,instructions,created_at) VALUES('q','Q','','main','agent','',?)`, now())
	p, _ := s.projectBySlug("p")
	tok := machineWithToken(t, s, "fws", "fedora-ws", "p")
	machineWithToken(t, s, "oth", "other-box", "p")
	// a running agent on another machine of the project, and the project assistant
	s.insertRun("run-agent1", p.ID, nil, "oth", "work", &proto.Assignment{}, nil)
	s.insertRun("run-asst01", p.ID, nil, "oth", assistantKind, &proto.Assignment{}, nil)
	s.db.Exec(`UPDATE runs SET status='running'`)
	m := caller{t: t, srv: srv, bearer: tok}

	// post to an assigned project, on both paths; author fields in the body are ignored
	var res struct {
		ID       int64
		Delivery string
	}
	json.Unmarshal([]byte(m.want(201, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "deployed v1.2", "author": "human", "sender": "root"})), &res)
	if res.ID == 0 || !strings.Contains(res.Delivery, "other-box/") {
		t.Fatalf("result: %+v", res)
	}
	m.want(201, "POST", "/api/projects/p/chat", map[string]any{"message": "second"})
	msgs, _ := s.messages(p.ID, 10)
	if len(msgs) != 2 {
		t.Fatalf("messages: %+v", msgs)
	}
	for _, x := range msgs {
		if x.Author != "fedora-ws" || x.Kind != scriptKind {
			t.Fatalf("sender must be the machine, marked as a script: %+v", x)
		}
	}
	q := s.queued("oth")
	if len(q) != 2 || q[0].RunID != "run-agent1" || !strings.Contains(q[0].Message, "script on machine fedora-ws") || !strings.Contains(q[0].Message, "deployed v1.2") {
		t.Fatalf("live delivery (only the agent, not the assistant): %+v", q)
	}

	// to: one machine, one agent, an unknown one
	m.want(201, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "to box", "to": "other-box"})
	m.want(201, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "to agent", "to": "other-box/run-age"})
	m.want(404, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "x", "to": "nobody"})
	if q := s.queued("oth"); len(q) != 4 || q[3].RunID != "run-agent1" {
		t.Fatalf("targeted delivery: %+v", q)
	}
	if q := s.queued("fws"); len(q) != 0 {
		t.Fatalf("no new sessions or messages for idle machines: %+v", q)
	}

	// limits
	m.want(400, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "   "})
	m.want(400, "POST", "/api/runner/projects/p/chat", map[string]any{"message": strings.Repeat("x", 4001)})
	m.want(201, "POST", "/api/runner/projects/p/chat", map[string]any{"message": strings.Repeat("ü", 4000)})

	// scope: unassigned or unknown projects
	m.want(403, "POST", "/api/runner/projects/q/chat", map[string]any{"message": "x"})
	m.want(403, "POST", "/api/projects/q/chat", map[string]any{"message": "x"})
	m.want(403, "POST", "/api/runner/projects/nope/chat", map[string]any{"message": "x"})

	// write only: no chat reading, issues, projects or admin
	m.want(401, "GET", "/api/projects/p/messages", nil)
	m.want(401, "POST", "/api/projects/p/messages", map[string]any{"body": "x"})
	m.want(401, "GET", "/api/projects/p/issues", nil)
	m.want(401, "POST", "/api/projects/p/issues", map[string]any{"title": "x"})
	m.want(401, "GET", "/api/nodes", nil)
	m.want(401, "GET", "/api/projects", nil)
	if code, _ := m.do("GET", "/api/runner/projects/p/chat", nil); code == 200 {
		t.Fatal("GET on the chat endpoint must not answer")
	}
	if code, _ := m.do("GET", "/api/projects/p/chat", nil); code == 200 {
		t.Fatal("GET on the chat alias must not answer")
	}

	// web sessions (and other credentials) post as before; the machine endpoint isn't theirs
	root.want(200, "POST", "/api/projects/p/messages", map[string]any{"body": "hello agents", "silent": true})
	if msgs, _ := s.messages(p.ID, 1); msgs[0].Author != "human" || msgs[0].Kind != "" {
		t.Fatalf("person's message: %+v", msgs[0])
	}
	root.want(401, "POST", "/api/projects/p/chat", map[string]any{"message": "x"})
	root.want(401, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "x"})

	// bad and revoked tokens
	caller{t: t, srv: srv, bearer: "mcn_bogus"}.want(401, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "x"})
	caller{t: t, srv: srv, bearer: "mcn_bogus"}.want(401, "POST", "/api/projects/p/chat", map[string]any{"message": "x"})
	root.want(204, "DELETE", "/api/nodes/fws", nil)
	m.want(401, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "x"})
	m.want(401, "POST", "/api/projects/p/chat", map[string]any{"message": "x"})
}

func TestMachineChatRateLimit(t *testing.T) {
	s, srv := accessServer(t)
	m := caller{t: t, srv: srv, bearer: machineWithToken(t, s, "rl", "ratebox", "p")}
	machineChatMu.Lock()
	delete(machineChatSent, "rl")
	machineChatMu.Unlock()
	for i := 0; i < machineChatLimit; i++ {
		m.want(201, "POST", "/api/runner/projects/p/chat", map[string]any{"message": "tick"})
	}
	req, _ := http.NewRequest("POST", srv.URL+"/api/runner/projects/p/chat", strings.NewReader(`{"message":"one too many"}`))
	req.Header.Set("Authorization", "Bearer "+m.bearer)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("over the limit: HTTP %d, Retry-After %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	// the window slides
	if ok, _ := takeMachineChatBudget("rl", time.Now().Add(machineChatWindow+time.Second)); !ok {
		t.Fatal("the limit must free up after an hour")
	}
}
