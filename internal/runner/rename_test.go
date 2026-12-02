package runner

import (
	"os"
	"path/filepath"
	"testing"
)

// Machines enrolled before the rename keep their work directory.
func TestDefaultWorkDirCompat(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := defaultWorkDir(""); got != filepath.Join(home, ".mgent") {
		t.Fatal(got)
	}
	os.Mkdir(filepath.Join(home, ".multiclaude"), 0o755)
	if got := defaultWorkDir(""); got != filepath.Join(home, ".multiclaude") {
		t.Fatal(got)
	}
	os.Mkdir(filepath.Join(home, ".mgent"), 0o755)
	if got := defaultWorkDir(""); got != filepath.Join(home, ".mgent") {
		t.Fatal(got)
	}
	if got := defaultWorkDir("/x"); got != "/x" {
		t.Fatal(got)
	}
}
