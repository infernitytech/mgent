package server

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// Access rights
//
// People (users) and agents outside mgent (access tokens) share one model and
// one table: access(subject, project_id, level).
//
//   - subject is "user:<id>" or "token:<id>".
//   - project_id 0 is the server-wide default; a row for a project overrides it
//     for that project, up or down (e.g. read everywhere, write on one
//     project; or no access by default and read on one project).
//   - level is none, read, write or admin. admin exists only for users and
//     only server-wide: admins can do everything everywhere, including users,
//     machines and server settings.
//
// A token belongs to a user and acts with at most the user's current rights on
// each project, never more than write. Every request carries an *access in its
// context; routeLevel says which level a route needs, and routeProject which
// project it is about (none: the server-wide level counts).

const (
	levelNone = iota
	levelRead
	levelWrite
	levelAdmin
)

var levelNames = []string{"none", "read", "write", "admin"}

func levelName(l int) string { return levelNames[max(0, min(l, levelAdmin))] }

func parseLevel(s string) (int, bool) {
	for i, n := range levelNames {
		if s == n {
			return i, true
		}
	}
	return 0, false
}

const accessSchema = `
CREATE TABLE IF NOT EXISTS access(
  subject TEXT NOT NULL,
  project_id INTEGER NOT NULL,
  level TEXT NOT NULL,
  PRIMARY KEY(subject, project_id)
);
`

func userSubject(id int64) string  { return "user:" + strconv.FormatInt(id, 10) }
func tokenSubject(id int64) string { return "token:" + strconv.FormatInt(id, 10) }

// grants is one subject's rights: a default and per-project overrides.
type grants struct {
	base     int
	projects map[int64]int
}

func (g grants) level(pid int64) int {
	if g.base == levelAdmin {
		return levelAdmin
	}
	if l, ok := g.projects[pid]; ok && pid != 0 {
		return l
	}
	return g.base
}

// best is the highest level on any project.
func (g grants) best() int {
	b := g.base
	for _, l := range g.projects {
		b = max(b, l)
	}
	return b
}

func (s *Server) loadGrants(subject string) grants {
	g := grants{projects: map[int64]int{}}
	rows, err := s.db.Query(`SELECT project_id, level FROM access WHERE subject=?`, subject)
	if err != nil {
		return g
	}
	defer rows.Close()
	for rows.Next() {
		var pid int64
		var name string
		rows.Scan(&pid, &name)
		l, _ := parseLevel(name)
		if pid == 0 {
			g.base = l
		} else {
			g.projects[pid] = min(l, levelWrite)
		}
	}
	return g
}

type execer interface {
	Exec(string, ...any) (sql.Result, error)
}

// setGrants replaces a subject's rights. projects maps project ids to levels.
func setGrants(tx execer, subject string, base int, projects map[int64]int) {
	tx.Exec(`DELETE FROM access WHERE subject=?`, subject)
	tx.Exec(`INSERT INTO access(subject,project_id,level) VALUES(?,0,?)`, subject, levelName(base))
	for pid, l := range projects {
		tx.Exec(`INSERT INTO access(subject,project_id,level) VALUES(?,?,?)`, subject, pid, levelName(l))
	}
}

// access is who a request acts as and what it may do.
type access struct {
	user  *User
	token *AccessToken
	u, t  grants
	full  bool // machines and the server itself
}

func (a *access) level(pid int64) int {
	if a == nil {
		return levelNone
	}
	if a.full {
		return levelAdmin
	}
	l := a.u.level(pid)
	if a.token != nil {
		l = min(l, a.t.level(pid), levelWrite)
	}
	return l
}

// server is the level for things not tied to one project.
func (a *access) server() int { return a.level(0) }

func (a *access) admin() bool { return a.server() >= levelAdmin }

// best is the highest level on any project.
func (a *access) best() int {
	if a == nil {
		return levelNone
	}
	if a.full || a.admin() {
		return levelAdmin
	}
	l := a.u.best()
	if a.token != nil {
		l = min(l, a.t.best(), levelWrite)
	}
	return l
}

func (a *access) canRead(pid int64) bool  { return a.level(pid) >= levelRead }
func (a *access) canWrite(pid int64) bool { return a.level(pid) >= levelWrite }

const (
	ctxLevel  ctxKey = 100
	ctxAccess ctxKey = 101
)

func accessFrom(r *http.Request) *access {
	a, _ := r.Context().Value(ctxAccess).(*access)
	return a
}

func withAccess(ctx context.Context, a *access) context.Context {
	return context.WithValue(ctx, ctxAccess, a)
}

// levelFrom is the caller's level for what this request is about (its project,
// or the server). Machines and the server itself have every right on git;
// their own API routes don't check levels.
func levelFrom(r *http.Request) int {
	if l, ok := r.Context().Value(ctxLevel).(int); ok {
		return l
	}
	return levelNone
}

