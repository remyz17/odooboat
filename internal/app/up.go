package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

const (
	OperationUp   Operation = "up"
	OperationDown Operation = "down"
)

var (
	// ErrConflict: an expected resource name is held by a resource odooboat
	// does not own, or an owned resource cannot be mutated (read-only or
	// malformed claim).
	ErrConflict = runtime.ErrConflict
	// ErrIncompatibleData: an existing data volume does not match the
	// configuration; reusing it could damage data (ADR 0001 §5).
	ErrIncompatibleData = errors.New("existing data is incompatible with the configuration")
	// ErrNotReady: a container did not become ready in time, or stopped.
	ErrNotReady = errors.New("environment did not become ready")
)

// Readiness deadlines and polling interval (ADR 0009 §5). Variables so tests
// do not wait.
var (
	postgresReadyTimeout = 60 * time.Second
	odooReadyTimeout     = 120 * time.Second
	readyInterval        = time.Second
	// odooErrorGrace is how long Odoo may answer with errors only.
	odooErrorGrace = 10 * time.Second
)

// Stop grace periods: PostgreSQL gets time for a clean shutdown.
const (
	odooStopGrace     = 10 * time.Second
	postgresStopGrace = 30 * time.Second
	// failureLogLines is how many log lines are attached to a readiness error.
	failureLogLines = 50
)

type UpRequest struct {
	Selector Selector
	Wait     WaitOptions
	// Pull allows pulling missing images pinned by digest: the base and the
	// PostgreSQL server image.
	Pull bool
	// Reporter receives the pulls, the build, a step per resource, and the
	// readiness waits; nil discards them.
	Reporter Reporter
}

// ResourceReport describes one resource and what an operation did with it.
type ResourceReport struct {
	Kind   runtime.ResourceType `yaml:"kind" json:"kind"`
	Role   runtime.Role         `yaml:"role" json:"role"`
	Name   string               `yaml:"name" json:"name"`
	Action Action               `yaml:"action,omitempty" json:"action,omitempty"`
	State  string               `yaml:"state,omitempty" json:"state,omitempty"`
	Reason string               `yaml:"reason,omitempty" json:"reason,omitempty"`
}

type UpImage struct {
	Image    string `yaml:"image" json:"image"`
	ImageID  string `yaml:"imageId" json:"imageId"`
	Identity string `yaml:"identity,omitempty" json:"identity,omitempty"`
	Reused   bool   `yaml:"reused,omitempty" json:"reused,omitempty"`
	Pulled   bool   `yaml:"pulled,omitempty" json:"pulled,omitempty"`
}

