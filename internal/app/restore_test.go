package app

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

const testDump = "-- dump\n\\restrict K\nSET a;\n\\unrestrict K\n"

// odooZipFile writes an Odoo zip: dump.sql, filestore entries, manifest.
func odooZipFile(t *testing.T, major string, filestore map[string]string) string {
	t.Helper()
	return odooZipOf(t, testDump, major, filestore)
}

func odooZipOf(t *testing.T, dump, major string, filestore map[string]string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "backup.zip")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	w := zip.NewWriter(f)
	add := func(name, content string) {
		e, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		io.WriteString(e, content)
	}
	add("dump.sql", dump)
	for name, content := range filestore {
		add("filestore/"+name, content)
	}
	add("manifest.json", `{"major_version": "`+major+`"}`)
	w.Close()
	f.Close()
	return path
}

func customDump(t *testing.T, minor byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "demo.dump")
	if err := os.WriteFile(path, append([]byte{'P', 'G', 'D', 'M', 'P', 1, minor, 0}, []byte("payload")...), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func tarGzFilestore(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	w := tar.NewWriter(gz)
	w.WriteHeader(&tar.Header{Name: "fs/aa/x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
	w.Write([]byte("1"))
	w.Close()
	gz.Close()
	path := filepath.Join(t.TempDir(), "fs.tar.gz")
	os.WriteFile(path, buf.Bytes(), 0o644)
	return path
}

func (f *lifecycleFixture) restore(ctx context.Context, req RestoreDatabaseRequest) (RestoreDatabaseResult, error) {
	req.Selector, req.Wait = f.selector, WaitOptions{Policy: WaitFailFast}
	return f.service.RestoreDatabase(ctx, req)
}

func tmpDatabases(p *pgFake) []string {
	var out []string
	for name := range p.dbs {
		if strings.HasPrefix(name, "ob-restore-") {
			out = append(out, name)
		}
	}
	return out
}

func yes(context.Context, string) (bool, error) { return true, nil }
func no(context.Context, string) (bool, error)  { return false, nil }

func TestRestoreDatabase(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()

	t.Run("odoo zip into a new name", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		zipPath := odooZipFile(t, "18.0", map[string]string{"aa/x": "1"})
		result, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: zipPath})
		if err != nil {
			t.Fatal(err)
		}
		var tmp, load string
		for db, body := range fake.loads {
			tmp, load = db, body
		}
		first, rest, _ := strings.Cut(load, "\n")
		if !regexp.MustCompile(`^\\restrict [0-9a-f]{32}$`).MatchString(first) || strings.Contains(rest, `\restrict K`) ||
			strings.Contains(rest, `\unrestrict K`) || !strings.Contains(rest, "SET a;") {
			t.Errorf("load = %q", load)
		}
		if names := fake.extracted[tmp]; !slices.Contains(names, "aa/x") {
			t.Errorf("extracted = %v", fake.extracted)
		}
		if !slices.Equal(fake.adaptRequests, []adaptCall{{db: tmp, neutralize: true, reset: true}}) {
			t.Errorf("adapt = %+v", fake.adaptRequests)
		}
		if d := fake.dbs["prod"]; d == nil || d.owner != envspec.PostgresUser || len(tmpDatabases(fake)) != 0 {
			t.Errorf("prod = %+v, tmp left %v", d, tmpDatabases(fake))
		}
		if !fake.filestores["prod"] || fake.filestores[tmp] {
			t.Errorf("filestores = %v", fake.filestores)
		}
		var record struct {
			Origin      struct{ Kind, Source string }
			Formats     []string
			Neutralized *struct{}
		}
		if err := json.Unmarshal([]byte(fake.recordContent["prod"]), &record); err != nil {
			t.Fatal(err)
		}
		if record.Origin.Kind != "restored" || record.Origin.Source != "backup.zip" ||
			!slices.Equal(record.Formats, []string{"odoo-zip"}) || record.Neutralized == nil {
			t.Errorf("record = %s", fake.recordContent["prod"])
		}
		if result.Identity != "new" || !result.Neutralized || !result.Filestore || result.Replaced || result.Series != "18.0" {
			t.Errorf("result = %+v", result)
		}
	})

	t.Run("custom dump with a tar.gz filestore", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fs := tarGzFilestore(t)
		result, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15), Filestore: fs})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(fake.order(), "pg_restore") {
			t.Errorf("calls = %q", fake.order())
		}
		var record struct{ Formats []string }
		json.Unmarshal([]byte(fake.recordContent["prod"]), &record)
		if !slices.Equal(record.Formats, []string{"pg-custom", "tar.gz"}) || !strings.Contains(fake.recordContent["prod"], `"demo.dump + fs.tar.gz"`) {
			t.Errorf("record = %s", fake.recordContent["prod"])
		}
		if !result.Filestore || !slices.Equal(result.Formats, []string{"pg-custom", "tar.gz"}) {
			t.Errorf("result = %+v", result)
		}
	})

	t.Run("custom dump without a filestore", func(t *testing.T) {
		f.databases(map[string]*fakeDatabase{})
		result, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15)})
		if err != nil || result.Filestore {
			t.Fatalf("result %+v, err %v", result, err)
		}
	})

	t.Run("no neutralize, keep identity", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		result, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15),
			NoNeutralize: true, KeepIdentity: true})
		if err != nil {
			t.Fatal(err)
		}
		if len(fake.adaptRequests) != 0 || result.Identity != "kept" || result.Neutralized {
			t.Errorf("adapt %+v, result %+v", fake.adaptRequests, result)
		}

		fake = f.databases(map[string]*fakeDatabase{})
		fake.onScript = func(script string) {
			if script == seriesScript { // the load is done
				for _, d := range fake.dbs {
					d.neutralized = true
				}
			}
		}
		result, err = f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15),
			NoNeutralize: true, KeepIdentity: true})
		if err != nil || !result.Neutralized || len(fake.adaptRequests) != 0 {
			t.Errorf("a backup already neutralized: adapt %+v, result %+v, err %v", fake.adaptRequests, result, err)
		}
	})

	t.Run("existing name without replace", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("18.0.1.3")})
		_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15)})
		if !errors.Is(err, ErrConflict) || Hint(err) != "add --replace to overwrite it" || len(tmpDatabases(fake)) != 0 {
			t.Fatalf("err = %v (hint %q)", err, Hint(err))
		}
	})

	t.Run("replace not confirmed", func(t *testing.T) {
		for name, confirm := range map[string]func(context.Context, string) (bool, error){"nil": nil, "declined": no} {
			fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("18.0.1.3")})
			_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15), Replace: true, Confirm: confirm})
			if !errors.Is(err, ErrNotConfirmed) || fake.dbs["prod"] == nil || len(tmpDatabases(fake)) != 0 || len(fake.loads) != 0 {
				t.Errorf("%s: err = %v", name, err)
			}
		}
	})

	t.Run("replace confirmed", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("17.0.1.3")})
		var question string
		confirm := func(_ context.Context, q string) (bool, error) { question = q; return true, nil }
		result, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15), Replace: true, Confirm: confirm})
		if err != nil {
			t.Fatal(err)
		}
		if question != `Replace database "prod" with the content of demo.dump?` || !result.Replaced ||
			*fake.dbs["prod"].latestVersion != "18.0.1.3" || len(tmpDatabases(fake)) != 0 {
			t.Errorf("question %q, result %+v, prod %+v", question, result, fake.dbs["prod"])
		}
	})

	t.Run("load failure drops the temporary database", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("18.0.1.3")})
		fake.loadFail = true
		_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15), Replace: true, Confirm: yes})
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("err = %v", err)
		}
		if len(tmpDatabases(fake)) != 0 || fake.dbs["prod"] == nil {
			t.Errorf("tmp %v, prod %v", tmpDatabases(fake), fake.dbs["prod"])
		}
	})

	t.Run("restored database is not Odoo, or of another series", func(t *testing.T) {
		for _, v := range []string{"none", "17.0.1.3"} {
			fake := f.databases(map[string]*fakeDatabase{})
			fake.restoredVersion = v
			_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15)})
			if !errors.Is(err, ErrIncompatibleData) || len(tmpDatabases(fake)) != 0 || fake.dbs["prod"] != nil {
				t.Errorf("%s: err = %v, tmp %v", v, err, tmpDatabases(fake))
			}
		}
	})

	t.Run("adapt problems drop the temporary database", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.adaptProblems = []string{"database.uuid did not change"}
		_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15)})
		if !errors.Is(err, ErrDatabase) || len(tmpDatabases(fake)) != 0 || fake.dbs["prod"] != nil {
			t.Fatalf("err = %v, tmp %v", err, tmpDatabases(fake))
		}
	})

	t.Run("refused before any change", func(t *testing.T) {
		plain := filepath.Join(t.TempDir(), "a.sql")
		os.WriteFile(plain, []byte("SET a;\n"), 0o644)
		badFs := filepath.Join(t.TempDir(), "bad.zip")
		{
			out, _ := os.Create(badFs)
			w := zip.NewWriter(out)
			e, _ := w.Create("../x")
			io.WriteString(e, "x")
			w.Close()
			out.Close()
		}
		for name, tc := range map[string]struct {
			req   RestoreDatabaseRequest
			class error
			want  string
		}{
			"filestore with an odoo zip": {RestoreDatabaseRequest{File: odooZipFile(t, "18.0", nil), Filestore: tarGzFilestore(t)}, ErrDatabase, "--filestore"},
			"manifest of 17.0":           {RestoreDatabaseRequest{File: odooZipFile(t, "17.0", nil)}, ErrIncompatibleData, "17.0"},
			"newer custom archive":       {RestoreDatabaseRequest{File: customDump(t, 16)}, ErrDatabase, "1.16"},
			"plain SQL":                  {RestoreDatabaseRequest{File: plain}, ErrDatabase, "is not supported yet"},
			"unsafe filestore":           {RestoreDatabaseRequest{File: customDump(t, 15), Filestore: badFs}, ErrDatabase, "../x"},
			"odoo zip with unsafe entry": {RestoreDatabaseRequest{File: odooZipFile(t, "18.0", map[string]string{"../x": "x"})}, ErrDatabase, "../x"},
		} {
			fake := f.databases(map[string]*fakeDatabase{})
			tc.req.Name = "prod"
			_, err := f.restore(context.Background(), tc.req)
			if !errors.Is(err, tc.class) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s: err = %v", name, err)
			}
			if len(fake.calls) != 0 {
				t.Errorf("%s: calls %q", name, fake.order())
			}
		}
		if _, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 16)}); !strings.Contains(err.Error(), "1.15") {
			t.Errorf("newer archive message %q", err)
		}
	})

	t.Run("rename failure keeps the data", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.failOn = "RENAME"
		_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15)})
		tmp := tmpDatabases(fake)
		if err == nil || len(tmp) != 1 || !strings.Contains(Hint(err), tmp[0]) {
			t.Fatalf("err = %v (hint %q), tmp %v", err, Hint(err), tmp)
		}
	})
}

