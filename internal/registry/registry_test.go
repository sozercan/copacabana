package registry

import (
	"testing"

	v1 "github.com/google/go-containerregistry/pkg/v1"
)

func TestPlatformString(t *testing.T) {
	for _, tc := range []struct {
		p    v1.Platform
		want string
	}{
		{v1.Platform{OS: "linux", Architecture: "amd64"}, "linux/amd64"},
		{v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}, "linux/arm64"},
		{v1.Platform{OS: "linux", Architecture: "arm", Variant: "v7"}, "linux/arm/v7"},
	} {
		if got := PlatformString(&tc.p); got != tc.want {
			t.Errorf("PlatformString(%+v) = %q, want %q", tc.p, got, tc.want)
		}
	}
}

// Trivy's --insecure also disables certificate checks, so it's set only for images on listed plain-HTTP registries.
func TestInsecureOnlyForListedRegistries(t *testing.T) {
	c := New(" kind-registry:5000,, ")
	for image, want := range map[string]bool{
		"kind-registry:5000/library/nginx@sha256:1111":                  true,
		"registry.copa-registry.svc.cluster.local:5000/staging/nginx:x": false,
		"nginx:1.25":               false,
		"ghcr.io/org/app:1":        false,
		"kind-registry:5001/app:1": false,
		"not a reference":          false,
	} {
		if got := c.Insecure(image); got != want {
			t.Errorf("Insecure(%q) = %v, want %v", image, got, want)
		}
	}
}
