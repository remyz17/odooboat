package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// throwawayPrefix names the datasets of test runs (ADR 0012 §9).
const throwawayPrefix = "ob-test-"

// dropThrowawayTimeout bounds a drop that an interruption does not end.
const dropThrowawayTimeout = 60 * time.Second

// reservedName picks a name starting with prefix that is not in dbs.
func reservedName(prefix string, dbs []databaseInfo) (string, error) {
	for range 2 {
		b := make([]byte, 4)
		if _, err := rand.Read(b); err != nil {
			return "", err
		}
		name := prefix + hex.EncodeToString(b)
		if !slices.ContainsFunc(dbs, func(d databaseInfo) bool { return d.Name == name }) {
			return name, nil
		}
	}
	return "", fmt.Errorf("%w: no free name with prefix %q", ErrDatabase, prefix)
}

// createThrowaway creates dataset name for a test run, with base only. It
// stays owned by the staging role, so the running server neither lists it
// nor runs its crons (ADR 0014 §2). An interruption drops it.
func (s WorkspaceService) createThrowaway(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo,
	name string, demo bool, t *tracker) error {
	run, _, err := s.prepareDataset(ctx, b, pg, odoo, name, DatasetCreateOptions{Demo: demo}.withDefaults(), nil, t)
	if err == nil {
		run.finishAs(OutcomeDone)
		return nil
	}
	if ctx.Err() == nil {
		return err // prepareDataset cleaned up
	}
	if dropErr := b.dropThrowaway(ctx, pg, odoo, name, t); dropErr != nil {
		return fmt.Errorf("%w; %w", ctx.Err(), dropErr)
	}
	return ctx.Err()
}

// dropThrowaway removes dataset name, whatever happened to ctx.
func (b boundEnvironment) dropThrowaway(ctx context.Context, pg, odoo runtime.ContainerInfo, name string, t *tracker) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dropThrowawayTimeout)
	defer cancel()
	parts, err := b.datasetParts(ctx, pg, odoo, name)
	if err == nil {
		_, err = b.dropDataset(ctx, pg, odoo, name, parts, t, "")
	}
	if err != nil {
		return WithHint(fmt.Errorf("removing the throwaway database %q: %w", name, err), "run odooboat db drop "+name)
	}
	return nil
}

// keepThrowaway hands dataset name to Odoo instead of dropping it.
func (s WorkspaceService) keepThrowaway(ctx context.Context, b boundEnvironment, pg, odoo runtime.ContainerInfo, name string) error {
	if _, err := b.runSQL(ctx, pg, maintenanceDatabase, publishScript,
		map[string]string{"name": name, "owner": envspec.PostgresUser}); err != nil {
		return err
	}
	return b.writeRecord(ctx, odoo, name, datasetRecord{Schema: 1,
		Origin: recordOrigin{Kind: "throwaway", Time: time.Now().UTC()}, Odooboat: s.version, Series: b.cfg.OdooVersion})
}

// removeLeftoverThrowaways drops the datasets of test runs that died: under
// the lock, one still owned by the staging role has no run (ADR 0014 §2).
// A kept dataset belongs to Odoo and stays. So does a name that is no
// dataset's: code in a dataset can choose it, and it leads to a filestore.
func (b boundEnvironment) removeLeftoverThrowaways(ctx context.Context, pg, odoo runtime.ContainerInfo, t *tracker) error {
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return err
	}
	for _, d := range dbs {
		if !strings.HasPrefix(d.Name, throwawayPrefix) || d.Owner != envspec.StagingRole || !config.ValidDatabaseName(d.Name) {
			continue
		}
		parts, err := b.datasetParts(ctx, pg, odoo, d.Name)
		if err != nil {
			return err
		}
		if _, err := b.dropDataset(ctx, pg, odoo, d.Name, parts, t, ""); err != nil {
			return err
		}
	}
	return nil
}
