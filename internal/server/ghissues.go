package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GitHub issues. A human picks issues of a project's GitHub mirrors to import
// as tasks; nothing is imported by itself. From then on the two are in sync:
//
//   - GitHub → task: comments, title/description edits, close/reopen. Only
//     from people GitHub reports as owner, member or collaborator. Anything by
//     others waits for a human's approval: agents run commands unattended and
//     must not be steered by whoever can comment on a public repository. Text
//     that is waiting is kept out of the issues/comments tables, so nothing
//     that feeds agents can see it.
//   - Task → GitHub: closed when the task is done, reopened when it no longer
//     is; comments a human explicitly addressed to GitHub; and the agent's
//     completion summary once the work is merged. Nothing else.
//
// Links belong to (project, owner/name), not to one mirror row: the token of
// any enabled mirror with that address is used, and syncing pauses without one.

const ghSchema = `
CREATE TABLE IF NOT EXISTS gh_links(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  issue_id INTEGER NOT NULL UNIQUE,
  project_id INTEGER NOT NULL,
  repo TEXT NOT NULL,                        -- owner/name, lower case
  number INTEGER NOT NULL,
  url TEXT NOT NULL,
  author TEXT NOT NULL,
  base_title TEXT NOT NULL,                  -- as last applied to the task
  base_body TEXT NOT NULL,
  seen_digest TEXT NOT NULL,                 -- last title/body looked at (applied, waiting or rejected)
  remote_closed INTEGER NOT NULL DEFAULT 0,  -- last GitHub state dealt with
  local_closed INTEGER NOT NULL DEFAULT 0,   -- last task state (done or not) dealt with
  remote_updated TEXT NOT NULL DEFAULT '',
  pend_title TEXT NOT NULL DEFAULT '',       -- edit waiting for approval
  pend_body TEXT NOT NULL DEFAULT '',
  pend_rev TEXT NOT NULL DEFAULT '',
  pend_why TEXT NOT NULL DEFAULT '',
  pend_state TEXT NOT NULL DEFAULT '',       -- open | closed, waiting for approval
  pend_actor TEXT NOT NULL DEFAULT '',
  synced_at INTEGER NOT NULL DEFAULT 0,
  error TEXT NOT NULL DEFAULT '',
  retry_at INTEGER NOT NULL DEFAULT 0,
  UNIQUE(project_id, repo, number)
);
CREATE TABLE IF NOT EXISTS gh_comments(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  link_id INTEGER NOT NULL,
  gh_id INTEGER NOT NULL,
  comment_id INTEGER NOT NULL DEFAULT 0,     -- the task's comment (0 = none)
  author TEXT NOT NULL,
  body TEXT NOT NULL,
  updated TEXT NOT NULL,
  status TEXT NOT NULL,                      -- synced | pending | rejected | ours
  UNIQUE(link_id, gh_id)
);
CREATE TABLE IF NOT EXISTS gh_outbox(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  link_id INTEGER NOT NULL,
  comment_id INTEGER NOT NULL DEFAULT 0,
  key TEXT NOT NULL,                         -- hidden marker in the posted comment
  body TEXT NOT NULL,
  attempts INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS gh_cursors(
  project_id INTEGER NOT NULL,
  repo TEXT NOT NULL,
  issues_since TEXT NOT NULL,
  comments_since TEXT NOT NULL,
  polled_at INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY(project_id, repo)
);
`

type ghUser struct {
	Login string `json:"login"`
}

type ghIssue struct {
	Number      int       `json:"number"`
	Title       string    `json:"title"`
	Body        string    `json:"body"`
	State       string    `json:"state"`
	HTMLURL     string    `json:"html_url"`
	User        *ghUser   `json:"user"`
	Association string    `json:"author_association"`
	Comments    int       `json:"comments"`
	Labels      []ghLabel `json:"labels"`
	CreatedAt   string    `json:"created_at"`
	UpdatedAt   string    `json:"updated_at"`
	PullRequest *struct{} `json:"pull_request"`
}

type ghLabel struct {
	Name string `json:"name"`
}

type ghComment struct {
	ID          int64   `json:"id"`
	Body        string  `json:"body"`
	User        *ghUser `json:"user"`
	Association string  `json:"author_association"`
	IssueURL    string  `json:"issue_url"`
	UpdatedAt   string  `json:"updated_at"`
}

func (u *ghUser) name() string {
	if u == nil || u.Login == "" {
		return "ghost"
	}
	return u.Login
}

func (g *ghIssue) normalize() {
	g.Title = strings.TrimSpace(g.Title)
	g.Body = normNL(g.Body)
}

func normNL(s string) string { return strings.ReplaceAll(s, "\r\n", "\n") }

func (g *ghIssue) closed() bool { return g.State == "closed" }

func ghDigest(title, body string) string {
	h := sha256.Sum256([]byte(title + "\x00" + body))
	return hex.EncodeToString(h[:16])
}

// ghTrusted: people with a role in the repository.
func ghTrusted(association string) bool {
	return association == "OWNER" || association == "MEMBER" || association == "COLLABORATOR"
}

// ghAuthor is how a GitHub user appears on tasks; "@" keeps it distinct from
// the names of humans and machines here.
func ghAuthor(login string) string { return "@" + login + " on GitHub" }

type ghLink struct {
	ID, IssueID, ProjectID          int64
	Repo                            string
	Number                          int
	URL, Author                     string
	BaseTitle, BaseBody, SeenDigest string
	RemoteClosed, LocalClosed       bool
	RemoteUpdated                   string
	PendTitle, PendBody, PendRev    string
	PendWhy, PendState, PendActor   string
	SyncedAt                        int64
	Error                           string
	RetryAt                         int64
}

