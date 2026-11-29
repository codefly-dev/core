package services

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"strings"

	dockerhelpers "github.com/codefly-dev/core/agents/helpers/docker"
	serviceaudit "github.com/codefly-dev/core/agents/services/audit"
	servicesbom "github.com/codefly-dev/core/agents/services/sbom"
	"github.com/codefly-dev/core/builders"
	"github.com/codefly-dev/core/failures"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/templates"
	"github.com/codefly-dev/core/wool"

	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	agentv1 "github.com/codefly-dev/core/generated/go/codefly/services/agent/v1"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/shared"
)

type BuilderWrapper struct {
	*Base

	BuildResult *builderv1.BuildResult

	GettingStarted string

	CreationMode *builderv1.CreationMode
	SyncMode     *builderv1.SyncMode
}

// BuilderLoad describes the small set of choices in a conventional plugin
// Builder.Load implementation. Endpoint resolution is the plugin-specific
// seam; the base owns identity/settings loading, creation-mode documentation,
// endpoint loading, dependency localization, and structured responses.
type BuilderLoad struct {
	Settings         any
	Requirements     *builders.Dependencies
	FactoryTemplates fs.FS
	ResolveEndpoints func(context.Context, []*basev1.Endpoint) error
}

// LoadService implements the conventional service builder Load lifecycle.
func (s *BuilderWrapper) LoadService(ctx context.Context, req *builderv1.LoadRequest, load BuilderLoad) (*builderv1.LoadResponse, error) {
	if req == nil || req.GetIdentity() == nil {
		return s.LoadError(fmt.Errorf("builder load requires a service identity"))
	}
	if err := s.Base.Load(ctx, req.GetIdentity(), load.Settings); err != nil {
		return s.LoadError(err)
	}
	ctx = s.Wool.Inject(ctx)
	if req.GetDisableCatch() {
		s.Wool.DisableCatch()
	}
	if load.Requirements != nil {
		load.Requirements.Localize(s.Location)
	}
	if req.GetCreationMode() != nil {
		s.CreationMode = req.GetCreationMode()
		if load.FactoryTemplates != nil {
			gettingStarted, err := templates.ApplyTemplateFrom(ctx, shared.Embed(load.FactoryTemplates), "templates/factory/GETTING_STARTED.md", s.Information)
			if err != nil {
				return s.LoadError(err)
			}
			s.GettingStarted = gettingStarted
		}
		return s.LoadResponse()
	}

	endpoints, err := s.Service.LoadEndpoints(ctx)
	if err != nil {
		return s.LoadError(err)
	}
	s.Endpoints = endpoints
	if load.ResolveEndpoints != nil {
		if err = load.ResolveEndpoints(ctx, endpoints); err != nil {
			return s.LoadError(err)
		}
	}
	return s.LoadResponse()
}

func ErrorMessage(err error, msg string, args ...any) string {
	msg = fmt.Sprintf(msg, args...)
	return fmt.Sprintf("%s: %s", msg, err)
}

func operationFailure(operation string, err error, message string) *basev1.Failure {
	failure := failures.FromError(operation, err)
	if failure == nil && message != "" {
		failure = failures.New(basev1.FailureCode_FAILURE_CODE_INTERNAL, operation, message)
	}
	if failure != nil && message != "" {
		failure.Message = message
	}
	return failure
}

func (s *BuilderWrapper) LoadResponse() (*builderv1.LoadResponse, error) {
	if !s.loaded {
		return s.LoadError(fmt.Errorf("not loaded"))
	}
	for _, e := range s.Endpoints {
		e.Module = s.Identity.Module
		e.Service = s.Identity.Name
	}
	return &builderv1.LoadResponse{
		Version:        s.Version(),
		Endpoints:      s.Endpoints,
		GettingStarted: s.GettingStarted,
		State:          &builderv1.LoadStatus{State: builderv1.LoadStatus_READY},
	}, nil
}