func withLevel(ctx context.Context, l int) context.Context {
	return context.WithValue(ctx, ctxLevel, l)
}

func (s *Server) userAccess(u *User) *access {
	a := &access{user: u, u: s.loadGrants(userSubject(u.ID))}
	u.Role = levelName(a.u.base)
	return a
}

// routeLevel is the level a UI/REST API route needs on its project (see
// routeProject), or server-wide for the rest. Lists that span projects need no
// level: they only show what the caller may read.
func routeLevel(method, p string) int {
	read := method == "GET" || method == "HEAD"
	switch {
	case p == "/api/users", strings.HasPrefix(p, "/api/users/"):
		if method == "PATCH" { // your own password; checked in the handler
			return levelNone
		}
		return levelAdmin
	case p == "/api/tokens", strings.HasPrefix(p, "/api/tokens/"):
		return levelNone // own tokens; the handlers check the rest
	case strings.HasPrefix(p, "/api/runner-setup"):
		return levelAdmin // the join token enrolls machines
	case strings.HasPrefix(p, "/api/nodes/") && strings.Contains(p, "/login/"):
		return levelAdmin // sign-in codes for agent accounts
	case strings.HasPrefix(p, "/api/nodes/") && strings.Contains(p, "/projects/"):
		return levelWrite // which machines work on a project is project work
	case strings.HasPrefix(p, "/api/nodes/") && !read:
		return levelAdmin
	case strings.HasPrefix(p, "/api/settings/") && !read:
		return levelAdmin
	case method == "DELETE" && strings.HasPrefix(p, "/api/projects/") && strings.Count(strings.TrimPrefix(p, "/api/projects/"), "/") == 0:
		return levelAdmin // deleting a whole project
	case strings.HasPrefix(p, "/api/projects/"), strings.HasPrefix(p, "/api/runs/"), strings.HasPrefix(p, "/api/questions/"):
		if read {
			return levelRead
		}
		return levelWrite
	case read:
		return levelNone
	}
	return levelWrite // e.g. creating a project
}

// routeProject finds the project a request is about. ok is false for routes
// that aren't about one project.
func (s *Server) routeProject(p string) (pid int64, ok bool) {
	seg := strings.Split(strings.Trim(p, "/"), "/")
	bySlug := func(slug string) (int64, bool) {
		var id int64
		s.db.QueryRow(`SELECT id FROM projects WHERE slug=?`, slug).Scan(&id)
		return id, true // an unknown project: id 0, the handler says 404
	}
	switch {
	case len(seg) >= 3 && seg[0] == "api" && seg[1] == "projects":
		return bySlug(seg[2])
	case len(seg) >= 5 && seg[0] == "api" && seg[1] == "nodes" && seg[3] == "projects":
		return bySlug(seg[4])
	case len(seg) >= 3 && seg[0] == "api" && seg[1] == "runs":
		s.db.QueryRow(`SELECT project_id FROM runs WHERE id=?`, seg[2]).Scan(&pid)
		return pid, true
	case len(seg) >= 3 && seg[0] == "api" && seg[1] == "questions":
		s.db.QueryRow(`SELECT project_id FROM questions WHERE id=?`, seg[2]).Scan(&pid)
		return pid, true
	case len(seg) >= 2 && seg[0] == "git":
		key := strings.TrimPrefix(p, "/git/")
		if i := strings.Index(key, ".git"); i > 0 {
			key = key[:i]
		}
		slug, _, _ := strings.Cut(key, "/")
		return bySlug(slug)
	}
	return 0, false
}

// sessionOnly lists routes an access token can't use: account and token
// management stay with the person.
func sessionOnly(p string) bool {
	return p == "/api/users" || strings.HasPrefix(p, "/api/users/") ||
		p == "/api/tokens" || strings.HasPrefix(p, "/api/tokens/")
}

func forbidden(w http.ResponseWriter, have, need int) {
	msg := "you don't have access to this"
	switch {
	case need >= levelAdmin:
		msg = "only admins can do this"
	case have == levelRead:
		msg = "read-only access: you can look but not change anything here"
	}
	httpErr(w, 403, msg)
}

// ---- access tokens ---------------------------------------------------------------

const tokenSchema = `
CREATE TABLE IF NOT EXISTS access_tokens(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  user_id INTEGER NOT NULL,
  name TEXT NOT NULL,
  token_hash TEXT NOT NULL UNIQUE,
  hint TEXT NOT NULL DEFAULT '',
  created_at INTEGER NOT NULL,
  expires_at INTEGER NOT NULL DEFAULT 0,
  last_used_at INTEGER NOT NULL DEFAULT 0
);
`

const accessTokenPrefix = "mga_"

