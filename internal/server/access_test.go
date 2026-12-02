package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// accessServer is a server behind the real routes and auth middleware, with
// one project and an admin "root".
func accessServer(t *testing.T) (*Server, *httptest.Server) {
	s := testRepo(t)
	if err := s.SetPassword("root", "rootpassword"); err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.routes(mux)
	srv := httptest.NewServer(s.authMiddleware(mux))
	t.Cleanup(srv.Close)
	return s, srv
}

type caller struct {
	t      *testing.T
	srv    *httptest.Server
	user   string // Basic auth user:password, or
	pw     string
	bearer string // an access token
}

func (c caller) do(method, path string, body any) (int, string) {
	c.t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	}
	req, _ := http.NewRequest(method, c.srv.URL+path, rd)
	if c.bearer != "" {
		req.Header.Set("Authorization", "Bearer "+c.bearer)
	} else if c.user != "" {
		req.SetBasicAuth(c.user, c.pw)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func (c caller) want(code int, method, path string, body any) string {
	c.t.Helper()
	got, out := c.do(method, path, body)
	if got != code {
		c.t.Fatalf("%s %s as %s%s: HTTP %d, want %d: %s", method, path, c.user, map[bool]string{true: " (token)"}[c.bearer != ""], got, code, out)
	}
	return out
}

func (c caller) token(name, scope string) string {
	c.t.Helper()
	var res struct{ Token string }
	json.Unmarshal([]byte(c.want(200, "POST", "/api/tokens", map[string]any{"name": name, "scope": scope})), &res)
	return res.Token
}

func (c caller) mcp(method string, params any) map[string]any {
	c.t.Helper()
	var res struct {
		Result map[string]any
		Error  map[string]any
	}
	json.Unmarshal([]byte(c.want(200, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})), &res)
	if res.Error != nil {
		c.t.Fatalf("mcp %s: %v", method, res.Error)
	}
	return res.Result
}

// callTool returns the tool's text and whether it was an error.
func (c caller) callTool(name string, args map[string]any) (string, bool) {
	c.t.Helper()
	res := c.mcp("tools/call", map[string]any{"name": name, "arguments": args})
	content, _ := res["content"].([]any)
	text := ""
	if len(content) > 0 {
		text, _ = content[0].(map[string]any)["text"].(string)
	}
	return text, res["isError"] == true
}

