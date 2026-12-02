package runner

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"multiclaude/internal/proto"
)

// Signing in to Claude Code from the web UI. The runner only relays what a
// human would do in a terminal: it starts `claude auth login`, passes the
// sign-in URL it prints to the server, and types the code the human got on
// Claude's page into it. Claude Code does the rest and keeps the credentials;
// a code is useless without the verifier inside that process.

var (
	loginTimeout       = 15 * time.Minute        // the whole sign-in
	loginVerifyTimeout = 90 * time.Second        // after a code was entered
	loginRejectDelay   = 1500 * time.Millisecond // a complaint after which the CLI keeps running = it wants another code
)

var (
	ansiRe     = regexp.MustCompile("\x1b\\][^\x07\x1b]*(\x07|\x1b\\\\)|\x1b\\[[0-9;?]*[A-Za-z]")
	loginURLRe = regexp.MustCompile(`(https://\S+)\s`) // (trailing space: the URL arrived completely)
)

type claudeLogin struct {
	id      string
	backend string
	ctx     context.Context
	cancel  context.CancelFunc
	codes   chan string
	ended   chan struct{} // the claude process is gone
}

// submit never blocks the poll loop; a code nobody is waiting for is dropped.
func (l *claudeLogin) submit(code string) {
	select {
	case l.codes <- code:
	default:
	}
}

func (r *Runner) currentLogin(id string) *claudeLogin {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.login == nil || r.login.id != id {
		return nil
	}
	return r.login
}

// startLogin replaces a sign-in that is still running (its URL is stale).
func (r *Runner) startLogin(id, backend string) {
	if backend == "" {
		backend = "claude"
	}
	ctx, cancel := context.WithTimeout(context.Background(), loginTimeout)
	l := &claudeLogin{id: id, backend: backend, ctx: ctx, cancel: cancel, codes: make(chan string, 1), ended: make(chan struct{})}
	r.mu.Lock()
	if r.login != nil {
		r.login.cancel()
	}
	r.login = l
	r.mu.Unlock()
	go func() {
		defer cancel()
		log.Printf("%s sign-in requested from the web UI", backend)
		u := r.runLogin(l)
		close(l.ended)
		u.ID = id
		log.Printf("%s sign-in: %s %s", backend, u.Status, u.Error)
		// Report before giving up the slot, so that a pending self-update
		// doesn't restart this process before the result is delivered.
		r.reportLogin(context.Background(), u)
		if u.Status == proto.LoginDone {
			r.refreshTools(true)
		}
		r.mu.Lock()
		if r.login == l {
			r.login = nil
		}
		r.mu.Unlock()
	}()
}

func (r *Runner) reportLogin(ctx context.Context, u proto.LoginUpdate) {
	for i := 0; i < 5; i++ {
		err := r.postCtx(ctx, "/api/runner/claude-login", u, nil)
		var he *httpError
		if err == nil || ctx.Err() != nil || (errors.As(err, &he) && he.code < 500) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(2 * time.Second):
		}
	}
}

