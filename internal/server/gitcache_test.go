package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func testRepo(t testing.TB) *Server {
	s, err := New(t.TempDir(), "", "")
	if err != nil {
		t.Fatal(err)
	}
	s.db.Exec(`INSERT INTO projects(slug,name,description,default_branch,review_mode,instructions,created_at) VALUES('p','P','','main','agent','',?)`, now())
	s.ensurePrimaryRepos()
	if err := s.createRepo("p", "P", "", "main", ""); err != nil {
		t.Fatal(err)
	}
	return s
}

func browse(s *Server, h http.HandlerFunc, query, etag string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("GET", "/x?"+query, nil)
	r.SetPathValue("slug", "p")
	if etag != "" {
		r.Header.Set("If-None-Match", etag)
	}
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// What the browser shows must follow pushes, merges and removals at once.
func TestGitCacheFollowsRefs(t *testing.T) {
	s := testRepo(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handleGit(w, r.WithContext(withLevel(r.Context(), levelAdmin)))
	}))
	defer srv.Close()
	wd := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir = wd
		c.Env = append(os.Environ(), gitIdentity...)
		if out, err := c.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	git("clone", "-q", srv.URL+"/git/p.git", ".")
	file := func(ref string) string { return browse(s, s.apiBlob, "ref="+ref+"&path=a.txt", "").Body.String() }
	if w := browse(s, s.apiBlob, "ref=main&path=a.txt", ""); w.Code != 404 || w.Header().Get("ETag") != "" {
		t.Fatalf("missing file: %d %v", w.Code, w.Header())
	}
	for i := 1; i <= 4; i++ {
		want := fmt.Sprintf("version-%d", i)
		os.WriteFile(filepath.Join(wd, "a.txt"), []byte(want), 0o644)
		git("add", ".")
		git("commit", "-qm", want)
		git("push", "-q", "origin", "HEAD:main")
		if got := file("main"); !strings.Contains(got, want) {
			t.Fatalf("after push: %s", got)
		}
		if l, _ := s.gitLog("p", "main", 10); len(l) != i+1 || l[0].Subject != want || !strings.Contains(l[0].Refs, "main") {
			t.Fatalf("log after push: %+v", l)
		}
		if i == 2 { // must keep working on compacted repos, and for pushes to them
			if err := s.maintainRepo("p"); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Ahead/behind, then a merge done by the server.
	git("checkout", "-q", "-b", "issue-1", "HEAD~1")
	os.WriteFile(filepath.Join(wd, "b.txt"), []byte("b"), 0o644)
	git("add", ".")
	git("commit", "-qm", "b")
	git("push", "-q", "origin", "issue-1", "issue-1:other")
	check := func(ahead, behind int) {
		t.Helper()
		for range 2 { // computed, then cached
			bs, err := s.branches("p", "main")
			if err != nil || len(bs) != 3 {
				t.Fatalf("%v %+v", err, bs)
			}
			for _, b := range bs {
				if b.Name != "main" && (b.Ahead != ahead || b.Behind != behind) {
					t.Fatalf("want %d/%d: %+v", ahead, behind, b)
				}
			}
		}
	}
	check(1, 1)
	if _, err := s.mergeBranch("p", "main", "issue-1", "merge"); err != nil {
		t.Fatal(err)
	}
	check(0, 2)

	// Unchanged content is revalidated, not sent again; changed content is.
	w := browse(s, s.apiTree, "ref=main", "")
	tag := w.Header().Get("ETag")
	if w2 := browse(s, s.apiTree, "ref=main", tag); tag == "" || w2.Code != 304 {
		t.Fatalf("etag %q: %d", tag, w2.Code)
	}
	if !strings.Contains(w.Body.String(), "b.txt") {
		t.Fatalf("tree after merge: %s", w.Body)
	}
	if w2 := browse(s, s.apiTree, "ref=issue-1~1", tag); w2.Code != 200 {
		t.Fatalf("other tree with that etag: %d", w2.Code)
	}

	// Subdirectories, and the older content by commit id.
	l, _ := s.gitLog("p", "main", 10)
	old := l[len(l)-2].SHA
	if got := file(old); !strings.Contains(got, "version-1") {
		t.Fatalf("by commit id: %s", got)
	}
	if w := browse(s, s.apiCommit, "sha="+old[:10], ""); !strings.Contains(w.Body.String(), "+version-1") {
		t.Fatalf("diff by short id: %s", w.Body)
	}

	// A removed repo's content must not show up in a new one of that name.
	os.RemoveAll(s.repoPath("p"))
	s.gitc.forget("p")
	if len(s.gitc.items) != 0 || s.gitc.size != 0 {
		t.Fatalf("left over: %d items, %d bytes", len(s.gitc.items), s.gitc.size)
	}
	if err := s.createRepo("p", "P", "", "main", ""); err != nil {
		t.Fatal(err)
	}
	if w := browse(s, s.apiBlob, "ref="+old+"&path=a.txt", ""); w.Code != 404 {
		t.Fatalf("old content in new repo: %s", w.Body)
	}
}

func TestGitCacheEvicts(t *testing.T) {
	c := newGitCache()
	for i := range 100 {
		c.put(fmt.Sprintf("r\x00%d", i), i, 2<<20)
		c.get("r\x000") // keeps it recent
	}
	c.put("r\x00big", 0, gitCacheEntry+1)
	if c.size > gitCacheBytes || len(c.items) != c.lru.Len() {
		t.Fatalf("size %d, %d/%d items", c.size, len(c.items), c.lru.Len())
	}
	_, first := c.get("r\x000")
	_, second := c.get("r\x001")
	_, big := c.get("r\x00big")
	if !first || second || big {
		t.Fatalf("first %v second %v big %v", first, second, big)
	}
}
