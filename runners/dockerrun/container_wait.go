package dockerrun

import (
	"context"
	"fmt"

	"github.com/containerd/errdefs"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/client"
)

// Wait blocks until the container's own process exits or ctx is cancelled.
//
// A headless environment IS its container's process: there is no exec to hold a
// Proc for, so a supervisor that must notice a service dying has nothing else to
// wait on. It returns nil for a clean (status 0) exit, an error carrying the
// status otherwise, and ctx.Err() when ctx ends first, matching Proc.Wait.
//
// It must be called after Init, which is what acquires the container.
func (docker *DockerEnvironment) Wait(ctx context.Context) error {
	id, err := docker.ContainerID()
	if err != nil {
		return err
	}
	wait := docker.client.ContainerWait(ctx, id, client.ContainerWaitOptions{Condition: container.WaitConditionNotRunning})
	select {
	case <-ctx.Done():
		return ctx.Err()
	case err := <-wait.Error:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("cannot wait for container %s: %w", docker.name, err)
	case result := <-wait.Result:
		if result.Error != nil && result.Error.Message != "" {
			return fmt.Errorf("cannot wait for container %s: %s", docker.name, result.Error.Message)
		}
		if result.StatusCode != 0 {
			return fmt.Errorf("container %s exited with code %d", docker.name, result.StatusCode)
		}
		return nil
	}
}

// IsRunning reports whether the container's own process is running. Like Wait,
// it speaks for a headless environment, whose container is the process; an
// environment that has acquired no container is running nothing.
func (docker *DockerEnvironment) IsRunning(ctx context.Context) (bool, error) {
	if docker.instance == nil || docker.instance.ID == "" {
		return false, nil
	}
	inspect, err := inspectContainer(ctx, docker.client, docker.instance.ID)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot inspect container %s: %w", docker.name, err)
	}
	return inspect.State != nil && inspect.State.Running, nil
}
