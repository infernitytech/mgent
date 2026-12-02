package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"multiclaude/internal/proto"
)

// fakeClaude behaves like `claude auth login` without a terminal.
const fakeClaude = `#!/bin/sh
if [ "$3" = "--help" ]; then echo "Usage: claude auth login [options]"; exit 0; fi
echo $$ > "$(dirname "$0")/pid"
echo "Opening browser to sign in…"
echo "If the browser didn't open, visit:"
echo "https://claude.ai/oauth/authorize?z-abc"
printf "Paste code here if prompted > "
while read -r code; do
  case "$code" in
    good#state) echo "Login successful."; echo "just a warning" >&2; sleep 0.5; exit 0;;
    *#*) echo "Couldn't log in: That code wasn't accepted." >&2; exit 1;;
    *) echo "That doesn't look like the full code." >&2;;
  esac
done
sleep 60 # like the real one, it stays when stdin is closed
`

func loginRunner(t *testing.T, script string) (*Runner, chan proto.LoginUpdate, string) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	old := loginRejectDelay
	loginRejectDelay = 200 * time.Millisecond
	t.Cleanup(func() { loginRejectDelay = old })
	dir := t.TempDir()
	bin := filepath.Join(dir, "claude")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	updates := make(chan proto.LoginUpdate, 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var u proto.LoginUpdate
		json.NewDecoder(r.Body).Decode(&u)
		updates <- u
		w.WriteHeader(204)
	}))
	t.Cleanup(srv.Close)
	r := &Runner{cfg: Config{WorkDir: dir, Server: srv.URL, ClaudePath: bin}, http: srv.Client(), tools: newToolbox()}
	t.Cleanup(func() { // whatever happened: no sign-in survives the test
		r.mu.Lock()
		l := r.login
		r.mu.Unlock()
		if l != nil {
			l.cancel()
			<-l.ended
		}
	})
	r.tools.info["claude"] = proto.BackendInfo{ID: "claude", Path: bin}
	return r, updates, dir
}

func nextUpdate(t *testing.T, c chan proto.LoginUpdate, status string) proto.LoginUpdate {
	t.Helper()
	select {
	case u := <-c:
		if u.Status != status || u.ID != "l1" {
			t.Fatalf("got %+v, want status %s", u, status)
		}
		return u
	case <-time.After(10 * time.Second):
		t.Fatalf("no update, want %s", status)
	}
	panic("unreachable")
}

func TestClaudeLogin(t *testing.T) {
	r, updates, _ := loginRunner(t, fakeClaude)
	r.handle(proto.Command{Type: "claude_login", LoginID: "l1"})
	if u := nextUpdate(t, updates, proto.LoginWaiting); u.URL != "https://claude.ai/oauth/authorize?z-abc" {
		t.Fatalf("url %q", u.URL)
	}
	r.handle(proto.Command{Type: "claude_login_code", LoginID: "other", Message: "good#state"}) // not this sign-in
	// An incomplete code can be corrected in the same sign-in.
	r.handle(proto.Command{Type: "claude_login_code", LoginID: "l1", Message: "half"})
	if u := nextUpdate(t, updates, proto.LoginWaiting); !strings.Contains(u.Error, "full code") {
		t.Fatalf("error %q", u.Error)
	}
	r.handle(proto.Command{Type: "claude_login_code", LoginID: "l1", Message: "good#\n state"})
	nextUpdate(t, updates, proto.LoginDone)
}

func TestClaudeLoginRejected(t *testing.T) {
	r, updates, _ := loginRunner(t, fakeClaude)
	r.handle(proto.Command{Type: "claude_login", LoginID: "l1"})
	nextUpdate(t, updates, proto.LoginWaiting)
	r.handle(proto.Command{Type: "claude_login_code", LoginID: "l1", Message: "bad#state"})
	if u := nextUpdate(t, updates, proto.LoginFailed); u.Error != "That code wasn't accepted." {
		t.Fatalf("error %q", u.Error)
	}
}

func TestClaudeLoginCancelKillsProcess(t *testing.T) {
	r, updates, dir := loginRunner(t, fakeClaude)
	r.handle(proto.Command{Type: "claude_login", LoginID: "l1"})
	nextUpdate(t, updates, proto.LoginWaiting)
	pid, _ := os.ReadFile(filepath.Join(dir, "pid"))
	r.handle(proto.Command{Type: "claude_login_cancel", LoginID: "l1"})
	nextUpdate(t, updates, proto.LoginCancelled)
	if _, err := os.Stat("/proc/self"); err == nil {
		if _, err := os.Stat("/proc/" + strings.TrimSpace(string(pid))); err == nil {
			t.Fatal("claude is still running")
		}
	}
}

// A CLI without `auth login` must not be started with it (it would be a prompt).
func TestClaudeLoginOldCLI(t *testing.T) {
	r, updates, dir := loginRunner(t, "#!/bin/sh\n[ \"$3\" = --help ] && { echo 'Usage: claude [options] [prompt]'; exit 0; }\ntouch \"$(dirname \"$0\")/started\"\n")
	r.handle(proto.Command{Type: "claude_login", LoginID: "l1"})
	if u := nextUpdate(t, updates, proto.LoginFailed); !strings.Contains(u.Error, "claude update") {
		t.Fatalf("error %q", u.Error)
	}
	if _, err := os.Stat(filepath.Join(dir, "started")); err == nil {
		t.Fatal("started anyway")
	}
}
