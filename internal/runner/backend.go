package runner

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

// backend drives one kind of agent CLI. See docs/design/backends.md.
type backend interface {
	id() string
	// run starts the agent in s.dir, feeds it messages and returns when it
	// ended. While it can take messages it keeps s.input set; it resumes
	// s.sessionID if that is set, and fills s.sessionID, s.result, s.isError
	// and s.cost. Cancelling kills the process registered with attach.
	run(s *session, messages []string) error
}

// agentCommand prepares an agent process: the workspace as directory, git and
// artifact access, its own process group, and stderr kept for error reports.
func (s *session) agentCommand(path string, args ...string) *exec.Cmd {
	cmd := exec.Command(path, args...)
	cmd.Dir = s.dir
	cmd.Env = append(os.Environ(),
		"MULTICLAUDE_RUN_ID="+s.a.RunID,
		"MULTICLAUDE_SERVER="+s.r.cfg.Server,
		"MULTICLAUDE_PROJECT="+s.a.ProjectSlug,
	)
	// The artifact CLI (`multiclaude artifact …`) authenticates with the machine token.
	cmd.Env = append(cmd.Env, "MC_TOKEN="+s.r.token,
		"PATH="+filepath.Join(s.r.cfg.WorkDir, "bin")+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.Env = append(cmd.Env, s.r.gitEnv()...) // git push/pull from the agent's shell is authenticated
	for k, v := range s.a.Env {                // e.g. CUDA_VISIBLE_DEVICES: only this session's GPUs
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s.stderr.Reset()
	cmd.Stderr = &limitedBuf{buf: &s.stderr, max: 64 << 10}
	return cmd
}

// attach registers the started process so that cancel reaches it. The caller holds s.mu.
func (s *session) attach(cmd *exec.Cmd) {
	s.proc = cmd
	if s.cancelled { // cancelled while it was starting
		syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
}

func (s *session) detach() {
	s.mu.Lock()
	s.proc = nil
	s.mu.Unlock()
}
