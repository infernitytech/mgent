package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"multiclaude/internal/proto"
)

func TestClaudeLoginFlow(t *testing.T) {
	s, err := New(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"n1", "n2"} {
		if _, err := s.db.Exec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen) VALUES(?,?,'["worker"]',1,?)`, id, id, now()); err != nil {
			t.Fatal(err)
		}
	}
	setCanClaudeLogin("n1", false)
	ui := func(h http.HandlerFunc, body any) (int, nodeLogin) {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "/x", strings.NewReader(string(b)))
		r.SetPathValue("id", "n1")
		r.SetPathValue("backend", "claude")
		w := httptest.NewRecorder()
		h(w, r)
		var l nodeLogin
		json.Unmarshal(w.Body.Bytes(), &l)
		return w.Code, l
	}
	report := func(node string, u proto.LoginUpdate) int {
		b, _ := json.Marshal(u)
		r := httptest.NewRequest("POST", "/x", strings.NewReader(string(b)))
		w := httptest.NewRecorder()
		s.runnerLogin(w, r.WithContext(context.WithValue(r.Context(), ctxNode, node)))
		return w.Code
	}

	if code, _ := ui(s.apiStartLogin, nil); code != 409 {
		t.Fatalf("old runner: got %d, want 409", code)
	}
	setCanClaudeLogin("n1", true)
	_, l := ui(s.apiStartLogin, nil)
	if cmds := s.drain("n1"); len(cmds) != 1 || cmds[0].Type != "claude_login" || cmds[0].LoginID != l.ID {
		t.Fatalf("commands %+v", cmds)
	}
	if _, again := ui(s.apiStartLogin, nil); again.ID != l.ID || len(s.drain("n1")) != 0 {
		t.Fatal("reopening the dialog must resume the running sign-in")
	}
	code := map[string]string{"id": l.ID, "code": "abc#\n def"}
	if c, _ := ui(s.apiLoginCode, code); c != 409 {
		t.Fatalf("code before the link is known: %d", c)
	}
	if c := report("n2", proto.LoginUpdate{ID: l.ID, Status: proto.LoginWaiting, URL: "https://claude.ai/x"}); c != 409 {
		t.Fatalf("another machine's report was accepted: %d", c)
	}
	report("n1", proto.LoginUpdate{ID: l.ID, Status: proto.LoginWaiting, URL: "https://claude.ai/oauth/authorize?z-abc"})
	if c, got := ui(s.apiLoginCode, code); c != 200 || got.Status != proto.LoginVerifying {
		t.Fatalf("code: %d %+v", c, got)
	}
	if cmds := s.drain("n1"); len(cmds) != 1 || cmds[0].Message != "abc#def" || cmds[0].LoginID != l.ID {
		t.Fatalf("commands %+v", cmds)
	}
	report("n1", proto.LoginUpdate{ID: l.ID, Status: proto.LoginDone, ClaudeAuth: "subscription", ClaudeAccount: "Jane"})
	if n, _ := s.node("n1"); n.ClaudeAccount != "Jane" || n.ClaudeAuth != "subscription" {
		t.Fatalf("account not updated: %+v", n)
	}

	// A machine can't send the human elsewhere; a silent one fails.
	_, l = ui(s.apiStartLogin, nil)
	report("n1", proto.LoginUpdate{ID: l.ID, Status: proto.LoginWaiting, URL: "https://claude.ai.evil.example/"})
	if _, got := ui(s.apiNodeLogin, nil); got.Status != proto.LoginFailed || got.URL != "" {
		t.Fatalf("foreign address: %+v", got)
	}
	ui(s.apiStartLogin, nil)
	s.logins["n1"].updatedAt -= 61_000
	if _, got := ui(s.apiNodeLogin, nil); got.Status != proto.LoginFailed {
		t.Fatalf("silent machine: %+v", got)
	}
}

func TestIsLoginURL(t *testing.T) {
	for u, want := range map[string]bool{
		"https://claude.ai/oauth/authorize?z-abc":       true,
		"https://claude.com/cai/oauth/authorize?code=1": true,
		"https://platform.claude.com/oauth":             true,
		"http://claude.ai/":                             false,
		"javascript:alert(1)//claude.ai":                false,
		"https://notclaude.ai/":                         false,
		"https://claude.ai@evil.example/":               false,
		"https://x@claude.ai/":                          false,
	} {
		if isLoginURL("claude", u) != want {
			t.Errorf("%s: want %v", u, want)
		}
	}
}
