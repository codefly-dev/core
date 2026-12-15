package dockerrun

import (
	"context"
	"fmt"
	"time"

	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/wool"
	"github.com/containerd/errdefs"
	"github.com/moby/moby/client"
)

// serviceImageRole prefixes the name of a container that IS a service, started
// from the service's own image, apart from the toolchain and companion
// containers the same service may own. A name is still only a name: the service
// label bound to the container, checked on adoption and on cleanup, is what
// says whose it is, so two services whose names happen to compose to the same
// string refuse each other's container instead of replacing or removing it.
const serviceImageRole = "image."

// ServiceImageContainerName is the Docker name of the container that runs a
// service from its own image, for the Codefly name the service's other
// containers are derived from.
func ServiceImageContainerName(name string) string {
	return ContainerName(serviceImageRole + name)
}

// imageInspector is the one daemon call a local-only image check may make. It
// has no pull: a function given only this cannot reach a registry.
type imageInspector interface {
	ImageInspect(ctx context.Context, image string, options ...client.ImageInspectOption) (client.ImageInspectResult, error)
}

// requireLocalImage refuses an image the engine does not already hold. A digest
// proves which content a reference means, not that this engine has it: pruned
// between the build and the start, or built against another daemon, it is
// absent, and resolving it then would send the reference to a registry and
// start whatever came back.
func requireLocalImage(ctx context.Context, daemon imageInspector, image *resources.DockerImage) error {
	reference := image.FullName()
	if _, err := daemon.ImageInspect(ctx, reference); err != nil {
		if errdefs.IsNotFound(err) {
			return fmt.Errorf("image %s is not in this container engine, and a locally built image is never pulled: run again to rebuild it", reference)
		}
		return fmt.Errorf("cannot inspect image %s: %w", reference, err)
	}
	return nil
}

// NewServiceImageEnvironment prepares the container that runs a service from
// its own image: headless, named in the image role, and bound to the service
// so neither adoption nor cleanup can take another service's container.
//
// The container runs under the posture a deployment gives the same image (see
// deployedPosture), so what only works on a writable root or with a default
// capability fails here, on the developer's machine, and not after delivery.
//
// localOnly is for the image a local run built and handed over: it must already
// be in the engine and is never pulled. An image the service's manifest names
// is the author's choice of a registry image and is pulled when absent.
func NewServiceImageEnvironment(ctx context.Context, image *resources.DockerImage, name string, identity *resources.ServiceIdentity, localOnly bool) (*DockerEnvironment, error) {
	w := wool.Get(ctx).In("NewServiceImageEnvironment")
	if image == nil {
		return nil, w.NewError("no image to run the service from")
	}
	cli, host, err := newDockerClient()
	if err != nil {
		return nil, w.Wrapf(err, "cannot create docker client")
	}
	if pingErr := pingDockerClient(ctx, cli); pingErr != nil {
		_ = cli.Close()
		return nil, w.NewError("docker daemon at %s (from %s) not reachable (%v) — is Docker Desktop / dockerd running? Try `docker info` to confirm", host.Host, host.Source, pingErr)
	}
	env := &DockerEnvironment{client: cli, out: w, image: image, name: ServiceImageContainerName(name), deployedPosture: true}
	if err := env.WithServiceIdentity(identity); err != nil {
		_ = cli.Close()
		return nil, w.Wrap(err)
	}
	if localOnly {
		err = requireLocalImage(ctx, cli, image)
	} else {
		err = env.GetImageIfNotPresent(ctx, image)
	}
	if err != nil {
		_ = cli.Close()
		return nil, w.Wrap(err)
	}
	return env, nil
}

// ShutdownServiceImageContainer removes the container a service was started in
// from its image, for a caller that no longer holds the environment that
// started it. It acts only on a Codefly container of that exact name that is
// bound to this service; anything else under the name is not this service's
// and is left alone.
func ShutdownServiceImageContainer(ctx context.Context, name string, identity *resources.ServiceIdentity) error {
	key, err := containerServiceKey(identity)
	if err != nil {
		return err
	}
	cli, _, err := newDockerClient()
	if err != nil {
		return fmt.Errorf("cannot create teardown client: %w", err)
	}
	closeClient := true
	defer func() {
		if closeClient {
			_ = cli.Close()
		}
	}()

	containerName := ServiceImageContainerName(name)
	inspectCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	inspect, err := inspectContainer(inspectCtx, cli, containerName)
	if errdefs.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot acquire container %s for teardown: %w", containerName, err)
	}
	if inspect.ID == "" ||
		labelOf(inspect.Config, LabelCodeflyOwner) != labelTrue ||
		labelOf(inspect.Config, LabelCodeflyName) != containerName ||
		labelOf(inspect.Config, LabelCodeflyService) != key {
		return nil
	}
	if mine, err := inCallersRecoveryScope(inspect.Config); err != nil || !mine {
		return err
	}
	closeClient = false // Shutdown closes it.
	env := &DockerEnvironment{client: cli, name: containerName, instance: &DockerContainerInstance{ID: inspect.ID}}
	return env.Shutdown(ctx)
}
