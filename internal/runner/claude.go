package runner

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// claudeBackend drives Claude Code: one process per session, stream-json in and out.
type claudeBackend struct{}

func (claudeBackend) id() string { return "claude" }

func userLine(text string) []byte {
	b, _ := json.Marshal(map[string]any{
		"type":    "user",
		"message": map[string]any{"role": "user", "content": []map[string]string{{"type": "text", "text": text}}},
	})
	return append(b, '\n')
}

// idleClose: after a result with messages still nominally pending, stdin is
// closed once output has been quiet this long.
var idleClose = 20 * time.Second

func (claudeBackend) run(s *session, messages []string) error {
	path := s.r.toolInfo("claude").Path
	if path == "" {
		return errors.New("Claude Code is not installed on this machine")
	}
	mcpCfg := map[string]any{"mcpServers": map[string]any{
		"multiclaude": map[string]any{
			"type":    "stdio",
			"command": s.r.self,
			"args":    s.mcpArgs(30 * time.Minute),
			"env":     map[string]string{"MC_TOKEN": s.r.token},
		},
	}}
	mcpPath := filepath.Join(s.r.cfg.WorkDir, "mcp", s.a.RunID+".json")
	os.MkdirAll(filepath.Dir(mcpPath), 0o755)
	b, _ := json.Marshal(mcpCfg)
	os.WriteFile(mcpPath, b, 0o600)
	defer os.Remove(mcpPath)

	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--permission-mode", s.r.cfg.PermissionMode,
		"--mcp-config", mcpPath,
		"--append-system-prompt", s.a.SystemPrompt + s.environmentPrompt()}
	if s.sessionID != "" {
		args = append(args, "--resume", s.sessionID)
	}
	if s.a.Model != "" {
		args = append(args, "--model", s.a.Model)
	}
	args = append(args, s.r.cfg.ExtraArgs...)

	cmd := s.agentCommand(path, args...)
	if os.Getenv("MCP_TOOL_TIMEOUT") == "" {
		cmd.Env = append([]string{"MCP_TOOL_TIMEOUT=1980000"}, cmd.Env...) // ask_human waits up to 30 min
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("starting claude: %w", err)
	}
	protectFromOOM(cmd.Process.Pid) // the agent and what it starts die before the runner does
	s.mu.Lock()
	s.attach(cmd)
	open := true // guarded by s.mu
	s.input = func(text string) error {
		_, err := stdin.Write(userLine(text))
		return err
	}
	s.pending = 0
	for _, m := range messages {
		if s.input(m) == nil {
			s.pending++
		}
	}
	s.mu.Unlock()

	closeStdin := func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if open { // (a late timer must not cut off the next process)
			stdin.Close() // no more input: claude finishes queued work and exits
			open, s.input = false, nil
		}
	}
	// Claude may fold a message injected mid-turn into the running turn, so
	// "one result per message" doesn't always hold. After a result with
	// messages still nominally pending, close stdin once output goes quiet.
	// The quiet timer is re-armed on every line after a result until a new
	// turn starts; otherwise trailing output (system/status events) would
	// cancel it for good and the session would sit at "turn finished" forever.
	var idle *time.Timer
	afterResult := false
	defer func() {
		if idle != nil {
			idle.Stop()
		}
	}()

	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if idle != nil {
			idle.Stop()
			idle = nil
		}
		var ev struct {
			Type      string  `json:"type"`
			Subtype   string  `json:"subtype"`
			SessionID string  `json:"session_id"`
			Result    string  `json:"result"`
			IsError   bool    `json:"is_error"`
			Cost      float64 `json:"total_cost_usd"`
		}
		if json.Unmarshal(line, &ev) != nil {
			s.emit("raw", map[string]string{"type": "raw", "text": string(line)})
			continue
		}
		if ev.SessionID != "" {
			s.sessionID = ev.SessionID
		}
		s.emit(ev.Type, json.RawMessage(append([]byte{}, line...)))
		if ev.Type == "result" {
			s.result, s.isError = ev.Result, ev.IsError
			s.cost += ev.Cost
			s.mu.Lock()
			s.pending--
			done := s.pending <= 0
			s.mu.Unlock()
			if done {
				closeStdin()
			} else {
				afterResult = true
				idle = time.AfterFunc(idleClose, closeStdin)
			}
		} else if afterResult {
			if ev.Type == "assistant" {
				afterResult = false // a new turn is running; its result decides
			} else {
				idle = time.AfterFunc(idleClose, closeStdin)
			}
		}
	}
	err = cmd.Wait()
	closeStdin()
	s.detach()
	if err != nil && !s.isCancelled() {
		return fmt.Errorf("claude exited: %v", err)
	}
	return nil
}
