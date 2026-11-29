package manager

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/codefly-dev/core/localsource"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/shared"
	"gopkg.in/yaml.v3"
)

func localAgentCheckout(s *localsource.Selection, agent *resources.Agent) (localsource.Checkout, error) {
	src, err := toGithubSource(agent)
	if err != nil {
		return localsource.Checkout{}, err
	}
	return s.Find(src.Owner + "/" + src.Repo)
}

func missingLocalAgent(s *localsource.Selection, agent *resources.Agent) error {
	checkout, err := localAgentCheckout(s, agent)
	if err != nil {
		return err
	}
	return fmt.Errorf("local agent %s is missing: run codefly agent build --dir %s --native-only", agent.Unique(), checkout.Path)
}

func selectedVersion(ctx context.Context, agent *resources.Agent) (bool, error) {
	s, err := localsource.FromEnv(ctx)
	if err != nil || s == nil {
		return false, err
	}
	candidate := *agent
	candidate.Version = "latest"
	checkout, err := localAgentCheckout(s, &candidate)
	if err != nil {
		return true, err
	}
	data, err := os.ReadFile(filepath.Join(checkout.Path, "agent.codefly.yaml"))
	if err != nil {
		return true, err
	}
	var manifest resources.Agent
	if err = yaml.Unmarshal(data, &manifest); err != nil {
		return true, err
	}
	if manifest.Publisher != agent.Publisher || manifest.Kind != agent.Kind || manifest.Name != agent.Name || SelectsLatest(manifest.Version) {
		return true, fmt.Errorf("local agent identity mismatch for %s in %s", agent.Unique(), checkout.Path)
	}
	if _, err = manifest.Proto(); err != nil {
		return true, err
	}
	agent.Version = manifest.Version
	return true, nil
}

// LocalBuildInputs binds a builder to the selected producer and all selected dependencies.
func LocalBuildInputs(ctx context.Context, agent *resources.Agent, dir string) (string, error) {
	s, err := localsource.FromEnv(ctx)
	if err != nil || s == nil {
		return "", err
	}
	c, err := localAgentCheckout(s, agent)
	if err != nil {
		return "", err
	}
	a, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	b, err := os.Stat(c.Path)
	if err != nil {
		return "", err
	}
	if !os.SameFile(a, b) {
		return "", fmt.Errorf("build %s from selected checkout %s", agent.Unique(), c.Path)
	}
	return agentBuildFingerprint(ctx, s, c)
}

// RecordLocalBuild publishes a receipt only if the inputs still match the build start.
func RecordLocalBuild(ctx context.Context, agent *resources.Agent, dir, bin, artifact, before string) error {
	if before == "" {
		return nil
	}
	after, err := LocalBuildInputs(ctx, agent, dir)
	if err != nil {
		return err
	}
	if before != after {
		return fmt.Errorf("local sources changed while building %s", agent.Unique())
	}
	digest, _, err := executableIdentity(ctx, artifact)
	if err != nil {
		return err
	}
	return shared.WriteFileAtomic(ctx, bin+".source", []byte(before+" "+digest+" "+agent.Unique()), 0600)
}
func verifyLocalBuild(ctx context.Context, s *localsource.Selection, agent *resources.Agent, bin, digest string) error {
	checkout, err := localAgentCheckout(s, agent)
	if err != nil {
		return err
	}
	data, err := os.ReadFile(bin + ".source") // #nosec G304 -- bin is the validated executable path, with its receipt alongside.
	if err != nil {
		return fmt.Errorf("build selected agent from %s with codefly agent build: %w", checkout.Path, err)
	}
	inputs, err := agentBuildFingerprint(ctx, s, checkout)
	if err != nil {
		return err
	}
	if string(data) != inputs+" "+digest+" "+agent.Unique() {
		return fmt.Errorf("local build for %s is stale; rebuild from %s", agent.Unique(), checkout.Path)
	}
	return nil
}

func agentBuildFingerprint(ctx context.Context, s *localsource.Selection, c localsource.Checkout) (string, error) {
	data, err := os.ReadFile(filepath.Join(c.Path, "agent.codefly.yaml"))
	if err != nil {
		return "", err
	}
	var manifest struct{ Source struct{ Directory string } }
	if err = yaml.Unmarshal(data, &manifest); err != nil {
		return "", err
	}
	return s.GoBuildFingerprint(ctx, filepath.Join(c.Path, manifest.Source.Directory))
}
