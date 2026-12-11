// Package runner implements the per-machine daemon that drives the agent CLIs.
package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"mgent/internal/proto"
)

type Config struct {
	Server         string
	Name           string
	Roles          []string
	ExtraCaps      []string
	Concurrency    int
	ClaudePath     string
	WorkDir        string
	PermissionMode string
	ExtraArgs      []string
	JoinToken      string // enrolls the machine if it has no credentials yet
}

// credentials are what a machine keeps after enrolling (WorkDir/credentials.json).
type credentials struct {
	Server string `json:"server"`
	NodeID string `json:"node_id"`
	Token  string `json:"token"`
}

type Runner struct {
	cfg    Config
	nodeID string
	token  string // node token (Bearer); read it with tok(), other goroutines post while register() replaces it
	idMu   sync.RWMutex
	http   *http.Client
	self   string // path of this executable (used as MCP server command)

	mu        sync.Mutex
	sessions  map[string]*session
	finishing map[string]bool // ended runs whose finish report has not reached the server yet
	wsInUse   map[string]bool
	tools     *toolbox
	refreshMu sync.Mutex
	login     *claudeLogin // sign-in driven from the web UI, if one is running

	updateTried   map[string]time.Time // server versions a self-update was attempted for
	pendingUpdate string               // newer server version: take no new work, update when idle
	drainSince    time.Time            // when the current drain for an update began
	drainPaused   time.Time            // a drain ran out of time: keep working (and update when idle) until then
}

func defaultWorkDir(dir string) string {
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".mgent")
		// Machines enrolled before the rename (MultiClaude) keep their state,
		// checkouts and tools where they are.
		if _, err := os.Stat(dir); err != nil {
			if old := filepath.Join(home, ".multiclaude"); isDir(old) {
				dir = old
			}
		}
	}
	return dir
}

func loadCredentials(workDir string) credentials {
	var c credentials
	if b, err := os.ReadFile(filepath.Join(defaultWorkDir(workDir), "credentials.json")); err == nil {
		json.Unmarshal(b, &c)
	}
	return c
}