// Odoo's indexes call unaccent(text), which PostgreSQL accepts only once it
// is immutable. Odoo alters it at creation, and no dump keeps that.
func TestRestorePreparesUnaccent(t *testing.T) {
	const create = "CREATE EXTENSION IF NOT EXISTS unaccent WITH SCHEMA public;\n"
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	for name, tc := range map[string]struct {
		file    string
		preData string
		want    bool
	}{
		"odoo zip with it":       {file: odooZipOf(t, create+testDump, "18.0", nil), want: true},
		"odoo zip without it":    {file: odooZipFile(t, "18.0", nil)},
		"custom dump with it":    {file: customDump(t, 15), preData: create, want: true},
		"custom dump without it": {file: customDump(t, 15), preData: "SET a;\n"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := f.databases(map[string]*fakeDatabase{})
			fake.preData = tc.preData
			if _, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: tc.file}); err != nil {
				t.Fatal(err)
			}
			prepared, loaded := -1, -1
			for i, c := range fake.calls {
				switch {
				case strings.Contains(c.script, "ALTER FUNCTION public.unaccent(text) IMMUTABLE"):
					prepared = i
					if !strings.HasPrefix(c.db, "ob-restore-") || c.role != envspec.SuperUser {
						t.Errorf("prepared in %q as %q", c.db, c.role)
					}
				case c.script == "pg_restore" || strings.HasPrefix(c.script, "\\restrict "):
					loaded = i
				}
			}
			if (prepared >= 0) != tc.want || loaded < 0 || prepared > loaded {
				t.Errorf("prepared at %d, loaded at %d, want prepared %v", prepared, loaded, tc.want)
			}
		})
	}

	t.Run("an unreadable custom dump changes nothing", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.preDataFail = true
		_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15)})
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "injected") || len(tmpDatabases(fake)) != 0 || len(fake.loads) != 0 {
			t.Fatalf("err = %v, tmp %v", err, tmpDatabases(fake))
		}
	})
}