// runClaudeLogin drives one sign-in to its end and returns the final state.
func (r *Runner) runClaudeLogin(l *claudeLogin) proto.LoginUpdate {
	fail := func(msg string) proto.LoginUpdate {
		return proto.LoginUpdate{Status: proto.LoginFailed, Error: msg}
	}
	for _, k := range []string{"ANTHROPIC_API_KEY", "CLAUDE_CODE_OAUTH_TOKEN"} {
		if os.Getenv(k) != "" {
			return fail(k + " is set in the runner's environment and takes precedence over a sign-in. Remove it and restart the runner first.")
		}
	}
	// An older CLI would take "auth login" as a prompt.
	hctx, hcancel := context.WithTimeout(l.ctx, 20*time.Second)
	path := r.toolInfo("claude").Path
	help, _ := exec.CommandContext(hctx, path, "auth", "login", "--help").CombinedOutput()
	hcancel()
	if l.ctx.Err() == nil && !strings.Contains(string(help), "auth login") {
		return fail("Claude Code on this machine has no `claude auth login`; update it (`claude update`) and try again.")
	}

	cmd := exec.Command(path, "auth", "login", "--claudeai")
	cmd.Dir = r.cfg.WorkDir
	cmd.Env = append(os.Environ(), "BROWSER=true", "NO_COLOR=1") // the human signs in elsewhere: open nothing here
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fail(err.Error())
	}
	// Copied by exec's own goroutines, so Wait returns with all output delivered.
	out, errLines := make(chan string, 64), make(chan string, 64)
	stop := make(chan struct{})
	defer close(stop)
	cmd.Stdout = chunkWriter(func(s string) { send(out, s, stop) })
	lw := &lineWriter{fn: func(s string) { send(errLines, s, stop) }}
	cmd.Stderr = lw
	if err := cmd.Start(); err != nil {
		return fail("could not start claude: " + err.Error())
	}
	exited := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		lw.flush()
		exited <- err
	}()
	kill := func() {
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		<-exited
	}

	var stdout, lastErr, url string
	var verifyC, rejectC <-chan time.Time
	onErrLine := func(s string) {
		if s = strings.TrimSpace(ansiRe.ReplaceAllString(s, "")); s == "" {
			return
		}
		lastErr = strings.TrimPrefix(s, "Couldn't log in: ")
		if verifyC != nil {
			rejectC = time.After(loginRejectDelay)
		}
	}
	for {
		select {
		case <-l.ctx.Done():
			kill()
			if errors.Is(l.ctx.Err(), context.DeadlineExceeded) {
				return fail("No code was entered in time.")
			}
			return proto.LoginUpdate{Status: proto.LoginCancelled}
		case s := <-out:
			if len(stdout) < 64<<10 {
				stdout += s
			}
			if url == "" {
				if m := loginURLRe.FindStringSubmatch(ansiRe.ReplaceAllString(stdout, "")); m != nil {
					url = m[1]
					r.reportLogin(l.ctx, proto.LoginUpdate{ID: l.id, Status: proto.LoginWaiting, URL: url})
				}
			}
		case s := <-errLines:
			onErrLine(s)
		case code := <-l.codes:
			if url == "" || verifyC != nil {
				continue
			}
			lastErr, rejectC = "", nil
			verifyC = time.After(loginVerifyTimeout)
			if _, err := io.WriteString(stdin, strings.Join(strings.Fields(code), "")+"\n"); err != nil {
				continue // it exited; handled below
			}
		case <-rejectC:
			rejectC = nil
			if strings.Contains(stdout, "Login successful") {
				continue // just a warning; it is about to exit
			}
			verifyC = nil
			r.reportLogin(l.ctx, proto.LoginUpdate{ID: l.id, Status: proto.LoginWaiting, URL: url, Error: lastErr})
		case <-verifyC:
			kill()
			return fail("Claude Code did not finish the sign-in. Check this machine's internet connection and try again.")
		case err := <-exited:
			for len(errLines) > 0 {
				onErrLine(<-errLines)
			}
			if l.ctx.Err() != nil && err != nil {
				return proto.LoginUpdate{Status: proto.LoginCancelled}
			}
			if err != nil || url == "" {
				if lastErr == "" {
					lastErr = "`claude auth login` ended without signing in"
					if err != nil {
						lastErr += " (" + err.Error() + ")"
					}
				}
				return fail(lastErr)
			}
			return proto.LoginUpdate{Status: proto.LoginDone, ClaudeAuth: ClaudeAuth(), ClaudeAccount: ClaudeAccount()}
		}
	}
}

func send(c chan<- string, s string, stop <-chan struct{}) {
	select {
	case c <- s:
	case <-stop:
	}
}

type chunkWriter func(string)

func (f chunkWriter) Write(p []byte) (int, error) { f(string(p)); return len(p), nil }

// lineWriter calls fn for every complete line (and, on flush, for the rest).
type lineWriter struct {
	mu  sync.Mutex
	buf string
	fn  func(string)
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf += string(p)
	for {
		line, rest, ok := strings.Cut(w.buf, "\n")
		if !ok {
			return len(p), nil
		}
		w.buf = rest
		w.fn(line)
	}
}

func (w *lineWriter) flush() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf != "" {
		w.fn(w.buf)
		w.buf = ""
	}
}
