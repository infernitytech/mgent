# Agent backends: Claude Code, Codex, Gemini CLI, Copilot CLI

Status: implemented, except the rename. No backend other than Claude has been run with a real subscription yet: the drivers
were checked by running the real CLIs without network against a fake model (`TestRealAgents`).

Goal: any session can run on any backend, projects mix them, every feature works the same, sign-in works from the
web UI, and runners install missing CLIs themselves while preferring ones that are already there.

## What the CLIs offer

Probed on 2026-12-01: codex 0.172.0, gemini-cli 0.71.1, copilot 1.0.118 and claude 2.1.333. "Seen" = observed on the
wire; "schema" = from the CLI's own help or JSON schema; "open" = not verified yet.

| | Claude Code | Codex | Gemini CLI | Copilot CLI |
|---|---|---|---|---|
| Session protocol | stream-json on stdio (in use) | `codex app-server`, JSON-RPC (seen: initialize, account, login, models) | `gemini --acp` (seen: initialize) | `copilot --acp` (seen: initialize) |
| Message into a running turn | stdin line | `turn/steer` (seen) | queued: a second prompt cancels the turn (seen) | queued, same (seen) |
| Cancel | signal | signal (seen) | signal | signal |
| Resume | `--resume` | `thread/resume` (seen) | `session/load`, replays the history (seen) | same (seen) |
| System prompt | `--append-system-prompt` | `developerInstructions` (seen) | leads the first message | same |
| Our MCP tools | `--mcp-config` | thread `config.mcp_servers` (seen) | `session/new` `mcpServers` (seen) | same (seen) |
| No approval prompts | `--permission-mode` | `approvalPolicy: never`, `sandbox: danger-full-access` (seen) | `--approval-mode yolo` (seen) | `--allow-all` (seen) |
| Cost | reported | tokens only (seen) | tokens only (seen) | tokens only (seen) |
| Subscription sign-in | URL, then paste a code (seen) | device code: show URL + code (seen) | Google URL, then paste a code; refuses without a terminal in `-p` mode (seen), prints the URL into the ACP stream (seen) | device code: show URL + code (seen) |
| Ships as | native binary, npm | native binary, npm (429 MB unpacked) | JavaScript, needs Node ≥ 20 | native binary, npm (225 MB) |

Hence three drivers: `claude` (stream-json), `codex` (app-server) and `acp` (Gemini and Copilot, later other ACP agents).

## Runner

A driver implements `backend` (`internal/runner/backend.go`): `run(session, messages)` starts the agent, takes messages
while `session.input` is set, and fills in session id and result. `claude.go`, `codex.go` and `acp.go` are the drivers,
`agentproc.go` has what the JSON-RPC ones share, `tools.go` finds, isolates and inspects the CLIs, `provision.go` installs
them, `login.go` and `login_other.go` sign in. `session.go` keeps workspaces, git, salvage and event shipping.

**Events.** Drivers emit one normalized form, the one Claude's stream-json already has, so activity, run view and
chat need no per-backend code. Old runs and old runners keep working: the server still reads Claude's raw events.

**Isolation.** Copilot CLI appears to pick up a GitHub login from the desktop keyring or `gh` by itself (with a fresh
HOME the backend answered 403; with an empty environment it answered "Authentication required"). Agents must not silently run on, or be given, a personal login. Backends therefore run with a reduced
environment, and a login counts as available only if it was made for the backend or explicitly enabled on the machine.

**Privacy.** Client names and similar metadata sent to vendors are generic (Codex puts `clientInfo.name` in its user
agent): never the project, machine or user name. Probes and tests run with an empty environment and a throwaway HOME.

**Provisioning.** Order: explicit path, `PATH` and known locations, then `~/.multiclaude/tools/<backend>/<version>`.
Missing ones are downloaded as npm registry tarballs over HTTPS (no npm needed), checked against the registry's
sha512, unpacked into a new directory and switched atomically. Gemini also gets a private Node, checked against
nodejs.org's checksums. Only backends enabled for the machine are downloaded. Installed CLIs are never modified.
Versions are pinned by the server (tested set, can be overridden), so an upstream release can't break a fleet.

## Server

- Nodes report `backends: [{id, path, version, provisioned, auth, account, login_expires}]` instead of `claude_*`;
  old columns stay filled for old runners.
- Choice per session: issue → project → machine order → any signed-in backend on the machine. A spec lists
  alternatives (`claude:opus, codex`) and is binding unless it ends with `*`. It becomes part of claiming, next to `requires`: a machine without it can't claim the issue.
- Projects can split work, e.g. Codex implements and Claude reviews.
- Models are per backend (`codex:gpt-6.2-sol`); a plain name keeps meaning Claude, so existing settings are unchanged.
- Session ids are tied to the backend: assistant and chat resume only on the same one, otherwise they start fresh with
  a recap.
- Prompts: Claude-specific text (subagents, haiku/sonnet advice) moves into per-backend fragments.
- Sign-in generalizes to `/api/nodes/{id}/login/{backend}`, with a pasted code or a displayed device code, and an
  allow-list of sign-in hosts per backend.

## Testing without subscriptions

Fake protocol servers for each driver in unit tests. Where a CLI accepts a custom model endpoint, run the real one
against a fake model with an empty environment. A final check per backend needs a real account.

## Order

1. Runner interface with Claude behind it; no behavior change.
2. Normalized events; server, database and UI for several backends; selection.
3. Codex. 4. ACP: Copilot, then Gemini. 5. Provisioning. 6. Sign-in for all. 7. Rename to mgent.

## Models

Each runner asks its CLIs which models they offer, in the background, again when the version or login changes and
at least every 12 hours: Claude Code through the `initialize` control request of its stream-json protocol, Codex
through `model/list` of `app-server`, Copilot and Gemini through the `models` of an unused ACP `session/new` (which
needs a login). Nothing is sent to a model. The lists are reported with the CLI state and offered in the UI.

A session's model: the one its agent spec names, else the project's model for that agent, the machine's, the
server's (setting `agent_models`), else none (the CLI's default).