func TestRestoreDatabaseInterrupted(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{})
	ctx, cancel := context.WithCancel(context.Background())
	fake.onScript = func(script string) {
		if script == "pg_restore" {
			cancel()
		}
	}
	_, err := f.restore(ctx, RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15)})
	tmp := tmpDatabases(fake)
	if !errors.Is(err, context.Canceled) || len(tmp) != 1 || Hint(err) != "run odooboat db drop "+tmp[0]+" to remove it" {
		t.Fatalf("err = %v (hint %q), tmp %v", err, Hint(err), tmp)
	}
	fake.onScript = nil
	if roles := restoreRoles(fake); !slices.Equal(roles, tmp) {
		t.Fatalf("roles left = %v", roles)
	}
	if _, err := f.service.DropDatabase(context.Background(), DropDatabaseRequest{Selector: f.selector, Name: tmp[0],
		Wait: WaitOptions{Policy: WaitFailFast}, Confirm: yes}); err != nil {
		t.Fatal(err)
	}
	if len(tmpDatabases(fake)) != 0 || len(restoreRoles(fake)) != 0 {
		t.Errorf("after db drop: databases %v, roles %v", tmpDatabases(fake), restoreRoles(fake))
	}
}

// A filestore or record left by an earlier failed drop must not be taken
// for the restored dataset's.
func TestRestoreClearsStaleParts(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	for name, req := range map[string]RestoreDatabaseRequest{
		"with a filestore":    {File: odooZipFile(t, "18.0", map[string]string{"aa/x": "1"})},
		"without a filestore": {File: customDump(t, 15)},
	} {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.filestores["prod"], fake.records["prod"] = true, true
		fake.recordContent["prod"] = `{"stale": true}`
		req.Name = "prod"
		result, err := f.restore(context.Background(), req)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if strings.Contains(fake.recordContent["prod"], "stale") {
			t.Errorf("%s: stale record kept", name)
		}
		if fake.filestores["prod"] != result.Filestore {
			t.Errorf("%s: filestore present %v, result says %v", name, fake.filestores["prod"], result.Filestore)
		}
	}
}

