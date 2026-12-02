package server

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// A server from before the rename keeps its data; old runners keep updating.
func TestRenameCompat(t *testing.T) {
	dir := t.TempDir()
	old, err := New(dir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	old.setSetting("probe", "kept")
	old.db.Close()
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if _, err := os.Stat(filepath.Join(dir, "mgent.db"+suffix)); err == nil {
			os.Rename(filepath.Join(dir, "mgent.db"+suffix), filepath.Join(dir, "multiclaude.db"+suffix))
		}
	}
	s, err := New(dir, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if s.setting("probe") != "kept" {
		t.Fatal("the old database was not taken over")
	}
	if _, err := os.Stat(filepath.Join(dir, "multiclaude.db")); err == nil {
		t.Fatal("old database still there")
	}

	s.DownloadDir = t.TempDir()
	os.WriteFile(filepath.Join(s.DownloadDir, "mgent-runner-linux-amd64"), []byte("bin"), 0o644)
	for f, want := range map[string]int{"mgent-runner-linux-amd64": 200, "multiclaude-runner-linux-amd64": 200, "multiclaude-runner-linux-amd64/../x": 404, "other": 404} {
		r := httptest.NewRequest("GET", "/download/x", nil)
		r.SetPathValue("file", f)
		w := httptest.NewRecorder()
		s.download(w, r)
		if w.Code != want {
			t.Errorf("%s: %d", f, w.Code)
		}
	}
	if m := ghMarkerRe.FindStringSubmatch("hi\n\n<!-- multiclaude:ab12 -->"); m == nil || m[1] != "ab12" {
		t.Error("old GitHub markers are not recognised")
	}
}
