package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"mgent/internal/proto"
)

// MCP for agents outside mgent (your own Claude Code, Codex, Gemini, …).
//
// Streamable HTTP transport, stateless: every POST carries one JSON-RPC
// message and gets a JSON answer; there is no server-initiated stream. The
// caller authenticates with an access token (Bearer). A read-only token sees
// only the reading tools; a read-write token also gets the ones that change
// the board. Every tool names its project, since an outside agent isn't
// working inside one.

type mcpTool struct {
	proto.Tool
	write bool
}

// mcpTools derives the outside tools from the ones mgent's own agents get, with
// a project argument added.
var mcpTools = func() []mcpTool {
	byName := map[string]proto.Tool{}
	for _, t := range proto.Tools {
		byName[t.Name] = t
	}
	withProject := func(name, description string, write bool) mcpTool {
		t := byName[name]
		props := map[string]any{"project": map[string]any{"type": "string", "description": "project slug (see list_projects)"}}
		for k, v := range t.InputSchema["properties"].(map[string]any) {
			props[k] = v
		}
		req := append([]string{"project"}, t.InputSchema["required"].([]string)...)
		if description == "" {
			description = t.Description
		}
		return mcpTool{proto.Tool{Name: name, Description: description, InputSchema: map[string]any{"type": "object", "properties": props, "required": req}}, write}
	}
	return []mcpTool{
		{proto.Tool{Name: "list_projects", Description: "List the mgent projects: slug, name, description, open issues and the git URL of each repository (clone it with your access token as the password).",
			InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "required": []string{}}}, false},
		withProject("list_issues", "List issues of a project (at most 'limit', default 60; the output says when there are more). By default only open (not done) issues.", false),
		withProject("get_issue", "", false),
		withProject("read_chat", "Read recent messages of a project's chat (humans, mgent's agents and the project assistant).", false),
		withProject("list_artifacts", "List a project's artifact store: builds, datasets, checkpoints and other large files shared outside git.", false),
		{byName["list_agents"], false},
		withProject("create_issue", "Create an issue on a project's board; mgent's agents pick it up when it is in todo. 'requires' lists capabilities a machine must have (see list_agents). 'depends_on' lists issue numbers that must be done first. 'model' picks the agent, e.g. \"codex\" or \"claude:opus\".", true),
		withProject("update_issue", "Update fields of an issue (title, body, priority, labels, requires, depends_on, status, model).", true),
		withProject("comment_issue", "Add a comment to an issue. If an agent is working on it, the comment is passed on to that agent.", true),
		withProject("post_chat", "Post to a project's chat. Omit 'to' to reach every agent on the project, use to=\"assistant\" for the project assistant or a machine name for that machine's agents.", true),
	}
}()

func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		w.Header().Set("Allow", "POST")
		httpErr(w, 405, "this MCP endpoint is stateless: POST JSON-RPC messages")
		return
	}
	var req struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": nil, "error": map[string]any{"code": -32700, "message": "parse error"}})
		return
	}
	if len(req.ID) == 0 || string(req.ID) == "null" { // notification
		w.WriteHeader(202)
		return
	}
	reply := func(result any) {
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}
	a := accessFrom(r)
	level, tok := a.best(), a.token
	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		mode := "read-only"
		if level >= levelWrite {
			mode = "with write access to some projects"
			if a.server() >= levelWrite {
				mode = "read-write"
			}
		}
		reply(map[string]any{
			"protocolVersion": firstNonEmpty(p.ProtocolVersion, "2025-06-18"),
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "mgent", "version": proto.Version},
			"instructions": fmt.Sprintf("mgent runs a swarm of coding agents on a shared issue board. You are connected %s as %q. "+
				"Start with list_projects; every other tool takes the project slug. Repositories can be cloned over git with the access token as the password.", mode, tok.Name),
		})
	case "ping":
		reply(map[string]any{})
	case "tools/list":
		tools := []map[string]any{}
		for _, t := range mcpTools {
			if t.write && level < levelWrite {
				continue
			}
			tools = append(tools, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": t.InputSchema,
				"annotations": map[string]any{"readOnlyHint": !t.write}})
		}
		reply(map[string]any{"tools": tools})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		json.Unmarshal(req.Params, &p)
		text, err := s.mcpCall(r, p.Name, p.Arguments)
		res := map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": err != nil}
		if err != nil {
			res["content"] = []map[string]string{{"type": "text", "text": err.Error()}}
		}
		reply(res)
	default:
		writeJSON(w, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found: " + req.Method}})
	}
}