// A failure after the old dataset is dropped says so.
func TestRestoreReplaceFailureSaysWhatCompleted(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("17.0.1.3")})
	fake.filestores["prod"] = true
	fake.failOn = "RENAME"
	_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15), Replace: true, Confirm: yes})
	var partialErr *PartialError
	if !errors.As(err, &partialErr) || !strings.Contains(partialErr.Completed(), "database") {
		t.Fatalf("err = %v, want a partial error naming the removed database", err)
	}
	tmp := tmpDatabases(fake)
	if !strings.Contains(err.Error(), `database "prod" was removed`) || len(tmp) != 1 || !strings.Contains(Hint(err), tmp[0]) {
		t.Fatalf("err = %v (hint %q), tmp %v", err, Hint(err), tmp)
	}
}

// Only a superuser may create most extensions: such a backup is refused
// before the question and before any change (ADR 0015 §3).
func TestRestoreRefusesExtension(t *testing.T) {
	const statements = "CREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;\nCREATE EXTENSION IF NOT EXISTS pg_stat_statements WITH SCHEMA public;\n"
	const both = statements + "CREATE EXTENSION IF NOT EXISTS postgis WITH SCHEMA public;\n"
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	for name, tc := range map[string]struct{ file, preData, want string }{
		"odoo zip":    {odooZipOf(t, statements+testDump, "18.0", nil), "", "needs the PostgreSQL extension pg_stat_statements, which only a superuser can create"},
		"custom dump": {customDump(t, 15), statements, "needs the PostgreSQL extension pg_stat_statements, which only a superuser can create"},
		"several":     {customDump(t, 15), both, "needs the PostgreSQL extensions pg_stat_statements, postgis, which only a superuser can create"},
	} {
		t.Run(name, func(t *testing.T) {
			fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("18.0.1.3")})
			fake.preData = tc.preData
			asked, created := false, false
			fake.onScript = func(script string) { created = created || strings.Contains(script, "CREATE DATABASE") }
			_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: tc.file, Replace: true,
				Confirm: func(context.Context, string) (bool, error) { asked = true; return true, nil }})
			if !errors.Is(err, ErrIncompatibleData) || !strings.Contains(err.Error(), tc.want) ||
				Hint(err) != "drop it from the source database, if nothing uses it, then make the backup again" {
				t.Fatalf("err = %v (hint %q)", err, Hint(err))
			}
			if asked || created || fake.dbs["prod"] == nil || len(fake.dbs) != 1 {
				t.Errorf("asked %v, created %v, databases %v", asked, created, fake.dbs)
			}
		})
	}
}

