package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/remyz17/odooboat/internal/config"
	"github.com/remyz17/odooboat/internal/dataset/archive"
	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

type ExportDatabaseRequest struct {
	Selector Selector
	Name     string
	// File is the zip to write, absolute; Force replaces an existing one.
	File     string
	Force    bool
	Reporter Reporter
}

type ExportDatabaseResult struct {
	Environment string                     `yaml:"environment" json:"environment"`
	Name        string                     `yaml:"name" json:"name"`
	File        string                     `yaml:"file" json:"file"`
	Series      string                     `yaml:"series" json:"series"`
	Size        int64                      `yaml:"size" json:"size"`
	Files       int                        `yaml:"files" json:"files"`
	Preferences config.ResolvedPreferences `yaml:"-" json:"-"`
}

type manifestReport struct {
	Protocol int             `json:"protocol"`
	OK       bool            `json:"ok"`
	Manifest json.RawMessage `json:"manifest"`
	Problems []string        `json:"problems"`
}

// ExportDatabase writes a dataset as an Odoo zip (ADR 0012 §12, A4.1). It
// changes nothing, so it takes no lock and does not quiesce: pg_dump's
// snapshot, then the filestore, as Odoo's own backup does. FILE appears
// only once complete.
func (s WorkspaceService) ExportDatabase(ctx context.Context, req ExportDatabaseRequest) (result ExportDatabaseResult, err error) {
	result = ExportDatabaseResult{Name: req.Name, File: req.File}
	// An existing FILE that is a symlink has its target replaced, not the
	// link: the rename below would not follow it.
	target := req.File
	if info, err := os.Lstat(req.File); err == nil && info.Mode()&os.ModeSymlink != 0 {
		resolved, err := filepath.EvalSymlinks(req.File)
		if err != nil {
			return result, fmt.Errorf("%w: resolving %s: %w", ErrDatabase, req.File, err)
		}
		target = resolved
	}
	// The file gets the usual mode of a new file, or keeps the one it
	// replaces.
	mode := os.FileMode(0o644)
	dir := filepath.Dir(target)
	if info, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) || err == nil && !info.IsDir() {
		return result, fmt.Errorf("%w: directory %s does not exist", ErrDatabase, dir)
	} else if err != nil {
		return result, fmt.Errorf("%w: directory %s: %w", ErrDatabase, dir, withoutPath(err))
	}
	if info, err := os.Stat(target); err == nil {
		if info.IsDir() {
			return result, fmt.Errorf("%w: %s is a directory", ErrDatabase, req.File)
		}
		if !req.Force {
			return result, WithHint(fmt.Errorf("%w: %s already exists", ErrConflict, req.File), "add --force to overwrite it")
		}
		mode = info.Mode().Perm()
	}
	// Created first: a directory that cannot be written fails before any work.
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(target)+".odooboat-*")
	if err != nil {
		return result, fmt.Errorf("%w: directory %s cannot be written: %w", ErrDatabase, dir, withoutPath(err))
	}
	defer func() {
		tmp.Close()
		os.Remove(tmp.Name()) // gone already after a success
	}()

	b, release, err := s.connectBound(ctx, req.Selector)
	if err != nil {
		return result, err
	}
	defer release()
	result.Environment, result.Preferences = b.cfg.EnvironmentName, b.cfg.Preferences
	pg, err := b.running(ctx, runtime.RolePostgres)
	if err != nil {
		return result, err
	}
	odoo, err := b.running(ctx, runtime.RoleOdoo)
	if err != nil {
		return result, err
	}
	dbs, err := b.listDatabases(ctx, pg)
	if err != nil {
		return result, err
	}
	i := slices.IndexFunc(dbs, func(d databaseInfo) bool { return d.Name == req.Name })
	switch {
	case i < 0:
		return result, WithHint(fmt.Errorf("%w: database %q does not exist", ErrDatabase, req.Name), "odooboat db list")
	case datasetState(dbs[i]) != DatasetReady:
		return result, WithHint(fmt.Errorf("%w: database %q is %s; only a ready database can be exported",
			ErrDatabase, req.Name, datasetState(dbs[i])), "odooboat db list")
	}
	if err := b.checkSeries(ctx, req.Name); err != nil {
		return result, err
	}
	result.Series = b.cfg.OdooVersion

	run := newTracker(req.Reporter).start("", StepExport, Subject{Kind: ResourceDatabase, Name: req.Name})
	defer func() { run.finish(ctx, err) }()

	// The manifest runs Odoo's code: a broken helper fails before the dump.
	manifest, err := b.readManifest(ctx, odoo, req.Name)
	if err != nil {
		return result, err
	}

	z := archive.NewOdooZipWriter(tmp)
	dump, err := z.Dump()
	if err != nil {
		return result, err
	}
	err = run.phase(ctx, StepDump, ResourceDatabase, req.Name, func(m *meter) error {
		stderr := &lastLines{max: 50}
		exit, err := b.runRemote(ctx, pg, runtime.ExecRequest{
			Cmd: []string{"pg_dump", "-U", envspec.PostgresUser, "--no-owner", "-d", connectTo(req.Name)}, User: postgresSystemUser,
			Stdout: io.MultiWriter(dump, m), Stderr: stderr})
		if err != nil {
			return err
		}
		if exit != 0 {
			return fmt.Errorf("%w: pg_dump exited %d: %s", ErrDatabase, exit, stderr.String())
		}
		return nil
	})
	if err != nil {
		return result, err
	}
	has, err := b.pathExists(ctx, odoo, filestorePath(req.Name))
	if err != nil {
		return result, err
	}
	if has {
		err := run.phase(ctx, StepCopy, ResourceFilestore, req.Name, func(m *meter) (err error) {
			result.Files, err = b.streamFilestore(ctx, odoo, req.Name, z, m)
			return err
		})
		if err != nil {
			return result, err
		}
	}
	if err := z.Manifest(manifest); err != nil {
		return result, err
	}
	if err := z.Close(); err != nil {
		return result, err
	}
	if err := tmp.Chmod(mode); err != nil {
		return result, err
	}
	if err := tmp.Sync(); err != nil {
		return result, err
	}
	if err := tmp.Close(); err != nil {
		return result, err
	}
	if err := placeFile(tmp.Name(), target, req.Force); errors.Is(err, fs.ErrExist) {
		return result, WithHint(fmt.Errorf("%w: %s was created during the export, which was discarded", ErrConflict, req.File),
			"export to another file, or add --force to overwrite it")
	} else if err != nil {
		return result, fmt.Errorf("%w: %w", ErrDatabase, err)
	}
	if info, err := os.Stat(target); err == nil {
		result.Size = info.Size()
	}
	return result, nil
}