func (s *Server) mcpCall(r *http.Request, name string, raw json.RawMessage) (string, error) {
	var tool *mcpTool
	for i := range mcpTools {
		if mcpTools[i].Name == name {
			tool = &mcpTools[i]
		}
	}
	if tool == nil {
		return "", fmt.Errorf("unknown tool %q", name)
	}
	a := accessFrom(r)
	if tool.write && a.best() < levelWrite {
		return "", fmt.Errorf("this access token is read-only")
	}
	var args map[string]json.RawMessage
	if len(raw) > 0 {
		json.Unmarshal(raw, &args)
	}
	str := func(k string) string {
		var v string
		json.Unmarshal(args[k], &v)
		return v
	}
	intv := func(k string) int {
		var v int
		json.Unmarshal(args[k], &v)
		return v
	}
	if name == "list_projects" {
		return s.mcpProjects(r), nil
	}
	if name == "list_agents" {
		text, _, err := s.readTool(nil, name, args, "", a.canRead)
		return strings.Replace(text, "post_chat to=\"<agent>\" (e.g. machine/abc123), all agents of a machine with to=\"<machine>\"", "post_chat to=\"<machine>\" for a machine's agents", 1), err
	}
	slug := str("project")
	if slug == "" {
		return "", fmt.Errorf("project is required (see list_projects)")
	}
	p, err := s.projectBySlug(slug)
	if err != nil || !a.canRead(p.ID) {
		return "", fmt.Errorf("no project %q (see list_projects)", slug)
	}
	if tool.write && !a.canWrite(p.ID) {
		return "", fmt.Errorf("read-only access to project %s", slug)
	}
	if text, ok, err := s.readTool(p, name, args, "", a.canRead); ok {
		return text, err
	}
	author := authorName(r)
	switch name {
	case "create_issue":
		var in issueInput
		json.Unmarshal(raw, &in)
		i, err := s.createIssue(p, in, author)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Created issue #%d (%s).", i.Number, i.Status) + s.schedulabilityNote(p, i), nil
	case "update_issue":
		i, err := s.issueByNumber(p.ID, intv("number"))
		if err != nil {
			return "", fmt.Errorf("issue #%d not found", intv("number"))
		}
		var in issueInput
		json.Unmarshal(raw, &in)
		u, err := s.updateIssue(p, i, in, author)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Updated #%d.", i.Number) + s.schedulabilityNote(p, u), nil
	case "comment_issue":
		i, err := s.issueByNumber(p.ID, intv("number"))
		if err != nil {
			return "", fmt.Errorf("issue #%d not found", intv("number"))
		}
		if strings.TrimSpace(str("body")) == "" {
			return "", fmt.Errorf("body is empty")
		}
		s.commentIssue(p, i, author, str("body"))
		return "Comment added.", nil
	case "post_chat":
		msg := str("message")
		if strings.TrimSpace(msg) == "" {
			return "", fmt.Errorf("message is empty")
		}
		target := ""
		switch to := strings.TrimSpace(str("to")); {
		case to == "" || to == "all" || to == "*":
		case strings.EqualFold(to, "assistant"):
			target = AssistantTarget
		default:
			n, err := s.nodeByName(to)
			if err != nil {
				return "", fmt.Errorf("unknown machine %q (see list_agents)", to)
			}
			target = n.ID
		}
		_, note := s.chatFrom(p, author, target, msg, false)
		return "Posted. " + note, nil
	}
	return "", fmt.Errorf("unknown tool %q", name)
}

func (s *Server) mcpProjects(r *http.Request) string {
	base := baseURL(r)
	a := accessFrom(r)
	var b strings.Builder
	for _, p := range s.allProjects() {
		if !a.canRead(p.ID) {
			continue
		}
		fmt.Fprintf(&b, "%s — %s [%s]", p.Slug, p.Name, map[bool]string{true: "read-write", false: "read-only"}[a.canWrite(p.ID)])
		if p.Description != "" {
			d := strings.Join(strings.Fields(p.Description), " ")
			if len([]rune(d)) > 200 {
				d = string([]rune(d)[:200]) + "…"
			}
			fmt.Fprintf(&b, ": %s", d)
		}
		var open int
		s.db.QueryRow(`SELECT COUNT(*) FROM issues WHERE project_id=? AND status<>'done'`, p.ID).Scan(&open)
		fmt.Fprintf(&b, "\n   %d open issue(s)", open)
		if !p.Dispatch {
			b.WriteString("; stopped (agents don't pick up work)")
		}
		b.WriteString("\n")
		for _, rp := range s.projectRepos(p) {
			fmt.Fprintf(&b, "   repo %s: %s/%s (default branch %s)\n", rp.Name, base, strings.TrimPrefix(rp.CloneURL, "/"), rp.DefaultBranch)
		}
	}
	if b.Len() == 0 {
		return "No projects yet."
	}
	return b.String()
}
