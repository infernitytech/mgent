package runner

import (
	"strings"
	"testing"
)

// Two tokens from the environment look alike ("CLAUDE_CODE_OAUTH_TOKEN env"); the
// server has to notice when one replaces the other, without seeing any of it.
func TestClaudeTokenID(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	if id := claudeTokenID(); id != "" {
		t.Fatalf("no token: %q", id)
	}
	ids := map[string]bool{}
	for _, name := range []string{"CLAUDE_CODE_OAUTH_TOKEN", "ANTHROPIC_API_KEY"} { // the key wins, as in ClaudeAuth
		for _, token := range []string{name + "-one", name + "-two"} {
			t.Setenv(name, token)
			id := claudeTokenID()
			if len(id) != 8 || strings.Contains(token, id) || id != claudeTokenID() {
				t.Errorf("%s: %q", token, id)
			}
			if strings.Contains(ClaudeAuth(), token) || id != "" && strings.Contains(ClaudeAuth(), id) {
				t.Errorf("shown: %q", ClaudeAuth())
			}
			ids[id] = true
		}
	}
	if len(ids) != 4 {
		t.Errorf("four tokens, %d ids", len(ids))
	}
}
