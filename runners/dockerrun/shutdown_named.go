package dockerrun

import (
	"context"
	"fmt"
	"time"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
)

// ShutdownNamedContainer explicitly acquires the current generation of a named
// Codefly container for destruction. Unlike environment Shutdown, this is for
// callers that no longer hold the environment that started the container.
// Ownership and identity come from one inspection; subsequent teardown never
// resolves the name again, so a replacement after acquisition is left alone.
func ShutdownNamedContainer(ctx context.Context, name string) error {
	cli, _, err := newDockerClient()
	if err != nil {
		return fmt.Errorf("cannot create teardown client: %w", err)
	}
	defer func() { _ = cli.Close() }()

	containerName := ContainerName(name)
	inspectCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	inspect, err := inspectContainer(inspectCtx, cli, containerName)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot acquire container %s for teardown: %w", containerName, err)
	}
	const ownerLabelValue = "true"
	if inspect.ID == "" ||
		labelOf(inspect.Config, LabelCodeflyOwner) != ownerLabelValue ||
		labelOf(inspect.Config, LabelCodeflyName) != containerName {
		return fmt.Errorf("cannot prove identity and Codefly ownership of container %s", containerName)
	}
	if mine, err := inCallersRecoveryScope(inspect.Config); err != nil || !mine {
		return err
	}
	env := &DockerEnvironment{client: cli, name: containerName, instance: &DockerContainerInstance{ID: inspect.ID}}
	return env.Shutdown(ctx)
}

// inCallersRecoveryScope reports whether a container found by name was created
// under the caller's recovery scope, the home/workspace/naming-scope it runs
// for. A name is the same in two checkouts of one workspace, so the name and
// the owner label alone let a Destroy in one checkout remove the container the
// other is running; adoption already refuses that container, and cleanup must.
//
// Another scope's container is not this caller's: false, and it is left alone.
// A container with no scope label predates scoping and cannot be told apart, so
// it stays removable as it always was. A caller that resolved no scope at all
// cannot say what is its own, and is refused rather than guessed for.
func inCallersRecoveryScope(config *container.Config) (bool, error) {
	labelled := labelOf(config, LabelCodeflyRecoveryScope)
	if labelled == "" {
		return true, nil
	}
	scope, err := inheritedContainerRecoveryScope()
	if err != nil {
		return false, err
	}
	if scope.id == "" {
		return false, fmt.Errorf("container %s belongs to a recovery scope and this caller resolved none; refusing to remove it", labelOf(config, LabelCodeflyName))
	}
	return labelled == scope.id, nil
}