// restoreRoles are the loader roles left in the cluster.
func restoreRoles(p *pgFake) []string {
	var out []string
	for role := range p.roles {
		if strings.HasPrefix(role, "ob-restore-") {
			out = append(out, role)
		}
	}
	return out
}

// The backup is loaded by a role made for it, whose objects Odoo's role
// takes over; the superuser is not in the database once it is loaded, which
// pgFake checks (ADR 0015 §3).
func TestRestoreLoader(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	for name, file := range map[string]string{
		"odoo zip":    odooZipFile(t, "18.0", map[string]string{"aa/x": "1"}),
		"custom dump": customDump(t, 15),
	} {
		t.Run(name, func(t *testing.T) {
			fake := f.databases(map[string]*fakeDatabase{})
			var ownerAtLoad string
			fake.onScript = func(script string) {
				if script == "pg_restore" || strings.HasPrefix(script, "\\restrict ") {
					ownerAtLoad = fake.dbs[tmpDatabases(fake)[0]].owner
				}
				if script == seriesScript && len(restoreRoles(fake)) != 0 {
					t.Error("the loader outlives the load")
				}
			}
			if _, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: file}); err != nil {
				t.Fatal(err)
			}
			if ownerAtLoad != envspec.StagingRole {
				t.Errorf("owner during the load = %q", ownerAtLoad)
			}
			if d := fake.dbs["prod"]; d.loader != "" || !slices.Equal(d.extensions, []string{"pg_trgm"}) || len(restoreRoles(fake)) != 0 {
				t.Errorf("prod = %+v, roles %v", d, fake.roles)
			}
		})
	}
}

// PostgreSQL 12 has no trusted extension: the superuser creates them all,
// and pg_restore may not comment on them.
func TestRestorePostgres12(t *testing.T) {
	const preData = "CREATE EXTENSION IF NOT EXISTS plpgsql WITH SCHEMA pg_catalog;\nCREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA public;\nCREATE EXTENSION IF NOT EXISTS hstore WITH SCHEMA public;\n"
	for extra, want := range map[string]struct {
		extensions []string
		noComments bool
	}{
		"  postgres: 12\n": {[]string{"pg_trgm", "hstore"}, true},
		"":                 {[]string{"pg_trgm"}, false},
	} {
		engine := newResourceEngine(t)
		engine.images[postgresRef(t, 12)] = runtime.ImageInfo{ID: "sha256:" + strings.Repeat("4", 64), Arch: "arm64", Env: []string{"PG_MAJOR=12"}}
		engine.images["sha256:"+strings.Repeat("4", 64)] = engine.images[postgresRef(t, 12)]
		f := newLifecycle(t, engine, extra)
		f.mustUp()
		fake := f.databases(map[string]*fakeDatabase{})
		fake.preData = preData
		if _, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 14)}); err != nil {
			t.Fatalf("%q: %v", extra, err)
		}
		i := slices.IndexFunc(fake.calls, func(c sqlCall) bool { return c.script == "pg_restore" })
		if got := fake.dbs["prod"].extensions; !slices.Equal(got, want.extensions) || slices.Contains(fake.calls[i].cmd, "--no-comments") != want.noComments {
			t.Errorf("%q: extensions %v, pg_restore %q", extra, got, fake.calls[i].cmd)
		}
	}
}

