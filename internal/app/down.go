package app

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

type DownRequest struct {
	Selector Selector
	Wait     WaitOptions
	// Reporter receives a remove step per container and network; nil
	// discards them.
	Reporter Reporter
}

type DownResult struct {
	WorkspaceID   string           `yaml:"workspaceId" json:"workspaceId"`
	EnvironmentID string           `yaml:"environmentId" json:"environmentId"`
	Environment   string           `yaml:"environment" json:"environment"`
	Removed       []ResourceReport `yaml:"removed" json:"removed"`
	// Kept lists the volumes: down never removes data (ADR 0009 §7).
	Kept []ResourceReport `yaml:"kept" json:"kept"`
	// Skipped lists resources down refused to touch, with the reason.
	Skipped     []ResourceReport           `yaml:"skipped" json:"skipped"`
	Warnings    []string                   `yaml:"warnings" json:"warnings"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

// stopOrder stops Odoo before PostgreSQL, so Odoo never loses its database
// while serving.
var stopOrder = map[runtime.Role]int{runtime.RoleOdoo: 0, runtime.RoleJob: 1, runtime.RolePostgres: 2}

// Down stops and removes the environment's containers and network, keeping
// its volumes (ADR 0009 §7).
func (s WorkspaceService) Down(ctx context.Context, req DownRequest) (DownResult, error) {
	tracker := newTracker(req.Reporter)
	var result DownResult
	err := s.withEnvironment(ctx, req.Selector, OperationDown, req.Wait, req.Reporter, func(ctx context.Context, env LockedEnvironment) error {
		result.WorkspaceID, result.EnvironmentID, result.Environment, result.Preferences = env.WorkspaceID, env.Binding.ID, env.Name, env.Preferences
		stores, err := lifecycleStores(env, runtime.CapLabelsContainer, runtime.CapLabelsNetwork, runtime.CapLabelsVolume, runtime.CapLabelsFilter)
		if err != nil {
			return err
		}
		filter := runtime.LabelFilter{runtime.LabelWorkspace: env.WorkspaceID, runtime.LabelEnvironment: env.Binding.ID}
		claimOf := func(kind runtime.ResourceType, labels map[string]string) (runtime.Role, string) {
			claim := runtime.DecodeOwnership(kind, labels)
			switch {
			case claim.State == runtime.ClaimNewerSchema || claim.State == runtime.ClaimRequiresUnknown:
				return claim.Ownership.Role, "written by a newer odooboat; read-only"
			case claim.State != runtime.ClaimValid:
				return "", "odooboat labels are malformed; never mutated"
			case claim.Ownership.WorkspaceID != env.WorkspaceID || claim.Ownership.EnvironmentID != env.Binding.ID:
				return claim.Ownership.Role, "belongs to another environment"
			}
			return claim.Ownership.Role, ""
		}

		containers, err := stores.containers.ListContainers(ctx, filter)
		if err != nil {
			return err
		}
		type target struct {
			info runtime.ContainerInfo
			role runtime.Role
			// database is set on the job of a killed module operation.
			database string
		}
		var targets []target
		for _, c := range containers {
			role, reason := claimOf(runtime.ResourceContainer, c.Labels)
			if reason != "" {
				result.Skipped = append(result.Skipped, ResourceReport{Kind: runtime.ResourceContainer, Role: role, Name: c.Name, Reason: reason})
				continue
			}
			targets = append(targets, target{c, role, runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels).Ownership.Database})
		}
		sort.SliceStable(targets, func(i, j int) bool { return stopOrder[targets[i].role] < stopOrder[targets[j].role] })
		for _, t := range targets {
			grace := odooStopGrace
			if t.role == runtime.RolePostgres {
				grace = postgresStopGrace
			}
			run := tracker.start("", StepRemove, resourceSubject(runtime.ResourceContainer, t.info.Name, t.role))
			var err error
			if t.info.State == runtime.ContainerRunning {
				err = ignoreNotFound(stores.containers.StopContainer(ctx, t.info.ID, grace))
			}
			if err == nil && t.database != "" {
				// The next up will not know the database: reset it now. down
				// must still end when PostgreSQL cannot answer.
				if resetErr := resetBeforeDown(ctx, env, t.database, &result.Warnings); resetErr != nil && ctx.Err() == nil {
					result.Warnings = append(result.Warnings, fmt.Sprintf("database %q: a module operation was killed and its module states "+
						"could not be reset, so Odoo may finish the operation at its next start: %v", t.database, resetErr))
				}
				err = ctx.Err()
			}
			if err == nil {
				err = ignoreNotFound(stores.containers.RemoveContainer(ctx, t.info.ID))
			}
			run.finish(ctx, err)
			if err != nil {
				return partial(err, result.Removed)
			}
			result.Removed = append(result.Removed, ResourceReport{Kind: runtime.ResourceContainer, Role: t.role, Name: t.info.Name,
				Action: ActionOf(StepRemove, OutcomeDone)})
		}

		networks, err := stores.networks.ListNetworks(ctx, filter)
		if err != nil {
			return err
		}
		for _, n := range networks {
			role, reason := claimOf(runtime.ResourceNetwork, n.Labels)
			if reason != "" {
				result.Skipped = append(result.Skipped, ResourceReport{Kind: runtime.ResourceNetwork, Role: role, Name: n.Name, Reason: reason})
				continue
			}
			run := tracker.start("", StepRemove, resourceSubject(runtime.ResourceNetwork, n.Name, role))
			err := ignoreNotFound(stores.networks.RemoveNetwork(ctx, n.ID))
			run.finish(ctx, err)
			if err != nil {
				return partial(err, result.Removed)
			}
			result.Removed = append(result.Removed, ResourceReport{Kind: runtime.ResourceNetwork, Role: role, Name: n.Name,
				Action: ActionOf(StepRemove, OutcomeDone)})
		}

		volumes, err := stores.volumes.ListVolumes(ctx, filter)
		if err != nil {
			return err
		}
		for _, v := range volumes {
			role, _ := claimOf(runtime.ResourceVolume, v.Labels)
			result.Kept = append(result.Kept, ResourceReport{Kind: runtime.ResourceVolume, Role: role, Name: v.Name, Action: ActionKept})
		}
		return nil
	})
	return result, err
}

// resetBeforeDown resets the module states a killed job left in db.
func resetBeforeDown(ctx context.Context, env LockedEnvironment, db string, warnings *[]string) error {
	b, err := boundFromLocked(env)
	if err != nil {
		return err
	}
	pg, err := b.running(ctx, runtime.RolePostgres)
	if err != nil {
		return err
	}
	return b.resetAfterJob(ctx, pg, db, warnings)
}

// ignoreNotFound treats a resource that is already gone as removed.
func ignoreNotFound(err error) error {
	if errors.Is(err, runtime.ErrNotFound) {
		return nil
	}
	return err
}

type StatusRequest struct{ Selector Selector }

type StatusResult struct {
	Environment   string `yaml:"environment" json:"environment"`
	Bound         bool   `yaml:"bound" json:"bound"`
	EnvironmentID string `yaml:"environmentId,omitempty" json:"environmentId,omitempty"`
	// Running is true when both containers run.
	Running   bool             `yaml:"running" json:"running"`
	URL       string           `yaml:"url,omitempty" json:"url,omitempty"`
	Resources []ResourceReport `yaml:"resources" json:"resources"`
	// Orphans are resources of this workspace whose environment is not in
	// local state.
	Orphans     []ResourceReport           `yaml:"orphans" json:"orphans"`
	Warnings    []string                   `yaml:"warnings" json:"warnings"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

// Status observes the environment's resources without the lock and without
// changing anything (ADR 0009 §8).
func (s WorkspaceService) Status(ctx context.Context, req StatusRequest) (StatusResult, error) {
	o, err := s.observeBinding(req.Selector)
	if err != nil {
		return StatusResult{}, err
	}
	cfg := o.cfg
	result := StatusResult{Environment: cfg.EnvironmentName, Preferences: cfg.Preferences, Resources: []ResourceReport{}, Orphans: []ResourceReport{}}
	if cfg.Odoo.MasterPassword.IsZero() {
		result.Warnings = append(result.Warnings, "no masterPassword is configured: Odoo's database manager uses its default master password")
	}
	if !o.bound {
		return result, nil
	}
	binding := o.binding
	result.Bound, result.EnvironmentID = true, binding.ID

	engine, err := s.connectBinding(ctx, o)
	if err != nil {
		return result, err
	}
	defer engine.Close()
	stores, err := lifecycleStores(LockedEnvironment{Engine: engine, Binding: binding}, runtime.CapLabelsFilter)
	if err != nil {
		return result, err
	}

	workspaceID := o.workspaceID
	known := map[string]bool{}
	for _, b := range o.state.Environments {
		known[b.ID] = true
	}
	running := map[runtime.Role]bool{}
	report := func(kind runtime.ResourceType, name, state string, labels map[string]string) {
		claim := runtime.DecodeOwnership(kind, labels)
		r := ResourceReport{Kind: kind, Role: claim.Ownership.Role, Name: name, State: state}
		if claim.State != runtime.ClaimValid {
			r.Reason = "claim " + string(claim.State)
		}
		switch {
		case claim.Ownership.EnvironmentID == binding.ID:
			result.Resources = append(result.Resources, r)
		case !known[claim.Ownership.EnvironmentID]:
			result.Orphans = append(result.Orphans, r)
		}
	}
	filter := runtime.LabelFilter{runtime.LabelWorkspace: workspaceID}
	containers, err := stores.containers.ListContainers(ctx, filter)
	if err != nil {
		return result, err
	}
	for _, c := range containers {
		state := string(c.State)
		if c.State == runtime.ContainerExited {
			state += " (" + strconv.Itoa(c.ExitCode) + ")"
		}
		report(runtime.ResourceContainer, c.Name, state, c.Labels)
		claim := runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels)
		if claim.State == runtime.ClaimValid && claim.Ownership.EnvironmentID == binding.ID && c.State == runtime.ContainerRunning {
			running[claim.Ownership.Role] = true
			if claim.Ownership.Role == runtime.RoleOdoo {
				for _, p := range c.Ports {
					if p.ContainerPort == envspec.HTTPPort {
						result.URL = "http://" + envspec.HostAddress + ":" + strconv.Itoa(p.HostPort)
					}
				}
			}
		}
	}
	networks, err := stores.networks.ListNetworks(ctx, filter)
	if err != nil {
		return result, err
	}
	for _, n := range networks {
		report(runtime.ResourceNetwork, n.Name, "", n.Labels)
	}
	volumes, err := stores.volumes.ListVolumes(ctx, filter)
	if err != nil {
		return result, err
	}
	for _, v := range volumes {
		report(runtime.ResourceVolume, v.Name, "", v.Labels)
	}
	result.Running = running[runtime.RoleOdoo] && running[runtime.RolePostgres]
	return result, nil
}
