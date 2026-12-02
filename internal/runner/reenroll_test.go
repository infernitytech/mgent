package runner

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"multiclaude/internal/proto"
)

// Re-enrolling a machine while its runner keeps running revoked the token the
// process held: it failed with 401 forever although the new credentials were
// already on disk. It now adopts them.
func TestRegisterAdoptsNewerEnrollment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mcn_new" {
			w.WriteHeader(401)
			w.Write([]byte(`{"error":"this machine's token was revoked"}`))
			return
		}
		var req proto.RegisterRequest
		json.NewDecoder(r.Body).Decode(&req)
		json.NewEncoder(w).Encode(proto.RegisterResponse{NodeID: req.NodeID})
	}))
	defer srv.Close()

	dir := t.TempDir()
	r := &Runner{tools: newToolbox(), cfg: Config{WorkDir: dir, Server: srv.URL, ClaudePath: "/bin/true"}, http: srv.Client(),
		nodeID: "old-node", token: "mcn_old", updateTried: map[string]time.Time{}}
	b, _ := json.Marshal(credentials{Server: srv.URL, NodeID: "new-node", Token: "mcn_new"})
	os.WriteFile(filepath.Join(dir, "credentials.json"), b, 0o600)

	if err := r.register(); err != nil {
		t.Fatalf("register: %v", err)
	}
	if r.token != "mcn_new" || r.nodeID != "new-node" {
		t.Fatalf("still on the old identity: %s %s", r.nodeID, r.token)
	}
}