func TestRoles(t *testing.T) {
	s, srv := accessServer(t)
	root := caller{t: t, srv: srv, user: "root", pw: "rootpassword"}
	root.want(204, "POST", "/api/users", map[string]any{"username": "vera", "password": "viewerpass", "role": "read"})
	root.want(204, "POST", "/api/users", map[string]any{"username": "ed", "password": "editorpass"}) // default: write
	root.want(400, "POST", "/api/users", map[string]any{"username": "x", "password": "whatever1", "role": "boss"})
	viewer := caller{t: t, srv: srv, user: "vera", pw: "viewerpass"}
	editor := caller{t: t, srv: srv, user: "ed", pw: "editorpass"}
	if out := root.want(200, "GET", "/api/users", nil); !strings.Contains(out, `"username":"ed","created_at":`) || !strings.Contains(out, `"role":"write"`) {
		t.Fatalf("users: %s", out)
	}

	// viewer: reads, can't change anything
	viewer.want(200, "GET", "/api/projects", nil)
	viewer.want(200, "GET", "/api/projects/p/issues", nil)
	viewer.want(200, "GET", "/api/nodes", nil)
	viewer.want(403, "POST", "/api/projects/p/issues", map[string]any{"title": "nope"})
	viewer.want(403, "POST", "/api/projects/p/messages", map[string]any{"body": "hi"})
	viewer.want(403, "POST", "/api/projects", map[string]any{"name": "q"})
	viewer.want(403, "GET", "/api/users", nil)
	viewer.want(403, "GET", "/api/runner-setup", nil)

	// editor: works on projects, no administration
	editor.want(200, "POST", "/api/projects/p/issues", map[string]any{"title": "by editor"})
	editor.want(200, "PATCH", "/api/projects/p/issues/1", map[string]any{"title": "renamed"})
	editor.want(403, "PUT", "/api/settings/tools", map[string]any{})
	editor.want(403, "GET", "/api/runner-setup", nil)
	editor.want(403, "DELETE", "/api/projects/p", nil)
	editor.want(403, "PATCH", "/api/nodes/n1", map[string]any{})
	editor.want(403, "GET", "/api/nodes/n1/login/codex", nil)

	// accounts: your own password only; roles are the admin's
	var ids = map[string]int64{}
	rows, _ := s.db.Query(`SELECT username,id FROM users`)
	for rows.Next() {
		var n string
		var id int64
		rows.Scan(&n, &id)
		ids[n] = id
	}
	rows.Close()
	path := func(u string) string { return "/api/users/" + itoa(ids[u]) }
	viewer.want(403, "PATCH", path("ed"), map[string]any{"password": "hijacked1"})
	viewer.want(403, "PATCH", path("vera"), map[string]any{"role": "admin"})
	viewer.want(204, "PATCH", path("vera"), map[string]any{"current": "viewerpass", "password": "viewerpass2"})
	viewer.pw = "viewerpass2"
	viewer.want(200, "GET", "/api/projects", nil)

	// the last admin stays
	root.want(400, "PATCH", path("root"), map[string]any{"role": "write"})
	root.want(204, "PATCH", path("ed"), map[string]any{"role": "admin"})
	editor.want(200, "GET", "/api/runner-setup", nil) // promoted at once
	root.want(204, "PATCH", path("root"), map[string]any{"role": "read"})
	root.want(403, "GET", "/api/users", nil)
	editor.want(400, "PATCH", path("ed"), map[string]any{"role": "read"})
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func TestAccessTokens(t *testing.T) {
	s, srv := accessServer(t)
	root := caller{t: t, srv: srv, user: "root", pw: "rootpassword"}
	root.want(204, "POST", "/api/users", map[string]any{"username": "vera", "password": "viewerpass", "role": "read"})
	root.want(204, "POST", "/api/users", map[string]any{"username": "ed", "password": "editorpass", "role": "write"})
	viewer := caller{t: t, srv: srv, user: "vera", pw: "viewerpass"}
	editor := caller{t: t, srv: srv, user: "ed", pw: "editorpass"}

	viewer.want(403, "POST", "/api/tokens", map[string]any{"name": "laptop", "scope": "write"})
	viewer.want(400, "POST", "/api/tokens", map[string]any{"name": "human", "scope": "read"})
	viewerRead := caller{t: t, srv: srv, bearer: viewer.token("vera-reader", "read")}
	read := caller{t: t, srv: srv, bearer: editor.token("reader", "read")}
	write := caller{t: t, srv: srv, bearer: editor.token("ed-laptop", "write")}

	// tokens list: own for users, all for admins; never the secret
	if out := viewer.want(200, "GET", "/api/tokens", nil); strings.Contains(out, "ed-laptop") || !strings.Contains(out, "vera-reader") {
		t.Fatalf("viewer's tokens: %s", out)
	}
	if out := root.want(200, "GET", "/api/tokens", nil); !strings.Contains(out, "ed-laptop") || strings.Contains(out, write.bearer) {
		t.Fatalf("admin's token list: %s", out)
	}

	// REST with a token
	read.want(200, "GET", "/api/projects/p/issues", nil)
	read.want(403, "POST", "/api/projects/p/issues", map[string]any{"title": "x"})
	write.want(200, "POST", "/api/projects/p/issues", map[string]any{"title": "from my laptop"})
	var by string
	s.db.QueryRow(`SELECT created_by FROM issues WHERE title='from my laptop'`).Scan(&by)
	if by != "ed-laptop" {
		t.Fatalf("issue signed %q, want the token's name", by)
	}
	write.want(403, "PUT", "/api/settings/tools", map[string]any{}) // a token is never admin…
	write.want(403, "GET", "/api/tokens", nil)                      // …and can't manage tokens or accounts
	write.want(403, "PATCH", "/api/users/1", map[string]any{"password": "whatever1"})
	write.want(403, "GET", "/api/runner-setup", nil)
	adminWrite := caller{t: t, srv: srv, bearer: root.token("root-agent", "write")}
	adminWrite.want(403, "GET", "/api/runner-setup", nil)
	caller{t: t, srv: srv, bearer: "mga_nonsense"}.want(401, "GET", "/api/projects", nil)

	// MCP
	caller{t: t, srv: srv}.want(401, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "initialize"})
	caller{t: t, srv: srv, bearer: write.bearer}.want(405, "GET", "/mcp", nil)
	if init := read.mcp("initialize", map[string]any{"protocolVersion": "2025-06-18"}); !strings.Contains(init["instructions"].(string), "read-only") {
		t.Fatalf("initialize: %v", init)
	}
	names := func(c caller) string {
		var out []string
		for _, tl := range c.mcp("tools/list", nil)["tools"].([]any) {
			out = append(out, tl.(map[string]any)["name"].(string))
		}
		return strings.Join(out, ",")
	}
	if got := names(read); got != "list_projects,list_issues,get_issue,read_chat,list_artifacts,list_agents" {
		t.Fatalf("read-only tools: %s", got)
	}
	if got := names(write); !strings.Contains(got, "create_issue") || !strings.Contains(got, "post_chat") {
		t.Fatalf("read-write tools: %s", got)
	}
	if text, isErr := read.callTool("list_projects", nil); isErr || !strings.Contains(text, "p — P") || !strings.Contains(text, srv.URL+"/git/p.git") {
		t.Fatalf("list_projects: %v %s", isErr, text)
	}
	if text, isErr := read.callTool("list_issues", map[string]any{"project": "p"}); isErr || !strings.Contains(text, "from my laptop") {
		t.Fatalf("list_issues: %v %s", isErr, text)
	}
	if text, isErr := read.callTool("create_issue", map[string]any{"project": "p", "title": "sneaky"}); !isErr || !strings.Contains(text, "read-only") {
		t.Fatalf("create_issue with a read-only token: %v %s", isErr, text)
	}
	if _, isErr := read.callTool("list_issues", map[string]any{"project": "nope"}); !isErr {
		t.Fatal("unknown project accepted")
	}
	if text, isErr := write.callTool("create_issue", map[string]any{"project": "p", "title": "via mcp", "status": "todo"}); isErr || !strings.Contains(text, "Created issue #2") {
		t.Fatalf("create_issue: %v %s", isErr, text)
	}
	if text, isErr := write.callTool("comment_issue", map[string]any{"project": "p", "number": 2, "body": "looks good"}); isErr {
		t.Fatalf("comment_issue: %s", text)
	}
	if text, isErr := write.callTool("post_chat", map[string]any{"project": "p", "message": "hello agents"}); isErr || !strings.HasPrefix(text, "Posted.") {
		t.Fatalf("post_chat: %s", text)
	}
	if text, _ := read.callTool("get_issue", map[string]any{"project": "p", "number": 2}); !strings.Contains(text, "ed-laptop") || !strings.Contains(text, "looks good") {
		t.Fatalf("get_issue: %s", text)
	}
	if text, _ := read.callTool("read_chat", map[string]any{"project": "p"}); !strings.Contains(text, "ed-laptop: hello agents") {
		t.Fatalf("read_chat: %s", text)
	}
	if text, isErr := viewerRead.callTool("list_agents", nil); isErr {
		t.Fatalf("list_agents: %s", text)
	}
	// notifications get no answer
	if code, _ := read.do("POST", "/mcp", map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"}); code != 202 {
		t.Fatalf("notification: HTTP %d", code)
	}

	// a token never has more rights than its user right now
	var edID int64
	s.db.QueryRow(`SELECT id FROM users WHERE username='ed'`).Scan(&edID)
	root.want(204, "PATCH", "/api/users/"+itoa(edID), map[string]any{"role": "read"})
	write.want(403, "POST", "/api/projects/p/issues", map[string]any{"title": "after demotion"})
	if _, isErr := write.callTool("create_issue", map[string]any{"project": "p", "title": "after demotion"}); !isErr {
		t.Fatal("demoted user's token still writes")
	}
	root.want(204, "PATCH", "/api/users/"+itoa(edID), map[string]any{"role": "write"})

	// revoking and expiry
	var id int64
	s.db.QueryRow(`SELECT id FROM access_tokens WHERE name='reader'`).Scan(&id)
	viewer.want(403, "DELETE", "/api/tokens/"+itoa(id), nil) // not hers
	editor.want(204, "DELETE", "/api/tokens/"+itoa(id), nil)
	read.want(401, "GET", "/api/projects", nil)
	s.db.Exec(`UPDATE access_tokens SET expires_at=1 WHERE name='vera-reader'`)
	viewerRead.want(401, "POST", "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"})
	// deleting a user removes their tokens
	var veraID int64
	s.db.QueryRow(`SELECT id FROM users WHERE username='vera'`).Scan(&veraID)
	root.want(204, "DELETE", "/api/users/"+itoa(veraID), nil)
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM access_tokens WHERE user_id=?`, veraID).Scan(&n)
	if n != 0 {
		t.Fatalf("%d tokens left of a deleted user", n)
	}
}

func TestGitRights(t *testing.T) {
	_, srv := accessServer(t)
	root := caller{t: t, srv: srv, user: "root", pw: "rootpassword"}
	root.want(204, "POST", "/api/users", map[string]any{"username": "vera", "password": "viewerpass", "role": "read"})
	root.want(204, "POST", "/api/users", map[string]any{"username": "ed", "password": "editorpass", "role": "write"})
	readTok := caller{t: t, srv: srv, user: "ed", pw: "editorpass"}.token("reader", "read")
	writeTok := caller{t: t, srv: srv, user: "ed", pw: "editorpass"}.token("writer", "write")

	push := func(user, pw string) error {
		t.Helper()
		wd := t.TempDir()
		u := strings.Replace(srv.URL, "http://", "http://"+user+":"+pw+"@", 1) + "/git/p.git"
		run := func(args ...string) error {
			c := exec.Command("git", args...)
			c.Dir = wd
			c.Env = append(os.Environ(), gitIdentity...)
			c.Env = append(c.Env, "GIT_TERMINAL_PROMPT=0")
			if out, err := c.CombinedOutput(); err != nil {
				return &gitErr{err, string(out)}
			}
			return nil
		}
		if err := run("clone", "-q", u, "."); err != nil {
			t.Fatalf("clone as %s: %v", user, err)
		}
		os.WriteFile(filepath.Join(wd, user+".txt"), []byte(user), 0o644)
		run("add", ".")
		run("commit", "-qm", "by "+user)
		return run("push", "-q", "origin", "HEAD:main")
	}
	if err := push("vera", "viewerpass"); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("viewer pushed: %v", err)
	}
	if err := push("x", readTok); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("read-only token pushed: %v", err)
	}
	if err := push("ed", "editorpass"); err != nil {
		t.Fatalf("editor push: %v", err)
	}
	if err := push("x", writeTok); err != nil {
		t.Fatalf("read-write token push: %v", err)
	}
}

type gitErr struct {
	err error
	out string
}

func (e *gitErr) Error() string { return e.err.Error() + ": " + e.out }

func TestProjectAccess(t *testing.T) {
	s, srv := accessServer(t)
	s.db.Exec(`INSERT INTO projects(slug,name,description,default_branch,review_mode,instructions,created_at) VALUES('q','Q','','main','agent','',?)`, now())
	s.ensurePrimaryRepos()
	if err := s.createRepo("q", "Q", "", "main", ""); err != nil {
		t.Fatal(err)
	}
	var pID, qID int64
	s.db.QueryRow(`SELECT id FROM projects WHERE slug='p'`).Scan(&pID)
	s.db.QueryRow(`SELECT id FROM projects WHERE slug='q'`).Scan(&qID)
	root := caller{t: t, srv: srv, user: "root", pw: "rootpassword"}
	// pat: nothing by default, write on p, read on q; rita: read everywhere except q
	root.want(204, "POST", "/api/users", map[string]any{"username": "pat", "password": "patpassword", "role": "none", "projects": map[string]string{"p": "write", "q": "read"}})
	root.want(204, "POST", "/api/users", map[string]any{"username": "rita", "password": "ritapassword", "role": "read", "projects": map[string]string{"q": "none"}})
	root.want(400, "POST", "/api/users", map[string]any{"username": "x", "password": "whatever1", "role": "read", "projects": map[string]string{"q": "admin"}})
	pat := caller{t: t, srv: srv, user: "pat", pw: "patpassword"}
	rita := caller{t: t, srv: srv, user: "rita", pw: "ritapassword"}

	projects := func(c caller) string {
		var ps []struct{ Slug, Access string }
		json.Unmarshal([]byte(c.want(200, "GET", "/api/projects", nil)), &ps)
		var out []string
		for _, p := range ps {
			out = append(out, p.Slug+":"+p.Access)
		}
		return strings.Join(out, ",")
	}
	if got := projects(pat); got != "p:write,q:read" {
		t.Fatalf("pat sees %s", got)
	}
	if got := projects(rita); got != "p:read" {
		t.Fatalf("rita sees %s", got)
	}
	pat.want(200, "POST", "/api/projects/p/issues", map[string]any{"title": "pat on p"})
	pat.want(403, "POST", "/api/projects/q/issues", map[string]any{"title": "pat on q"})
	pat.want(200, "GET", "/api/projects/q/issues", nil)
	pat.want(403, "POST", "/api/projects", map[string]any{"name": "new"}) // creating projects needs write everywhere
	rita.want(200, "GET", "/api/projects/p/issues", nil)
	rita.want(403, "GET", "/api/projects/q", nil)
	rita.want(403, "GET", "/api/projects/q/issues", nil)
	rita.want(403, "POST", "/api/projects/p/issues", map[string]any{"title": "x"})
	{ // what the UI learns at login
		resp, err := http.Post(srv.URL+"/api/login", "application/json", strings.NewReader(`{"username":"rita","password":"ritapassword"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		req, _ := http.NewRequest("GET", srv.URL+"/api/auth", nil)
		for _, c := range resp.Cookies() {
			req.AddCookie(c)
		}
		resp, _ = http.DefaultClient.Do(req)
		out, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(out), `"role":"read"`) || !strings.Contains(string(out), `"q":"none"`) {
			t.Fatalf("auth: %s", out)
		}
	}

	// runs and questions belong to their project
	s.db.Exec(`INSERT INTO runs(id,project_id,node_id,kind,status,prompt,started_at) VALUES('runq',?,'n1','chat','done','',?)`, qID, now())
	rita.want(403, "GET", "/api/runs/runq", nil)
	pat.want(200, "GET", "/api/runs/runq", nil)
	pat.want(403, "POST", "/api/runs/runq/cancel", nil)

	// git follows the project
	gitCode := func(c caller, slug, service string) int {
		code, _ := c.do("GET", "/git/"+slug+".git/info/refs?service="+service, nil)
		return code
	}
	if a, b, c, d := gitCode(pat, "q", "git-upload-pack"), gitCode(pat, "q", "git-receive-pack"), gitCode(pat, "p", "git-receive-pack"), gitCode(rita, "q", "git-upload-pack"); a != 200 || b != 403 || c != 200 || d != 403 {
		t.Fatalf("git: pat clone q %d, push q %d, push p %d; rita clone q %d", a, b, c, d)
	}

	// tokens use the same model and can't exceed their user, per project
	pat.want(403, "POST", "/api/tokens", map[string]any{"name": "all", "scope": "read"}) // pat has nothing server-wide
	pat.want(403, "POST", "/api/tokens", map[string]any{"name": "qw", "scope": "none", "projects": map[string]string{"q": "write"}})
	pat.want(400, "POST", "/api/tokens", map[string]any{"name": "empty", "scope": "none"})
	tok := caller{t: t, srv: srv, bearer: pat.token2("pw", map[string]string{"p": "write"})}
	tok.want(200, "POST", "/api/projects/p/issues", map[string]any{"title": "token on p"})
	tok.want(403, "GET", "/api/projects/q/issues", nil) // pat could read q, the token can't
	if text, _ := tok.callTool("list_projects", nil); !strings.Contains(text, "p — P [read-write]") || strings.Contains(text, "q — Q") {
		t.Fatalf("token's projects: %s", text)
	}
	if text, isErr := tok.callTool("list_issues", map[string]any{"project": "q"}); !isErr {
		t.Fatalf("token read q: %s", text)
	}
	if text, isErr := tok.callTool("create_issue", map[string]any{"project": "p", "title": "mcp on p"}); isErr {
		t.Fatalf("create on p: %s", text)
	}
	var subjects []string
	rows, _ := s.db.Query(`SELECT subject||'/'||project_id||'/'||level FROM access WHERE subject LIKE 'token:%'`)
	for rows.Next() {
		var x string
		rows.Scan(&x)
		subjects = append(subjects, x)
	}
	rows.Close()
	if strings.Join(subjects, " ") != "token:1/0/none token:1/"+itoa(pID)+"/write" {
		t.Fatalf("token rights in the access table: %v", subjects)
	}

	// lowering the user lowers the token at once
	var patID int64
	s.db.QueryRow(`SELECT id FROM users WHERE username='pat'`).Scan(&patID)
	root.want(204, "PATCH", "/api/users/"+itoa(patID), map[string]any{"projects": map[string]string{"p": "read"}})
	tok.want(403, "POST", "/api/projects/p/issues", map[string]any{"title": "after"})
	if out := root.want(200, "GET", "/api/users", nil); !strings.Contains(out, `"username":"pat","created_at":`) || !strings.Contains(out, `"projects":{"p":"read"}`) {
		t.Fatalf("users: %s", out)
	}

	// live events: only for projects you can read
	ritaEvents := make(chan string, 10)
	req, _ := http.NewRequest("GET", srv.URL+"/api/events", nil)
	req.SetBasicAuth("rita", "ritapassword")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			if err != nil {
				return
			}
			ritaEvents <- string(buf[:n])
		}
	}()
	<-ritaEvents // retry line
	s.emit(event{Type: "issues", ProjectID: qID})
	s.emit(event{Type: "issues", ProjectID: pID})
	got := <-ritaEvents
	if !strings.Contains(got, `"project_id":`+itoa(pID)) || strings.Contains(got, `"project_id":`+itoa(qID)) {
		t.Fatalf("rita's events: %s", got)
	}

	// deleting a project removes its rows
	root.want(204, "DELETE", "/api/projects/q?confirm=q", nil)
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM access WHERE project_id=?`, qID).Scan(&n)
	if n != 0 {
		t.Fatalf("%d access rows left for a deleted project", n)
	}
}

func (c caller) token2(name string, projects map[string]string) string {
	c.t.Helper()
	var res struct{ Token string }
	json.Unmarshal([]byte(c.want(200, "POST", "/api/tokens", map[string]any{"name": name, "scope": "none", "projects": projects})), &res)
	return res.Token
}

// Accounts from before rights existed keep full access; later changes stick.
func TestAccessMigration(t *testing.T) {
	s := testRepo(t)
	s.db.Exec(`INSERT INTO users(username,pw_hash,created_at) VALUES('old','x',1)`)
	s.migrateAccess()
	var id int64
	s.db.QueryRow(`SELECT id FROM users WHERE username='old'`).Scan(&id)
	if l := s.loadGrants(userSubject(id)).base; l != levelAdmin {
		t.Fatalf("old account: %s", levelName(l))
	}
	setGrants(s.db, userSubject(id), levelRead, nil)
	s.migrateAccess()
	if l := s.loadGrants(userSubject(id)).base; l != levelRead {
		t.Fatalf("after a second start: %s", levelName(l))
	}
}
