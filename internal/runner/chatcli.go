package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const chatUsage = `mgent chat — post to a project's chat from a script on this machine

  mgent chat post [--to X] [--project SLUG] <message…>
  mgent chat post [--to X] [--project SLUG] -          (the message is read from stdin)

The message appears in the project chat under this machine's name, marked as a
machine script, and is delivered to the project's running agents (with --to:
only to that agent, e.g. fedora-ws/3f2a, or that machine's agents).
It uses this machine's token (credentials.json); the machine must be assigned
to the project. Limits: 4000 characters per message, 30 messages per hour.
Inside agent sessions server and project come from the environment;
elsewhere pass --project (and --server if the credentials don't name one).
`

// ChatCLI implements `mgent chat …`; returns the exit code.
func ChatCLI(args []string) int {
	return chatCLI(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv)
}

func chatCLI(args []string, stdin io.Reader, stdout, stderr io.Writer, getenv func(string) string) int {
	server, project, token, to := getenv("MGENT_SERVER"), getenv("MGENT_PROJECT"), getenv("MC_TOKEN"), ""
	var pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		next := func() string {
			if i+1 < len(args) {
				i++
				return args[i]
			}
			return ""
		}
		switch {
		case a == "--to" || a == "-t":
			to = next()
		case strings.HasPrefix(a, "--to="):
			to = a[5:]
		case a == "--project" || a == "-p":
			project = next()
		case strings.HasPrefix(a, "--project="):
			project = a[10:]
		case a == "--server":
			server = next()
		case strings.HasPrefix(a, "--server="):
			server = a[9:]
		case a == "-h" || a == "--help" || a == "help":
			fmt.Fprint(stdout, chatUsage)
			return 0
		case a == "--":
			pos = append(pos, args[i+1:]...)
			i = len(args)
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) == 0 || (pos[0] != "post" && pos[0] != "send") {
		fmt.Fprint(stderr, chatUsage)
		return 2
	}
	pos = pos[1:]
	if token == "" { // a script on an enrolled machine
		cr := loadCredentials(defaultWorkDir(getenv("MC_WORKDIR")))
		token = cr.Token
		if server == "" {
			server = cr.Server
		}
	}
	server = strings.TrimRight(server, "/")
	var msg string
	switch {
	case len(pos) == 1 && pos[0] == "-":
		b, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
		if err != nil {
			fmt.Fprintln(stderr, "error: reading stdin:", err)
			return 1
		}
		msg = string(b)
	default:
		msg = strings.Join(pos, " ")
	}
	msg = strings.TrimSpace(msg)
	switch {
	case msg == "":
		fmt.Fprintln(stderr, "error: empty message (give it as arguments, or \"-\" to read stdin)")
		return 2
	case token == "":
		fmt.Fprintln(stderr, "error: this machine is not enrolled (no credentials.json); see `mgent-runner enroll`")
		return 2
	case server == "":
		fmt.Fprintln(stderr, "error: server unknown (use --server URL)")
		return 2
	case project == "":
		fmt.Fprintln(stderr, "error: project unknown (use --project SLUG or set MGENT_PROJECT)")
		return 2
	}
	id, note, err := postChat(&http.Client{Timeout: 30 * time.Second}, server, token, project, to, msg)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	fmt.Fprintf(stdout, "posted message %d to %s: %s\n", id, project, note)
	return 0
}

func postChat(hc *http.Client, server, token, project, to, msg string) (int64, string, error) {
	body, _ := json.Marshal(map[string]string{"message": msg, "to": to})
	req, err := http.NewRequest("POST", server+"/api/runner/projects/"+url.PathEscape(project)+"/chat", bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var out struct {
		ID       int64  `json:"id"`
		Delivery string `json:"delivery"`
		Error    string `json:"error"`
	}
	if json.Unmarshal(b, &out) != nil || (resp.StatusCode >= 300 && out.Error == "") {
		out.Error = strings.TrimSpace(string(b))
	}
	if resp.StatusCode >= 300 {
		e := fmt.Sprintf("HTTP %d: %s", resp.StatusCode, out.Error)
		if ra := resp.Header.Get("Retry-After"); resp.StatusCode == 429 && ra != "" && !strings.Contains(out.Error, "retry") {
			e += " (retry after " + ra + "s)"
		}
		return 0, "", errors.New(e)
	}
	return out.ID, out.Delivery, nil
}
