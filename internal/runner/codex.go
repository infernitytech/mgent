package runner

import (
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// codexBackend drives Codex CLI through `codex app-server`.
type codexBackend struct{}

func (codexBackend) id() string { return "codex" }

type codexItem struct {
	Type       string          `json:"type"`
	ID         string          `json:"id"`
	Text       string          `json:"text"`
	Summary    []string        `json:"summary"`
	Command    string          `json:"command"`
	Output     *string         `json:"aggregatedOutput"`
	ExitCode   *int            `json:"exitCode"`
	Status     string          `json:"status"`
	Server     string          `json:"server"`
	Tool       string          `json:"tool"`
	Prompt     string          `json:"prompt"`
	Query      string          `json:"query"`
	Arguments  json.RawMessage `json:"arguments"`
	Result     json.RawMessage `json:"result"`
	Error      json.RawMessage `json:"error"`
	CmdActions json.RawMessage `json:"commandActions"`
	Changes    []struct {
		Path string `json:"path"`
		Diff string `json:"diff"`
		Kind struct {
			Type string `json:"type"`
		} `json:"kind"`
	} `json:"changes"`
}

type codexTurn struct {
	ID     string `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func codexText(text string) []map[string]any { return []map[string]any{{"type": "text", "text": text}} }

func (codexBackend) run(s *session, messages []string) error {
	p, err := s.startAgent("codex", "app-server")
	if err != nil {
		return err
	}
	turns := make(chan codexTurn, 16)
	var usage map[string]any // of the thread so far; set on the reading goroutine before the turn's end is sent
	var threadID string
	ready := make(chan struct{})
	p.rpc.notify = func(method string, raw json.RawMessage) {
		switch method {
		case "item/started", "item/completed", "turn/completed", "thread/tokenUsage/updated", "error":
		default:
			return
		}
		<-ready // (threadID is known)
		var n struct {
			ThreadID  string    `json:"threadId"`
			Item      codexItem `json:"item"`
			Turn      codexTurn `json:"turn"`
			WillRetry bool      `json:"willRetry"`
			Error     struct {
				Message string `json:"message"`
			} `json:"error"`
			Usage struct {
				Total map[string]any `json:"total"`
			} `json:"tokenUsage"`
		}
		if json.Unmarshal(raw, &n) != nil || n.ThreadID != threadID { // subagents have threads of their own
			return
		}
		switch method {
		case "item/started":
			p.codexItem(n.Item, false)
		case "item/completed":
			p.codexItem(n.Item, true)
		case "thread/tokenUsage/updated":
			usage = n.Usage.Total
		case "error":
			if n.WillRetry {
				s.info("codex: %s (retrying)", n.Error.Message)
			}
		case "turn/completed":
			msg := ""
			switch {
			case n.Turn.Error != nil:
				msg = n.Turn.Error.Message
			case n.Turn.Status == "failed":
				msg = "the turn failed"
			case n.Turn.Status == "interrupted":
				msg = "the turn was interrupted"
			}
			p.turnEnd(msg, usage)
			turns <- n.Turn
		}
	}
	err = func() error {
		opened := false
		open := func() {
			if !opened {
				opened = true
				close(ready)
			}
		}
		defer open()
		// The client name ends up in the user agent sent to OpenAI: keep it generic.
		if err := p.rpc.call("initialize", map[string]any{"clientInfo": map[string]any{"name": "agent-runner", "title": "Agent runner", "version": "1"}}, nil); err != nil {
			return rpcFailure("codex", err)
		}
		p.rpc.write(map[string]any{"method": "initialized"})
		params := map[string]any{
			"cwd": s.dir, "approvalPolicy": "never", "sandbox": "danger-full-access",
			"developerInstructions": s.a.SystemPrompt + s.environmentPrompt(),
			"config": map[string]any{"mcp_servers": map[string]any{"multiclaude": map[string]any{
				"command": s.r.self, "args": s.mcpArgs(30 * time.Minute), "env": map[string]string{"MC_TOKEN": s.r.token},
				"tool_timeout_sec": 1980, "startup_timeout_sec": 60,
			}}},
		}
		if s.a.Model != "" {
			params["model"] = s.a.Model
		}
		method := "thread/start"
		if s.sessionID != "" {
			method = "thread/resume"
			params["threadId"], params["excludeTurns"] = s.sessionID, true
		}
		var th struct {
			Model  string `json:"model"`
			Thread struct {
				ID string `json:"id"`
			} `json:"thread"`
		}
		if err := p.rpc.call(method, params, &th); err != nil {
			return rpcFailure("codex "+method, err)
		}
		threadID, s.sessionID = th.Thread.ID, th.Thread.ID
		p.emitInit(th.Model)
		open()
		p.begin()

		next := strings.Join(messages, "\n\n")
		for {
			var st struct {
				Turn codexTurn `json:"turn"`
			}
			if err := p.rpc.call("turn/start", map[string]any{"threadId": threadID, "input": codexText(next)}, &st); err != nil {
				return rpcFailure("codex turn", err)
			}
			var missed []string // came too late for the running turn
			for running := true; running; {
				select {
				case t := <-turns:
					running = t.ID != st.Turn.ID
				case <-p.rpc.done:
					return errAgentGone
				case <-p.wake:
					for _, m := range p.take(false) {
						err := p.rpc.call("turn/steer", map[string]any{"threadId": threadID, "expectedTurnId": st.Turn.ID, "input": codexText(m)}, nil)
						var re *rpcError
						if errors.As(err, &re) {
							missed = append(missed, m)
						} else if err != nil {
							return err
						}
					}
				}
			}
			missed = append(missed, p.take(len(missed) == 0)...)
			if len(missed) == 0 || s.isCancelled() {
				return nil
			}
			next = strings.Join(missed, "\n\n")
		}
	}()
	p.stop()
	if s.isCancelled() {
		return nil
	}
	return err
}

// codexItem translates one item of a turn.
func (p *agentProc) codexItem(it codexItem, done bool) {
	switch it.Type {
	case "agentMessage":
		if done && it.Text != "" {
			p.flush()
			p.say(it.Text)
			p.flush()
		}
	case "reasoning":
		if done && len(it.Summary) > 0 {
			p.ponder(strings.Join(it.Summary, "\n\n"))
			p.flush()
		}
	case "commandExecution":
		p.toolUse(it.ID, "Bash", map[string]any{"command": it.Command})
		if done {
			out := ""
			if it.Output != nil {
				out = *it.Output
			}
			p.toolResult(it.ID, out, it.Status != "completed" || (it.ExitCode != nil && *it.ExitCode != 0))
		}
	case "fileChange":
		if !done {
			return // the changes are complete at the end
		}
		for k, c := range it.Changes {
			id, name := it.ID, "Edit"
			if k > 0 {
				id += "#" + c.Path
			}
			in := map[string]any{"file_path": c.Path}
			if c.Kind.Type == "add" {
				name, in["content"] = "Write", c.Diff
			} else {
				in["old_string"], in["new_string"] = splitDiff(c.Diff)
			}
			p.toolUse(id, name, in)
			p.toolResult(id, it.Status, it.Status != "completed")
		}
	case "mcpToolCall":
		p.toolUse(it.ID, "mcp__"+it.Server+"__"+it.Tool, jsonObject(it.Arguments))
		if done {
			text, failed := mcpText(it.Result), it.Status != "completed"
			if len(it.Error) > 0 && string(it.Error) != "null" {
				text, failed = string(it.Error), true
			}
			p.toolResult(it.ID, text, failed)
		}
	case "collabAgentToolCall":
		p.toolUse(it.ID, "Agent", map[string]any{"description": it.Tool, "prompt": it.Prompt})
		if done {
			p.toolResult(it.ID, it.Status, it.Status == "failed")
		}
	case "webSearch":
		if done {
			p.toolUse(it.ID, "WebSearch", map[string]any{"query": it.Query})
			p.toolResult(it.ID, "", false)
		}
	}
}

// splitDiff turns a unified diff into the text before and after.
func splitDiff(diff string) (before, after string) {
	var o, n []string
	for _, l := range strings.Split(strings.TrimSuffix(diff, "\n"), "\n") {
		switch {
		case strings.HasPrefix(l, "@@"), strings.HasPrefix(l, "--- "), strings.HasPrefix(l, "+++ "), strings.HasPrefix(l, `\`):
		case strings.HasPrefix(l, "-"):
			o = append(o, l[1:])
		case strings.HasPrefix(l, "+"):
			n = append(n, l[1:])
		default:
			l = strings.TrimPrefix(l, " ")
			o, n = append(o, l), append(n, l)
		}
	}
	return strings.Join(o, "\n"), strings.Join(n, "\n")
}

func jsonObject(raw json.RawMessage) map[string]any {
	var m map[string]any
	json.Unmarshal(raw, &m)
	return m
}

// mcpText is the text of an MCP tool result.
func mcpText(raw json.RawMessage) string {
	var r struct {
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
	}
	json.Unmarshal(raw, &r)
	var out []string
	for _, c := range r.Content {
		out = append(out, c.Text)
	}
	return strings.Join(out, "\n")
}