const ghLinkCols = `id,issue_id,project_id,repo,number,url,author,base_title,base_body,seen_digest,remote_closed,local_closed,remote_updated,pend_title,pend_body,pend_rev,pend_why,pend_state,pend_actor,synced_at,error,retry_at`

func (s *Server) ghLinks(where string, args ...any) []*ghLink {
	rows, err := s.db.Query(`SELECT `+ghLinkCols+` FROM gh_links WHERE `+where, args...)
	if err != nil {
		log.Printf("github links: %v", err)
		return nil
	}
	defer rows.Close()
	var out []*ghLink
	for rows.Next() {
		l := &ghLink{}
		if rows.Scan(&l.ID, &l.IssueID, &l.ProjectID, &l.Repo, &l.Number, &l.URL, &l.Author, &l.BaseTitle, &l.BaseBody, &l.SeenDigest, &l.RemoteClosed, &l.LocalClosed, &l.RemoteUpdated,
			&l.PendTitle, &l.PendBody, &l.PendRev, &l.PendWhy, &l.PendState, &l.PendActor, &l.SyncedAt, &l.Error, &l.RetryAt) == nil {
			out = append(out, l)
		}
	}
	return out
}

func (s *Server) ghLinkOf(issueID int64) *ghLink {
	if l := s.ghLinks(`issue_id=?`, issueID); len(l) == 1 {
		return l[0]
	}
	return nil
}

func (s *Server) ghSave(l *ghLink) {
	if _, err := s.db.Exec(`UPDATE gh_links SET base_title=?,base_body=?,seen_digest=?,remote_closed=?,local_closed=?,remote_updated=?,pend_title=?,pend_body=?,pend_rev=?,pend_why=?,pend_state=?,pend_actor=?,synced_at=?,error=?,retry_at=? WHERE id=?`,
		l.BaseTitle, l.BaseBody, l.SeenDigest, l.RemoteClosed, l.LocalClosed, l.RemoteUpdated, l.PendTitle, l.PendBody, l.PendRev, l.PendWhy, l.PendState, l.PendActor, l.SyncedAt, l.Error, l.RetryAt, l.ID); err != nil {
		log.Printf("github link %s#%d: %v", l.Repo, l.Number, err)
	}
}

// One sync, import or decision at a time per project.
var (
	ghMu    sync.Mutex
	ghLocks = map[int64]*sync.Mutex{}
)

func ghLock(pid int64) func() {
	ghMu.Lock()
	l := ghLocks[pid]
	if l == nil {
		l = &sync.Mutex{}
		ghLocks[pid] = l
	}
	ghMu.Unlock()
	l.Lock()
	return l.Unlock
}

// ---- sources: the project's GitHub mirrors ------------------------------------

type ghSource struct {
	Repo       string `json:"repo"`      // owner/name
	RepoName   string `json:"repo_name"` // the project's repository it mirrors
	Visibility string `json:"visibility"`
	token      string
}

func (g ghSource) api(suffix string) string { return "/repos/" + g.Repo + suffix }

// ghSources lists the distinct GitHub repositories the project's enabled mirrors point to.
func (s *Server) ghSources(p *Project) []ghSource {
	out := []ghSource{}
	seen := map[string]int{}
	for _, r := range s.projectRepos(p) {
		for _, m := range r.Mirrors {
			o, n, ok := ghOwnerRepo(m.URL)
			if !ok || !m.Enabled {
				continue
			}
			key := strings.ToLower(o + "/" + n)
			tok := s.tokenFor(m.URL, m.token)
			if k, dup := seen[key]; dup {
				out[k].token = firstNonEmpty(out[k].token, tok)
				continue
			}
			seen[key] = len(out)
			out = append(out, ghSource{Repo: key, RepoName: r.Name, Visibility: m.Visibility, token: tok})
		}
	}
	return out
}

func (s *Server) ghSource(p *Project, repo string) (ghSource, bool) {
	for _, g := range s.ghSources(p) {
		if g.Repo == strings.ToLower(strings.TrimSpace(repo)) {
			return g, true
		}
	}
	return ghSource{}, false
}

func ghErr(code int, err error) string {
	switch code {
	case 401:
		return "GitHub rejected the token"
	case 403, 429:
		return "GitHub refused the request — rate limit, or the token lacks Issues: read & write for this repository (" + err.Error() + ")"
	case 404:
		return "not found on GitHub, or the token has no access to this repository's issues"
	case 410:
		return "issues are disabled in this GitHub repository, or the issue was deleted"
	}
	return err.Error()
}

// ---- import --------------------------------------------------------------------