func (s *BuilderWrapper) LoadError(err error) (*builderv1.LoadResponse, error) {
	return &builderv1.LoadResponse{
		State: &builderv1.LoadStatus{State: builderv1.LoadStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.load", err, err.Error())},
	}, nil
}

func (s *BuilderWrapper) LoadErrorf(err error, msg string, args ...any) (*builderv1.LoadResponse, error) {
	message := ErrorMessage(err, msg, args...)
	return &builderv1.LoadResponse{
		State: &builderv1.LoadStatus{State: builderv1.LoadStatus_ERROR, Message: message, Failure: operationFailure("builder.load", err, message)},
	}, nil
}

func (s *BuilderWrapper) InitResponse() (*builderv1.InitResponse, error) {
	if !s.loaded {
		return s.InitError(fmt.Errorf("not loaded"))
	}
	if s.Service != nil {
		if err := resources.ValidateDependencyEndpoints(s.Service.ServiceDependencies, s.DependencyEndpoints); err != nil {
			return s.InitError(err)
		}
	}
	return &builderv1.InitResponse{
		State: &builderv1.InitStatus{State: builderv1.InitStatus_SUCCESS},
	}, nil
}

func (s *BuilderWrapper) InitError(err error) (*builderv1.InitResponse, error) {
	return &builderv1.InitResponse{
		State: &builderv1.InitStatus{State: builderv1.InitStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.init", err, err.Error())},
	}, nil
}

func (s *BuilderWrapper) InitErrorf(err error, msg string, args ...any) (*builderv1.InitResponse, error) {
	message := ErrorMessage(err, msg, args...)
	return &builderv1.InitResponse{
		State: &builderv1.InitStatus{State: builderv1.InitStatus_ERROR, Message: message, Failure: operationFailure("builder.init", err, message)},
	}, nil
}

func (s *BuilderWrapper) CreateResponse(ctx context.Context, settings any) (*builderv1.CreateResponse, error) {
	if !s.loaded {
		return s.CreateError(fmt.Errorf("not loaded"))
	}
	// Save settings
	err := s.Service.UpdateSpecFromSettings(settings)
	if err != nil {
		return s.CreateError(err)
	}

	// Save endpoints
	s.Service.Endpoints, err = resources.FromProtoEndpoints(s.Endpoints...)
	if err != nil {
		return s.CreateError(err)
	}

	err = s.Service.Save(ctx)
	if err != nil {
		return s.CreateErrorf(err, "base: cannot save configuration")
	}
	return &builderv1.CreateResponse{
		Endpoints: s.Endpoints,
		State:     &builderv1.CreateStatus{State: builderv1.CreateStatus_CREATED},
	}, nil
}

func (s *BuilderWrapper) CreateError(err error) (*builderv1.CreateResponse, error) {
	return &builderv1.CreateResponse{
		State: &builderv1.CreateStatus{State: builderv1.CreateStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.create", err, err.Error())},
	}, nil
}

func (s *BuilderWrapper) CreateErrorf(err error, msg string, args ...any) (*builderv1.CreateResponse, error) {
	message := ErrorMessage(err, msg, args...)
	return &builderv1.CreateResponse{
		State: &builderv1.CreateStatus{State: builderv1.CreateStatus_ERROR, Message: message, Failure: operationFailure("builder.create", err, message)},
	}, nil
}

func (s *BuilderWrapper) UpdateResponse() (*builderv1.UpdateResponse, error) {
	if !s.loaded {
		return s.UpdateError(fmt.Errorf("not loaded"))
	}
	return &builderv1.UpdateResponse{
		State: &builderv1.UpdateStatus{State: builderv1.UpdateStatus_SUCCESS},
	}, nil

}

func (s *BuilderWrapper) UpdateError(err error) (*builderv1.UpdateResponse, error) {
	return &builderv1.UpdateResponse{
		State: &builderv1.UpdateStatus{State: builderv1.UpdateStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.update", err, err.Error())},
	}, nil
}

func (s *BuilderWrapper) SyncResponse() (*builderv1.SyncResponse, error) {
	if !s.loaded {
		return s.SyncError(fmt.Errorf("not loaded"))
	}
	return &builderv1.SyncResponse{
		State: &builderv1.SyncStatus{State: builderv1.SyncStatus_SUCCESS}}, nil
}

func (s *BuilderWrapper) SyncError(err error) (*builderv1.SyncResponse, error) {
	return &builderv1.SyncResponse{
		State: &builderv1.SyncStatus{State: builderv1.SyncStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.sync", err, err.Error())}}, nil
}

// SyncUnsupported reports that the requested synchronization mode cannot be
// performed authoritatively. CI dry-run callers must never infer "no drift"
// from an agent that only implements mutating Sync.
func (s *BuilderWrapper) SyncUnsupported(message string) (*builderv1.SyncResponse, error) {
	return &builderv1.SyncResponse{
		State: &builderv1.SyncStatus{State: builderv1.SyncStatus_UNSUPPORTED, Message: message, Failure: failures.New(basev1.FailureCode_FAILURE_CODE_UNSUPPORTED_OPERATION, "builder.sync", message)}}, nil
}

func (s *BuilderWrapper) WithDockerImages(ims ...*resources.DockerImage) {
	var imgs []string
	for _, im := range ims {
		imgs = append(imgs, im.FullName())

	}
	s.Builder.BuildResult = &builderv1.BuildResult{
		Kind: &builderv1.BuildResult_DockerBuildResult{
			DockerBuildResult: &builderv1.DockerBuildResult{
				Images: imgs,
			},
		},
	}
}

// WithBuildPlan records a reproducible Docker build plan as the build result.
// Agents that emit recipes to the caller's output_directory return this instead
// of WithDockerImages: the caller (the CLI) owns running docker buildx from the
// recipes, so the build recipe becomes a durable, first-class artifact.
func (s *BuilderWrapper) WithBuildPlan(plan *builderv1.DockerBuildPlan) {
	s.Builder.BuildResult = &builderv1.BuildResult{
		Kind: &builderv1.BuildResult_DockerBuildPlan{
			DockerBuildPlan: plan,
		},
	}
}

// SingleImageBuildResponse records a single-image recipe over the caller's
// output_directory and returns the build response. The CLI executes the plan.
// emitted is the path set the caller just rendered, from PrepareRecipeDestination:
// it scopes the plan's inventory to the files this build wrote and decides whether
// the recipe references a dockerignore at all. options add declarations to the
// recipe, as for SingleImageBuildPlan.
func (s *BuilderWrapper) SingleImageBuildResponse(req *builderv1.BuildRequest, image string, emitted []string, options ...RecipeOption) (*builderv1.BuildResponse, error) {
	plan, err := SingleImageBuildPlan(req.GetOutputDirectory(), image, RecipeBuildPlatforms(), emitted, options...)
	if err != nil {
		return s.BuildError(err)
	}
	s.WithBuildPlan(plan)
	return s.BuildResponse()
}

func (s *BuilderWrapper) BuildResponse() (*builderv1.BuildResponse, error) {
	if !s.loaded {
		return s.BuildError(fmt.Errorf("not loaded"))
	}
	resp := &builderv1.BuildResponse{State: &builderv1.BuildStatus{State: builderv1.BuildStatus_SUCCESS}}
	if s.BuildResult != nil {
		resp.Result = s.BuildResult
	}
	return resp, nil
}

func (s *BuilderWrapper) BuildError(err error) (*builderv1.BuildResponse, error) {
	return &builderv1.BuildResponse{
		State: &builderv1.BuildStatus{State: builderv1.BuildStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.build", err, err.Error())}}, nil
}

func (s *BuilderWrapper) DeployResponse(
	configuration *basev1.Configuration,
	deployment *builderv1.DeploymentOutput,
) (*builderv1.DeploymentResponse, error) {
	if !s.loaded {
		return s.deployError(fmt.Errorf("not loaded"), deployment)
	}
	return &builderv1.DeploymentResponse{
		Configuration: configuration,
		Deployment:    deployment,
		State:         &builderv1.DeploymentStatus{State: builderv1.DeploymentStatus_SUCCESS},
	}, nil
}

func (s *BuilderWrapper) DeployError(err error) (*builderv1.DeploymentResponse, error) {
	return s.deployError(err, nil)
}

func (s *BuilderWrapper) deployError(err error, deployment *builderv1.DeploymentOutput) (*builderv1.DeploymentResponse, error) {
	return &builderv1.DeploymentResponse{
		State:      &builderv1.DeploymentStatus{State: builderv1.DeploymentStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.deploy", err, err.Error())},
		Deployment: deployment,
	}, nil
}

// AuditResponse builds a successful AuditResponse. State is CLEAN if
// findings is empty, FINDINGS otherwise. Tool/language identify the
// scanner used so the CLI can render "[govulncheck+go list -u] go-grpc/api"
// in mixed-workspace audits.
func (s *BuilderWrapper) AuditResponse(req *builderv1.AuditRequest, findings []*builderv1.AuditFinding, outdated []*builderv1.OutdatedDep, tool, language string) (*builderv1.AuditResponse, error) {
	state := builderv1.AuditStatus_CLEAN
	message := ""
	var failure *basev1.Failure
	if len(findings) > 0 {
		state = builderv1.AuditStatus_FINDINGS
	}
	if req.GetFailOnVuln() {
		for _, finding := range findings {
			if finding.GetSeverity() >= builderv1.AuditFinding_HIGH {
				state = builderv1.AuditStatus_ERROR
				message = "audit found HIGH or CRITICAL vulnerabilities"
				failure = failures.New(basev1.FailureCode_FAILURE_CODE_SECURITY_POLICY_FAILED, "builder.audit", message)
				break
			}
		}
	}
	return &builderv1.AuditResponse{
		State:    &builderv1.AuditStatus{State: state, Message: message, Failure: failure},
		Findings: findings,
		Outdated: outdated,
		Tool:     tool,
		Language: language,
	}, nil
}

// AuditResult builds the AuditResponse for a completed scan. Requirements the
// scanner was not given (result.NotAudited) are named in the status message, so
// a clean state is never read as covering dependencies nobody assessed.
func (s *BuilderWrapper) AuditResult(req *builderv1.AuditRequest, result *serviceaudit.Result) (*builderv1.AuditResponse, error) {
	response, err := s.AuditResponse(req, result.Findings, result.Outdated, result.Tool, result.Language)
	if err != nil {
		return nil, err
	}
	if note := result.NotAuditedMessage(); note != "" {
		if response.State.Message != "" {
			note = response.State.Message + "; " + note
		}
		response.State.Message = note
	}
	return response, nil
}

func (s *BuilderWrapper) AuditError(err error) (*builderv1.AuditResponse, error) {
	return &builderv1.AuditResponse{
		State: &builderv1.AuditStatus{State: builderv1.AuditStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.audit", err, err.Error())},
	}, nil
}

func (s *BuilderWrapper) AuditErrorf(err error, msg string, args ...any) (*builderv1.AuditResponse, error) {
	message := ErrorMessage(err, msg, args...)
	return &builderv1.AuditResponse{
		State: &builderv1.AuditStatus{State: builderv1.AuditStatus_ERROR, Message: message, Failure: operationFailure("builder.audit", err, message)},
	}, nil
}

// AuditUnsupported reports that this agent has no authoritative scanner.
func (s *BuilderWrapper) AuditUnsupported(message string) (*builderv1.AuditResponse, error) {
	return &builderv1.AuditResponse{
		State: &builderv1.AuditStatus{State: builderv1.AuditStatus_UNSUPPORTED, Message: message, Failure: failures.New(basev1.FailureCode_FAILURE_CODE_UNSUPPORTED_OPERATION, "builder.audit", message)},
	}, nil
}

// AuditContainer is the shared implementation for stock-image service agents.
func (s *BuilderWrapper) AuditContainer(ctx context.Context, req *builderv1.AuditRequest, image string) (*builderv1.AuditResponse, error) {
	result, err := serviceaudit.Docker(ctx, image)
	if err != nil {
		return s.AuditError(err)
	}
	return s.AuditResult(req, result)
}

// SBOMResponse builds a complete, authoritative CycloneDX response.
func (s *BuilderWrapper) SBOMResponse(bom *agentv1.Bom, tool, language, sha256 string) (*builderv1.SBOMResponse, error) {
	return &builderv1.SBOMResponse{
		State:    &builderv1.SBOMStatus{State: builderv1.SBOMStatus_COMPLETE},
		Scope:    builderv1.SBOMScope_SBOM_SCOPE_SOURCE,
		Bom:      bom,
		Tool:     tool,
		Language: language,
		Sha256:   sha256,
	}, nil
}

// SBOMError reports a failed inventory. It never returns an empty COMPLETE
// response because incomplete inventories are unsafe release evidence.
func (s *BuilderWrapper) SBOMError(err error) (*builderv1.SBOMResponse, error) {
	return &builderv1.SBOMResponse{
		State: &builderv1.SBOMStatus{State: builderv1.SBOMStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.sbom", err, err.Error())},
	}, nil
}

// SBOMImageError reports a failed image inventory. It carries image scope so a
// caller can tell which request failed instead of reading the absent scope as a
// source inventory.
func (s *BuilderWrapper) SBOMImageError(err error) (*builderv1.SBOMResponse, error) {
	return &builderv1.SBOMResponse{
		State: &builderv1.SBOMStatus{State: builderv1.SBOMStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.sbom", err, err.Error())},
		Scope: builderv1.SBOMScope_SBOM_SCOPE_IMAGE,
	}, nil
}

// SBOMUnsupported reports that this plugin has no authoritative generator.
func (s *BuilderWrapper) SBOMUnsupported(message string) (*builderv1.SBOMResponse, error) {
	return &builderv1.SBOMResponse{
		State: &builderv1.SBOMStatus{State: builderv1.SBOMStatus_UNSUPPORTED, Message: message, Failure: failures.New(basev1.FailureCode_FAILURE_CODE_UNSUPPORTED_OPERATION, "builder.sbom", message)},
	}, nil
}

// SBOMContainer is the shared implementation for stock-image service agents.
func (s *BuilderWrapper) SBOMContainer(ctx context.Context, image string) (*builderv1.SBOMResponse, error) {
	result, err := servicesbom.Container(ctx, image)
	if err != nil {
		return s.SBOMError(err)
	}
	return s.SBOMResponse(result.Bom, result.Tool, result.Language, result.SHA256)
}

// SBOMImageResponse builds a complete image-scope response from evidence that
// is already bound to the digest each image was scanned from.
func (s *BuilderWrapper) SBOMImageResponse(images []*builderv1.ImageSBOM) (*builderv1.SBOMResponse, error) {
	return &builderv1.SBOMResponse{
		State:  &builderv1.SBOMStatus{State: builderv1.SBOMStatus_COMPLETE},
		Scope:  builderv1.SBOMScope_SBOM_SCOPE_IMAGE,
		Images: images,
	}, nil
}

// SBOMNoImage reports that the service legitimately ships no image. It is the
// only complete image-scope response carrying no inventories, and it is
// distinct from SBOMUnsupported, which means this agent has no implementation.
func (s *BuilderWrapper) SBOMNoImage(reason builderv1.NoImageReason, message string) (*builderv1.SBOMResponse, error) {
	if err := servicesbom.ValidateNoImageReason(reason, message); err != nil {
		return s.SBOMImageError(err)
	}
	return &builderv1.SBOMResponse{
		State:         &builderv1.SBOMStatus{State: builderv1.SBOMStatus_COMPLETE, Message: message},
		Scope:         builderv1.SBOMScope_SBOM_SCOPE_IMAGE,
		NoImageReason: reason,
	}, nil
}

// SBOMImageSubjectsRequired reports that the caller owns this service's image
// build, so the agent has no digest of its own to inventory. The service does
// ship an image, which is why this is a precondition failure rather than
// unsupported or a no-image reason.
func (s *BuilderWrapper) SBOMImageSubjectsRequired() (*builderv1.SBOMResponse, error) {
	message := "this agent does not build its own images; supply image subjects resolved from the build"
	return &builderv1.SBOMResponse{
		State: &builderv1.SBOMStatus{
			State:   builderv1.SBOMStatus_ERROR,
			Message: message,
			Failure: failures.New(basev1.FailureCode_FAILURE_CODE_PRECONDITION_FAILED, "builder.sbom", message),
		},
		Scope: builderv1.SBOMScope_SBOM_SCOPE_IMAGE,
	}, nil
}

// SBOMImages is the shared implementation for agents that inventory their own
// images. Identical digests are scanned once and reported once, retaining every
// subject they cover, and any failed scan fails the whole response rather than
// returning partial coverage.
//
// Each subject says where its own image lives, so one request may mix a pushed
// runtime image with a migration image that was only loaded into the daemon.
func (s *BuilderWrapper) SBOMImages(ctx context.Context, subjects []*builderv1.ImageSubject) (*builderv1.SBOMResponse, error) {
	if len(subjects) == 0 {
		return s.SBOMImageSubjectsRequired()
	}
	var images []*builderv1.ImageSBOM
	index := map[string]*builderv1.ImageSBOM{}
	for _, subject := range subjects {
		result, err := servicesbom.ImageForSubject(ctx, subject)
		if err != nil {
			return s.SBOMImageError(err)
		}
		key := result.Digest + "|" + result.Platform
		if existing, ok := index[key]; ok {
			existing.Subjects = append(existing.Subjects, subject)
			continue
		}
		evidence := &builderv1.ImageSBOM{
			Digest:   result.Digest,
			Platform: result.Platform,
			Subjects: []*builderv1.ImageSubject{subject},
			Bom:      result.Bom,
			Tool:     result.Tool,
			Sha256:   result.SHA256,
		}
		index[key] = evidence
		images = append(images, evidence)
	}
	return s.SBOMImageResponse(images)
}

// PackageResponse builds a successful portable-package response.
func (s *BuilderWrapper) PackageResponse(artifacts []*builderv1.PackageArtifact) (*builderv1.PackageResponse, error) {
	if !s.loaded {
		return s.PackageError(fmt.Errorf("not loaded"))
	}
	return &builderv1.PackageResponse{
		State:     &builderv1.PackageStatus{State: builderv1.PackageStatus_SUCCESS},
		Artifacts: artifacts,
	}, nil
}

// PackageError reports a failed portable-package operation.
func (s *BuilderWrapper) PackageError(err error) (*builderv1.PackageResponse, error) {
	return &builderv1.PackageResponse{
		State: &builderv1.PackageStatus{
			State:   builderv1.PackageStatus_ERROR,
			Message: err.Error(),
			Failure: operationFailure("builder.package", err, err.Error()),
		},
	}, nil
}

// PackageUnsupported reports that the plugin cannot package its loaded source.
func (s *BuilderWrapper) PackageUnsupported(message string) (*builderv1.PackageResponse, error) {
	return &builderv1.PackageResponse{
		State: &builderv1.PackageStatus{
			State:   builderv1.PackageStatus_UNSUPPORTED,
			Message: message,
			Failure: failures.New(basev1.FailureCode_FAILURE_CODE_UNSUPPORTED_OPERATION, "builder.package", message),
		},
	}, nil
}

// UpgradeResponse builds a successful UpgradeResponse. State is NOOP if
// no changes were applied (or would be, in dry-run), SUCCESS otherwise.
func (s *BuilderWrapper) UpgradeResponse(changes []*builderv1.UpgradeChange, lockfileDiff string) (*builderv1.UpgradeResponse, error) {
	state := builderv1.UpgradeStatus_SUCCESS
	if len(changes) == 0 {
		state = builderv1.UpgradeStatus_NOOP
	}
	return &builderv1.UpgradeResponse{
		State:        &builderv1.UpgradeStatus{State: state},
		Changes:      changes,
		LockfileDiff: lockfileDiff,
	}, nil
}

func (s *BuilderWrapper) UpgradeError(err error) (*builderv1.UpgradeResponse, error) {
	return &builderv1.UpgradeResponse{
		State: &builderv1.UpgradeStatus{State: builderv1.UpgradeStatus_ERROR, Message: err.Error(), Failure: operationFailure("builder.upgrade", err, err.Error())},
	}, nil
}

func (s *BuilderWrapper) UpgradeErrorf(err error, msg string, args ...any) (*builderv1.UpgradeResponse, error) {
	message := ErrorMessage(err, msg, args...)
	return &builderv1.UpgradeResponse{
		State: &builderv1.UpgradeStatus{State: builderv1.UpgradeStatus_ERROR, Message: message, Failure: operationFailure("builder.upgrade", err, message)},
	}, nil
}

type DeploymentBase struct {
	*Information
	Sha         string
	Namespace   string
	Environment *resources.Environment
	Image       *resources.DockerImage
	Replicas    int
	Profile     builderv1.KubernetesOutputProfile
	// Restricted is true when the selected profile forbids inline Secret values
	// and requires digest-pinned, policy-restricted manifests. It is a security
	// property of the output, not a statement about how the manifests are
	// transported, reconciled, or promoted.
	Restricted bool

	// Specialization
	Parameters any
}

// ImageIDResolver resolves a locally-built Docker image's ID (digest) for
// deployment SHA stamping. It is injected by the CLI (which links the Docker
// client) via runners/dockerrun.GetImageID; left nil inside agent processes so
// package services stays free of the Docker client. See CreateKubernetesBase.
var ImageIDResolver func(*resources.DockerImage) (string, error)

func (s *BuilderWrapper) CreateKubernetesBase(_ context.Context, env *basev1.Environment, namespace string, builderContext *builderv1.DockerBuildContext) (*DeploymentBase, error) {
	envInfo := resources.EnvironmentFromProto(env)
	dockerImage := s.DockerImage(builderContext)

	// Try to get local image SHA. For stock/external images that aren't
	// built locally, fall back to the tag as the SHA marker.
	//
	// Image-ID resolution needs the Docker client, which we deliberately do
	// NOT link into this package: package services is compiled into every
	// agent binary, and pulling in the Docker client would drag the Moby
	// modules (and their advisories) into agents that never touch Docker. Instead the CLI — which legitimately links the
	// Docker client — injects ImageIDResolver at startup. When it is unset
	// (e.g. inside an agent process), we fall back to the tag, which is the
	// same path stock/non-local images already take.
	sha := dockerImage.Tag
	if ImageIDResolver != nil {
		if id, err := ImageIDResolver(dockerImage); err == nil {
			if trimmed, ok := strings.CutPrefix(id, "sha256:"); ok {
				sha = trimmed[:12]
			}
		} else {
			s.Wool.Debug("image not found locally, using tag as sha", wool.Field("image", dockerImage.FullName()))
		}
	}

	return &DeploymentBase{
		Sha:         sha,
		Namespace:   namespace,
		Information: s.Information,
		Environment: envInfo,
		Image:       dockerImage,
		Replicas:    1,
	}, nil
}

type EnvironmentMap map[string]string

type Parameters struct {
	Values map[string]string
}

type DeploymentParameters struct {
	ConfigMap        EnvironmentMap
	SecretMap        EnvironmentMap
	SecretReferences map[string]*builderv1.KubernetesSecretKeyReference
	Parameters       any
	PodOverlay       *PodTemplateOverlay
	// FileCarriers are the values delivered by file rather than as
	// environment; core mounts them after the agent's templates render.
	FileCarriers *FileCarrierDelivery
}

// DeploymentInputs declares which standard Codefly inputs a Kubernetes
// workload consumes. Keeping this policy explicit lets resource plugins avoid
// receiving application-only values while application plugins can opt into the
// complete, conventional environment with one helper.
type DeploymentInputs struct {
	OwnEndpoints             bool
	DependencyEndpoints      bool
	OwnConfiguration         bool
	DependencyConfigurations bool
}

// ApplicationDeploymentInputs returns the conventional inputs for an
// application workload: its own container-local endpoints plus dependency
// endpoints and both service and dependency configuration.
func ApplicationDeploymentInputs() DeploymentInputs {
	return DeploymentInputs{
		OwnEndpoints:             true,
		DependencyEndpoints:      true,
		OwnConfiguration:         true,
		DependencyConfigurations: true,
	}
}

// KustomizeDeployment describes the common deployment pipeline used by
// Codefly service plugins. Prepare is the plugin-specific seam: managed
// resources typically use it to derive and export their connection
// configuration, while gateways use it to generate route configuration and
// set Parameters.
type KustomizeDeployment struct {
	EnvironmentVariables *resources.EnvironmentVariableManager
	Templates            fs.FS
	Inputs               DeploymentInputs
	Parameters           any
	// PodOverlay carries the standard, typed pod/workload customizations
	// (serviceAccountName, an annotated ServiceAccount, pod labels and
	// annotations) shared across all service agents. Nil leaves rendering
	// unchanged.
	PodOverlay *PodTemplateOverlay
	Prepare    func(context.Context, *KustomizeDeploymentContext) error
}

// KustomizeDeploymentOption customizes a KustomizeDeployment so language
// helpers such as golang.DeployGoKubernetes can expose opt-in features without
// each agent re-inlining the DeployKustomize wiring.
type KustomizeDeploymentOption func(*KustomizeDeployment)

// WithPodOverlay threads a typed pod-template overlay into the deployment.
func WithPodOverlay(overlay *PodTemplateOverlay) KustomizeDeploymentOption {
	return func(d *KustomizeDeployment) { d.PodOverlay = overlay }
}

// KustomizeDeploymentContext is passed to a plugin's Prepare hook after the
// requested standard inputs have been collected and before ConfigMap/Secret
// data is rendered.
type KustomizeDeploymentContext struct {
	Request              *builderv1.DeploymentRequest
	Kubernetes           *builderv1.KubernetesDeployment
	Profile              builderv1.KubernetesOutputProfile
	EnvironmentVariables *resources.EnvironmentVariableManager
	Parameters           any
	// PodOverlay is seeded from the KustomizeDeployment and may be replaced by
	// a Prepare hook that derives it centrally (e.g. from spec.service-account)
	// so agents don't each parse the same configuration.
	PodOverlay            *PodTemplateOverlay
	ConfigMap             []*resources.EnvironmentVariable
	Secrets               []*resources.EnvironmentVariable
	exportedConfiguration *basev1.Configuration
}

// ExportConfiguration publishes a resource's connection configuration in the
// deployment response and makes its values available to the rendered
// workload. This is the standard operation for managed resource plugins.
func (d *KustomizeDeploymentContext) ExportConfiguration(ctx context.Context, configuration *basev1.Configuration) error {
	if configuration == nil {
		return fmt.Errorf("cannot export a nil configuration")
	}
	d.exportedConfiguration = configuration
	return d.EnvironmentVariables.AddConfigurations(ctx, configuration)
}

// AddConfigMap appends raw, non-secret values to the generated ConfigMap.
func (d *KustomizeDeploymentContext) AddConfigMap(values ...*resources.EnvironmentVariable) {
	d.ConfigMap = append(d.ConfigMap, values...)
}

// AddSecrets appends raw secret values to the generated Kubernetes Secret.
func (d *KustomizeDeploymentContext) AddSecrets(values ...*resources.EnvironmentVariable) {
	d.Secrets = append(d.Secrets, values...)
}

func EnvsAsConfigMapData(envs ...*resources.EnvironmentVariable) (EnvironmentMap, error) {
	m := make(EnvironmentMap)
	for _, env := range envs {
		m[env.Key] = env.ValueAsString()
	}
	return m, nil
}

func EnvsAsSecretData(envs ...*resources.EnvironmentVariable) (EnvironmentMap, error) {
	m := make(EnvironmentMap)
	for _, env := range envs {
		m[env.Key] = env.ValueAsEncodedString()
	}
	return m, nil
}

func (s *BuilderWrapper) KubernetesDeploymentRequest(_ context.Context, req *builderv1.DeploymentRequest) (*builderv1.KubernetesDeployment, error) {
	kubernetes, _, err := s.judgeKubernetesDeployment(req)
	return kubernetes, err
}

// judgeKubernetesDeployment is the one place a deployment request's target and
// profile are judged: KubernetesDeploymentRequest (a plugin's own pre-flight)
// and DeployKustomize both read this and nothing else, so there is no second
// parse to fall out of step with the first.
func (s *BuilderWrapper) judgeKubernetesDeployment(req *builderv1.DeploymentRequest) (*builderv1.KubernetesDeployment, OutputProfile, error) {
	kubernetes, err := s.kubernetesDeploymentTarget(req)
	if err != nil {
		return nil, OutputProfile{}, err
	}
	// The profile first: a request whose number survived decoding — a deleted
	// value, an unknown one — is refused before anything else about the
	// target is judged, and before anything is rendered under it.
	profile, err := ParseOutputProfile(kubernetes.GetProfile())
	if err != nil {
		return nil, OutputProfile{}, s.Wool.Wrapf(err, "cannot deploy: kubernetes output profile is required")
	}
	if kubernetes.GetNamespace() == "" {
		return nil, OutputProfile{}, s.Wool.Wrapf(fmt.Errorf("kubernetes namespace is required"), "cannot deploy")
	}
	if kubernetes.GetDestination() == "" {
		return nil, OutputProfile{}, s.Wool.Wrapf(fmt.Errorf("kubernetes destination is required"), "cannot deploy")
	}
	return kubernetes, profile, nil
}

func (s *BuilderWrapper) kubernetesDeploymentTarget(req *builderv1.DeploymentRequest) (*builderv1.KubernetesDeployment, error) {
	if req == nil {
		return nil, s.Wool.Wrapf(fmt.Errorf("deployment request is nil"), "cannot deploy")
	}
	if req.Deployment == nil {
		return nil, s.Wool.Wrapf(fmt.Errorf("deployment target is missing"), "cannot deploy")
	}
	switch v := req.Deployment.Kind.(type) {
	case *builderv1.Deployment_Kubernetes:
		if v.Kubernetes == nil {
			return nil, s.Wool.Wrapf(fmt.Errorf("kubernetes deployment is missing"), "cannot deploy")
		}
		return v.Kubernetes, nil
	default:
		return nil, s.Wool.Wrapf(fmt.Errorf("unsupported deployment kind: %T", v), "cannot deploy")
	}
}

// deploymentMembers is a snapshot of the caller's resolved composition.
// The existing resources judge owns every edge verdict.
type deploymentMembers map[string]resources.Member

func (members deploymentMembers) Member(name string) (resources.Member, bool) {
	member, ok := members[name]
	return member, ok
}

func (s *BuilderWrapper) deploymentProvenance(ctx context.Context, req *builderv1.DeploymentRequest) (resources.Provenance, error) {
	if supplied := req.GetCompositionProvenance(); supplied != nil {
		members := make(deploymentMembers, len(supplied.GetMembers()))
		for _, member := range supplied.GetMembers() {
			if strings.TrimSpace(member.GetName()) == "" || strings.TrimSpace(member.GetWorkspace()) == "" {
				return nil, fmt.Errorf("%w: supplied composition member requires a name and owning workspace", resources.ErrUnjudgedProvenance)
			}
			if _, exists := members[member.GetName()]; exists {
				return nil, fmt.Errorf("%w: duplicate supplied composition member %q", resources.ErrUnjudgedProvenance, member.GetName())
			}
			var role resources.MemberRole
			switch member.GetRole() {
			case builderv1.CompositionMember_ROLE_MODULE:
				role = resources.MemberRoleModule
			case builderv1.CompositionMember_ROLE_SOLUTION:
				role = resources.MemberRoleSolution
			default:
				return nil, fmt.Errorf("%w: supplied composition member %q has unknown role %d", resources.ErrUnjudgedProvenance, member.GetName(), member.GetRole())
			}
			members[member.GetName()] = resources.Member{Name: member.GetName(), Role: role, Workspace: member.GetWorkspace()}
		}
		// Presence is authoritative, even when no members were supplied. Never
		// complete the request from a different composition on disk.
		return members, nil
	}
	// Older CLIs supply no provenance. This discovery is correct only for a
	// checkout inside the rendering composition, not a pinned module cache.
	workspace, err := resources.FindWorkspaceUpFrom(ctx, s.Location)
	if err != nil {
		return nil, err
	}
	if workspace == nil {
		return nil, fmt.Errorf("%w: service %s at %s is loaded outside any workspace, so the dependency addresses it was handed cannot be judged", resources.ErrUnjudgedProvenance, s.Identity.Name, s.Location)
	}
	return workspace, nil
}

// DeployKustomize runs the standard service-plugin Kubernetes deployment
// pipeline: validate the target, collect declared inputs, run the plugin's
// preparation hook, split configuration from secrets, render Kustomize, and
// return the structured builder response.
func (s *BuilderWrapper) DeployKustomize(ctx context.Context, req *builderv1.DeploymentRequest, deployment KustomizeDeployment) (*builderv1.DeploymentResponse, error) {
	if deployment.EnvironmentVariables == nil {
		return s.DeployError(fmt.Errorf("kustomize deployment requires an environment variable manager"))
	}
	if deployment.Templates == nil {
		return s.DeployError(fmt.Errorf("kustomize deployment requires templates"))
	}
	deployment.PodOverlay.DefaultServiceAccountName(s.serviceName())
	deployment.PodOverlay.DefaultConfigMounts()
	if err := deployment.PodOverlay.Validate(); err != nil {
		return s.DeployError(err)
	}

	kubernetes, profile, err := s.judgeKubernetesDeployment(req)
	if err != nil {
		return s.DeployError(err)
	}
	output := KustomizeOutput(profile)
	fail := func(err error) (*builderv1.DeploymentResponse, error) {
		return s.deployError(err, output)
	}
	if profile.Restricted() {
		if err = validateRestrictedDeploymentRequest(req, kubernetes.GetSecretReferences()); err != nil {
			return fail(err)
		}
	}

	s.LogDeployRequest(req, s.Wool.Debug)
	manager := deployment.EnvironmentVariables.DeploymentScope()
	manager.SetEnvironment(req.GetEnvironment())
	manager.SetRunning()
	if profile.Restricted() {
		// This render carries no secret values, and the gate above has already
		// required a secret reference for every templated value's carrier — so
		// the assemblies are delivered from the environment's secret store, not
		// emitted here.
		manager.DeliverConfigurationTemplatesByReference()
	}
	// Every Kubernetes output profile renders a deployed workload; say so
	// explicitly rather than leaving a service to infer it from an
	// environment name.
	manager.SetRuntimeContext(resources.NewRuntimeContextKubernetes())

	if deployment.Inputs.OwnEndpoints {
		// The service LISTENS on its own endpoints, so their endpoint carriers
		// are localized. That address is meaningless to anyone else, so the
		// in-cluster address peers use (the container-access instance, i.e.
		// the Kubernetes Service DNS name) is carried separately under
		// resources.SelfEndpointPrefix for a service that must advertise
		// itself — registering an upstream with a gateway, for instance.
		err = manager.AddEndpoints(ctx,
			resources.LocalizeNetworkMapping(req.GetNetworkMappings(), "localhost"),
			resources.NewContainerNetworkAccess())
		if err != nil {
			return fail(err)
		}
		if err = manager.AddSelfEndpoints(ctx, req.GetNetworkMappings(), resources.NewContainerNetworkAccess()); err != nil {
			return fail(err)
		}
	}
	if deployment.Inputs.DependencyEndpoints {
		dependencyMappings := req.GetDependenciesNetworkMappings()
		if len(dependencyMappings) > 0 {
			if s.Service == nil {
				return fail(fmt.Errorf("%w: dependency addresses were handed to an agent with no service to judge them for", resources.ErrUnjudgedProvenance))
			}
			provenance, err := s.deploymentProvenance(ctx, req)
			if err != nil {
				return fail(err)
			}
			dependencyMappings, err = resources.ResolveDependencyNetworkMappings(provenance, s.Identity.Module, s.Service.ServiceDependencies, dependencyMappings)
			if err != nil {
				return fail(err)
			}
		}
		err = manager.AddEndpoints(ctx, dependencyMappings, resources.NewContainerNetworkAccess())
		if err != nil {
			return fail(err)
		}
	}
	if deployment.Inputs.OwnConfiguration {
		if err = manager.AddConfigurations(ctx, req.GetConfiguration()); err != nil {
			return fail(err)
		}
	}
	if deployment.Inputs.DependencyConfigurations {
		if err = manager.AddConfigurations(ctx, req.GetDependenciesConfigurations()...); err != nil {
			return fail(err)
		}
	}

	deploymentContext := &KustomizeDeploymentContext{
		Request:              req,
		Kubernetes:           kubernetes,
		Profile:              profile.Proto(),
		EnvironmentVariables: manager,
		Parameters:           deployment.Parameters,
		PodOverlay:           deployment.PodOverlay,
	}
	if deployment.Prepare != nil {
		if err = deployment.Prepare(ctx, deploymentContext); err != nil {
			return fail(err)
		}
		deploymentContext.PodOverlay.DefaultServiceAccountName(s.serviceName())
		deploymentContext.PodOverlay.DefaultConfigMounts()
		if err = deploymentContext.PodOverlay.Validate(); err != nil {
			return fail(err)
		}
	}

	configurations, err := manager.Configurations()
	if err != nil {
		return fail(err)
	}
	configurations = append(configurations, deploymentContext.ConfigMap...)
	secretValues, err := manager.Secrets()
	if err != nil {
		return fail(err)
	}
	if profile.Restricted() {
		if len(secretValues) > 0 || len(deploymentContext.Secrets) > 0 {
			return fail(fmt.Errorf("restricted rendering cannot receive secret values"))
		}
		for _, configuration := range configurations {
			if credentialLikeEnvironmentKey(configuration.Key) {
				return fail(fmt.Errorf("restricted rendering cannot receive credential-like value %q", configuration.Key))
			}
		}
	}
	// A value too large for the environment reaches the workload as a file
	// in a mounted volume; the environment carries only its path.
	// Normalize within each category after restricted-profile checks, matching
	// the last-key-wins ConfigMap/Secret maps without erasing secret inputs.
	configurations = resources.EffectiveEnvironmentVariables(configurations)
	// Secrets are loaded inline beside the configuration: the budget the
	// configuration may spend is what they leave, a secret delivered by file
	// leaving the path that stands for it.
	inlineBudget := 0
	if profile.InlineSecrets() {
		secretPath := resources.MountedPathLen(resources.KubernetesSecretFileCarrierMount)
		for _, secret := range resources.EffectiveEnvironmentVariables(secretValues, deploymentContext.Secrets) {
			if secret.File {
				inlineBudget += resources.FileCarrierSize(secret.Key, secretPath(secret.Key))
			} else {
				inlineBudget += len(secret.Key) + len(secret.ValueAsString()) + 2
			}
		}
	}
	configurations = resources.SpillToFileCarriers(configurations, inlineBudget, resources.MountedPathLen(resources.KubernetesFileCarrierMount))
	fileCarriers := &FileCarrierDelivery{ConfigMap: map[string]string{}, Secret: map[string]string{}}
	if configurations, err = splitFileCarriers(configurations, resources.KubernetesFileCarrierMount, fileCarriers.ConfigMap); err != nil {
		return fail(err)
	}
	configMap, err := EnvsAsConfigMapData(configurations...)
	if err != nil {
		return fail(err)
	}
	var secretMap EnvironmentMap
	var inlineSecrets []*resources.EnvironmentVariable
	if profile.InlineSecrets() {
		secrets := resources.EffectiveEnvironmentVariables(secretValues, deploymentContext.Secrets)
		if inlineSecrets, err = splitFileCarriers(secrets, resources.KubernetesSecretFileCarrierMount, fileCarriers.Secret); err != nil {
			return fail(err)
		}
		secretMap, err = EnvsAsSecretData(inlineSecrets...)
		if err != nil {
			return fail(err)
		}
	}
	// The ConfigMap and Secret are loaded as the container's environment: a
	// render the kubelet could not start is refused here, naming the key,
	// rather than as an E2BIG in a crash-looping pod.
	if err = resources.CheckProcessEnvironment(append(append([]*resources.EnvironmentVariable(nil), configurations...), inlineSecrets...)); err != nil {
		return fail(err)
	}

	parameters := DeploymentParameters{
		ConfigMap:        configMap,
		SecretMap:        secretMap,
		SecretReferences: kubernetes.GetSecretReferences(),
		Parameters:       deploymentContext.Parameters,
		PodOverlay:       deploymentContext.PodOverlay,
		FileCarriers:     fileCarriers,
	}
	if err = s.KustomizeDeploy(ctx, req.GetEnvironment(), kubernetes, deployment.Templates, parameters); err != nil {
		return fail(err)
	}
	validation := ValidateKubernetesManifestTree(
		ctx,
		kubernetes.GetDestination(),
		req.GetEnvironment().GetName(),
		kubernetes.GetNamespace(),
		profile.Proto(),
		kubernetes.GetValidateServerSide(),
		kubernetes.GetValidationKubeconfig(),
		kubernetes.GetValidationContext(),
	)
	output.GetKubernetes().Validation = validation
	if validation.GetStaticValidation() == builderv1.KubernetesManifestValidation_STATUS_FAILED ||
		validation.GetServerSideValidation() == builderv1.KubernetesManifestValidation_STATUS_FAILED {
		return fail(fmt.Errorf("generated Kubernetes manifests violate %s: %s",
			KubernetesManifestContractVersion, strings.Join(validation.GetViolations(), "; ")))
	}
	if profile.Restricted() && !validation.GetRestricted() {
		return fail(fmt.Errorf("restricted rendering requires successful validation"))
	}
	// The bundle describes a deliverable manifest tree, so it is emitted only
	// once validation has passed. A failed deployment carries validation
	// evidence but no bundle a consumer could mistake for applyable output.
	bundle, bundleErr := BuildKubernetesManifestBundle(
		kubernetes.GetDestination(),
		req.GetEnvironment().GetName(),
		profile.Proto(),
		validation,
		kubernetes.GetSecretReferences(),
	)
	if bundleErr != nil {
		return fail(bundleErr)
	}
	output.GetKubernetes().Bundle = bundle
	return s.DeployResponse(deploymentContext.exportedConfiguration, output)
}

// KustomizeOutput starts the response for a render under a judged profile.
func KustomizeOutput(profile OutputProfile) *builderv1.DeploymentOutput {
	return &builderv1.DeploymentOutput{
		Kind: &builderv1.DeploymentOutput_Kubernetes{
			Kubernetes: &builderv1.KubernetesDeploymentOutput{
				Kind:            builderv1.KubernetesDeploymentOutput_KUSTOMIZE,
				Profile:         profile.Proto(),
				ContractVersion: KubernetesManifestContractVersion,
			},
		},
	}
}

// KustomizeDeploy renders the deployment templates for req into its
// destination. The profile is judged first — a deleted or unknown number is
// refused before the base is built and before anything is written — and the
// template inputs that say what the render may emit (.Restricted) are derived
// from that one judgement, never from the raw number.
func (s *BuilderWrapper) KustomizeDeploy(ctx context.Context, env *basev1.Environment, req *builderv1.KubernetesDeployment, fsys fs.FS, params any) error {
	defer s.Wool.Catch()

	profile, err := ParseOutputProfile(req.GetProfile())
	if err != nil {
		return s.Wool.Wrapf(err, "cannot render")
	}
	b, err := s.CreateKubernetesBase(ctx, env, req.Namespace, req.BuildContext)
	if err != nil {
		return s.Wool.Wrapf(err, "cannot create base")
	}
	b.Profile = profile.Proto()
	b.Restricted = profile.Restricted()
	err = s.Builder.GenerateGenericKustomize(ctx, fsys, req, b, params)
	if err != nil {
		return err
	}
	return nil
}

// WithFactory scaffolds a service from the factory templates. It DOES NOT
// overwrite files that already exist on disk (Override: SkipAll) — factory
// templates seed a NEW service, so re-running Create / a Sync over an existing
// service must preserve the user's edits rather than clobber them (the old
// nil-Override default silently truncated every existing file). Agents that
// genuinely need to overwrite specific files set an explicit .WithOverride(...)
// — e.g. go-grpc overwrites everything except *.proto.
func WithFactory(fsys fs.FS) *TemplateWrapper {
	return &TemplateWrapper{fs: shared.Embed(fsys), dir: "templates/factory", Override: shared.SkipAll()}
}

// serviceName returns the workload's DNS-cased service name, or "" when the
// builder has no service identity loaded.
func (s *BuilderWrapper) serviceName() string {
	if s.Information == nil || s.Information.Service == nil {
		return ""
	}
	return s.Information.Service.Name.DNSCase
}

// WithBuilder renders build-time templates (Dockerfile, etc.). These are
// regenerated artifacts, not user-editable, so they overwrite by default.
func WithBuilder(fsys fs.FS) *TemplateWrapper {
	return &TemplateWrapper{fs: shared.Embed(fsys), dir: "templates/builder", relative: "builder"}
}

// WithDeployment renders deployment (kustomize) manifests. A guarded template
// that renders blank — e.g. a Secret or Namespace elided under a restricted
// profile — must not leave an empty manifest stub in the tree, which would be
// inventoried and digested into the signed promotion bundle, so empty renders
// are skipped here.
func WithDeployment(fsys fs.FS, sub string) *TemplateWrapper {
	return &TemplateWrapper{
		fs: shared.Embed(fsys), dir: fmt.Sprintf("templates/deployment/%s", sub), relative: "deployment", SkipEmptyRender: true}
}

type DeploymentWrapper struct {
	*DeploymentBase
	Deployment any

	// Stable convenience aliases for plugin templates. These keep the golden
	// path shallow ({{ .Name }}, {{ range .SecretMap }}) while Deployment keeps
	// the complete plugin-specific parameter object available.
	Name             string
	ConfigMap        EnvironmentMap
	SecretMap        EnvironmentMap
	SecretReferences map[string]*builderv1.KubernetesSecretKeyReference

	// PodOverlay is the typed, shared pod-customization model. Core binds it into
	// the rendered workload manifests after templating (applyPodOverlay), so an
	// agent inherits serviceAccountName, the SA object, and the pod labels and
	// annotations without touching its own template. A template may still render
	// {{ with .PodOverlay }}…{{ end }} itself; the post-render binding is
	// idempotent and leaves any field the template already set untouched.
	PodOverlay *PodTemplateOverlay
}

// GenerateGenericKustomize writes the rendered tree for k from the template
// inputs in base. It is the write, so it holds the same line as KustomizeDeploy:
// the request's profile is judged, and the base must say what that judgement
// says — a base whose .Restricted disagrees with the request's profile is
// refused before the destination is touched, so no caller renders inline
// Secret data under a profile that forbids it by assembling the inputs by hand.
func (s *BuilderWrapper) GenerateGenericKustomize(ctx context.Context, fsys fs.FS, k *builderv1.KubernetesDeployment, base *DeploymentBase, params any) error {
	profile, err := ParseOutputProfile(k.GetProfile())
	if err != nil {
		return s.Wool.Wrapf(err, "cannot render")
	}
	if base == nil || base.Profile != profile.Proto() || base.Restricted != profile.Restricted() {
		return s.Wool.Wrapf(fmt.Errorf("the deployment base does not carry the request's judged profile %s (restricted=%t)", profile, profile.Restricted()), "cannot render")
	}
	wrapper := &DeploymentWrapper{DeploymentBase: base, Deployment: params}
	if base.Information != nil && base.Information.Service != nil {
		wrapper.Name = base.Information.Service.Name.DNSCase
	}
	var fileCarriers *FileCarrierDelivery
	switch deployment := params.(type) {
	case DeploymentParameters:
		wrapper.ConfigMap = deployment.ConfigMap
		wrapper.SecretMap = deployment.SecretMap
		wrapper.SecretReferences = deployment.SecretReferences
		wrapper.PodOverlay = deployment.PodOverlay
		fileCarriers = deployment.FileCarriers
	case *DeploymentParameters:
		if deployment != nil {
			wrapper.ConfigMap = deployment.ConfigMap
			wrapper.SecretMap = deployment.SecretMap
			wrapper.SecretReferences = deployment.SecretReferences
			wrapper.PodOverlay = deployment.PodOverlay
			fileCarriers = deployment.FileCarriers
		}
	}
	// Delete
	err = shared.EmptyDir(ctx, k.Destination)
	if err != nil {
		return s.Wool.Wrapf(err, "cannot empty destination")
	}
	err = s.Templates(ctx, wrapper,
		WithDeployment(fsys, "kustomize/base").WithDestination("%s", path.Join(k.Destination, "base")),
		WithDeployment(fsys, "kustomize/overlays/environment").WithDestination("%s", path.Join(k.Destination, "overlays", base.Environment.Name)),
	)
	if err != nil {
		return err
	}
	baseDir := path.Join(k.Destination, "base")
	if wrapper.PodOverlay.HasServiceAccount() {
		if err = emitWorkloadServiceAccount(ctx, baseDir, base.Namespace, wrapper.PodOverlay.ServiceAccount); err != nil {
			return s.Wool.Wrapf(err, "cannot emit workload service account")
		}
	}
	overlayResult, err := applyPodOverlay(ctx, baseDir, wrapper.PodOverlay)
	if err != nil {
		return s.Wool.Wrapf(err, "cannot apply pod overlay")
	}
	if err = emitFileCarriers(baseDir, path.Join(k.Destination, "overlays", base.Environment.Name), base.Namespace, wrapper.Name, fileCarriers); err != nil {
		return s.Wool.Wrapf(err, "cannot deliver configuration by file")
	}
	if wrapper.PodOverlay.HasServiceAccount() && !overlayResult.boundServiceAccount {
		s.Wool.Warn("pod overlay requested a service account but no workload manifest carried a pod template to bind it to; pods will run under the namespace default",
			wool.Field("serviceAccount", wrapper.PodOverlay.ServiceAccountName()))
	}
	if wrapper.PodOverlay.HasConfigMounts() {
		var missing []string
		for _, mount := range wrapper.PodOverlay.ConfigMounts {
			if !overlayResult.renderedConfigVolumes[mount.VolumeName] {
				missing = append(missing, mount.MountPath)
			}
		}
		if len(missing) > 0 {
			s.Wool.Warn("pod overlay requested config mounts but the workload template rendered no matching volumes; the config files will be absent from the pod",
				wool.Field("mountPaths", missing))
		}
	}
	return nil
}

func validateRestrictedDeploymentRequest(
	req *builderv1.DeploymentRequest,
	references map[string]*builderv1.KubernetesSecretKeyReference,
) error {
	for _, configuration := range append([]*basev1.Configuration{req.GetConfiguration()}, req.GetDependenciesConfigurations()...) {
		for _, information := range configuration.GetInfos() {
			if data := information.GetData(); data.GetSecret() && len(data.GetContent()) > 0 {
				return fmt.Errorf("restricted rendering cannot receive secret data %q", information.GetName())
			}
			for _, value := range information.GetConfigurationValues() {
				if value.GetValue() != "" && (value.GetSecret() || resources.IsSensitiveKey(value.GetKey())) {
					return fmt.Errorf("restricted rendering cannot receive secret value %q", value.GetKey())
				}
				if value.GetTemplate() == nil {
					continue
				}
				// A templated value carries no value, so the loop above admits
				// it — but nothing in a restricted render assembles it either.
				// It reaches the workload only through the secret reference
				// declared for its carrier, so require that reference here.
				// Without this check the value passes the gate and is delivered
				// as nothing at all: the workload boots with the credential
				// silently absent.
				if err := resources.ValidateTemplatedConfigurationValue(value); err != nil {
					return err
				}
				carrier := resources.ConfigurationValueEnvironmentKey(configuration, information.GetName(), value)
				if references[carrier] == nil {
					return fmt.Errorf("restricted rendering has no secret reference for %q, the carrier of templated configuration value %q: the assembly must be delivered by the environment's secret store", carrier, value.GetKey())
				}
			}
		}
	}
	for environmentVariable, reference := range references {
		if environmentVariable == "" || reference.GetName() == "" || reference.GetKey() == "" {
			return fmt.Errorf("restricted rendering secret references require environment variable, Secret name, and key")
		}
	}
	return nil
}

func (s *BuilderWrapper) LogInitRequest(req *builderv1.InitRequest) {
	w := s.Wool.In("builder::init")
	w.Debug("input",
		wool.Field("dependency endpoints", resources.MakeManyEndpointSummary(req.GetDependenciesEndpoints())),
	)
}

func (s *BuilderWrapper) LogDeployRequest(req *builderv1.DeploymentRequest, log wool.LogFunc) {
	if req == nil {
		log("input", wool.Field("request", "nil"))
		return
	}
	log("input",
		wool.Field("configuration", resources.MakeConfigurationSummary(req.GetConfiguration())),
		wool.Field("dependencies configurations", resources.MakeManyConfigurationSummary(req.GetDependenciesConfigurations())),
		wool.Field("network mappings", resources.MakeManyNetworkMappingSummary(req.GetNetworkMappings())),
		wool.Field("dependencies network mappings", resources.MakeManyNetworkMappingSummary(req.GetDependenciesNetworkMappings())),
	)
}

func (s *BuilderWrapper) DockerBuildRequest(_ context.Context, req *builderv1.BuildRequest) (*builderv1.DockerBuildContext, error) {
	if err := ValidateBuildRequestOutputDirectory(req); err != nil {
		return nil, s.Wool.Wrapf(err, "cannot build")
	}
	switch v := req.BuildContext.Kind.(type) {
	case *builderv1.BuildContext_DockerBuildContext:
		if _, err := dockerhelpers.CacheArguments(v.DockerBuildContext.GetCache(), RecipeBuildPlatforms()); err != nil {
			return nil, err
		}
		return v.DockerBuildContext, nil
	default:
		return nil, s.Wool.Wrapf(fmt.Errorf("unsupported build context kind: %T", v), "cannot build")
	}
}
