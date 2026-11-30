package server

import (
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"multiclaude/internal/proto"
)

// Browsing a repository used to start several git processes per click, each
// reading from disk. Git objects never change, so everything derived from an
// object id (trees, files, diffs, ahead/behind of two commits) is kept in
// memory. Only the refs are mutable: they are kept as a snapshot that is
// dropped whenever the server changes a ref or receives a push.

const (
	gitCacheBytes = 64 << 20
	gitCacheEntry = 4 << 20 // larger results are not kept
	// All ref changes go through this process; the age limit only matters
	// when someone edits a repository on the server's disk by hand.
	refSnapMaxAge = 30 * time.Second
)

var fullSHARe = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

type cacheItem struct {
	key  string
	val  any
	size int
}

type gitCache struct {
	mu    sync.Mutex
	lru   *list.List // front = most recently used
	items map[string]*list.Element
	size  int
	refs  map[string]*repoRefs
	dirty map[string]time.Time // repos changed since their last maintenance
}

// repoRefs is guarded by gitCache.mu, except load, which serialises loading.
type repoRefs struct {
	load    sync.Mutex
	gen     int // counts invalidations
	pushing int // pushes in progress: refs may change at any moment
	snap    *refSnap
	at      time.Time
}

// refSnap is the state of all refs of a repo. It must not be modified.
type refSnap struct {
	id    string // changes when any ref (or HEAD) does
	heads []BranchInfo
	sha   map[string]string // branch or tag name → object id
}

func newGitCache() *gitCache {
	return &gitCache{lru: list.New(), items: map[string]*list.Element{}, refs: map[string]*repoRefs{}, dirty: map[string]time.Time{}}
}

func cacheKey(repo string, parts ...string) string {
	return repo + "\x00" + strings.Join(parts, "\x00")
}

func (c *gitCache) get(key string) (any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.items[key]
	if e == nil {
		return nil, false
	}
	c.lru.MoveToFront(e)
	return e.Value.(*cacheItem).val, true
}

func (c *gitCache) put(key string, val any, size int) {
	size += len(key) + 200 // bookkeeping
	if size > gitCacheEntry {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.items[key] != nil {
		return // same key, same value
	}
	c.items[key] = c.lru.PushFront(&cacheItem{key, val, size})
	c.size += size
	for c.size > gitCacheBytes {
		c.remove(c.lru.Back())
	}
}

func (c *gitCache) remove(e *list.Element) {
	it := c.lru.Remove(e).(*cacheItem)
	delete(c.items, it.key)
	c.size -= it.size
}

// repo returns the ref state of a repo; c.mu must be held.
func (c *gitCache) repo(key string) *repoRefs {
	r := c.refs[key]
	if r == nil {
		r = &repoRefs{}
		c.refs[key] = r
	}
	return r
}

// refsChanged drops what is known about a repo's refs.
func (c *gitCache) refsChanged(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.repo(key)
	r.gen++
	r.snap = nil
	if _, ok := c.dirty[key]; !ok {
		c.dirty[key] = time.Now()
	}
}

// pushStarted bypasses the ref snapshot until the returned func is called: the
// client may see its push succeed before the server's handler has returned.
func (c *gitCache) pushStarted(key string) (done func()) {
	c.mu.Lock()
	c.repo(key).pushing++
	c.mu.Unlock()
	return func() {
		c.mu.Lock()
		c.repo(key).pushing--
		c.mu.Unlock()
		c.refsChanged(key)
	}
}

// forget drops everything about a removed repo (its name may be reused), and
// about the further repos of a removed project.
func (c *gitCache) forget(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	mine := func(k string) bool { return k == key || strings.HasPrefix(k, key+"/") }
	for k, r := range c.refs {
		if mine(k) {
			r.gen++
			r.snap = nil
		}
	}
	for k := range c.dirty {
		if mine(k) {
			delete(c.dirty, k)
		}
	}
	for e := c.lru.Front(); e != nil; {
		next := e.Next()
		repo, _, _ := strings.Cut(e.Value.(*cacheItem).key, "\x00")
		if mine(repo) {
			c.remove(e)
		}
		e = next
	}
}

// gitCached runs a git command whose output can never change (its arguments
// name objects by full id) and keeps the output.
func (s *Server) gitCached(slug string, args ...string) ([]byte, error) {
	key := cacheKey(slug, args...)
	if v, ok := s.gitc.get(key); ok {
		return v.([]byte), nil
	}
	out, err := s.git(slug, nil, args...)
	if err == nil {
		s.gitc.put(key, out, cap(out))
	}
	return out, err
}

// refs returns the current state of a repo's refs.
func (s *Server) refs(slug string) (*refSnap, error) {
	c := s.gitc
	c.mu.Lock()
	r := c.repo(slug)
	c.mu.Unlock()
	fresh := func() (*refSnap, int) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if r.snap != nil && r.pushing == 0 && time.Since(r.at) < refSnapMaxAge {
			return r.snap, r.gen
		}
		return nil, r.gen
	}
	if sn, _ := fresh(); sn != nil {
		return sn, nil
	}
	r.load.Lock()
	defer r.load.Unlock()
	sn, gen := fresh() // another request may have loaded it meanwhile
	if sn != nil {
		return sn, nil
	}
	at := time.Now()
	out, err := s.git(slug, nil, "for-each-ref", "--sort=-committerdate",
		"--format=%(refname)%1f%(objectname)%1f%(HEAD)%1f%(committerdate:unix)%1f%(subject)")
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(out)
	sn = &refSnap{id: hex.EncodeToString(sum[:]), sha: map[string]string{}}
	tags := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.SplitN(line, "\x1f", 5)
		if len(f) < 5 {
			continue
		}
		if name, ok := strings.CutPrefix(f[0], "refs/heads/"); ok {
			t, _ := strconv.ParseInt(f[3], 10, 64)
			sn.heads = append(sn.heads, BranchInfo{Name: name, SHA: f[1], Date: t * 1000, Subject: f[4]})
			sn.sha[name] = f[1]
		} else if name, ok := strings.CutPrefix(f[0], "refs/tags/"); ok {
			tags[name] = f[1]
		}
	}
	for name, sha := range tags {
		if sn.sha[name] == "" {
			sn.sha[name] = sha
		}
	}
	c.mu.Lock()
	if r.gen == gen && r.pushing == 0 {
		r.snap, r.at = sn, at
	}
	c.mu.Unlock()
	return sn, nil
}

