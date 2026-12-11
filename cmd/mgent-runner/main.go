package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"mgent/internal/proto"
	"mgent/internal/runner"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func split(s string) []string {
	var out []string
	for _, x := range strings.Split(s, ",") {
		if x = strings.TrimSpace(x); x != "" {
			out = append(out, x)
		}
	}
	return out
}

func usage() {
	fmt.Fprintf(os.Stderr, `mgent runner %s

Usage:
  mgent-runner enroll --server https://host --token mcj_…  register this machine once (stores credentials)
  mgent-runner run    [--server URL] [options]             run the daemon (server taken from credentials)
  mgent-runner doctor [--server URL] [options]             show detected hardware/agent CLIs and exit
  mgent-runner artifact put|get|ls|rm …                    the project's artifact store (see: artifact help)
  mgent-runner chat post [--to X] [--project SLUG] <msg|-> post a status message to the project chat (see: chat help)
  mgent-runner mcp    --server URL --run ID                (internal) MCP bridge used by the agent CLIs

Options for run/doctor:
`, proto.Version)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	sub := os.Args[1]
	if sub == "artifact" || sub == "artifacts" {
		os.Exit(runner.ArtifactCLI(os.Args[2:]))
	}
	if sub == "chat" {
		os.Exit(runner.ChatCLI(os.Args[2:]))
	}
	fs := flag.NewFlagSet(sub, flag.ExitOnError)
	server := fs.String("server", env("MC_SERVER", ""), "mgent server URL")
	name := fs.String("name", env("MC_NAME", ""), "machine name (default: hostname)")
	roles := fs.String("roles", env("MC_ROLES", "worker,reviewer"), "comma separated roles: worker,reviewer")
	caps := fs.String("caps", env("MC_CAPS", ""), "extra capability tags, comma separated (e.g. unity,staging-db)")
	conc := fs.Int("concurrency", 2, "max parallel agent sessions on this machine")
	claude := fs.String("claude", env("MC_CLAUDE", ""), "path to the claude CLI (default: auto-detect)")
	workdir := fs.String("workdir", env("MC_WORKDIR", ""), "work directory (default ~/.mgent)")
	perm := fs.String("permission-mode", env("MC_PERMISSION_MODE", "bypassPermissions"), "Claude Code --permission-mode")
	extra := fs.String("claude-args", env("MC_CLAUDE_ARGS", ""), "extra arguments passed to claude (space separated)")
	maxWait := fs.Int("max-wait", 1800, "seconds one tool call may block (mcp subcommand)")
	run := fs.String("run", "", "run id (mcp subcommand)")
	token := fs.String("token", env("MC_JOIN_TOKEN", ""), "join token for enrolling this machine (Machines → Add a machine)")
	fs.Usage = func() { usage(); fs.PrintDefaults() }
	fs.Parse(os.Args[2:])

	cfg := runner.Config{
		Server: *server, Name: *name, Roles: split(*roles), ExtraCaps: split(*caps), Concurrency: *conc,
		ClaudePath: *claude, WorkDir: *workdir, PermissionMode: *perm, ExtraArgs: strings.Fields(*extra),
		JoinToken: *token,
	}
	switch sub {
	case "mcp":
		if err := runner.ServeMCP(*server, *run, *maxWait, os.Stdin, os.Stdout); err != nil {
			os.Exit(1)
		}
	case "enroll":
		if err := runner.Enroll(cfg); err != nil {
			log.Fatal(err)
		}
	case "doctor":
		runner.Doctor(cfg)
	case "run":
		r, err := runner.New(cfg)
		if err != nil {
			log.Fatal(err)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		if err := r.Run(ctx); err != nil {
			log.Fatal(err)
		}
	case "version", "--version", "-v":
		fmt.Println(proto.Version)
	default:
		usage()
		os.Exit(2)
	}
}
