//go:build proto_companion_required

package proto

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/codefly-dev/core/runners/companion"
	"github.com/stretchr/testify/require"
)

// buf dep update, run where generation runs it: in the proto companion's
// container, in a folder made by companion.TempDir. On a network that
// inspects TLS with its own authority, this failed with "certificate signed
// by unknown authority" until the container was given the host's trusted
// certificates; with the folder in the system temporary folder, a Docker
// engine that does not share it (Colima on macOS) could not even mount it.
func TestBufDepUpdateRunsInTheCompanionOnThisMachine(t *testing.T) {
	ctx := context.Background()
	image, err := CompanionImage(ctx)
	require.NoError(t, err)
	// testutil.RequireProtoImage, inline: testutil imports this package.
	require.NoError(t, exec.CommandContext(ctx, "docker", "image", "inspect", image.FullName()).Run(),
		"proto companion image %s not present (run `codefly companion build --all` from core/)", image.FullName())

	dir, err := companion.TempDir("depupdate")
	require.NoError(t, err)
	defer os.RemoveAll(dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "buf.yaml"), []byte("version: v1\ndeps:\n  - buf.build/googleapis/googleapis\n"), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "api.proto"), []byte("syntax = \"proto3\";\npackage depupdate.v1;\nimport \"google/api/annotations.proto\";\n"), 0o644))

	runner, err := companion.NewCompanionRunner(ctx, companion.CompanionOpts{
		Name: fmt.Sprintf("proto-depupdate-%d", time.Now().UnixMilli()), SourceDir: dir, Image: image, PreferredBackend: companion.BackendDocker,
	})
	require.NoError(t, err)
	runner.WithMount(dir, "/workspace")
	runner.WithWorkDir("/workspace")
	runner.WithUser(hostUserSpec())
	runner.WithPause()
	defer func() { _ = runner.Shutdown(ctx) }()
	require.NoError(t, runner.Init(ctx))

	require.NoError(t, updateBufDependencies(ctx, runner))
	require.FileExists(t, filepath.Join(dir, "buf.lock"))
}