func New(cfg Config) (*Runner, error) {
	cfg.WorkDir = defaultWorkDir(cfg.WorkDir)
	if abs, err := filepath.Abs(cfg.WorkDir); err == nil {
		cfg.WorkDir = abs // claude runs in the checkout, so paths must not be relative
	}
	creds := loadCredentials(cfg.WorkDir)
	if cfg.Server == "" {
		cfg.Server = creds.Server
	}
	cfg.Server = strings.TrimRight(cfg.Server, "/")
	if cfg.Server == "" {
		return nil, errors.New("--server is required")
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		return nil, err
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 2
	}
	if cfg.PermissionMode == "" {
		cfg.PermissionMode = "bypassPermissions"
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	r := &Runner{cfg: cfg, self: self, tools: newToolbox(), http: &http.Client{Timeout: 60 * time.Second},
		sessions: map[string]*session{}, finishing: map[string]bool{}, wsInUse: map[string]bool{}, updateTried: map[string]time.Time{}}
	if b, err := os.ReadFile(filepath.Join(cfg.WorkDir, "node-id")); err == nil {
		r.nodeID = strings.TrimSpace(string(b)) // pre-auth versions
	}
	if creds.Token != "" {
		r.nodeID = creds.NodeID
		r.setToken(creds.Token)
	}
	// `mgent artifact …` in agent shells: a link to this binary on the session's PATH.
	bin := filepath.Join(cfg.WorkDir, "bin")
	os.MkdirAll(bin, 0o755)
	for _, name := range []string{"mgent", "multiclaude"} { // (the old name for sessions resumed from before the rename)
		link := filepath.Join(bin, name)
		os.Remove(link)
		if err := os.Symlink(self, link); err != nil {
			log.Printf("could not create %s: %v", link, err)
		}
	}
	// `mgent chat post …` for scripts on this machine: an "mgent" link next to
	// the installed runner (~/.local/bin), unless something else has the name.
	if filepath.Base(self) == "mgent-runner" {
		link := filepath.Join(filepath.Dir(self), "mgent")
		if _, err := os.Lstat(link); os.IsNotExist(err) {
			os.Symlink("mgent-runner", link)
		}
	}
	return r, nil
}

func (r *Runner) saveCredentials() error {
	b, _ := json.MarshalIndent(credentials{Server: r.cfg.Server, NodeID: r.nodeID, Token: r.tok()}, "", "  ")
	return os.WriteFile(filepath.Join(r.cfg.WorkDir, "credentials.json"), b, 0o600)
}

// gitEnv makes git (and git-lfs) send the node token to the mgent server
// only, without writing it into any repository config.
func (r *Runner) gitEnv() []string {
	if r.tok() == "" {
		return nil
	}
	return []string{"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + r.cfg.Server + "/.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Bearer " + r.tok()}
}

func (r *Runner) tok() string {
	r.idMu.RLock()
	defer r.idMu.RUnlock()
	return r.token
}

func (r *Runner) setToken(t string) {
	r.idMu.Lock()
	r.token = t
	r.idMu.Unlock()
}

func (r *Runner) post(path string, in, out any) error {
	return r.postCtx(context.Background(), path, in, out)
}

func (r *Runner) postCtx(ctx context.Context, path string, in, out any) error {
	b, _ := json.Marshal(in)
	req, err := http.NewRequestWithContext(ctx, "POST", r.cfg.Server+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.tok() != "" {
		req.Header.Set("Authorization", "Bearer "+r.tok())
	}
	resp, err := r.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2000))
		return &httpError{resp.StatusCode, strings.TrimSpace(string(msg))}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

type httpError struct {
	code int
	msg  string
}

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d: %s", e.code, e.msg) }

func (r *Runner) RegisterRequest() proto.RegisterRequest {
	hw := DetectHardware(r.cfg.WorkDir)
	r.refreshTools(false)
	claude := r.toolInfo("claude")
	name := r.cfg.Name
	if name == "" {
		name = hw.Hostname
	}
	return proto.RegisterRequest{
		NodeID:         r.nodeID,
		Name:           name,
		Hardware:       hw,
		Capabilities:   Capabilities(hw, r.cfg.ExtraCaps),
		Roles:          r.cfg.Roles,
		MaxConcurrency: r.cfg.Concurrency,
		ClaudePath:     claude.Path,
		ClaudeVersion:  claude.Version,
		ClaudeAuth:     ClaudeAuth(),
		ClaudeAccount:  ClaudeAccount(),
		RunnerVersion:  proto.Version,
		Backends:       r.backendInfos(),
	}
}

func (r *Runner) register() error {
	req := r.RegisterRequest()
	if r.tok() == "" {
		if r.cfg.JoinToken == "" {
			return errors.New("this machine is not enrolled yet: run `mgent-runner enroll --server URL --token <join token>` (the command is shown under Machines → Add a machine)")
		}
		req.JoinToken = r.cfg.JoinToken
	}
	var resp proto.RegisterResponse
	err := r.post("/api/runner/register", req, &resp)
	var he *httpError
	if errors.As(err, &he) && he.code == 401 && r.tok() != "" {
		// The machine was enrolled again (install script / `enroll`) while this
		// process kept running: the new identity is on disk, the old token is
		// revoked. Adopt it instead of failing until someone restarts us.
		if c := loadCredentials(r.cfg.WorkDir); c.Token != "" && c.Token != r.tok() {
			log.Printf("machine token rejected; using the newer enrollment in credentials.json (machine %s)", c.NodeID)
			r.setToken(c.Token)
			r.nodeID = c.NodeID
			req.NodeID = c.NodeID
			err = r.post("/api/runner/register", req, &resp)
		}
	}
	if errors.As(err, &he) && he.code == 401 && r.tok() != "" && r.cfg.JoinToken != "" {
		log.Printf("machine token rejected; enrolling again with the join token")
		r.setToken("")
		req.JoinToken = r.cfg.JoinToken
		err = r.post("/api/runner/register", req, &resp)
	}
	if err != nil {
		return err
	}
	r.nodeID = resp.NodeID
	r.applyBackends(resp.Backends)
	defer r.maybeSelfUpdate(resp.ServerVersion)
	if resp.NodeToken != "" {
		r.setToken(resp.NodeToken)
		if err := r.saveCredentials(); err != nil {
			return fmt.Errorf("saving credentials: %w", err)
		}
		os.Remove(filepath.Join(r.cfg.WorkDir, "node-id"))
		log.Printf("enrolled with %s; credentials saved to %s", r.cfg.Server, filepath.Join(r.cfg.WorkDir, "credentials.json"))
	}
	log.Printf("registered as %q (%s) caps=%v roles=%v claude=%s (%s)", req.Name, r.nodeID, req.Capabilities, req.Roles, req.ClaudeVersion, req.ClaudeAuth)
	return nil
}

// Run is the main loop.
func (r *Runner) Run(ctx context.Context) error {
	backoff := time.Second
	ensureOOMPolicy()
	go r.loadLoop(ctx)
	go r.toolLoop(ctx)
	for {
		if err := r.register(); err != nil {
			log.Printf("register failed: %v (retrying in %s)", err, backoff)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		backoff = time.Second
		if err := r.pollLoop(ctx); err != nil {
			log.Printf("poll loop: %v", err)
		}
		if ctx.Err() != nil {
			r.shutdown()
			return nil
		}
	}
}

// pollLoop returns when the server forgot us (re-register needed).
func (r *Runner) pollLoop(ctx context.Context) error {
	fails := 0
	for ctx.Err() == nil {
		r.mu.Lock()
		active := make([]string, 0, len(r.sessions)+len(r.finishing))
		for id := range r.sessions {
			active = append(active, id)
		}
		for id := range r.finishing { // still ours until the server has its result
			active = append(active, id)
		}
		r.mu.Unlock()
		var resp proto.PollResponse
		err := r.postCtx(ctx, "/api/runner/poll", proto.PollRequest{NodeID: r.nodeID, FreeSlots: r.freeSlots(len(active)), ActiveRuns: active, Draining: r.pendingUpdate,
			Version: proto.Version, AutoUpdate: r.canSelfUpdate(), SelfUpdate: ptr(r.followsUpdates()), ClaudeLogin: true}, &resp)
		if err != nil {
			var he *httpError
			if errors.As(err, &he) && (he.code == 404 || he.code == 401) {
				return err
			}
			if ctx.Err() != nil {
				return nil
			}
			fails++
			if fails == 1 || fails%20 == 0 {
				log.Printf("server unreachable (%v); running sessions continue, retrying every 3s", err)
			}
			select { // keep retrying for as long as it takes (e.g. while the server is updated)
			case <-ctx.Done():
				return nil
			case <-time.After(3 * time.Second):
			}
			continue
		}
		if fails > 0 {
			log.Printf("reconnected to the server after %d failed polls", fails)
		}
		fails = 0
		r.applyBackends(resp.Backends)
		for _, c := range resp.Commands {
			r.handle(c)
		}
		r.maybeSelfUpdate(resp.ServerVersion)
	}
	return nil
}

// freeSlots: a server that only knows Claude gets no slots without Claude.
func (r *Runner) freeSlots(active int) int {
	r.tools.mu.Lock()
	defer r.tools.mu.Unlock()
	if r.tools.cfg == nil && r.tools.info["claude"].Path == "" {
		return 0
	}
	return r.cfg.Concurrency - active
}

func (r *Runner) handle(c proto.Command) {
	switch c.Type {
	case "assign":
		if c.Assignment == nil {
			return
		}
		s := newSession(r, c.Assignment)
		r.mu.Lock()
		r.sessions[s.a.RunID] = s
		r.mu.Unlock()
		go func() {
			fin := s.run()
			r.mu.Lock()
			delete(r.sessions, s.a.RunID)
			r.finishing[s.a.RunID] = true
			r.mu.Unlock()
			r.reportFinish(s.a.RunID, fin)
			r.mu.Lock()
			delete(r.finishing, s.a.RunID)
			r.mu.Unlock()
		}()
	case "message":
		r.mu.Lock()
		s := r.sessions[c.RunID]
		r.mu.Unlock()
		if s != nil {
			s.sendUser(c.Message)
		}
	case "cancel":
		r.mu.Lock()
		s := r.sessions[c.RunID]
		r.mu.Unlock()
		if s != nil {
			s.cancel()
		}
	case "claude_login":
		r.startLogin(c.LoginID, c.Backend)
	case "claude_login_code":
		if l := r.currentLogin(c.LoginID); l != nil {
			l.submit(c.Message)
		}
	case "claude_login_cancel":
		if l := r.currentLogin(c.LoginID); l != nil {
			l.cancel()
		}
	}
}

// reportFinish delivers a run's result, retrying for as long as the server is
// unreachable (an update or restart must not turn finished work into a failure).
func (r *Runner) reportFinish(runID string, fin proto.RunFinish) {
	wait := 2 * time.Second
	for i := 0; ; i++ {
		err := r.post("/api/runner/runs/"+runID+"/finish", fin, nil)
		var he *httpError
		if err == nil || (errors.As(err, &he) && he.code >= 400 && he.code < 500 && he.code != 408 && he.code != 429) {
			if err != nil {
				log.Printf("[%s] server rejected the finish report: %v", runID, err)
			}
			return
		}
		if i == 0 || i%10 == 0 {
			log.Printf("[%s] finish report not delivered yet (%v); retrying", runID, err)
		}
		time.Sleep(wait)
		wait = min(wait*2, 30*time.Second)
	}
}

func (r *Runner) shutdown() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.login != nil {
		r.login.cancel()
		select { // the process does not notice that we are gone
		case <-r.login.ended:
		case <-time.After(3 * time.Second):
		}
	}
	for _, s := range r.sessions {
		s.cancel()
	}
}

// workspaceRoot resolves where project checkouts go: the directory the server
// configured (machine setting or server-wide default; "~" and $VARS expanded
// here) or <workdir>/workspaces. An unusable directory falls back to the
// default, with the reason, so a typo in the setting doesn't stop all work.
func (r *Runner) workspaceRoot(configured string) (root, problem string) {
	def := filepath.Join(r.cfg.WorkDir, "workspaces")
	dir := strings.TrimSpace(configured)
	if dir == "" {
		return def, ""
	}
	if dir == "~" || strings.HasPrefix(dir, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			dir = filepath.Join(home, dir[1:])
		}
	}
	dir = os.ExpandEnv(dir)
	if !filepath.IsAbs(dir) {
		return def, fmt.Sprintf("workspace directory %q is not an absolute path; using %s", configured, def)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return def, fmt.Sprintf("workspace directory %s is not usable (%v); using %s", dir, err, def)
	}
	return filepath.Clean(dir), ""
}

// acquireWorkspace returns a reusable checkout directory for a project.
func (r *Runner) acquireWorkspace(root, slug string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := 1; ; i++ {
		dir := filepath.Join(root, slug, fmt.Sprintf("slot-%d", i))
		if !r.wsInUse[dir] {
			r.wsInUse[dir] = true
			return dir
		}
	}
}

// acquireNamedWorkspace returns the dedicated checkout <slug>/<name>. Should it
// be in use (two sessions of that kind at once), it falls back to "<name>-2", …
func (r *Runner) acquireNamedWorkspace(root, slug, name string) string {
	name = filepath.Base(filepath.Clean("/" + name)) // a plain directory name, nothing else
	r.mu.Lock()
	defer r.mu.Unlock()
	for i := 1; ; i++ {
		d := name
		if i > 1 {
			d = fmt.Sprintf("%s-%d", name, i)
		}
		dir := filepath.Join(root, slug, d)
		if !r.wsInUse[dir] {
			r.wsInUse[dir] = true
			return dir
		}
	}
}

func (r *Runner) releaseWorkspace(dir string) {
	r.mu.Lock()
	delete(r.wsInUse, dir)
	r.mu.Unlock()
}

// Enroll registers this machine with a join token and stores its credentials.
func Enroll(cfg Config) error {
	if cfg.JoinToken == "" {
		return errors.New("--token is required (copy it from Machines → Add a machine)")
	}
	r, err := New(cfg)
	if err != nil {
		return err
	}
	if err := r.register(); err != nil {
		return err
	}
	fmt.Printf("Enrolled %s as machine %s. Start it with: mgent-runner run\n", r.cfg.Server, r.nodeID)
	return nil
}

// Doctor prints what the runner would report.
func Doctor(cfg Config) {
	fmt.Println("mgent runner", proto.Version)
	r, err := New(cfg)
	if err != nil {
		fmt.Println("ERROR:", err)
		return
	}
	req := r.RegisterRequest()
	b, _ := json.MarshalIndent(req, "", "  ")
	fmt.Println(string(b))
	for _, t := range []string{"git", "git-lfs"} {
		if _, err := exec.LookPath(t); err != nil {
			fmt.Printf("WARNING: %s not found in PATH\n", t)
		}
	}
	if os.Geteuid() == 0 && cfg.PermissionMode == "bypassPermissions" {
		fmt.Println("WARNING: Claude Code refuses bypassPermissions as root; run the runner as a normal user")
	}
	resp, err := http.Get(r.cfg.Server + "/api/auth")
	if err != nil {
		fmt.Println("WARNING: server not reachable:", err)
		return
	}
	resp.Body.Close()
	fmt.Println("Server reachable:", r.cfg.Server)
	if r.tok() == "" {
		fmt.Println("Not enrolled yet: run `mgent-runner enroll --server", r.cfg.Server, "--token <join token>`")
	} else {
		fmt.Println("Enrolled as machine", r.nodeID)
	}
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}