// placeFile gives the finished file tmp the name target. Unless replace is
// set, it never replaces a file, even one created a moment ago: a hard link
// fails when its name exists. A file system without hard links gets a check
// just before the rename.
func placeFile(tmp, target string, replace bool) error {
	if !replace {
		err := os.Link(tmp, target)
		if err == nil || errors.Is(err, fs.ErrExist) {
			return err
		}
		if _, err := os.Lstat(target); err == nil {
			return fs.ErrExist
		}
	}
	return os.Rename(tmp, target)
}

// withoutPath drops the path of a file error whose message names it already.
func withoutPath(err error) error {
	if pe := (*fs.PathError)(nil); errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// readManifest asks the helper for Odoo's manifest of database name.
func (b boundEnvironment) readManifest(ctx context.Context, odoo runtime.ContainerInfo, name string) ([]byte, error) {
	stdout, log, exit, err := b.runHelperSession(ctx, odoo,
		[]string{"manifest", "--config", path.Join(envspec.RunDir, envspec.ConfFile), "--db", name}, nil)
	if err != nil {
		return nil, err
	}
	var report manifestReport
	if json.Unmarshal(bytes.TrimSpace(stdout), &report) != nil || report.Protocol != helperProtocol {
		return nil, fmt.Errorf("%w: reading the manifest of %q failed: helper exited %d without a report: %s", ErrDatabase, name, exit, log)
	}
	if !report.OK || exit != 0 || len(report.Manifest) == 0 {
		return nil, fmt.Errorf("%w: reading the manifest of %q failed: %s", ErrDatabase, name, strings.Join(report.Problems, "; "))
	}
	return json.MarshalIndent(json.RawMessage(report.Manifest), "", "    ")
}

// streamFilestore writes database name's filestore into z, from a tar
// produced in the odoo container, whose bytes m counts. An error of the zip side wins over the
// exit code it causes.
func (b boundEnvironment) streamFilestore(ctx context.Context, odoo runtime.ContainerInfo, name string, z *archive.OdooZipWriter, m *meter) (int, error) {
	pr, pw := io.Pipe()
	type outcome struct {
		files int
		err   error
	}
	consumed := make(chan outcome, 1)
	go func() {
		files, err := z.AddFilestoreTar(pr)
		if err == nil {
			// Drain what tar may still write after its end-of-archive.
			_, err = io.Copy(io.Discard, pr)
		}
		pr.CloseWithError(err)
		consumed <- outcome{files, err}
	}()
	stderr := &lastLines{max: 50}
	exit, err := b.runRemote(ctx, odoo, runtime.ExecRequest{
		Cmd: []string{"tar", "--warning=no-file-changed", "--warning=no-file-removed", "--warning=no-file-shrank",
			"-c", "-C", filestorePath(name), "."}, Stdout: io.MultiWriter(pw, m), Stderr: stderr})
	pw.CloseWithError(err)
	got := <-consumed
	if err != nil {
		return got.files, err
	}
	if got.err != nil && !errors.Is(got.err, io.ErrClosedPipe) {
		return got.files, fmt.Errorf("%w: %w", ErrDatabase, got.err)
	}
	// GNU tar exits 1 when a file changed, grew or vanished while it was
	// read: Odoo kept working during the export, which A4.1 accepts.
	if exit > 1 {
		return got.files, fmt.Errorf("%w: tar exited %d: %s", ErrDatabase, exit, stderr.String())
	}
	return got.files, nil
}