func TestRestoreFailureDropsLoader(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	for name, fail := range map[string]func(*pgFake){
		"load":              func(p *pgFake) { p.loadFail = true },
		"reassignment":      func(p *pgFake) { p.failOn = "REASSIGN OWNED" },
		"database creation": func(p *pgFake) { p.failOn = "CREATE DATABASE" },
		"extension":         func(p *pgFake) { p.failOn = "RESET ROLE" },
	} {
		t.Run(name, func(t *testing.T) {
			prod := odooDatabase("18.0.1.3")
			fake := f.databases(map[string]*fakeDatabase{"prod": prod})
			fail(fake)
			_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15), Replace: true, Confirm: yes})
			if !errors.Is(err, ErrDatabase) || len(tmpDatabases(fake)) != 0 || len(restoreRoles(fake)) != 0 || fake.dbs["prod"] != prod {
				t.Fatalf("err = %v, databases %v, roles %v", err, tmpDatabases(fake), restoreRoles(fake))
			}
		})
	}
}

// An extension stays in the schema the backup names: its indexes name the
// operator classes with it.
func TestRestoreExtensionSchema(t *testing.T) {
	const preData = "CREATE SCHEMA tools;\nCREATE EXTENSION IF NOT EXISTS pg_trgm WITH SCHEMA tools;\n"
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{})
	fake.preData = preData
	if _, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15)}); err != nil {
		t.Fatal(err)
	}
	if got := fake.dbs["prod"].extensions; len(got) != 0 {
		t.Errorf("prepared %v, want the load to create pg_trgm in its schema", got)
	}

	engine := newResourceEngine(t)
	engine.images[postgresRef(t, 12)] = runtime.ImageInfo{ID: "sha256:" + strings.Repeat("4", 64), Arch: "arm64", Env: []string{"PG_MAJOR=12"}}
	engine.images["sha256:"+strings.Repeat("4", 64)] = engine.images[postgresRef(t, 12)]
	f = newLifecycle(t, engine, "  postgres: 12\n")
	f.mustUp()
	fake = f.databases(map[string]*fakeDatabase{})
	fake.preData = preData
	_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 14)})
	if !errors.Is(err, ErrIncompatibleData) || !strings.Contains(err.Error(), `extension pg_trgm in schema "tools"`) || len(tmpDatabases(fake)) != 0 || len(restoreRoles(fake)) != 0 {
		t.Errorf("on 12: err = %v", err)
	}
}

// A backup that has vector restores even when the project does not ask for it:
// the superuser creates the extension in the empty database, and the load skips
// the comment that only its owner may write (ADR 0016 §3, §4).
func TestRestoreVector(t *testing.T) {
	const create = "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;\nCOMMENT ON EXTENSION vector IS 'vector data type and ivfflat and hnsw access methods';\n"
	for name, tc := range map[string]struct {
		extra      string
		zip        bool
		statements string
		extensions []string
		noComments bool
	}{
		"odoo zip":                     {zip: true, statements: create, extensions: []string{"vector", "pg_trgm"}},
		"custom dump":                  {statements: create, extensions: []string{"vector", "pg_trgm"}, noComments: true},
		"custom dump without it":       {statements: "SET a;\n", extensions: []string{"pg_trgm"}},
		"asked for, dump without it":   {extra: "  postgresExtensions: [vector]\n", statements: "SET a;\n", extensions: []string{"vector", "pg_trgm"}},
		"asked for, and in the backup": {extra: "  postgresExtensions: [vector]\n", statements: create, extensions: []string{"vector", "pg_trgm"}, noComments: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLifecycle(t, newResourceEngine(t), tc.extra)
			f.mustUp()
			fake := f.databases(map[string]*fakeDatabase{})
			file := customDump(t, 15)
			if tc.zip {
				file = odooZipOf(t, tc.statements+testDump, "18.0", nil)
			} else {
				fake.preData = tc.statements
			}
			if _, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: file}); err != nil {
				t.Fatal(err)
			}
			if got := fake.dbs["prod"].extensions; !slices.Equal(got, tc.extensions) {
				t.Errorf("prepared %v, want %v", got, tc.extensions)
			}
			created, loaded := -1, -1
			for i, c := range fake.calls {
				switch {
				case strings.Contains(c.script, `CREATE EXTENSION "vector"`):
					created = i
					if !strings.HasPrefix(c.db, "ob-restore-") || c.role != envspec.SuperUser {
						t.Errorf("vector created in %q as %q", c.db, c.role)
					}
				case c.script == "pg_restore" || strings.HasPrefix(c.script, "\\restrict "):
					loaded = i
				}
			}
			if loaded < 0 || created > loaded {
				t.Fatalf("created at %d, loaded at %d", created, loaded)
			}
			load := fake.calls[loaded]
			if strings.Contains(load.script, "COMMENT ON EXTENSION vector") || slices.Contains(load.cmd, "--no-comments") != tc.noComments {
				t.Errorf("load %q:\n%s", load.cmd, load.script)
			}
			// The project's own template does not follow the backup.
			fake.dbs = map[string]*fakeDatabase{}
			f.mustUp()
			if fake.dbs["odooboat_template"] == nil && tc.extra == "" {
				t.Errorf("templates after up: %v", fake.dbs)
			}
		})
	}
}

