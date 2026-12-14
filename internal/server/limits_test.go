package server

import (
	"strings"
	"testing"
	"time"

	"mgent/internal/proto"
)

func TestLimitFromText(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	for _, c := range []struct {
		text  string
		msg   string // the message must contain it
		reset func(start time.Time) int64
	}{
		{"Claude AI usage limit reached|1797300000", "Claude AI usage limit reached", func(time.Time) int64 { return 1797300000_000 }},
		{"You've hit your weekly limit · resets Dec 18, 3pm (Europe/Berlin)", "weekly limit", func(s time.Time) int64 {
			r := time.Date(s.In(berlin).Year(), 12, 18, 15, 0, 0, 0, berlin)
			if !r.After(s) {
				r = r.AddDate(1, 0, 0)
			}
			return r.UnixMilli()
		}},
		{"5-hour limit reached ∙ resets 3pm", "5-hour limit", func(s time.Time) int64 {
			r := time.Date(s.Year(), s.Month(), s.Day(), 15, 0, 0, 0, s.Location())
			if !r.After(s) {
				r = r.AddDate(0, 0, 1)
			}
			return r.UnixMilli()
		}},
		{"stream error\nYou've hit your usage limit. Upgrade to Pro (https://chatgpt.com/explore/pro), or try again in 2 days 3 hours 5 minutes.", "usage limit",
			func(s time.Time) int64 { return s.Add(51*time.Hour + 5*time.Minute).UnixMilli() }},
		{`[API Error: Quota exceeded for quota metric 'Generate Content API requests per minute'. Please retry in 23.5s]`, "Quota exceeded",
			func(s time.Time) int64 { return s.Add(23500 * time.Millisecond).UnixMilli() }},
		{`API Error: 429 {"type":"error","error":{"type":"rate_limit_error"}}`, "429", func(s time.Time) int64 { return s.Add(rateLimitRetry).UnixMilli() }},
	} {
		start := time.Now()
		l := limitFromText(c.text)
		if l == nil {
			t.Errorf("%q: not recognised", c.text)
			continue
		}
		if !strings.Contains(l.Message, c.msg) || strings.Contains(l.Message, "|") {
			t.Errorf("%q: message %q", c.text, l.Message)
		}
		if want := c.reset(start); l.ResetsAt < want-2000 || l.ResetsAt > want+2000 {
			t.Errorf("%q: resets %v, want %v", c.text, time.UnixMilli(l.ResetsAt), time.UnixMilli(want))
		}
	}
	for _, text := range []string{"", "claude exited: exit status 1", "error: tests failed in limits_test.go"} {
		if l := limitFromText(text); l != nil {
			t.Errorf("%q: taken for a limit: %+v", text, l)
		}
	}
}

func TestLimitFromEvent(t *testing.T) {
	l, _ := limitFromEvent("rate_limit_event", []byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1797300000,"rateLimitType":"seven_day"}}`))
	if l == nil || l.Warning || l.ResetsAt != 1797300000_000 || l.Message != "Weekly limit reached" {
		t.Fatalf("rejected: %+v", l)
	}
	l, _ = limitFromEvent("rate_limit_event", []byte(`{"type":"rate_limit_event","rate_limit_info":{"status":"allowed_warning","utilization":0.91,"rateLimitType":"five_hour"}}`))
	if l == nil || !l.Warning || l.Message != "91% of the 5-hour limit used" {
		t.Fatalf("warning: %+v", l)
	}
	if l, clear := limitFromEvent("rate_limit_event", []byte(`{"rate_limit_info":{"status":"allowed"}}`)); l != nil || clear {
		t.Fatalf("allowed: %+v %v", l, clear)
	}
	if l, clear := limitFromEvent("result", []byte(`{"type":"result","is_error":true,"result":"You've hit your limit · resets 5pm"}`)); l == nil || clear {
		t.Fatalf("error result: %+v %v", l, clear)
	}
	if l, clear := limitFromEvent("result", []byte(`{"type":"result","is_error":false,"result":"done; we hit the rate limit in tests"}`)); l != nil || !clear {
		t.Fatalf("a successful turn clears: %+v %v", l, clear)
	}
}

// A limited agent takes no work on that machine; others still do, and the
// limit can be lifted.
func TestBackendLimitDispatch(t *testing.T) {
	s, err := New(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	infos := jsonStr([]proto.BackendInfo{{ID: "claude", Path: "/x", Auth: proto.AuthOK}, {ID: "codex", Path: "/x", Auth: proto.AuthOK}})
	s.db.Exec(`INSERT INTO nodes(id,name,roles,max_conc,last_seen,backends,backend_cfg) VALUES('n1','n1','["worker"]',2,?,?,?)`, now(), infos, `{"codex":{"enabled":true}}`)
	node := func() *Node {
		n, err := s.node("n1")
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if !node().usable("claude") {
		t.Fatal("claude should be usable")
	}
	s.setBackendLimit("n1", "claude", &BackendLimit{Message: "Weekly limit reached", ResetsAt: now() + 3600_000, At: now(), RunID: "r1"})
	n := node()
	if n.usable("claude") || !n.usable("codex") {
		t.Fatal("claude must be held back, codex not")
	}
	if c, ok := chooseAgent(n, "claude, codex", ""); !ok || c.Backend != "codex" {
		t.Fatalf("should fall back to codex: %+v", c)
	}
	if !s.runHitLimit("n1", "claude", "r1") || s.runHitLimit("n1", "claude", "r2") {
		t.Fatal("runHitLimit")
	}
	if note := limitNote([]*Node{n}); !strings.Contains(note, "Claude on n1") {
		t.Fatalf("note: %q", note)
	}
	// a warning doesn't lift it
	s.setBackendLimit("n1", "claude", &BackendLimit{Message: "90% used", At: now(), Warning: true})
	if node().usable("claude") {
		t.Fatal("warning lifted the limit")
	}
	s.clearLimitAfterSuccess("n1", "claude")
	if !node().usable("claude") || node().Backends[0].Limit != nil {
		t.Fatal("success should lift it")
	}
	// expired limits don't hold
	s.setBackendLimit("n1", "claude", &BackendLimit{Message: "x", ResetsAt: now() - 1, At: now() - 10})
	if !node().usable("claude") {
		t.Fatal("expired limit holds")
	}
}
