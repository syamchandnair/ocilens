package registry

import (
	"net/url"
	"testing"
)

func TestResumePath(t *testing.T) {
	const prefix = "/acr/v1/team/app/_tags?"
	ok := map[string]string{
		"": prefix + "n=100&orderby=timedesc",
		prefix + "last=v1.2&n=100&orderby=timedesc": prefix + "last=v1.2&n=100&orderby=timedesc",
		prefix + "last=sha256%3Aabc&n=100":          prefix + "last=sha256%3Aabc&n=100",
		prefix + "orderby=timeasc&last=latest":      prefix + "last=latest&orderby=timeasc",
	}
	for in, want := range ok {
		got, err := resumePath(in, prefix, prefix+"n=100&orderby=timedesc")
		if err != nil || got != want {
			t.Errorf("resumePath(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"/acr/v1/other/_tags?n=1",                     // another endpoint
		"https://evil.example/acr/v1/team/app/_tags?", // absolute URL
		prefix + "n=100&x=1",                          // unknown parameter
		prefix + "n=0",                                // out of range
		prefix + "orderby=name",                       // not allow-listed
		prefix + "last=%2F..%2Fx",                     // not a tag or digest
		prefix + "n=1&n=2",                            // repeated
		prefix + "last=a%0d%0aX:1",                    // control characters
	} {
		if got, err := resumePath(in, prefix, ""); err == nil {
			t.Errorf("resumePath(%q) accepted as %q", in, got)
		}
	}
}

func TestResolveStaysOnRegistry(t *testing.T) {
	base, _ := url.Parse("https://reg.example.io")
	c := NewClient(base, nil, nil)
	if u, err := c.resolve("/v2/a/b/tags/list?n=1"); err != nil || u != "https://reg.example.io/v2/a/b/tags/list?n=1" {
		t.Fatalf("resolve = %q, %v", u, err)
	}
	for _, p := range []string{"//evil.example/v2/", "@evil.example/v2/", "v2/", ".evil.example/v2/", ":8443/v2/"} {
		if u, err := c.resolve(p); err == nil {
			t.Errorf("resolve(%q) = %q, want error", p, u)
		}
	}
}
