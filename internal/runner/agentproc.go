package runner

import (
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"syscall"
	"time"
)

// What the JSON-RPC backends (Codex, Copilot, Gemini) have in common: the
// process, the message queue, and events in the form the server knows
// (Claude's stream-json), so that nothing else depends on the backend.

type agentProc struct {
	s     *session
	id    string
	cmd   *exec.Cmd
	rpc   *rpcConn
	stdin interface{ Close() error }
	wake  chan struct{} // the queue has something
	queue []string      // guarded by s.mu

	text   string // what the agent said since its last tool call
	think  string
	opened map[string]bool // tool calls without a result yet
}

func (s *session) startAgent(id string, args ...string) (*agentProc, error) {
	path := s.r.toolInfo(id).Path
	if path == "" {
		return nil, fmt.Errorf("%s is not installed on this machine", tools[id].label)
	}
	argv := s.r.toolArgv(id, path, args)
	cmd := s.agentCommand(argv[0], argv[1:]...)
	cmd.Env = s.r.toolEnv(id, cmd.Env)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	p := &agentProc{s: s, id: id, cmd: cmd, stdin: stdin, rpc: newRPC(stdin), wake: make(chan struct{}, 1), opened: map[string]bool{}}
	p.rpc.raw = func(l string) { s.emit("raw", map[string]string{"type": "raw", "text": l}) }
	p.rpc.request = p.answer
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", id, err)
	}
	protectFromOOM(cmd.Process.Pid)
	s.mu.Lock()
	s.attach(cmd)
	s.mu.Unlock()
	go func() { p.rpc.read(stdout) }()
	return p, nil
}

// begin opens the message queue.
func (p *agentProc) begin() {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	p.s.input = func(text string) error {
		p.queue = append(p.queue, text)
		select {
		case p.wake <- struct{}{}:
		default:
		}
		return nil
	}
}

// take returns the queued messages. With last set, an empty queue is closed:
// later messages go to the session's leftovers instead.
func (p *agentProc) take(last bool) []string {
	p.s.mu.Lock()
	defer p.s.mu.Unlock()
	q := p.queue
	p.queue = nil
	if len(q) == 0 && last {
		p.s.input = nil
	}
	return q
}

// stop ends the process; messages it did not get are kept.
func (p *agentProc) stop() error {
	p.s.mu.Lock()
	p.s.input = nil
	p.s.leftover = append(p.s.leftover, p.queue...)
	p.queue = nil
	p.s.mu.Unlock()
	p.stdin.Close()
	select {
	case <-p.rpc.done:
	case <-time.After(3 * time.Second): // Gemini CLI ignores the end of its input
	}
	// Whatever it left running belongs to this session.
	syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL)
	select {
	case <-p.rpc.done:
	case <-time.After(3 * time.Second): // something detached itself and keeps the pipe open; Wait closes it
	}
	err := p.cmd.Wait()
	p.s.detach()
	return err
}

// answer replies to requests of the agent. Approvals are granted: sessions
// are unattended, as with Claude's bypassPermissions.
func (p *agentProc) answer(method string, params json.RawMessage) any {
	switch method {
	case "session/request_permission": // ACP
		var in struct {
			Options []struct {
				ID   string `json:"optionId"`
				Kind string `json:"kind"`
			} `json:"options"`
		}
		json.Unmarshal(params, &in)
		pick := ""
		for _, o := range in.Options {
			if o.Kind == "allow_once" || (o.Kind == "allow_always" && pick == "") {
				pick = o.ID
			}
		}
		if pick == "" {
			return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
		}
		return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": pick}}
	case "item/commandExecution/requestApproval", "item/fileChange/requestApproval": // Codex
		return map[string]any{"decision": "accept"}
	}
	return nil
}

// ---- events ----------------------------------------------------------------------

func (p *agentProc) emitInit(model string) {
	p.s.emit("system", map[string]any{"type": "system", "subtype": "init", "session_id": p.s.sessionID, "model": model,
		"backend": p.id, "cwd": p.s.dir, "tools": []string{}})
}

func (p *agentProc) emitBlock(block map[string]any) {
	p.s.emit("assistant", map[string]any{"type": "assistant", "session_id": p.s.sessionID,
		"message": map[string]any{"role": "assistant", "content": []any{block}}})
}

// say adds to the agent's message; flush emits it as a whole.
func (p *agentProc) say(text string) {
	if p.think != "" {
		p.flush()
	}
	p.text += text
}

func (p *agentProc) ponder(text string) { p.think += text }

func (p *agentProc) flush() {
	if strings.TrimSpace(p.think) != "" {
		p.emitBlock(map[string]any{"type": "thinking", "thinking": p.think})
	}
	p.think = ""
	if strings.TrimSpace(p.text) != "" {
		p.emitBlock(map[string]any{"type": "text", "text": p.text})
		p.s.result = p.text
	}
	p.text = ""
}

func (p *agentProc) toolUse(id, name string, input map[string]any) {
	if p.opened[id] {
		return
	}
	p.flush()
	p.opened[id] = true
	if input == nil {
		input = map[string]any{}
	}
	p.emitBlock(map[string]any{"type": "tool_use", "id": id, "name": name, "input": input})
}

func (p *agentProc) toolResult(id, text string, isError bool) {
	if !p.opened[id] {
		return
	}
	delete(p.opened, id)
	if len(text) > 60_000 {
		text = text[:30_000] + "\n…\n" + text[len(text)-30_000:]
	}
	p.s.emit("user", map[string]any{"type": "user", "session_id": p.s.sessionID, "message": map[string]any{"role": "user",
		"content": []any{map[string]any{"type": "tool_result", "tool_use_id": id, "content": strings.ToValidUTF8(text, "�"), "is_error": isError}}}})
}

// turnEnd emits the result of a turn.
func (p *agentProc) turnEnd(errText string, usage map[string]any) {
	p.flush()
	for id := range p.opened {
		p.toolResult(id, "(no result)", true)
	}
	s := p.s
	sub := "success"
	if s.isError = errText != ""; s.isError {
		sub, s.result = "error_during_execution", errText
	}
	s.mu.Lock()
	s.pending = 0
	s.mu.Unlock()
	s.emit("result", map[string]any{"type": "result", "subtype": sub, "session_id": s.sessionID, "result": s.result,
		"is_error": s.isError, "total_cost_usd": 0, "usage": usage})
}

// mcpArgs is the command line of the coordination tools' MCP server. maxWait
// limits how long one call may block (the CLI would give up on it).
func (s *session) mcpArgs(maxWait time.Duration) []string {
	return []string{"mcp", "--server", s.r.cfg.Server, "--run", s.a.RunID, "--max-wait", fmt.Sprint(int(maxWait.Seconds()))}
}

func rpcFailure(what string, err error) error {
	if e, ok := err.(*rpcError); ok && len(e.Data) > 0 && len(e.Data) < 500 && string(e.Data) != "null" {
		return fmt.Errorf("%s: %s %s", what, e.Message, e.Data)
	}
	return fmt.Errorf("%s: %w", what, err)
}
