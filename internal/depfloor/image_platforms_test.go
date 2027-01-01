package depfloor

import (
	"strings"
	"testing"
)

// The server image is published for amd64 and arm64, and its binaries are
// cross-compiled. Without GOARCH the arm64 image would hold amd64 binaries.
func TestServerImagePlatforms(t *testing.T) {
	workflow := readRepoFile(t, ".github/workflows/publish-image.yml")
	_, server, ok := strings.Cut(workflow, "file: deploy/Dockerfile\n")
	if !ok {
		t.Fatal("publish-image.yml does not build deploy/Dockerfile")
	}
	server, _, _ = strings.Cut(server, "build-and-push-update:")
	if !strings.Contains(server, "platforms: linux/amd64,linux/arm64\n") {
		t.Error("publish-image.yml does not build the server image for amd64 and arm64")
	}
	dockerfile := readRepoFile(t, "deploy/Dockerfile")
	builds := strings.Count(dockerfile, "go build ")
	cross := strings.Count(dockerfile, "GOOS=$TARGETOS GOARCH=$TARGETARCH go build ")
	if builds == 0 || cross != builds {
		t.Errorf("%d of %d go build commands in deploy/Dockerfile use the target platform", cross, builds)
	}
}
