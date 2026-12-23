package imageref

import (
	"slices"
	"strings"
	"testing"
)

func TestParseAndCanonical(t *testing.T) {
	tests := []struct {
		in        string
		canonical string
		tag       string
	}{
		{"nginx:1.25.3", "index.docker.io/library/nginx:1.25.3", "1.25.3"},
		{"docker.io/library/nginx:1.25.3", "index.docker.io/library/nginx:1.25.3", "1.25.3"},
		{"bitnami/redis:7.2.4", "index.docker.io/bitnami/redis:7.2.4", "7.2.4"},
		{"kind-registry:5000/library/nginx:1.25.3-alpine", "kind-registry:5000/library/nginx:1.25.3-alpine", "1.25.3-alpine"},
		{"nginx", "index.docker.io/library/nginx:latest", "latest"},
		{
			"nginx:1.25.3@sha256:4f7a0000000000000000000000000000000000000000000000000000000000ab",
			"index.docker.io/library/nginx@sha256:4f7a0000000000000000000000000000000000000000000000000000000000ab",
			"1.25.3",
		},
	}
	for _, tc := range tests {
		p, err := Parse(tc.in)
		if err != nil {
			t.Fatalf("Parse(%q): %v", tc.in, err)
		}
		if got := p.Canonical(); got != tc.canonical {
			t.Errorf("Canonical(%q) = %q, want %q", tc.in, got, tc.canonical)
		}
		if p.Tag != tc.tag {
			t.Errorf("Tag(%q) = %q, want %q", tc.in, p.Tag, tc.tag)
		}
	}
}

func TestAliasesDockerHub(t *testing.T) {
	p, _ := Parse("nginx:1.25.3")
	got := Aliases(p)
	for _, want := range []string{
		"nginx:1.25.3",
		"docker.io/nginx:1.25.3",
		"docker.io/library/nginx:1.25.3",
		"index.docker.io/library/nginx:1.25.3",
		"index.docker.io/nginx:1.25.3",
	} {
		if !slices.Contains(got, want) {
			t.Errorf("Aliases missing %q: %v", want, got)
		}
	}
	// Every alias must parse back to the same canonical reference.
	for _, a := range got {
		q, err := Parse(a)
		if err != nil {
			t.Fatalf("alias %q doesn't parse: %v", a, err)
		}
		if q.Canonical() != p.Canonical() {
			t.Errorf("alias %q canonicalizes to %q, want %q", a, q.Canonical(), p.Canonical())
		}
	}
}

func TestAliasesOtherRegistry(t *testing.T) {
	p, _ := Parse("kind-registry:5000/library/nginx:1.25.3-alpine")
	got := Aliases(p)
	if len(got) != 1 || got[0] != "kind-registry:5000/library/nginx:1.25.3-alpine" {
		t.Errorf("Aliases = %v, want only the exact string", got)
	}
}

func TestFloatingTag(t *testing.T) {
	cases := map[string]bool{
		"nginx":                       true,
		"nginx:latest":                true,
		"nginx:1":                     true,
		"nginx:1.25":                  true,
		"nginx:1.25-alpine":           true,
		"nginx:1.25-alpine3.18":       true,
		"python:3.12-slim-bookworm":   true,
		"python:3.12.1-slim-bookworm": false,
		"nginx:alpine":                true,
		"nginx:1.25.3":                false,
		"nginx:1.25.3-alpine":         false,
		"redis:7.2.4-bookworm":        false,
		"myapp:2026.11.03-abc12":      false,
		"nginx@sha256:4f7a0000000000000000000000000000000000000000000000000000000000ab": false,
	}
	for in, want := range cases {
		p, err := Parse(in)
		if err != nil {
			t.Fatal(err)
		}
		if got := FloatingTag(p); got != want {
			t.Errorf("FloatingTag(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestObjectName(t *testing.T) {
	n := ObjectName("index.docker.io/library/nginx@sha256:abc", "nginx", "abc")
	if n != ObjectName("index.docker.io/library/nginx@sha256:abc", "nginx", "abc") {
		t.Error("ObjectName not stable")
	}
	if len(n) > 63 {
		t.Errorf("ObjectName too long: %q", n)
	}
	long := ObjectName("k", "this-is-a-very-long-repository-name-that-goes-on-and-on-and-on")
	if len(long) > 63 {
		t.Errorf("ObjectName too long: %q", long)
	}
}

func TestTagBaseLeavesRoomForRevision(t *testing.T) {
	long := strings.Repeat("a", 128)
	a, b := TagBase(Parsed{Tag: long}), TagBase(Parsed{Tag: long[:127] + "b"})
	if len(a) > maxTagBase || a == b {
		t.Errorf("long tags: %q (%d), %q", a, len(a), b)
	}
	if got := TagBase(Parsed{Tag: "1.25.3-alpine"}); got != "1.25.3-alpine" {
		t.Errorf("short tag changed to %q", got)
	}
}

func TestExactTag(t *testing.T) {
	postgres := []string{"16", "16.1", "16.2", "16-alpine", "16.1-alpine", "16.1-alpine3.19", "latest"}
	nginx := []string{"1", "1.25", "1.25.3", "1.25-alpine", "1.25.3-alpine", "1-alpine"}
	for _, tc := range []struct {
		tag  string
		tags []string
		want bool
	}{
		{"16.1", postgres, true},
		{"16.1-alpine3.19", postgres, true},
		{"16", postgres, false},
		{"16-alpine", postgres, false},
		{"1.25", nginx, false},
		{"1.25-alpine", nginx, false},
		{"1-45", []string{"1", "1-45", "1-45-source"}, true},
		{"1-45", []string{"1", "1-45", "1-45.1699"}, false},
		{"1.25-alpine", []string{"1.25-alpine"}, false}, // a mirror with only this tag says nothing
		{"16.1", []string{"16", "16.1", "16.10"}, true},
		{"latest", postgres, false},
	} {
		if got := ExactTag(tc.tag, tc.tags); got != tc.want {
			t.Errorf("ExactTag(%q, %v) = %v, want %v", tc.tag, tc.tags, got, tc.want)
		}
	}
}
