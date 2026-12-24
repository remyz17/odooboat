package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/remyz17/odooboat/internal/dataset/archive"
	"github.com/remyz17/odooboat/internal/envspec"
)

func (f *lifecycleFixture) export(ctx context.Context, name, file string, force bool) (ExportDatabaseResult, error) {
	return f.service.ExportDatabase(ctx, ExportDatabaseRequest{Selector: f.selector, Name: name, File: file, Force: force})
}

// leftovers lists the temporary export files in dir.
func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	var out []string
	for _, e := range entries {
		if strings.Contains(e.Name(), ".odooboat-") {
			out = append(out, e.Name())
		}
	}
	return out
}

func TestExportDatabase(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()

	t.Run("writes an Odoo zip", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
		fake.filestores["demo"] = true
		dir := t.TempDir()
		file := filepath.Join(dir, "demo.zip")
		result, err := f.export(context.Background(), "demo", file, false)
		if err != nil {
			t.Fatal(err)
		}
		d, err := archive.DetectDatabase(file)
		if err != nil || d.Format != archive.OdooZip || d.Manifest == nil || d.Manifest.MajorVersion != "18.0" {
			t.Fatalf("detect = %+v, %v", d, err)
		}
		z, _ := archive.OpenOdooZip(file)
		defer z.Close()
		r, _ := z.DumpSQL()
		dump, _ := io.ReadAll(r)
		r.Close()
		if !strings.Contains(string(dump), "-- dump of demo") {
			t.Errorf("dump = %q", dump)
		}
		var out bytes.Buffer
		if n, err := archive.WriteOdooZipFilestoreTar(&out, z.Filestore(), func(int64) {}, io.Discard); err != nil || n != 1 {
			t.Errorf("filestore round trip: %d, %v", n, err)
		}
		if result.Files != 1 || result.Series != "18.0" || result.Size <= 0 || result.File != file {
			t.Errorf("result = %+v", result)
		}
		if l := leftovers(t, dir); len(l) != 0 {
			t.Errorf("leftovers %v", l)
		}
	})

	t.Run("no filestore", func(t *testing.T) {
		f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
		file := filepath.Join(t.TempDir(), "demo.zip")
		result, err := f.export(context.Background(), "demo", file, false)
		if err != nil || result.Files != 0 {
			t.Fatalf("result %+v, err %v", result, err)
		}
		z, _ := archive.OpenOdooZip(file)
		defer z.Close()
		if len(z.Filestore()) != 0 {
			t.Error("filestore entries in an export without filestore")
		}
	})

	t.Run("existing file without force", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
		file := filepath.Join(t.TempDir(), "demo.zip")
		os.WriteFile(file, []byte("old"), 0o644)
		_, err := f.export(context.Background(), "demo", file, false)
		if !errors.Is(err, ErrConflict) || Hint(err) != "add --force to overwrite it" {
			t.Fatalf("err = %v (hint %q)", err, Hint(err))
		}
		if b, _ := os.ReadFile(file); string(b) != "old" || len(fake.calls) != 0 {
			t.Errorf("content %q, calls %q", b, fake.order())
		}
	})

	t.Run("file created during the export", func(t *testing.T) {
		for _, force := range []bool{false, true} {
			fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
			dir := t.TempDir()
			file := filepath.Join(dir, "demo.zip")
			fake.onScript = func(script string) {
				if script == "pg_dump" {
					os.WriteFile(file, []byte("theirs"), 0o644)
				}
			}
			_, err := f.export(context.Background(), "demo", file, force)
			b, _ := os.ReadFile(file)
			if l := leftovers(t, dir); len(l) != 0 {
				t.Errorf("force %v: leftovers %v", force, l)
			}
			if force {
				if err != nil || string(b) == "theirs" {
					t.Errorf("with force: err %v, content %q", err, b)
				}
			} else if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), "was created during the export") || string(b) != "theirs" {
				t.Errorf("without force: err %v, content %q", err, b)
			}
		}
	})

	t.Run("directory refused before anything runs", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes everywhere")
		}
		fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
		readOnly := filepath.Join(t.TempDir(), "ro")
		closed := filepath.Join(t.TempDir(), "closed")
		os.MkdirAll(readOnly, 0o755)
		os.MkdirAll(filepath.Join(closed, "in"), 0o755)
		os.Chmod(readOnly, 0o555)
		os.Chmod(closed, 0)
		t.Cleanup(func() { os.Chmod(readOnly, 0o755); os.Chmod(closed, 0o755) })
		for dir, want := range map[string]string{readOnly: "cannot be written", filepath.Join(closed, "in"): "permission denied",
			filepath.Join(readOnly, "none"): "does not exist"} {
			_, err := f.export(context.Background(), "demo", filepath.Join(dir, "demo.zip"), false)
			if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), dir) ||
				strings.Contains(err.Error(), ".odooboat-") || (want != "does not exist" && strings.Contains(err.Error(), "does not exist")) {
				t.Errorf("%s: err = %v, want %q", dir, err, want)
			}
		}
		if len(fake.calls) != 0 {
			t.Errorf("calls %q", fake.order())
		}
	})

	t.Run("force keeps the old content until done", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
		dir := t.TempDir()
		file := filepath.Join(dir, "demo.zip")
		os.WriteFile(file, []byte("old"), 0o644)
		fake.dumpFail = true
		if _, err := f.export(context.Background(), "demo", file, true); !errors.Is(err, ErrDatabase) {
			t.Fatalf("err = %v", err)
		}
		if b, _ := os.ReadFile(file); string(b) != "old" || len(leftovers(t, dir)) != 0 {
			t.Fatalf("content %q, leftovers %v", b, leftovers(t, dir))
		}
		fake.dumpFail = false
		if _, err := f.export(context.Background(), "demo", file, true); err != nil {
			t.Fatal(err)
		}
		if d, _ := archive.DetectDatabase(file); d.Format != archive.OdooZip {
			t.Errorf("not replaced: %s", d.Format)
		}
	})

	t.Run("failed dump or helper leaves nothing", func(t *testing.T) {
		for name, set := range map[string]func(*pgFake){"dump": func(p *pgFake) { p.dumpFail = true }, "manifest": func(p *pgFake) { p.manifestFail = true }} {
			fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
			set(fake)
			dir := t.TempDir()
			file := filepath.Join(dir, "demo.zip")
			if _, err := f.export(context.Background(), "demo", file, false); !errors.Is(err, ErrDatabase) {
				t.Errorf("%s: err = %v", name, err)
			}
			if _, err := os.Stat(file); err == nil || len(leftovers(t, dir)) != 0 {
				t.Errorf("%s: file or leftovers remain", name)
			}
		}
	})

	t.Run("file is a directory, or its directory is missing", func(t *testing.T) {
		dir := t.TempDir()
		for _, file := range []string{dir, filepath.Join(dir, "missing", "demo.zip")} {
			fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
			_, err := f.export(context.Background(), "demo", file, true)
			if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), filepath.Base(file)) && !strings.Contains(err.Error(), "missing") {
				t.Errorf("%s: err = %v", file, err)
			}
			if len(fake.calls) != 0 {
				t.Errorf("%s: calls %q", file, fake.order())
			}
		}
	})

	t.Run("database missing, not ready, or of another series", func(t *testing.T) {
		for name, tc := range map[string]struct {
			db    *fakeDatabase
			class error
		}{
			"missing":   {nil, ErrDatabase},
			"preparing": {&fakeDatabase{owner: envspec.StagingRole, allowConnections: true}, ErrDatabase},
			"17.0":      {odooDatabase("17.0.1.3"), ErrIncompatibleData},
		} {
			dbs := map[string]*fakeDatabase{}
			if tc.db != nil {
				dbs["demo"] = tc.db
			}
			f.databases(dbs)
			if _, err := f.export(context.Background(), "demo", filepath.Join(t.TempDir(), "demo.zip"), false); !errors.Is(err, tc.class) {
				t.Errorf("%s: err = %v", name, err)
			}
		}
	})
}

