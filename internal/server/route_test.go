package server

import "testing"

func TestParseRepoRoute(t *testing.T) {
	cases := []struct{ method, rest, ref, repo, action, arg string }{
		{"GET", "app/tags", "", "app", "tags", ""},
		{"GET", "a/b/manifests", "", "a/b", "manifests", ""},
		{"POST", "a/b/bulk-delete", "", "a/b", "bulk-delete", ""},
		{"POST", "x/inspect/lock", "", "x/inspect", "lock", ""},
		{"DELETE", "app/tags/v1", "", "app", "tag", "v1"},
		{"DELETE", "tools/inspect/web/tags/v1", "", "tools/inspect/web", "tag", "v1"},
		{"DELETE", "app/tags/tags", "", "app", "tag", "tags"},
		{"GET", "app/inspect/lock", "", "app", "inspect", "lock"},
		{"GET", "app/inspect/v1", "", "app", "inspect", "v1"},
		{"GET", "app/inspect", "tags", "app", "inspect", "tags"},
		{"GET", "a/inspect/tags", "", "a/inspect", "tags", ""},
	}
	for _, c := range cases {
		repo, action, arg, ok := parseRepoRoute(c.method, c.rest, c.ref)
		if !ok || repo != c.repo || action != c.action || arg != c.arg {
			t.Errorf("%s %s ref=%q: got (%q, %q, %q, %v), want (%q, %q, %q)", c.method, c.rest, c.ref, repo, action, arg, ok, c.repo, c.action, c.arg)
		}
	}
	if _, _, _, ok := parseRepoRoute("GET", "app", ""); ok {
		t.Error("a bare repository is not a route")
	}
}