type UpResult struct {
	WorkspaceID   string           `yaml:"workspaceId" json:"workspaceId"`
	EnvironmentID string           `yaml:"environmentId" json:"environmentId"`
	Environment   string           `yaml:"environment" json:"environment"`
	URL           string           `yaml:"url" json:"url"`
	Odoo          UpImage          `yaml:"odooImage" json:"odooImage"`
	Postgres      UpImage          `yaml:"postgresImage" json:"postgresImage"`
	Resources     []ResourceReport `yaml:"resources" json:"resources"`
	Warnings      []string         `yaml:"warnings" json:"warnings"`
	// Database is the configured database when database.create is set.
	Database    *UpDatabase                `yaml:"database,omitempty" json:"database,omitempty"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

// UpDatabase reports what up did with database.name under database.create.
type UpDatabase struct {
	Name   string `yaml:"name" json:"name"`
	Action Action `yaml:"action" json:"action"`
	Series string `yaml:"series,omitempty" json:"series,omitempty"`
}

// lifecycleInputs are resolved from configuration before binding or locking,
// and again under the lock.
type lifecycleInputs struct {
	postgresRef    string
	masterPassword string
	configured     bool
}

func resolveLifecycle(cfg config.ResolvedConfig) (lifecycleInputs, error) {
	if err := requireBuildable(cfg); err != nil {
		return lifecycleInputs{}, err
	}
	images, err := config.EmbeddedPostgresImages()
	if err != nil {
		return lifecycleInputs{}, err
	}
	ref, ok := images.Lookup(cfg.Postgres)
	if !ok {
		return lifecycleInputs{}, fmt.Errorf("%w: no PostgreSQL server image for major version %d; available: %s",
			config.ErrResolved, cfg.Postgres, joinInts(images.Majors()))
	}
	password, configured, err := cfg.Odoo.MasterPassword.Resolve(os.LookupEnv)
	if err != nil {
		return lifecycleInputs{}, fmt.Errorf("odoo.masterPassword: %w", err)
	}
	return lifecycleInputs{postgresRef: ref, masterPassword: password, configured: configured}, nil
}

// lifecycleEngine is the primitive set the lifecycle needs.
type lifecycleEngine struct {
	images     runtime.ImageStore
	containers runtime.ContainerStore
	networks   runtime.NetworkStore
	volumes    runtime.VolumeStore
}

func lifecycleStores(env LockedEnvironment, required ...runtime.Capability) (lifecycleEngine, error) {
	var e lifecycleEngine
	var ok [4]bool
	e.images, ok[0] = env.Engine.(runtime.ImageStore)
	e.containers, ok[1] = env.Engine.(runtime.ContainerStore)
	e.networks, ok[2] = env.Engine.(runtime.NetworkStore)
	e.volumes, ok[3] = env.Engine.(runtime.VolumeStore)
	if slices.Contains(ok[:], false) {
		return lifecycleEngine{}, fmt.Errorf("%w: runtime connection %q does not manage containers, networks, and volumes",
			ErrRuntimeUnsupported, env.Binding.Connection.Alias)
	}
	var missing []string
	for _, c := range required {
		if !env.Engine.Capabilities().Has(c) {
			missing = append(missing, string(c))
		}
	}
	if len(missing) > 0 {
		return lifecycleEngine{}, fmt.Errorf("%w: runtime connection %q lacks %s", ErrRuntimeUnsupported,
			env.Binding.Connection.Alias, strings.Join(missing, ", "))
	}
	return e, nil
}

// Up brings the environment to its desired state and waits until it is ready
// (ADR 0009 §6).
func (s WorkspaceService) Up(ctx context.Context, req UpRequest) (UpResult, error) {
	resolved, err := config.Resolve(req.Selector.options())
	if err != nil {
		return UpResult{}, err
	}
	if _, err := resolveLifecycle(resolved.Config); err != nil {
		return UpResult{}, err
	}
	if _, err := datasetCreateOptions(resolved.Config); err != nil {
		return UpResult{}, err
	}
	var result UpResult
	err = s.withEnvironment(ctx, req.Selector, OperationUp, req.Wait, req.Reporter, func(ctx context.Context, env LockedEnvironment) error {
		up, err := s.up(ctx, env, req.Pull, newTracker(req.Reporter))
		up.WorkspaceID, up.EnvironmentID, up.Environment, up.Preferences = env.WorkspaceID, env.Binding.ID, env.Name, env.Preferences
		result = up
		return err
	})
	return result, err
}

func (s WorkspaceService) up(ctx context.Context, env LockedEnvironment, pull bool, t *tracker) (UpResult, error) {
	cfg := env.Config
	in, err := resolveLifecycle(cfg)
	if err != nil {
		return UpResult{}, err
	}
	// Every capability is checked before the first mutation, the image build
	// included (ADR 0001 §4).
	required := []runtime.Capability{
		runtime.CapImageBuild, runtime.CapImageNoImplicitPull, runtime.CapLabelsContainer, runtime.CapLabelsVolume,
		runtime.CapLabelsNetwork, runtime.CapNetworkPrivate, runtime.CapNetworkNames, runtime.CapVolumePersistent,
		runtime.CapContainerCopy, runtime.CapPortPublish, runtime.CapContainerExitStatus,
	}
	if needsBindMounts(cfg) {
		required = append(required, runtime.CapMountBind)
	}
	if cfg.HTTPPort != 0 {
		required = append(required, runtime.CapPortPublishFixed)
	}
	if pull {
		required = append(required, runtime.CapImagePull)
	}
	stores, err := lifecycleStores(env, required...)
	if err != nil {
		return UpResult{}, err
	}

	identity := envspec.Identity{
		WorkspaceID: env.WorkspaceID, EnvironmentID: env.Binding.ID, Project: cfg.ProjectName,
		Environment: env.Name, OperationID: env.OperationID, Version: s.version,
	}
	// Cheap refusals first: incompatible data, then a missing server image,
	// before anything is pulled or built.
	if err := guardData(ctx, stores, identity, cfg.Postgres); err != nil {
		return UpResult{}, err
	}
	if err := checkHostPort(ctx, stores.containers, identity, cfg.HTTPPort); err != nil {
		return UpResult{}, err
	}
	var result UpResult
	if result.Postgres, err = preparePostgres(ctx, env, stores.images, in.postgresRef, cfg.Postgres, pull, t); err != nil {
		return result, err
	}
	built, err := buildEnvironment(ctx, env, pull, t)
	if err != nil {
		return result, err
	}
	result.Odoo = UpImage{Image: built.Image, ImageID: built.ImageID, Identity: built.Identity, Reused: built.Reused}

	desired, err := envspec.New(envspec.Inputs{
		Config: cfg, Identity: identity,
		Images:         envspec.Images{Odoo: built.ImageID, Postgres: result.Postgres.ImageID},
		MasterPassword: in.masterPassword, Configured: in.configured,
	})
	if err != nil {
		return result, err
	}
	result.Warnings = desired.Warnings

	leftovers, err := stopLeftoverJobs(ctx, stores.containers, env.WorkspaceID, env.Binding.ID)
	if err != nil {
		return result, err
	}

	observed, err := observe(ctx, stores, desired)
	if err != nil {
		return result, err
	}
	steps, err := planUp(desired, observed, identity)
	if err != nil {
		return result, err
	}
	stale, err := staleResources(ctx, stores, desired, identity, leftovers)
	if err != nil {
		return result, err
	}
	for _, r := range stale {
		result.Warnings = append(result.Warnings, fmt.Sprintf("%s %s is no longer part of the environment and was left untouched", r.Kind, r.Name))
	}

	for _, step := range steps {
		if step.role == runtime.RoleOdoo && step.container != nil {
			// PostgreSQL is ready. Odoo needs its role, and would resume
			// what a killed module operation left (ADR 0013 A3.1).
			removed, err := prepareForOdoo(ctx, env, leftovers, t, &result.Warnings)
			result.Resources = append(result.Resources, removed...)
			if err != nil {
				return result, partial(err, result.Resources)
			}
		}
		run := t.start("", step.stepKind(), step.subject())
		if err := applyStep(ctx, stores, step); err != nil {
			run.finish(ctx, err)
			return result, partial(err, result.Resources)
		}
		result.Resources = append(result.Resources, step.report())
		if step.container != nil {
			wait := t.start(run.id(), StepWait, step.subject())
			err := waitReady(ctx, stores.containers, step.container, wait)
			wait.finish(ctx, err)
			if err != nil {
				run.finish(ctx, err)
				return result, partial(err, result.Resources)
			}
		}
		run.finishAs(step.outcome())
	}

	odoo, err := stores.containers.InspectContainer(ctx, desired.Odoo.Spec.Name)
	if err != nil {
		return result, err
	}
	for _, p := range odoo.Ports {
		if p.ContainerPort == envspec.HTTPPort {
			result.URL = "http://" + envspec.HostAddress + ":" + strconv.Itoa(p.HostPort)
		}
	}
	create, err := datasetCreateOptions(cfg)
	if err != nil || create == nil {
		return result, err
	}
	result.Database, err = s.ensureConfiguredDataset(ctx, env, *create, t)
	return result, err
}

// prepareForOdoo prepares the cluster, then settles the jobs up stopped,
// once PostgreSQL is ready.
func prepareForOdoo(ctx context.Context, env LockedEnvironment, jobs []leftoverJob, t *tracker, warnings *[]string) ([]ResourceReport, error) {
	b, err := boundFromLocked(env)
	if err != nil {
		return nil, err
	}
	pg, err := b.running(ctx, runtime.RolePostgres)
	if err != nil {
		return nil, err
	}
	if err := b.prepareCluster(ctx, pg); err != nil {
		return nil, err
	}
	if len(jobs) == 0 {
		return nil, nil
	}
	return b.settleLeftoverJobs(ctx, pg, jobs, t, warnings)
}

// datasetCreateOptions turns database.create into creation options, nil
// when it is not set; its password is read here, so an unset variable
// fails before anything changes.
func datasetCreateOptions(cfg config.ResolvedConfig) (*DatasetCreateOptions, error) {
	c := cfg.Database.Create
	if c == nil {
		return nil, nil
	}
	password, _, err := c.Password.Resolve(os.LookupEnv)
	if err != nil {
		return nil, fmt.Errorf("database.create.password: %w", err)
	}
	opts := DatasetCreateOptions{Modules: c.Modules, Demo: c.Demo, Language: c.Language, Country: c.Country,
		Login: c.Login, Password: password}.withDefaults()
	return &opts, nil
}

// ensureConfiguredDataset creates database.name once, after readiness; an
// existing database is never recreated or changed (ADR 0012 §5).
func (s WorkspaceService) ensureConfiguredDataset(ctx context.Context, env LockedEnvironment, opts DatasetCreateOptions, t *tracker) (*UpDatabase, error) {
	name := env.Config.Database.Name
	b, err := boundFromLocked(env)
	if err != nil {
		return nil, err
	}
	pg, err := b.running(ctx, runtime.RolePostgres)
	if err != nil {
		return nil, err
	}
	odoo, err := b.running(ctx, runtime.RoleOdoo)
	if err != nil {
		return nil, err
	}
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return nil, err
	}
	if i := slices.IndexFunc(dbs, func(d databaseInfo) bool { return d.Name == name }); i >= 0 {
		switch datasetState(dbs[i]) {
		case DatasetReady:
			return &UpDatabase{Name: name, Action: ActionKept}, nil
		case DatasetPreparing:
			return nil, WithHint(fmt.Errorf("%w: database %q is in preparation, probably from an interrupted creation",
				ErrConflict, name), "odooboat db drop "+name)
		default:
			return nil, WithHint(fmt.Errorf("%w: database %q is closed to connections", ErrConflict, name),
				"odooboat db drop "+name)
		}
	}
	series, err := s.createDataset(ctx, b, pg, odoo, name, opts, nil, t)
	if err != nil {
		return nil, err
	}
	return &UpDatabase{Name: name, Action: ActionCreated, Series: series}, nil
}

func needsBindMounts(cfg config.ResolvedConfig) bool {
	if cfg.Odoo.Source.Mode == config.SourceModeMount {
		return true
	}
	return slices.ContainsFunc(cfg.Addons, func(a config.ResolvedAddon) bool { return a.Enabled })
}

// preparePostgres finds the pinned server image, pulling it only when allowed,
// and checks it claims no ownership and runs the configured major version.
func preparePostgres(ctx context.Context, env LockedEnvironment, store runtime.ImageStore, ref string, major int,
	pull bool, t *tracker) (UpImage, error) {
	image := UpImage{Image: ref}
	info, err := store.InspectImage(ctx, ref)
	switch {
	case err == nil:
	case !errors.Is(err, runtime.ErrImageNotFound):
		return image, err
	case !pull:
		return image, WithHint(fmt.Errorf("%w: PostgreSQL image %s is not present in runtime %q",
			ErrImageNotFound, ref, env.Binding.Connection.Alias), "rerun with --pull")
	default:
		if err := pullImage(ctx, store, ref, t); err != nil {
			return image, err
		}
		if info, err = store.InspectImage(ctx, ref); err != nil {
			return image, err
		}
		image.Pulled = true
	}
	image.ImageID = info.ID
	if err := runtime.CheckImageLabels(info.Labels); err != nil {
		return image, fmt.Errorf("PostgreSQL image %s: %w", ref, err)
	}
	if got := imageEnv(info.Env, "PG_MAJOR"); got != strconv.Itoa(major) {
		return image, fmt.Errorf("%w: PostgreSQL image %s runs major version %q, the environment uses %d",
			ErrInvalidImage, ref, got, major)
	}
	return image, nil
}

func imageEnv(env []string, key string) string {
	for _, entry := range env {
		if name, value, ok := strings.Cut(entry, "="); ok && name == key {
			return value
		}
	}
	return ""
}

// observed holds the resources found under the desired names; nil is absent.
type observed struct {
	network    *runtime.NetworkInfo
	volumes    map[string]*runtime.VolumeInfo
	containers map[string]*runtime.ContainerInfo
}

func observe(ctx context.Context, e lifecycleEngine, d envspec.Desired) (observed, error) {
	o := observed{volumes: map[string]*runtime.VolumeInfo{}, containers: map[string]*runtime.ContainerInfo{}}
	if n, err := e.networks.InspectNetwork(ctx, d.Network.Name); err == nil {
		o.network = &n
	} else if !errors.Is(err, runtime.ErrNotFound) {
		return o, err
	}
	for _, v := range d.Volumes {
		if info, err := e.volumes.InspectVolume(ctx, v.Name); err == nil {
			o.volumes[v.Name] = &info
		} else if !errors.Is(err, runtime.ErrNotFound) {
			return o, err
		}
	}
	for _, c := range d.Containers() {
		if info, err := e.containers.InspectContainer(ctx, c.Spec.Name); err == nil {
			o.containers[c.Spec.Name] = &info
		} else if !errors.Is(err, runtime.ErrNotFound) {
			return o, err
		}
	}
	return o, nil
}

// step is one planned action of up.
type step struct {
	kind   runtime.ResourceType
	role   runtime.Role
	name   string
	action Action // created, kept, started, replaced
	// existing is the ID of the observed container, for start and replace.
	existing  string
	network   *envspec.Network
	volume    *envspec.Volume
	container *envspec.Container
}

// stepKind is the kind of the step that brings the resource to its desired
// state: create for one created or kept as it is.
func (s step) stepKind() StepKind {
	switch s.action {
	case ActionStarted:
		return StepStart
	case ActionReplaced:
		return StepReplace
	}
	return StepCreate
}

func (s step) outcome() Outcome {
	if s.action == ActionKept {
		return OutcomeKept
	}
	return OutcomeDone
}

func (s step) subject() Subject { return resourceSubject(s.kind, s.name, s.role) }

// resourceSubject names a runtime resource as a step subject.
func resourceSubject(kind runtime.ResourceType, name string, role runtime.Role) Subject {
	kinds := map[runtime.ResourceType]ResourceKind{
		runtime.ResourceContainer: ResourceContainer, runtime.ResourceNetwork: ResourceNetwork, runtime.ResourceVolume: ResourceVolume,
	}
	return Subject{Kind: kinds[kind], Name: name, Role: role}
}

// report is the result entry of a step that succeeded; its action is the
// step's, so results and events agree.
func (s step) report() ResourceReport {
	return ResourceReport{Kind: s.kind, Role: s.role, Name: s.name, Action: ActionOf(s.stepKind(), s.outcome())}
}

// owned checks that a resource found under an expected name is this
// environment's, with the expected role, and can be mutated.
func owned(kind runtime.ResourceType, name string, labels map[string]string, role runtime.Role, id envspec.Identity) (runtime.Ownership, error) {
	claim := runtime.DecodeOwnership(kind, labels)
	switch claim.State {
	case runtime.ClaimValid:
	case runtime.ClaimUnmanaged:
		return runtime.Ownership{}, WithHint(fmt.Errorf("%w: %s %s exists but is not managed by odooboat", ErrConflict, kind, name), "rename or remove it")
	case runtime.ClaimNewerSchema, runtime.ClaimRequiresUnknown:
		return runtime.Ownership{}, WithHint(fmt.Errorf("%w: %s %s was written by a newer odooboat and is read-only", ErrConflict, kind, name), "upgrade odooboat")
	default:
		return runtime.Ownership{}, fmt.Errorf("%w: %s %s has malformed odooboat labels and is never mutated: %v", ErrConflict, kind, name, claim.Err)
	}
	o := claim.Ownership
	if o.WorkspaceID != id.WorkspaceID || o.EnvironmentID != id.EnvironmentID || o.Role != role {
		return runtime.Ownership{}, fmt.Errorf("%w: %s %s belongs to another workspace or environment (workspace %s, environment %s, role %s)",
			ErrConflict, kind, name, o.WorkspaceID, o.EnvironmentID, o.Role)
	}
	return o, nil
}

// checkVolume verifies an existing volume is this environment's and, for
// postgres-data, that its cluster has the configured major version (ADR 0009
// §6). An absent fact is unknown, never compatible (ADR 0005 A2.4).
func checkVolume(v envspec.Volume, labels map[string]string, id envspec.Identity) error {
	ownership, err := owned(runtime.ResourceVolume, v.Name, labels, v.Role, id)
	if err != nil || v.Role != runtime.RolePostgresData {
		return err
	}
	switch {
	case ownership.PostgresMajor == 0:
		return fmt.Errorf("%w: volume %s records no PostgreSQL major version, so its cluster cannot be checked against PostgreSQL %d",
			ErrIncompatibleData, v.Name, v.PostgresMajor)
	case ownership.PostgresMajor != v.PostgresMajor:
		return WithHint(fmt.Errorf("%w: volume %s holds a PostgreSQL %d cluster and the environment uses PostgreSQL %d",
			ErrIncompatibleData, v.Name, ownership.PostgresMajor, v.PostgresMajor),
			fmt.Sprintf("set postgres back to %d, or migrate the data first (not supported yet)", ownership.PostgresMajor))
	}
	return nil
}

// guardData applies checkVolume to the existing data volumes before anything
// is pulled or built: an incompatible cluster must refuse up first.
func guardData(ctx context.Context, e lifecycleEngine, id envspec.Identity, postgresMajor int) error {
	for _, v := range []envspec.Volume{{Role: runtime.RolePostgresData, PostgresMajor: postgresMajor}, {Role: runtime.RoleOdooData}} {
		name, err := runtime.ResourceName(id.Project, id.Environment, v.Role, id.EnvironmentID)
		if err != nil {
			return err
		}
		v.Name = name
		info, err := e.volumes.InspectVolume(ctx, name)
		if errors.Is(err, runtime.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err := checkVolume(v, info.Labels, id); err != nil {
			return err
		}
	}
	return nil
}

// planUp computes the ordered actions bringing the observed resources to the
// desired ones (ADR 0009 §6). It refuses before any change when a name is
// held by a resource this environment does not own, or when existing data
// is incompatible.
func planUp(d envspec.Desired, o observed, id envspec.Identity) ([]step, error) {
	var steps []step
	network := step{kind: runtime.ResourceNetwork, role: runtime.RoleEnvironment, name: d.Network.Name, action: ActionKept}
	if o.network == nil {
		network.action, network.network = ActionCreated, &d.Network
	} else if _, err := owned(runtime.ResourceNetwork, d.Network.Name, o.network.Labels, runtime.RoleEnvironment, id); err != nil {
		return nil, err
	}
	steps = append(steps, network)

	for i := range d.Volumes {
		v := &d.Volumes[i]
		s := step{kind: runtime.ResourceVolume, role: v.Role, name: v.Name, action: ActionKept}
		existing := o.volumes[v.Name]
		if existing == nil {
			s.action, s.volume = ActionCreated, v
			steps = append(steps, s)
			continue
		}
		if err := checkVolume(*v, existing.Labels, id); err != nil {
			return nil, err
		}
		steps = append(steps, s)
	}

	for _, c := range d.Containers() {
		c := c
		s := step{kind: runtime.ResourceContainer, role: c.Role, name: c.Spec.Name, container: &c}
		existing := o.containers[c.Spec.Name]
		if existing == nil {
			s.action = ActionCreated
			steps = append(steps, s)
			continue
		}
		ownership, err := owned(runtime.ResourceContainer, c.Spec.Name, existing.Labels, c.Role, id)
		if err != nil {
			return nil, err
		}
		s.existing = existing.ID
		switch {
		// One that never started may lack its files: the copy failed, or the
		// process was killed before it. It holds no data.
		case ownership.Spec != c.Hash, existing.State == runtime.ContainerOther, existing.State == runtime.ContainerCreated:
			s.action = ActionReplaced
		case existing.State == runtime.ContainerRunning:
			s.action = ActionKept
		default:
			s.action = ActionStarted
		}
		steps = append(steps, s)
	}
	return steps, nil
}

// staleResources lists owned resources whose names are not desired anymore,
// such as those left by a renamed project. They are reported, never touched
// by up; down removes stale containers. up settles jobs itself.
func staleResources(ctx context.Context, e lifecycleEngine, d envspec.Desired, id envspec.Identity, jobs []leftoverJob) ([]ResourceReport, error) {
	filter := runtime.LabelFilter{runtime.LabelWorkspace: id.WorkspaceID, runtime.LabelEnvironment: id.EnvironmentID}
	desired := map[string]bool{d.Network.Name: true, d.Postgres.Spec.Name: true, d.Odoo.Spec.Name: true}
	for _, v := range d.Volumes {
		desired[v.Name] = true
	}
	for _, job := range jobs {
		desired[job.info.Name] = true
	}
	var stale []ResourceReport
	containers, err := e.containers.ListContainers(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, c := range containers {
		if !desired[c.Name] {
			stale = append(stale, ResourceReport{Kind: runtime.ResourceContainer, Name: c.Name})
		}
	}
	volumes, err := e.volumes.ListVolumes(ctx, filter)
	if err != nil {
		return nil, err
	}
	for _, v := range volumes {
		if !desired[v.Name] {
			stale = append(stale, ResourceReport{Kind: runtime.ResourceVolume, Name: v.Name})
		}
	}
	return stale, nil
}

func applyStep(ctx context.Context, e lifecycleEngine, s step) error {
	switch {
	case s.network != nil:
		_, err := e.networks.CreateNetwork(ctx, s.network.Name, s.network.Labels)
		return err
	case s.volume != nil:
		return e.volumes.CreateVolume(ctx, s.volume.Name, s.volume.Labels)
	case s.container == nil:
		return nil
	}
	switch s.action {
	case ActionKept:
		return nil
	case ActionStarted:
		return startContainer(ctx, e.containers, s.existing, s.container.Spec.Ports)
	case ActionReplaced:
		grace := odooStopGrace
		if s.role == runtime.RolePostgres {
			grace = postgresStopGrace
		}
		if err := e.containers.StopContainer(ctx, s.existing, grace); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return err
		}
		if err := e.containers.RemoveContainer(ctx, s.existing); err != nil && !errors.Is(err, runtime.ErrNotFound) {
			return err
		}
	}
	id, err := e.containers.CreateContainer(ctx, s.container.Spec)
	if err != nil {
		return err
	}
	if len(s.container.Files) > 0 {
		archive, err := envspec.Archive(s.container.Files)
		if err != nil {
			return err
		}
		if err := e.containers.CopyToContainer(ctx, id, s.container.Files[0].Dir, bytes.NewReader(archive)); err != nil {
			return err
		}
	}
	return startContainer(ctx, e.containers, id, s.container.Spec.Ports)
}

// checkHostPort refuses before any change when another odooboat environment
// runs a container published on port (ADR 0009 A1). A host process holding
// the port is found only when the engine refuses the start.
func checkHostPort(ctx context.Context, containers runtime.ContainerStore, id envspec.Identity, port int) error {
	if port == 0 {
		return nil
	}
	listed, err := containers.ListContainers(ctx, runtime.LabelFilter{runtime.LabelRole: string(runtime.RoleOdoo)})
	if err != nil {
		return err
	}
	for _, c := range listed {
		if c.State != runtime.ContainerRunning ||
			!slices.ContainsFunc(c.Ports, func(p runtime.PortBinding) bool { return p.HostPort == port }) {
			continue
		}
		o := runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels).Ownership
		if o.WorkspaceID == id.WorkspaceID && o.EnvironmentID == id.EnvironmentID {
			continue
		}
		holder := "container " + c.Name
		if o.DisplayEnvironment != "" {
			holder = fmt.Sprintf("environment %q of project %q", o.DisplayEnvironment, o.DisplayProject)
		}
		return WithHint(fmt.Errorf("%w: host port %d is used by %s", ErrConflict, port, holder),
			"run odooboat down for that environment, or set another httpPort")
	}
	return nil
}

// startContainer starts a container; when it publishes a fixed host port,
// a failure is hinted as that port being held, the usual cause. The
// engine's message, kept as is, says whether it is.
func startContainer(ctx context.Context, containers runtime.ContainerStore, id string, ports []runtime.PortBinding) error {
	err := containers.StartContainer(ctx, id)
	if err == nil || ctx.Err() != nil || errors.Is(err, runtime.ErrNotFound) {
		return err
	}
	for _, p := range ports {
		if p.HostPort != 0 {
			return WithHint(err, fmt.Sprintf("if host port %d is in use, free it or set another httpPort, then run odooboat up again", p.HostPort))
		}
	}
	return err
}

// readinessProbe is the command executed in a container to test readiness,
// with the time left to become ready. Odoo answers the first request once it
// has loaded the database, or failed to, which takes longer than the helper's
// own timeout on a large one.
func readinessProbe(role runtime.Role, left time.Duration) []string {
	if role == runtime.RolePostgres {
		// TCP, not the socket: during initialization the image runs a
		// temporary server listening on its socket only.
		return []string{"pg_isready", "-q", "-h", "127.0.0.1", "-p", strconv.Itoa(envspec.PostgresPort), "-U", envspec.SuperUser}
	}
	return []string{"python", "-I", envspec.HelperPath, "ready", "--url",
		"http://127.0.0.1:" + strconv.Itoa(envspec.HTTPPort) + "/web/health",
		"--timeout", strconv.Itoa(int(min(max(left, 5*time.Second), 30*time.Second).Seconds()))}
}

// answersWithError reads a failed probe's report: Odoo runs, and the page
// that only says so fails. It cannot load its database.
func answersWithError(report []byte) bool {
	var answer struct {
		Status int `json:"status"`
	}
	return json.Unmarshal(report, &answer) == nil && answer.Status == http.StatusInternalServerError
}

// waitReady polls the container's readiness probe until it succeeds, the
// container stops, Odoo keeps answering with errors, or the deadline passes
// (ADR 0009 §5, ADR 0013 A4).
// When it gives up, the container's last log lines are the wait step's
// output.
func waitReady(ctx context.Context, containers runtime.ContainerStore, c *envspec.Container, wait *stepRun) error {
	timeout := odooReadyTimeout
	if c.Role == runtime.RolePostgres {
		timeout = postgresReadyTimeout
	}
	deadline := time.Now().Add(timeout)
	var failingSince time.Time
	for {
		info, err := containers.InspectContainer(ctx, c.Spec.Name)
		if err != nil {
			return err
		}
		if info.State != runtime.ContainerRunning {
			return notReady(ctx, containers, info.ID, c.Role, wait, fmt.Sprintf("%s container %s stopped (state %s, exit code %d)",
				c.Role, c.Spec.Name, info.State, info.ExitCode))
		}
		var report bytes.Buffer
		result, err := containers.ExecContainer(ctx, info.ID, runtime.ExecRequest{
			Cmd: readinessProbe(c.Role, time.Until(deadline)), Stdout: &report})
		if err != nil {
			return err
		}
		if result.ExitCode == 0 {
			return nil
		}
		switch {
		case !answersWithError(report.Bytes()):
			failingSince = time.Time{}
		case failingSince.IsZero():
			failingSince = time.Now()
		case time.Since(failingSince) >= odooErrorGrace:
			return notReady(ctx, containers, info.ID, c.Role, wait, fmt.Sprintf("%s container %s runs, but answers every request with HTTP 500",
				c.Role, c.Spec.Name))
		}
		if time.Now().After(deadline) {
			return notReady(ctx, containers, info.ID, c.Role, wait, fmt.Sprintf("%s container %s was not ready after %s", c.Role, c.Spec.Name, timeout))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readyInterval):
		}
	}
}

// notReady reports the container's last log lines as output of the wait
// step; the error keeps the reason and points to the full log.
func notReady(ctx context.Context, containers runtime.ContainerStore, id string, role runtime.Role, wait *stepRun, reason string) error {
	var logs bytes.Buffer
	if err := containers.ContainerLogs(ctx, id, runtime.LogOptions{Tail: failureLogLines}, &logs, &logs); err != nil {
		return fmt.Errorf("%w: %s (logs unavailable: %v)", ErrNotReady, reason, err)
	}
	wait.output(StreamStdout, logs.Bytes())
	return WithHint(fmt.Errorf("%w: %s", ErrNotReady, reason), fmt.Sprintf("odooboat logs %s shows the full log", role))
}

// partial reports what was completed before a failure: nothing is rolled
// back, and the next up converges from what it observes (ADR 0001 §5).
// PartialError is a failure after some resources were already handled.
type PartialError struct {
	Err  error
	Done []ResourceReport
}

func (e *PartialError) Error() string {
	return e.Err.Error() + "\ncompleted before the failure: " + e.Completed()
}

func (e *PartialError) Unwrap() error { return e.Err }

// Completed lists the handled resources with their actions: "net created, db kept".
func (e *PartialError) Completed() string {
	parts := make([]string, len(e.Done))
	for i, r := range e.Done {
		parts[i] = r.Name + " " + string(r.Action)
	}
	return strings.Join(parts, ", ")
}

func partial(err error, done []ResourceReport) error {
	if len(done) == 0 {
		return err
	}
	err = &PartialError{Err: err, Done: done}
	if Hint(err) == "" {
		err = WithHint(err, "run odooboat up again once the cause is fixed")
	}
	return err
}

func joinInts(values []int) string {
	parts := make([]string, len(values))
	for i, v := range values {
		parts[i] = strconv.Itoa(v)
	}
	return strings.Join(parts, ", ")
}
