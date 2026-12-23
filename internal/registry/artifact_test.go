package registry

import (
	"context"
	"io"
	"log"
	"net/http/httptest"
	"strings"
	"testing"

	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
)

// Attestations are read before they're trusted, so their size is limited.
func TestFetchArtifactLimit(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	defer srv.Close()
	host := strings.TrimPrefix(srv.URL, "http://")
	c := New(host)
	ref, err := c.PushArtifact(ctx, host+"/a", VEX, []byte("0123456789"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := c.FetchArtifact(ctx, ref, Kind{limit: 10}); err != nil || string(data) != "0123456789" {
		t.Errorf("at the limit: %q, %v", data, err)
	}
	if _, err := c.FetchArtifact(ctx, ref, Kind{limit: 9}); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Errorf("over the limit: %v", err)
	}
	repo, _, _ := strings.Cut(ref, "@")
	if _, err := c.FetchArtifact(ctx, repo+":latest", Kind{limit: 10}); err == nil {
		t.Error("fetched an artifact that isn't pinned")
	}
}
