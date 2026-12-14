package server

import "testing"

func TestSplitGitPath(t *testing.T) {
	for _, c := range []struct{ in, key, sub string }{
		{"demo.git/info/refs", "demo", "/info/refs"},
		{"demo.git", "demo", ""},
		{"demo/extra.git/git-upload-pack", "demo/extra", "/git-upload-pack"},
		{"demo/web.git.git/info/refs", "demo/web.git", "/info/refs"},
		{"demo/site.github.io.git/info/lfs/objects/batch", "demo/site.github.io", "/info/lfs/objects/batch"},
		{"foo.github.git/HEAD", "foo.github", "/HEAD"},
		{"foo.git/x.git/info/refs", "foo.git/x", "/info/refs"},
	} {
		k, sub, ok := splitGitPath(c.in)
		if !ok || k != c.key || sub != c.sub {
			t.Errorf("%s: got %q %q %v, want %q %q", c.in, k, sub, ok, c.key, c.sub)
		}
	}
	for _, bad := range []string{"", ".git", "demo", "a/b/c.git/info/refs", "../x.git/info/refs"} {
		if k, _, ok := splitGitPath(bad); ok {
			t.Errorf("%s: accepted as %q", bad, k)
		}
	}
}