func (s *Server) ghImport(ctx context.Context, p *Project, src ghSource, number int, digest, status, who string) (*Issue, error) {
	defer ghLock(p.ID)()
	if l := s.ghLinks(`project_id=? AND repo=? AND number=?`, p.ID, src.Repo, number); len(l) > 0 {
		return nil, errors.New("already imported")
	}
	var g ghIssue
	if code, err := gitHubAPI(ctx, "GET", src.api(fmt.Sprintf("/issues/%d", number)), src.token, nil, &g); err != nil {
		return nil, errors.New(ghErr(code, err))
	}
	g.normalize()
	if g.PullRequest != nil || g.Number != number || g.Title == "" {
		return nil, errors.New("not an issue")
	}
	if ghDigest(g.Title, g.Body) != digest { // only what the human has seen gets in
		return nil, errors.New("it was edited on GitHub since you opened this list — reload and look at it again")
	}
	if g.closed() {
		return nil, errors.New("it was closed on GitHub meanwhile")
	}
	comments, err := s.ghAllComments(ctx, src, number)
	if err != nil {
		return nil, err
	}
	labels := []string{}
	for _, l := range g.Labels {
		labels = append(labels, l.Name)
	}
	// Parked until the link and the comments exist: a free machine would
	// otherwise claim the task without them.
	backlog := "backlog"
	i, err := s.createIssue(p, issueInput{Title: &g.Title, Body: &g.Body, Status: &backlog, Labels: &labels}, ghAuthor(g.User.name()))
	if err != nil {
		return nil, err
	}
	res, err := s.db.Exec(`INSERT INTO gh_links(issue_id,project_id,repo,number,url,author,base_title,base_body,seen_digest,remote_updated,synced_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		i.ID, p.ID, src.Repo, number, fmt.Sprintf("https://github.com/%s/issues/%d", src.Repo, number), g.User.name(), g.Title, g.Body, digest, g.UpdatedAt, now())
	if err != nil {
		s.db.Exec(`DELETE FROM issues WHERE id=?`, i.ID)
		return nil, err
	}
	id, _ := res.LastInsertId()
	// Start polling a little in the past: processing something twice is harmless.
	since := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	s.db.Exec(`INSERT OR IGNORE INTO gh_cursors(project_id,repo,issues_since,comments_since) VALUES(?,?,?,?)`, p.ID, src.Repo, since, since)
	s.addComment(i.ID, "mgent", fmt.Sprintf("Imported from GitHub %s#%d by %s.", src.Repo, number, who))
	l := s.ghLinks(`id=?`, id)[0]
	for _, c := range comments {
		s.ghApplyComment(l, c, false)
	}
	if status == "todo" {
		s.db.Exec(`UPDATE issues SET status='todo' WHERE id=? AND status='backlog'`, i.ID)
		s.workAvailable()
	}
	s.issueChanged(p.ID)
	return s.issueByID(i.ID)
}

func (s *Server) ghAllComments(ctx context.Context, src ghSource, number int) ([]ghComment, error) {
	var all []ghComment
	for page := 1; page <= 50; page++ {
		var cs []ghComment
		if code, err := gitHubAPI(ctx, "GET", src.api(fmt.Sprintf("/issues/%d/comments?per_page=100&page=%d", number, page)), src.token, nil, &cs); err != nil {
			return nil, errors.New(ghErr(code, err))
		}
		all = append(all, cs...)
		if len(cs) < 100 {
			break
		}
	}
	return all, nil
}

// ---- GitHub → task ---------------------------------------------------------------

var ghMarkerRe = regexp.MustCompile(`<!-- (?:mgent|multiclaude):([0-9a-f]+) -->`) // (the old name before the rename)

// ghApplyComment takes a comment as GitHub has it now. Call with the project's ghLock held.
func (s *Server) ghApplyComment(l *ghLink, c ghComment, notify bool) {
	var rowID, commentID int64
	var updated, status, oldBody string
	known := s.db.QueryRow(`SELECT id,comment_id,updated,status,body FROM gh_comments WHERE link_id=? AND gh_id=?`, l.ID, c.ID).Scan(&rowID, &commentID, &updated, &status, &oldBody) == nil
	c.Body = normNL(c.Body)
	if known && (status == "ours" || c.UpdatedAt <= updated) {
		return // ours, unchanged, or a stale read
	}
	if known && c.Body == oldBody {
		s.db.Exec(`UPDATE gh_comments SET updated=? WHERE id=?`, c.UpdatedAt, rowID)
		return
	}
	if m := ghMarkerRe.FindStringSubmatch(c.Body); !known && m != nil {
		// Posted by us, but the response got lost.
		var ob, cid int64
		if s.db.QueryRow(`SELECT id,comment_id FROM gh_outbox WHERE link_id=? AND key=? AND attempts>0`, l.ID, m[1]).Scan(&ob, &cid) == nil {
			s.ghPosted(l, ob, cid, c)
			return
		}
	}
	login := c.User.name()
	st := "pending"
	if ghTrusted(c.Association) {
		st = "synced"
	}
	if !known {
		res, err := s.db.Exec(`INSERT INTO gh_comments(link_id,gh_id,author,body,updated,status) VALUES(?,?,?,?,?,?)`, l.ID, c.ID, login, c.Body, c.UpdatedAt, st)
		if err != nil {
			return
		}
		rowID, _ = res.LastInsertId()
	} else {
		s.db.Exec(`UPDATE gh_comments SET body=?,updated=?,status=? WHERE id=?`, c.Body, c.UpdatedAt, st, rowID)
	}
	if st == "synced" {
		s.ghShowComment(l, rowID, notify)
	}
	s.issueChanged(l.ProjectID)
}

// ghShowComment puts a GitHub comment (or its new version) on the task and
// tells the agent working on it.
func (s *Server) ghShowComment(l *ghLink, rowID int64, notify bool) {
	var commentID int64
	var login, body string
	if s.db.QueryRow(`SELECT comment_id,author,body FROM gh_comments WHERE id=?`, rowID).Scan(&commentID, &login, &body) != nil {
		return
	}
	what := "commented on"
	if commentID != 0 {
		what = "edited a comment on"
		s.db.Exec(`UPDATE comments SET body=? WHERE id=? AND issue_id=?`, body, commentID, l.IssueID)
		s.db.Exec(`UPDATE issues SET updated_at=? WHERE id=?`, now(), l.IssueID)
	} else {
		commentID = s.addComment(l.IssueID, ghAuthor(login), body)
	}
	s.db.Exec(`UPDATE gh_comments SET status='synced', comment_id=? WHERE id=?`, commentID, rowID)
	if notify {
		s.ghTellAgent(l, fmt.Sprintf("[%s %s issue #%%d]\n%s", ghAuthor(login), what, strings.ReplaceAll(body, "%", "%%")))
	}
}

// ghTellAgent injects into the session working on the task, if any; "%d" in
// the format is the task number.
func (s *Server) ghTellAgent(l *ghLink, format string) {
	i, err := s.issueByID(l.IssueID)
	if err != nil || i.RunID == "" {
		return
	}
	if run, err := s.runByID(i.RunID); err == nil && run.Status == "running" {
		s.injectIntoRun(run, fmt.Sprintf(format, i.Number))
	}
}

// ghApplyIssue takes an issue as GitHub has it now. Call with the project's ghLock held.
func (s *Server) ghApplyIssue(ctx context.Context, src ghSource, l *ghLink, g ghIssue) error {
	if g.UpdatedAt < l.RemoteUpdated {
		return nil // a read older than what we have seen or written
	}
	g.normalize()
	if g.UpdatedAt == l.RemoteUpdated && g.closed() == l.RemoteClosed && ghDigest(g.Title, g.Body) == l.SeenDigest {
		return nil
	}
	i, err := s.issueByID(l.IssueID)
	if err != nil {
		return nil // deleted meanwhile
	}
	p, err := s.projectByID(l.ProjectID)
	if err != nil {
		return nil
	}
	trusted := ghTrusted(g.Association)

	// State first: it needs a request, and nothing may be half applied if that fails.
	stateBy, stateHeld := "", false
	if g.closed() != l.RemoteClosed {
		if stateBy, err = s.ghStateActor(ctx, src, l.Number); err != nil {
			return err
		}
		// Only its author and people with access can close or reopen an issue.
		stateHeld = !trusted && (stateBy == "" || strings.EqualFold(stateBy, g.User.name()))
	}

	if d := ghDigest(g.Title, g.Body); d != l.SeenDigest {
		l.SeenDigest = d
		l.PendTitle, l.PendBody, l.PendRev, l.PendWhy = "", "", "", ""
		switch {
		case g.Title == i.Title && g.Body == i.Body:
			l.BaseTitle, l.BaseBody = g.Title, g.Body
		case !trusted: // only its author and people with access can edit it
			l.PendTitle, l.PendBody, l.PendRev, l.PendWhy = g.Title, g.Body, d, "outsider"
		case i.Title != l.BaseTitle || normNL(i.Body) != l.BaseBody:
			l.PendTitle, l.PendBody, l.PendRev, l.PendWhy = g.Title, g.Body, d, "conflict"
		default:
			s.ghApplyEdit(p, i, l, g.Title, g.Body)
		}
	}
	if g.closed() != l.RemoteClosed {
		l.RemoteClosed = g.closed()
		l.PendState, l.PendActor = "", ""
		switch {
		case g.closed() == l.LocalClosed: // back to what the task says
		case stateHeld:
			l.PendState, l.PendActor = g.State, stateBy
		default:
			s.ghApplyState(p, l, g.closed(), stateBy)
		}
	}
	l.RemoteUpdated = g.UpdatedAt
	s.ghSave(l)
	s.issueChanged(l.ProjectID)
	return nil
}

func (s *Server) ghApplyEdit(p *Project, i *Issue, l *ghLink, title, body string) {
	s.updateIssue(p, i, issueInput{Title: &title, Body: &body}, "mgent")
	l.BaseTitle, l.BaseBody = title, body
	s.addComment(i.ID, "mgent", "Title/description updated from GitHub.")
	s.ghTellAgent(l, "[The description of issue #%d was edited on GitHub; the current version follows]\n"+strings.ReplaceAll(title+"\n\n"+body, "%", "%%"))
}

func (s *Server) ghApplyState(p *Project, l *ghLink, closed bool, by string) {
	l.LocalClosed = closed
	s.ghSave(l) // before the task changes, so that the change isn't sent back
	i, err := s.issueByID(l.IssueID)
	if err != nil || (i.Status == "done") == closed {
		return
	}
	st := "todo"
	if closed {
		st = "done"
	}
	s.updateIssue(p, i, issueInput{Status: &st}, ghAuthor(firstNonEmpty(by, "someone")))
}

// ghStateActor returns who closed or reopened an issue last ("" = unknown).
func (s *Server) ghStateActor(ctx context.Context, src ghSource, number int) (string, error) {
	by := ""
	for page := 1; page <= 50; page++ {
		var evs []struct {
			Event string  `json:"event"`
			Actor *ghUser `json:"actor"`
		}
		if code, err := gitHubAPI(ctx, "GET", src.api(fmt.Sprintf("/issues/%d/events?per_page=100&page=%d", number, page)), src.token, nil, &evs); err != nil {
			return "", errors.New(ghErr(code, err))
		}
		for _, e := range evs {
			if e.Event == "closed" || e.Event == "reopened" {
				by = ""
				if e.Actor != nil {
					by = e.Actor.Login
				}
			}
		}
		if len(evs) < 100 {
			break
		}
	}
	return by, nil
}

// ghPages walks a list sorted by update time. It moves "since" forward rather
// than the page number, so entries updated meanwhile can't shift others out of sight.
func ghPages[T any](ctx context.Context, path, since, tok string, updated func(T) string, fn func(T) error) (string, error) {
	page := 1
	for n := 0; n < 50; n++ {
		var items []T
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		u := fmt.Sprintf("%s%ssort=updated&direction=asc&per_page=100&since=%s&page=%d", path, sep, url.QueryEscape(since), page)
		if code, err := gitHubAPI(ctx, "GET", u, tok, nil, &items); err != nil {
			return since, errors.New(ghErr(code, err))
		}
		last := since
		for _, it := range items {
			if err := fn(it); err != nil {
				return since, err
			}
			if t := updated(it); t > last {
				last = t
			}
		}
		if len(items) < 100 {
			return last, nil
		}
		if last == since {
			page++ // a full page within one second
		} else {
			since, page = last, 1
		}
	}
	return since, nil
}

// ghPull brings everything new on GitHub to the linked tasks. Call with the project's ghLock held.
func (s *Server) ghPull(ctx context.Context, p *Project, src ghSource) error {
	links := map[int]*ghLink{}
	for _, l := range s.ghLinks(`project_id=? AND repo=?`, p.ID, src.Repo) {
		links[l.Number] = l
	}
	if len(links) == 0 {
		return nil
	}
	var issuesSince, commentsSince string
	if err := s.db.QueryRow(`SELECT issues_since,comments_since FROM gh_cursors WHERE project_id=? AND repo=?`, p.ID, src.Repo).Scan(&issuesSince, &commentsSince); err != nil {
		return err
	}
	// Comments before states: the reason for closing should be on the task first.
	next, err := ghPages(ctx, src.api("/issues/comments"), commentsSince, src.token, func(c ghComment) string { return c.UpdatedAt }, func(c ghComment) error {
		n, _ := strconv.Atoi(c.IssueURL[strings.LastIndex(c.IssueURL, "/")+1:])
		if l := links[n]; l != nil {
			s.ghApplyComment(l, c, true)
		}
		return nil
	})
	s.db.Exec(`UPDATE gh_cursors SET comments_since=? WHERE project_id=? AND repo=?`, next, p.ID, src.Repo)
	if err != nil {
		return err
	}
	next, err = ghPages(ctx, src.api("/issues?state=all"), issuesSince, src.token, func(g ghIssue) string { return g.UpdatedAt }, func(g ghIssue) error {
		if l := links[g.Number]; l != nil {
			return s.ghApplyIssue(ctx, src, l, g)
		}
		return nil
	})
	s.db.Exec(`UPDATE gh_cursors SET issues_since=?, polled_at=? WHERE project_id=? AND repo=?`, next, now(), p.ID, src.Repo)
	return err
}

// ---- task → GitHub ---------------------------------------------------------------

// ghQueueComment queues a comment for the task's GitHub issue.
func (s *Server) ghQueueComment(issueID, commentID int64, body string) {
	if l := s.ghLinkOf(issueID); l != nil {
		s.db.Exec(`INSERT INTO gh_outbox(link_id,comment_id,key,body) VALUES(?,?,?,?)`, l.ID, commentID, newID(), body)
		s.ghWakeUp()
	}
}

// ghWorkMerged queues the agent's summary after its work was merged.
func (s *Server) ghWorkMerged(issueID int64) {
	const prefix = "✔️ Work completed:\n\n"
	var body string
	s.db.QueryRow(`SELECT body FROM comments WHERE issue_id=? AND body LIKE ? ORDER BY id DESC LIMIT 1`, issueID, prefix+"%").Scan(&body)
	if body = strings.TrimSpace(strings.TrimPrefix(body, prefix)); body != "" {
		if r := []rune(body); len(r) > 50_000 { // GitHub's limit is 65536
			body = string(r[:50_000]) + "…"
		}
		s.ghQueueComment(issueID, 0, "✅ Implemented and merged.\n\n"+ghPublicText(body))
	}
}

var (
	ghMentionRe = regexp.MustCompile(`@([A-Za-z0-9])`)
	ghNumberRe  = regexp.MustCompile(`(^|[^\w&/#])#(\d+)\b`)
)

// ghPublicText makes agent text safe to post: no @mentions that notify
// strangers, and our task numbers don't turn into links to unrelated issues.
func ghPublicText(t string) string {
	t = ghNumberRe.ReplaceAllString(t, "${1}task $2")
	parts := strings.Split(t, "`")
	for k := range parts {
		if k%2 == 0 || len(parts)%2 == 0 { // outside code (or unbalanced: can't tell)
			parts[k] = ghMentionRe.ReplaceAllString(parts[k], "@\u200b$1")
		}
	}
	return strings.Join(parts, "`")
}

// ghPosted records a comment of ours that is now on GitHub.
func (s *Server) ghPosted(l *ghLink, outboxID, commentID int64, c ghComment) {
	s.db.Exec(`INSERT OR IGNORE INTO gh_comments(link_id,gh_id,comment_id,author,body,updated,status) VALUES(?,?,?,?,'',?,'ours')`, l.ID, c.ID, commentID, c.User.name(), c.UpdatedAt)
	s.db.Exec(`DELETE FROM gh_outbox WHERE id=?`, outboxID)
}

const ghMaxAttempts = 10

// ghPush sends what changed on the tasks. After a failed attempt a comment is
// only sent again when retry is set, i.e. after a pull could find out that it
// did arrive. Call with the project's ghLock held.
func (s *Server) ghPush(ctx context.Context, p *Project, src ghSource, retry bool) {
	links := s.ghLinks(`project_id=? AND repo=? AND retry_at<? AND (
		EXISTS(SELECT 1 FROM gh_outbox o WHERE o.link_id=gh_links.id) OR
		EXISTS(SELECT 1 FROM issues i WHERE i.id=gh_links.issue_id AND (i.status='done')<>gh_links.local_closed))`, p.ID, src.Repo, now())
	for _, l := range links {
		if err := s.ghPushLink(ctx, src, l, retry); err != nil {
			l.Error, l.RetryAt = err.Error(), now()+5*60_000
			log.Printf("github %s#%d: %v", l.Repo, l.Number, err)
		} else {
			l.Error, l.RetryAt, l.SyncedAt = "", 0, now()
		}
		s.ghSave(l)
		s.issueChanged(l.ProjectID)
	}
}

func (s *Server) ghPushLink(ctx context.Context, src ghSource, l *ghLink, retry bool) error {
	if src.token == "" {
		return errors.New("writing to GitHub needs a token (Users & account → GitHub, or on the mirror) with Issues: read & write")
	}
	type out struct {
		id, comment int64
		key, body   string
		attempts    int
	}
	var todo []out
	rows, err := s.db.Query(`SELECT id,comment_id,key,body,attempts FROM gh_outbox WHERE link_id=? ORDER BY id`, l.ID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var o out
		rows.Scan(&o.id, &o.comment, &o.key, &o.body, &o.attempts)
		todo = append(todo, o)
	}
	rows.Close()
	for _, o := range todo {
		if o.attempts > 0 && !retry {
			return errors.New(firstNonEmpty(l.Error, "waiting to retry"))
		}
		if o.attempts >= ghMaxAttempts {
			s.db.Exec(`DELETE FROM gh_outbox WHERE id=?`, o.id)
			s.addComment(l.IssueID, "mgent", "⚠ A comment could not be posted to GitHub and was given up: "+l.Error)
			continue
		}
		s.db.Exec(`UPDATE gh_outbox SET attempts=attempts+1 WHERE id=?`, o.id)
		var c ghComment
		if code, err := gitHubAPI(ctx, "POST", src.api(fmt.Sprintf("/issues/%d/comments", l.Number)), src.token, map[string]string{"body": o.body + "\n\n<!-- mgent:" + o.key + " -->"}, &c); err != nil {
			return errors.New(ghErr(code, err))
		}
		s.ghPosted(l, o.id, o.comment, c)
	}
	i, err := s.issueByID(l.IssueID)
	if err != nil {
		return nil
	}
	closed := i.Status == "done"
	if closed == l.LocalClosed {
		return nil
	}
	if closed != l.RemoteClosed {
		in := map[string]string{"state": "open", "state_reason": "reopened"}
		if closed {
			in = map[string]string{"state": "closed", "state_reason": "completed"}
		}
		var g ghIssue
		if code, err := gitHubAPI(ctx, "PATCH", src.api(fmt.Sprintf("/issues/%d", l.Number)), src.token, in, &g); err != nil {
			return errors.New(ghErr(code, err))
		}
		if g.UpdatedAt > l.RemoteUpdated {
			l.RemoteUpdated = g.UpdatedAt // older reads must not undo this
		}
	}
	l.RemoteClosed, l.LocalClosed = closed, closed
	l.PendState, l.PendActor = "", ""
	return nil
}

// ---- scheduling --------------------------------------------------------------------

const (
	ghPollEvery     = time.Minute
	ghPollAnonymous = 10 * time.Minute // without a token GitHub allows 60 requests per hour
)

// ghWakeUp makes local changes reach GitHub soon.
func (s *Server) ghWakeUp() {
	select {
	case s.ghWake <- struct{}{}:
	default:
	}
}

func (s *Server) ghLoop() {
	t := time.NewTicker(ghPollEvery)
	for {
		select {
		case <-t.C:
			s.ghSyncAll(true)
		case <-s.ghWake:
			time.Sleep(2 * time.Second) // let a burst of changes settle
			s.ghSyncAll(false)
		}
	}
}

// ghSyncAll pushes local changes, after pulling GitHub's if pull is set.
func (s *Server) ghSyncAll(pull bool) {
	byProject := map[int64][]string{}
	rows, err := s.db.Query(`SELECT DISTINCT project_id, repo FROM gh_links`)
	if err != nil {
		return
	}
	for rows.Next() {
		var pid int64
		var repo string
		rows.Scan(&pid, &repo)
		byProject[pid] = append(byProject[pid], repo)
	}
	rows.Close()
	var wg sync.WaitGroup
	for pid, repos := range byProject {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for _, repo := range repos {
				s.ghSyncRepo(pid, repo, pull, false)
			}
		}()
	}
	wg.Wait()
}

func (s *Server) ghSyncRepo(pid int64, repo string, pull, force bool) {
	defer ghLock(pid)()
	p, err := s.projectByID(pid)
	if err != nil {
		return
	}
	src, ok := s.ghSource(p, repo)
	if !ok {
		return // mirror removed or paused
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if pull {
		var polled int64
		s.db.QueryRow(`SELECT polled_at FROM gh_cursors WHERE project_id=? AND repo=?`, pid, repo).Scan(&polled)
		if src.token == "" && !force && now()-polled < ghPollAnonymous.Milliseconds() {
			return
		}
		if err := s.ghPull(ctx, p, src); err != nil {
			log.Printf("github issues %s: %v", repo, err)
			s.db.Exec(`UPDATE gh_links SET error=? WHERE project_id=? AND repo=?`, err.Error(), pid, repo)
			s.issueChanged(pid)
			return // without a pull, pushing could overwrite or repeat something
		}
		// Failed pushes (retry_at) keep their own message.
		s.db.Exec(`UPDATE gh_links SET synced_at=?, error=CASE WHEN retry_at>0 THEN error ELSE '' END WHERE project_id=? AND repo=?`, now(), pid, repo)
		if force {
			s.db.Exec(`UPDATE gh_links SET retry_at=0 WHERE project_id=? AND repo=?`, pid, repo)
		}
	}
	s.ghPush(ctx, p, src, pull)
}

func (s *Server) ghUnlink(issueID int64) {
	for _, q := range []string{
		`DELETE FROM gh_comments WHERE link_id IN (SELECT id FROM gh_links WHERE issue_id=?)`,
		`DELETE FROM gh_outbox WHERE link_id IN (SELECT id FROM gh_links WHERE issue_id=?)`,
		`DELETE FROM gh_links WHERE issue_id=?`,
	} {
		s.db.Exec(q, issueID)
	}
}

// ---- what the UI shows --------------------------------------------------------------

type GitHubInfo struct {
	Repo     string      `json:"repo"`
	Number   int         `json:"number"`
	URL      string      `json:"url"`
	Pending  int         `json:"pending"`
	Paused   bool        `json:"paused,omitempty"` // no enabled mirror (detail view)
	SyncedAt int64       `json:"synced_at"`
	Error    string      `json:"error,omitempty"`
	Items    []ghPending `json:"items,omitempty"` // waiting for approval (detail view)
}

type ghPending struct {
	Kind   string `json:"kind"` // comment | edit | state
	ID     int64  `json:"id,omitempty"`
	Rev    string `json:"rev"` // approve exactly what was shown
	Author string `json:"author"`
	Title  string `json:"title,omitempty"`
	Body   string `json:"body,omitempty"`
	State  string `json:"state,omitempty"`
	Why    string `json:"why,omitempty"` // outsider | conflict
	Edited bool   `json:"edited,omitempty"`
}

// markGitHub fills the link summary of listed issues.
func (s *Server) markGitHub(pid int64, issues []*Issue) {
	rows, err := s.db.Query(`SELECT l.issue_id,l.repo,l.number,l.url,l.synced_at,l.error,
		(l.pend_rev<>'')+(l.pend_state<>'')+(SELECT COUNT(*) FROM gh_comments c WHERE c.link_id=l.id AND c.status='pending') FROM gh_links l WHERE l.project_id=?`, pid)
	if err != nil {
		return
	}
	defer rows.Close()
	m := map[int64]*GitHubInfo{}
	for rows.Next() {
		var id int64
		g := &GitHubInfo{}
		if rows.Scan(&id, &g.Repo, &g.Number, &g.URL, &g.SyncedAt, &g.Error, &g.Pending) == nil {
			m[id] = g
		}
	}
	for _, i := range issues {
		i.GitHub = m[i.ID]
	}
}

func (s *Server) ghDetail(p *Project, i *Issue) {
	s.markGitHub(p.ID, []*Issue{i})
	l := s.ghLinkOf(i.ID)
	if i.GitHub == nil || l == nil {
		return
	}
	_, ok := s.ghSource(p, l.Repo)
	i.GitHub.Paused = !ok
	i.GitHub.Items = s.ghPendingItems(l)
}

func (s *Server) ghPendingItems(l *ghLink) []ghPending {
	out := []ghPending{}
	if l.PendRev != "" {
		out = append(out, ghPending{Kind: "edit", Rev: l.PendRev, Author: l.Author, Title: l.PendTitle, Body: l.PendBody, Why: l.PendWhy})
	}
	if l.PendState != "" {
		out = append(out, ghPending{Kind: "state", Rev: l.PendState, Author: l.PendActor, State: l.PendState})
	}
	rows, err := s.db.Query(`SELECT id,author,body,updated,comment_id<>0 FROM gh_comments WHERE link_id=? AND status='pending' ORDER BY gh_id`, l.ID)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		x := ghPending{Kind: "comment"}
		rows.Scan(&x.ID, &x.Author, &x.Body, &x.Rev, &x.Edited)
		out = append(out, x)
	}
	return out
}

// ---- API (humans only: agents' machine tokens don't reach these) ----------------------

// apiGitHubIssues lists the open issues of one mirror, a page at a time; without
// ?source it lists the mirrors.
func (s *Server) apiGitHubIssues(w http.ResponseWriter, r *http.Request) {
	p := s.projectFromReq(w, r)
	if p == nil {
		return
	}
	q := r.URL.Query()
	if q.Get("source") == "" {
		writeJSON(w, s.ghSources(p))
		return
	}
	src, ok := s.ghSource(p, q.Get("source"))
	if !ok {
		httpErr(w, 404, "not a GitHub mirror of this project")
		return
	}
	page, _ := strconv.Atoi(q.Get("page"))
	var list []ghIssue
	if code, err := gitHubAPI(r.Context(), "GET", src.api(fmt.Sprintf("/issues?state=open&sort=created&direction=desc&per_page=100&page=%d", max(page, 1))), src.token, nil, &list); err != nil {
		httpErr(w, 502, ghErr(code, err))
		return
	}
	imported := map[int]int{}
	rows, err := s.db.Query(`SELECT l.number,i.number FROM gh_links l JOIN issues i ON i.id=l.issue_id WHERE l.project_id=? AND l.repo=?`, p.ID, src.Repo)
	if err == nil {
		for rows.Next() {
			var g, n int
			rows.Scan(&g, &n)
			imported[g] = n
		}
		rows.Close()
	}
	items := []map[string]any{}
	for _, g := range list {
		if g.PullRequest != nil {
			continue
		}
		g.normalize()
		labels := []string{}
		for _, l := range g.Labels {
			labels = append(labels, l.Name)
		}
		items = append(items, map[string]any{"number": g.Number, "title": g.Title, "body": g.Body, "author": g.User.name(), "trusted": ghTrusted(g.Association),
			"labels": labels, "comments": g.Comments, "created_at": g.CreatedAt, "digest": ghDigest(g.Title, g.Body), "task": imported[g.Number]})
	}
	writeJSON(w, map[string]any{"items": items, "more": len(list) == 100})
}

func whoIs(r *http.Request) string {
	if u := userFrom(r); u != nil {
		return u.Username
	}
	return "human"
}

func (s *Server) apiGitHubImport(w http.ResponseWriter, r *http.Request) {
	p := s.projectFromReq(w, r)
	if p == nil {
		return
	}
	var in struct {
		Source string `json:"source"`
		Status string `json:"status"` // backlog (default) | todo
		Items  []struct {
			Number int    `json:"number"`
			Digest string `json:"digest"`
		} `json:"items"`
	}
	if err := readJSON(r, &in); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	src, ok := s.ghSource(p, in.Source)
	if !ok {
		httpErr(w, 404, "not a GitHub mirror of this project")
		return
	}
	if len(in.Items) == 0 || len(in.Items) > 100 {
		httpErr(w, 400, "select 1 to 100 issues")
		return
	}
	sort.Slice(in.Items, func(a, b int) bool { return in.Items[a].Number < in.Items[b].Number }) // oldest first on the board
	type result struct {
		Number int    `json:"number"`
		Task   int    `json:"task,omitempty"`
		Error  string `json:"error,omitempty"`
	}
	out := []result{}
	for _, it := range in.Items {
		res := result{Number: it.Number}
		if i, err := s.ghImport(r.Context(), p, src, it.Number, it.Digest, in.Status, whoIs(r)); err != nil {
			res.Error = err.Error()
		} else {
			res.Task = i.Number
		}
		out = append(out, res)
	}
	writeJSON(w, out)
}

// apiGitHubDecide approves or rejects something that waits on a task.
func (s *Server) apiGitHubDecide(w http.ResponseWriter, r *http.Request) {
	p, i := s.issueFromReq(w, r)
	if i == nil {
		return
	}
	var in struct {
		Kind    string `json:"kind"`
		ID      int64  `json:"id"`
		Rev     string `json:"rev"`
		Approve bool   `json:"approve"`
	}
	if err := readJSON(r, &in); err != nil {
		httpErr(w, 400, err.Error())
		return
	}
	defer ghLock(p.ID)()
	l := s.ghLinkOf(i.ID)
	if l == nil {
		httpErr(w, 404, "not linked to GitHub")
		return
	}
	found := false
	for _, x := range s.ghPendingItems(l) {
		found = found || (x.Kind == in.Kind && x.ID == in.ID && x.Rev == in.Rev)
	}
	if !found {
		httpErr(w, 409, "this changed on GitHub or was already decided — look again")
		return
	}
	i, err := s.issueByID(i.ID) // current, now that we hold the lock
	if err != nil {
		httpErr(w, 404, "issue not found")
		return
	}
	switch in.Kind {
	case "comment":
		if in.Approve {
			s.ghShowComment(l, in.ID, true)
		} else {
			s.db.Exec(`UPDATE gh_comments SET status='rejected' WHERE id=?`, in.ID)
		}
	case "edit":
		if in.Approve {
			s.ghApplyEdit(p, i, l, l.PendTitle, l.PendBody)
		}
		l.PendTitle, l.PendBody, l.PendRev, l.PendWhy = "", "", "", ""
		s.ghSave(l)
	case "state":
		st, by := l.PendState, l.PendActor
		l.PendState, l.PendActor = "", ""
		s.ghSave(l)
		if in.Approve {
			s.ghApplyState(p, l, st == "closed", by)
		}
	}
	s.issueChanged(p.ID)
	w.WriteHeader(204)
}

func (s *Server) apiGitHubSync(w http.ResponseWriter, r *http.Request) {
	p, i := s.issueFromReq(w, r)
	if i == nil {
		return
	}
	l := s.ghLinkOf(i.ID)
	if l == nil {
		httpErr(w, 404, "not linked to GitHub")
		return
	}
	s.ghSyncRepo(p.ID, l.Repo, true, true)
	w.WriteHeader(204)
}

func (s *Server) apiGitHubUnlink(w http.ResponseWriter, r *http.Request) {
	p, i := s.issueFromReq(w, r)
	if i == nil {
		return
	}
	defer ghLock(p.ID)()
	if l := s.ghLinkOf(i.ID); l != nil {
		s.ghUnlink(i.ID)
		s.addComment(i.ID, whoIs(r), fmt.Sprintf("Stopped syncing with GitHub %s#%d.", l.Repo, l.Number))
		s.issueChanged(p.ID)
	}
	w.WriteHeader(204)
}
