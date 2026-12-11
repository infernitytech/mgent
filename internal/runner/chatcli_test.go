package runner

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestChatCLI(t *testing.T) {
	var got struct {
		path, auth string
		body       map[string]string
	}
	status := 201
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.auth = r.URL.Path, r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got.body)
		w.Header().Set("Content-Type", "application/json")
		switch status {
		case 201:
			w.WriteHeader(201)
			w.Write([]byte(`{"id":42,"delivery":"posted"}`))
		case 429:
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(429)
			w.Write([]byte(`{"error":"machine x may post 30 chat messages per hour"}`))
		default:
			w.WriteHeader(status)
			w.Write([]byte(`{"error":"machine x is not assigned to project sharplight"}`))
		}
	}))
	defer srv.Close()

	// credentials of an enrolled machine
	work := t.TempDir()
	os.WriteFile(filepath.Join(work, "credentials.json"), []byte(`{"server":"`+srv.URL+`","node_id":"n1","token":"mcn_abc"}`), 0o600)
	env := map[string]string{"MC_WORKDIR": work}
	run := func(stdin string, args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		code := chatCLI(args, strings.NewReader(stdin), &out, &errb, func(k string) string { return env[k] })
		return code, out.String(), errb.String()
	}

	code, out, errOut := run("test from fedora-ws\n", "post", "--project", "sharplight", "-")
	if code != 0 || !strings.Contains(out, "posted message 42") {
		t.Fatalf("stdin post: %d %q %q", code, out, errOut)
	}
	if got.path != "/api/runner/projects/sharplight/chat" || got.auth != "Bearer mcn_abc" || got.body["message"] != "test from fedora-ws" || got.body["to"] != "" {
		t.Fatalf("request: %+v", got)
	}

	env["MGENT_PROJECT"] = "sharplight" // inside agent sessions
	if code, _, _ := run("", "post", "--to", "fedora-ws/3f2a", "deployed", "v1.2"); code != 0 || got.body["message"] != "deployed v1.2" || got.body["to"] != "fedora-ws/3f2a" {
		t.Fatalf("args post: %d %+v", code, got.body)
	}

	status = 403
	if code, _, e := run("", "post", "x"); code != 1 || !strings.Contains(e, "HTTP 403") || !strings.Contains(e, "not assigned") {
		t.Fatalf("403: %d %q", code, e)
	}
	status = 429
	if code, _, e := run("", "post", "x"); code != 1 || !strings.Contains(e, "retry after 120s") {
		t.Fatalf("429: %d %q", code, e)
	}
	status = 500
	if code, _, _ := run("", "post", "x"); code != 1 {
		t.Fatalf("500: %d", code)
	}

	// usage errors
	if code, _, _ := run("", "post"); code != 2 {
		t.Fatal("empty message must fail")
	}
	if code, _, _ := run("  \n", "post", "-"); code != 2 {
		t.Fatal("empty stdin must fail")
	}
	if code, _, _ := run("", "read"); code != 2 {
		t.Fatal("unknown subcommand must fail")
	}
	delete(env, "MGENT_PROJECT")
	if code, _, e := run("", "post", "x"); code != 2 || !strings.Contains(e, "--project") {
		t.Fatalf("no project: %d %q", code, e)
	}
	env["MC_WORKDIR"] = t.TempDir() // not enrolled
	if code, _, e := run("", "post", "-p", "s", "x"); code != 2 || !strings.Contains(e, "not enrolled") {
		t.Fatalf("no credentials: %d %q", code, e)
	}
	srv.Close()
	env["MC_WORKDIR"] = work
	if code, _, _ := run("", "post", "-p", "s", "x"); code != 1 {
		t.Fatal("server down must fail")
	}
}