// resolve turns a branch, tag, or anything else git understands into a full
// object id.
func (s *Server) resolve(slug, ref string) (string, error) {
	if fullSHARe.MatchString(ref) {
		return ref, nil
	}
	sn, err := s.refs(slug)
	if err != nil {
		return "", err
	}
	if sha := sn.sha[ref]; sha != "" {
		return sha, nil
	}
	if strings.HasPrefix(ref, "-") {
		return "", fmt.Errorf("bad ref %q", ref)
	}
	return s.gitStr(slug, "rev-parse", "--verify", ref)
}

// resolvePath returns the object id of a file or directory at ref. A path that
// didn't change between two commits has the same id in both, so its content
// stays cached across pushes.
func (s *Server) resolvePath(slug, ref, path string) (string, error) {
	sha, err := s.resolve(slug, ref)
	if err != nil {
		return "", err
	}
	spec := sha + "^{tree}"
	if path = strings.Trim(path, "/"); path != "" {
		spec = sha + ":" + path
	}
	out, err := s.gitCached(slug, "rev-parse", "--verify", spec)
	return strings.TrimSpace(string(out)), err
}

type aheadBehind struct{ ahead, behind int }

// aheadBehind compares every branch with base in a single history walk.
func (s *Server) aheadBehind(slug, base string, heads []BranchInfo) map[string]aheadBehind {
	res := map[string]aheadBehind{}
	load := func() (missing []string) {
		for _, b := range heads {
			if _, ok := res[b.SHA]; ok {
				continue
			}
			if v, ok := s.gitc.get(cacheKey(slug, "ahead-behind", base, b.SHA)); ok {
				res[b.SHA] = v.(aheadBehind)
			} else {
				missing = append(missing, b.SHA)
			}
		}
		return missing
	}
	store := func(sha string, ab aheadBehind) {
		res[sha] = ab
		s.gitc.put(cacheKey(slug, "ahead-behind", base, sha), ab, 0)
	}
	missing := load()
	if len(missing) > 1 {
		if out, err := s.git(slug, nil, "for-each-ref", "--format=%(objectname) %(ahead-behind:"+base+")", "refs/heads/"); err == nil {
			for _, line := range strings.Split(string(out), "\n") {
				var sha string
				var ab aheadBehind
				if n, _ := fmt.Sscanf(line, "%s %d %d", &sha, &ab.ahead, &ab.behind); n == 3 {
					store(sha, ab)
				}
			}
		}
		missing = load()
	}
	for _, sha := range missing { // a single one, or git older than 2.41
		if out, err := s.gitStr(slug, "rev-list", "--left-right", "--count", base+"..."+sha); err == nil {
			var ab aheadBehind
			if n, _ := fmt.Sscanf(out, "%d %d", &ab.behind, &ab.ahead); n == 2 {
				store(sha, ab)
			}
		}
	}
	return res
}

// notModified lets the browser reuse its copy of something that is fully
// determined by the URL and id. It reports whether the response is complete.
func notModified(w http.ResponseWriter, r *http.Request, id string) bool {
	tag := `"` + proto.Version + "-" + id + `"`
	w.Header().Set("ETag", tag)
	w.Header().Set("Cache-Control", "private, no-cache") // i.e. revalidate every time
	if r.Header.Get("If-None-Match") == tag {
		w.WriteHeader(http.StatusNotModified)
		return true
	}
	return false
}

// uncacheable undoes notModified for an error response.
func uncacheable(w http.ResponseWriter) {
	w.Header().Del("ETag")
	w.Header().Set("Cache-Control", "no-store")
}

// ---- maintenance ----------------------------------------------------------

// Every small push leaves loose objects, and every branch a file of its own:
// many seeks on a hard disk. Changed repos are compacted in the background.
const (
	maintainDelay    = 2 * time.Minute
	maintainInterval = 15 * time.Minute // per repo
)

func (s *Server) maintenanceLoop() {
	last := map[string]time.Time{}
	for range time.Tick(time.Minute) {
		var due []string
		s.gitc.mu.Lock()
		for k, since := range s.gitc.dirty {
			if time.Since(since) >= maintainDelay && time.Since(last[k]) >= maintainInterval {
				due = append(due, k)
				delete(s.gitc.dirty, k)
			}
		}
		s.gitc.mu.Unlock()
		for _, k := range due { // one at a time: this is disk-bound
			s.maintainRepo(k)
			last[k] = time.Now()
		}
	}
}

// maintainRepo packs loose refs and objects and indexes the commit history.
// It never deletes unreachable objects, so it is safe next to pushes and merges.
func (s *Server) maintainRepo(key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	defer cancel()
	for _, args := range [][]string{
		{"pack-refs", "--all", "--prune"},
		{"repack", "-d", "-l", "-q", "--geometric=2", "--write-midx"},
		{"commit-graph", "write", "--reachable", "--split", "--no-progress"},
	} {
		if _, err := s.gitCtx(ctx, key, nil, args...); err != nil {
			s.logf("maintenance of %s: %v", key, err)
			return err
		}
	}
	return nil
}