func TestExportDatabaseInterrupted(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
	ctx, cancel := context.WithCancel(context.Background())
	fake.onScript = func(s string) {
		if s == "pg_dump" {
			cancel()
		}
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "demo.zip")
	if _, err := f.export(ctx, "demo", file, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(file); err == nil || len(leftovers(t, dir)) != 0 {
		t.Fatal("file or leftovers remain")
	}
}

// Odoo writing the filestore during the export makes GNU tar exit 1; that
// is A4.1's documented cost, not a failure. Exit 2 stays fatal.
func TestExportDatabaseFilestoreChangedDuringTar(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
	fake.filestores["demo"], fake.tarExit = true, 1
	if _, err := f.export(context.Background(), "demo", filepath.Join(t.TempDir(), "demo.zip"), false); err != nil {
		t.Fatalf("tar exit 1: %v", err)
	}
	var tarCmd []string
	for _, c := range f.engine.sessionCalls {
		if c.req.Cmd[0] == "tar" {
			tarCmd = c.req.Cmd
		}
	}
	for _, flag := range []string{"--warning=no-file-changed", "--warning=no-file-removed", "--warning=no-file-shrank"} {
		if !slices.Contains(tarCmd, flag) {
			t.Errorf("tar %q lacks %s", tarCmd, flag)
		}
	}
	fake.tarExit = 2
	if _, err := f.export(context.Background(), "demo", filepath.Join(t.TempDir(), "demo.zip"), false); !errors.Is(err, ErrDatabase) {
		t.Fatalf("tar exit 2: %v", err)
	}
}

// The file gets the usual mode of a new file, or keeps an existing one's;
// a symlinked FILE has its target replaced, not the link.
func TestExportDatabaseFileMode(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")})
	dir := t.TempDir()

	fresh := filepath.Join(dir, "fresh.zip")
	if _, err := f.export(context.Background(), "demo", fresh, false); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(fresh); info.Mode().Perm()&0o044 == 0 {
		t.Errorf("new file mode %v is not readable by group and others", info.Mode().Perm())
	}

	shared := filepath.Join(dir, "shared.zip")
	os.WriteFile(shared, []byte("old"), 0o664)
	os.Chmod(shared, 0o664)
	if _, err := f.export(context.Background(), "demo", shared, true); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Stat(shared); info.Mode().Perm() != 0o664 {
		t.Errorf("--force changed the mode to %v", info.Mode().Perm())
	}

	target := filepath.Join(dir, "backups", "x.zip")
	os.MkdirAll(filepath.Dir(target), 0o755)
	os.WriteFile(target, []byte("old"), 0o644)
	link := filepath.Join(dir, "latest.zip")
	os.Symlink(target, link)
	if _, err := f.export(context.Background(), "demo", link, true); err != nil {
		t.Fatal(err)
	}
	if info, _ := os.Lstat(link); info.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink was replaced by a file")
	}
	if d, _ := archive.DetectDatabase(target); d.Format != archive.OdooZip {
		t.Errorf("the link's target was not replaced: %s", d.Format)
	}
}