type AccessToken struct {
	ID         int64             `json:"id"`
	UserID     int64             `json:"user_id"`
	Username   string            `json:"username"`
	Name       string            `json:"name"`
	Scope      string            `json:"scope"`    // on every project: none | read | write
	Projects   map[string]string `json:"projects"` // project slug → level, overriding scope
	Hint       string            `json:"hint"`     // last characters, to recognise it
	CreatedAt  int64             `json:"created_at"`
	ExpiresAt  int64             `json:"expires_at"` // 0 = never
	LastUsedAt int64             `json:"last_used_at"`
}

func tokenFrom(r *http.Request) *AccessToken {
	if a := accessFrom(r); a != nil {
		return a.token
	}
	return nil
}

// authorName is how changes made through this request are signed: "human"
// for people in the UI, the token's name for an outside agent.
func authorName(r *http.Request) string {
	if t := tokenFrom(r); t != nil {
		return t.Name
	}
	return "human"
}

// accessToken checks an access token. It returns nil for anything that isn't a
// valid, unexpired token of an existing user.
func (s *Server) accessToken(tok string) *access {
	if !strings.HasPrefix(tok, accessTokenPrefix) {
		return nil
	}
	var t AccessToken
	var u User
	err := s.db.QueryRow(`SELECT t.id,t.user_id,t.name,t.hint,t.created_at,t.expires_at,t.last_used_at,u.id,u.username,u.created_at
		FROM access_tokens t JOIN users u ON u.id=t.user_id WHERE t.token_hash=?`, tokenHash(tok)).
		Scan(&t.ID, &t.UserID, &t.Name, &t.Hint, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt, &u.ID, &u.Username, &u.CreatedAt)
	if err != nil {
		return nil
	}
	n := now()
	if t.ExpiresAt > 0 && t.ExpiresAt < n {
		return nil
	}
	if n-t.LastUsedAt > 60_000 {
		s.db.Exec(`UPDATE access_tokens SET last_used_at=? WHERE id=?`, n, t.ID)
	}
	t.Username = u.Username
	a := s.userAccess(&u)
	a.token, a.t = &t, s.loadGrants(tokenSubject(t.ID))
	t.Scope = levelName(a.t.base)
	return a
}

// projectLevels turns {slug: level} into {project id: level}, checking each
// level is between none and max.
func (s *Server) projectLevels(in map[string]string, maxLevel int) (map[int64]int, error) {
	out := map[int64]int{}
	for slug, name := range in {
		l, ok := parseLevel(name)
		if !ok || l > maxLevel {
			return nil, errors.New("project " + slug + ": level must be none, read or write")
		}
		p, err := s.projectBySlug(slug)
		if err != nil {
			return nil, errors.New("no project " + slug)
		}
		out[p.ID] = l
	}
	return out, nil
}

// projectNames turns grants back into {slug: level} for the UI.
func (s *Server) projectNames(g grants) map[string]string {
	out := map[string]string{}
	for pid, l := range g.projects {
		var slug string
		if s.db.QueryRow(`SELECT slug FROM projects WHERE id=?`, pid).Scan(&slug) == nil {
			out[slug] = levelName(l)
		}
	}
	return out
}

var tokenNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,39}$`)

func (s *Server) apiTokens(w http.ResponseWriter, r *http.Request) {
	a := accessFrom(r)
	q := `SELECT t.id,t.user_id,u.username,t.name,t.hint,t.created_at,t.expires_at,t.last_used_at
		FROM access_tokens t JOIN users u ON u.id=t.user_id`
	var rows *sql.Rows
	var err error
	if a.admin() { // admins see (and can revoke) everyone's
		rows, err = s.db.Query(q + ` ORDER BY u.username, t.created_at`)
	} else {
		rows, err = s.db.Query(q+` WHERE t.user_id=? ORDER BY t.created_at`, a.user.ID)
	}
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	out := []*AccessToken{}
	for rows.Next() {
		var t AccessToken
		rows.Scan(&t.ID, &t.UserID, &t.Username, &t.Name, &t.Hint, &t.CreatedAt, &t.ExpiresAt, &t.LastUsedAt)
		out = append(out, &t)
	}
	rows.Close()
	for _, t := range out {
		g := s.loadGrants(tokenSubject(t.ID))
		t.Scope, t.Projects = levelName(g.base), s.projectNames(g)
	}
	writeJSON(w, out)
}

func (s *Server) apiCreateToken(w http.ResponseWriter, r *http.Request) {
	a := accessFrom(r)
	me := a.user
	var in struct {
		Name     string            `json:"name"`
		Scope    string            `json:"scope"`    // none | read | write on every project
		Projects map[string]string `json:"projects"` // slug → none | read | write
		Expires  int               `json:"expires_days"`
	}
	if err := readJSON(r, &in); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if !tokenNameRe.MatchString(in.Name) {
		httpErr(w, 400, "name: 1–40 letters, digits, spaces, . _ or -")
		return
	}
	switch strings.ToLower(in.Name) {
	case "human", "system", "assistant", "mgent", "multiclaude":
		httpErr(w, 400, "that name is reserved")
		return
	}
	base, ok := parseLevel(in.Scope)
	if !ok || base > levelWrite {
		httpErr(w, 400, `scope must be "none", "read" or "write"`)
		return
	}
	projects, err := s.projectLevels(in.Projects, levelWrite)
	if err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	if base == levelNone && len(projects) == 0 {
		httpErr(w, 400, "the token would have no access: choose a scope or projects")
		return
	}
	// a token can't promise more than you have (it is also capped at use time)
	if base > min(a.server(), levelWrite) {
		httpErr(w, 403, "you don't have "+levelName(base)+" access on every project; give the token access to single projects instead")
		return
	}
	for pid, l := range projects {
		if l > a.level(pid) {
			httpErr(w, 403, "you don't have "+levelName(l)+" access to one of these projects")
			return
		}
	}
	if in.Expires < 0 || in.Expires > 3650 {
		httpErr(w, 400, "expires_days must be between 0 (never) and 3650")
		return
	}
	tok := randToken(accessTokenPrefix)
	t := AccessToken{UserID: me.ID, Username: me.Username, Name: in.Name, Scope: levelName(base), Projects: s.projectNames(grants{projects: projects}), Hint: tok[len(tok)-4:], CreatedAt: now()}
	if in.Expires > 0 {
		t.ExpiresAt = t.CreatedAt + int64(in.Expires)*86_400_000
	}
	tx, err := s.db.Begin()
	if err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	res, err := tx.Exec(`INSERT INTO access_tokens(user_id,name,token_hash,hint,created_at,expires_at) VALUES(?,?,?,?,?,?)`,
		t.UserID, t.Name, tokenHash(tok), t.Hint, t.CreatedAt, t.ExpiresAt)
	if err != nil {
		tx.Rollback()
		httpErr(w, 500, err.Error())
		return
	}
	t.ID, _ = res.LastInsertId()
	setGrants(tx, tokenSubject(t.ID), base, projects)
	if err := tx.Commit(); err != nil {
		httpErr(w, 500, err.Error())
		return
	}
	log.Printf("auth: %s created access token %q (%s, %d project(s))", me.Username, t.Name, t.Scope, len(projects))
	server := baseURL(r)
	writeJSON(w, map[string]any{"token": tok, "info": t, "mcp_url": server + "/mcp", "server": server})
}

func (s *Server) apiDeleteToken(w http.ResponseWriter, r *http.Request) {
	a := accessFrom(r)
	id, _ := strconv.ParseInt(r.PathValue("id"), 10, 64)
	var owner int64
	var name string
	if err := s.db.QueryRow(`SELECT user_id,name FROM access_tokens WHERE id=?`, id).Scan(&owner, &name); err != nil {
		httpErr(w, 404, "no such token")
		return
	}
	if owner != a.user.ID && !a.admin() {
		httpErr(w, 403, "not your token")
		return
	}
	s.db.Exec(`DELETE FROM access_tokens WHERE id=?`, id)
	s.db.Exec(`DELETE FROM access WHERE subject=?`, tokenSubject(id))
	log.Printf("auth: %s revoked access token %q", a.user.Username, name)
	w.WriteHeader(204)
}

// adminCount is the number of admins other than the user with id except.
func (s *Server) adminCount(except int64) int {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM access WHERE project_id=0 AND level='admin' AND subject LIKE 'user:%' AND subject<>?`, userSubject(except)).Scan(&n)
	return n
}

var errLastAdmin = errors.New("at least one admin must remain")

// migrateAccess gives every account from before rights existed full access,
// once.
func (s *Server) migrateAccess() {
	if s.setting("access_v1") != "" {
		return
	}
	s.db.Exec(`INSERT OR IGNORE INTO access(subject,project_id,level) SELECT 'user:'||id, 0, 'admin' FROM users`)
	s.setSetting("access_v1", "1")
}

// gitWrite reports whether a git HTTP request changes the repository.
func gitWrite(r *http.Request, sub string) bool {
	if strings.HasSuffix(sub, "/git-receive-pack") || r.URL.Query().Get("service") == "git-receive-pack" {
		return true
	}
	if strings.HasPrefix(sub, "/info/lfs/") {
		lfs := strings.TrimPrefix(sub, "/info/lfs/")
		// uploads, and lock changes; batch requests are checked per operation
		return r.Method == "PUT" || strings.HasPrefix(lfs, "locks") && r.Method == "POST"
	}
	return false
}
