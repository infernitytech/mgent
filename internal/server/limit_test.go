package server

import (
	"strings"
	"testing"

	"multiclaude/internal/proto"
)

// A project's limit holds over all machines, counts work and review sessions
// only, and doesn't hold back other projects.
func TestProjectMaxRuns(t *testing.T) {
	s, err := New(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	mustExec := func(q string, args ...any) {
		if _, err := s.db.Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	ids := map[string]int64{}
	for _, slug := range []string{"p", "q"} {
		mustExec(`INSERT INTO projects(slug,name,description,default_branch,review_mode,instructions,created_at) VALUES(?,'P','','main','agent','',?)`, slug, now())
		p, _ := s.projectBySlug(slug)
		if p.MaxRuns != 0 {
			t.Fatalf("default must be unlimited")
		}
		ids[slug] = p.ID
		for n := 1; n <= 5; n++ {
			mustExec(`INSERT INTO issues(project_id,number,title,body,status,priority,created_at,updated_at) VALUES(?,?,'t','','todo',2,?,?)`, p.ID, n, now(), now())
		}
	}
	var nodes []*Node
	for _, id := range []string{"n1", "n2"} {
		mustExec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen) VALUES(?,?,'["worker"]',9,?)`, id, id, now())
		mustExec(`INSERT INTO node_projects(node_id,project_id) VALUES(?,?)`, id, ids["p"])
		n, err := s.node(id)
		if err != nil {
			t.Fatal(err)
		}
		n.Projects = []int64{ids["p"]}
		nodes = append(nodes, n)
	}
	mustExec(`UPDATE projects SET max_runs=2 WHERE slug='p'`)
	s.insertRun("r-chat", ids["p"], nil, "n1", "chat", &proto.Assignment{}, nil)
	s.insertRun("r-asst", ids["p"], nil, "n1", assistantKind, &proto.Assignment{}, nil)

	first := s.claimWork(nodes[0], 1)
	if len(first) != 1 {
		t.Fatalf("first claim: %d", len(first))
	}
	if c := s.claimWork(nodes[1], 5); len(c) != 1 {
		t.Fatalf("other machine: %d, want 1", len(c))
	}
	nodes[0].Projects = []int64{ids["p"], ids["q"]}
	if c := s.claimWork(nodes[0], 3); len(c) != 3 || s.projectRunning(ids["q"]) != 3 {
		t.Fatalf("the full project must not hold back the other: %d", len(c))
	}
	nodes[0].Projects = []int64{ids["p"]}
	p, _ := s.projectBySlug("p")
	i, _ := s.issueByNumber(p.ID, 5)
	nodes[0].Online = true
	if w := s.waitReason(p, i, nodes[:1], map[string]int{}, nil); !strings.Contains(w, "2 of 2") {
		t.Fatalf("wait reason: %q", w)
	}
	s.finishRun(first[0].Assignment.RunID, proto.RunFinish{Status: "lost"})
	if c := s.claimWork(nodes[0], 5); len(c) != 1 {
		t.Fatalf("after one ended: %d, want 1", len(c))
	}
	mustExec(`UPDATE projects SET max_runs=0 WHERE slug='p'`)
	if c := s.claimWork(nodes[0], 2); len(c) != 2 {
		t.Fatalf("unlimited again: %d, want 2", len(c))
	}
}