// The tables of a backup name the schema of vector's type, and odooboat
// creates it in public only.
func TestRestoreRefusesVector(t *testing.T) {
	refused := func(t *testing.T, f *lifecycleFixture, preData, want, hint string) {
		t.Helper()
		fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("18.0.1.3")})
		fake.preData = preData
		asked := false
		_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 12), Replace: true,
			Confirm: func(context.Context, string) (bool, error) { asked = true; return true, nil }})
		if !errors.Is(err, ErrIncompatibleData) || !strings.Contains(err.Error(), want) || Hint(err) != hint {
			t.Errorf("err = %v (hint %q)", err, Hint(err))
		}
		if asked || len(fake.dbs) != 1 {
			t.Errorf("asked %v, databases %v", asked, fake.dbs)
		}
	}
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	refused(t, f, "CREATE SCHEMA tools;\nCREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA tools;\n", `extension vector in schema "tools"`,
		"run ALTER EXTENSION vector SET SCHEMA public in the source database, then make the backup again")

	engine := newResourceEngine(t)
	engine.images[postgresRef(t, 12)] = runtime.ImageInfo{ID: "sha256:" + strings.Repeat("4", 64), Arch: "arm64", Env: []string{"PG_MAJOR=12"}}
	engine.images["sha256:"+strings.Repeat("4", 64)] = engine.images[postgresRef(t, 12)]
	f = newLifecycle(t, engine, "  postgres: 12\n")
	f.mustUp()
	refused(t, f, "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;\n", "needs the PostgreSQL extension vector, which only a superuser can create",
		"drop it from the source database, if nothing uses it, then make the backup again")
}

// Until the next up, the server's container is the one of an earlier build,
// without pgvector: the restore says so before the question and any change.
func TestRestoreVectorNeedsUp(t *testing.T) {
	const create = "CREATE EXTENSION IF NOT EXISTS vector WITH SCHEMA public;\n"
	for name, tc := range map[string]struct {
		extra, preData string
		refused        bool
	}{
		"in the backup":  {"", create, true},
		"asked for":      {"  postgresExtensions: [vector]\n", "SET a;\n", true},
		"without vector": {"", "SET a;\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLifecycle(t, newResourceEngine(t), tc.extra)
			f.mustUp()
			prod := odooDatabase("18.0.1.3")
			fake := f.databases(map[string]*fakeDatabase{"prod": prod})
			fake.preData, fake.withoutVector = tc.preData, true
			asked := false
			_, err := f.restore(context.Background(), RestoreDatabaseRequest{Name: "prod", File: customDump(t, 15), Replace: true,
				Confirm: func(context.Context, string) (bool, error) { asked = true; return true, nil }})
			if !tc.refused {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "the running PostgreSQL server does not have the extension vector") ||
				Hint(err) != "run odooboat up --pull, then restore again" {
				t.Errorf("err = %v (hint %q)", err, Hint(err))
			}
			if asked || len(fake.dbs) != 1 || fake.dbs["prod"] != prod {
				t.Errorf("asked %v, databases %v", asked, fake.dbs)
			}
		})
	}
}
