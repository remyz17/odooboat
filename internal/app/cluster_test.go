package app

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// createsTemplate counts the databases created from template0.
func createsTemplate(p *pgFake) int {
	n := 0
	for _, c := range p.calls {
		if strings.Contains(c.script, "TEMPLATE template0") {
			n++
		}
	}
	return n
}

func TestUpPreparesCluster(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	fake := f.databases(map[string]*fakeDatabase{})
	fake.superPassword = true
	// The cluster is ready before Odoo's container exists.
	odooMade := false
	fake.onScript = func(string) {
		odooMade = odooMade || slices.ContainsFunc(f.engine.calls, func(c string) bool { return strings.Contains(c, "-odoo-") && strings.HasPrefix(c, "create ob-") })
	}
	f.mustUp()
	if odooMade {
		t.Error("odoo was created before the cluster was ready")
	}
	if !fake.roles[envspec.PostgresUser] || !fake.roles[envspec.StagingRole] || !fake.stagingGranted || fake.superPassword {
		t.Errorf("roles %v, granted %v, superuser password %v", fake.roles, fake.stagingGranted, fake.superPassword)
	}
	d := fake.dbs["odooboat_template"]
	if d == nil || !d.template || d.allowConnections || d.owner != envspec.SuperUser || !slices.Equal(d.extensions, []string{"pg_trgm"}) {
		t.Fatalf("template = %+v", d)
	}
	conf := func() string {
		for _, c := range f.engine.containers {
			if runtime.DecodeOwnership(runtime.ResourceContainer, c.Labels).Ownership.Role == runtime.RoleOdoo {
				return string(f.engine.copied[c.ID][envspec.RunDir+"/"+envspec.ConfFile])
			}
		}
		return ""
	}
	// A dataset's code can change its role's settings, for every dataset.
	if !strings.Contains(rolesScript, `ALTER ROLE :"odoo" RESET ALL;`) {
		t.Error("up keeps the settings that a dataset gave to Odoo's role")
	}
	if !strings.Contains(conf(), "db_template = odooboat_template\n") {
		t.Errorf("odoo.conf:\n%s", conf())
	}
	f.mustUp()
	if n := createsTemplate(fake); n != 1 {
		t.Errorf("%d templates made by two ups", n)
	}

	f.rewrite("    options:\n      unaccent: \"True\"\n")
	f.mustUp()
	d = fake.dbs["odooboat_template_unaccent"]
	if d == nil || !d.template || !slices.Equal(d.extensions, []string{"pg_trgm", "unaccent"}) || !strings.Contains(conf(), "db_template = odooboat_template_unaccent\n") {
		t.Errorf("template = %+v, odoo.conf:\n%s", d, conf())
	}
}

// The data of an earlier build is refused before Odoo's container or the
// states of a killed job are touched.
func TestUpRefusesUnconvertedCluster(t *testing.T) {
	for name, mark := range map[string]func(*pgFake){
		"no postgres role":  func(p *pgFake) { p.unconverted = true },
		"odoo is superuser": func(p *pgFake) { p.odooSuperuser = true },
	} {
		t.Run(name, func(t *testing.T) {
			f := newModuleFixture(t)
			job, odoo := f.killedJob("demo"), f.odooName()
			mark(f.pg)
			f.pg.calls = nil
			_, err := f.up(false)
			if !errors.Is(err, ErrIncompatibleData) || !strings.Contains(err.Error(), "was made by an earlier odooboat") ||
				!strings.Contains(Hint(err), "ADR 0015") {
				t.Fatalf("err = %v (hint %q)", err, Hint(err))
			}
			if !slices.Equal(f.engine.calls, []string{"stop " + job}) || f.engine.containers[odoo] == nil {
				t.Errorf("calls = %q", f.engine.calls)
			}
			for _, c := range f.pg.calls {
				if strings.Contains(c.script, "CREATE ") || strings.Contains(c.script, "ALTER ") {
					t.Errorf("changed the cluster: %s", c.script)
				}
			}
		})
	}
}

func TestUpTemplateStates(t *testing.T) {
	const name = "odooboat_template"
	t.Run("interrupted", func(t *testing.T) {
		f := newLifecycle(t, newResourceEngine(t), "")
		half := &fakeDatabase{owner: envspec.SuperUser, allowConnections: true, empty: true}
		fake := f.databases(map[string]*fakeDatabase{name: half})
		f.mustUp()
		if d := fake.dbs[name]; d == half || !d.template || createsTemplate(fake) != 1 {
			t.Errorf("template = %+v", d)
		}
	})
	t.Run("a database of someone else", func(t *testing.T) {
		f := newLifecycle(t, newResourceEngine(t), "")
		theirs := odooDatabase("18.0.1.3")
		fake := f.databases(map[string]*fakeDatabase{name: theirs})
		_, err := f.up(false)
		if !errors.Is(err, ErrConflict) || !strings.Contains(err.Error(), `database "odooboat_template" is not odooboat's template`) ||
			Hint(err) != "rename it, then run odooboat up" {
			t.Fatalf("err = %v (hint %q)", err, Hint(err))
		}
		if fake.dbs[name] != theirs || createsTemplate(fake) != 0 {
			t.Error("the database was touched")
		}
	})
}

func TestPrepareScript(t *testing.T) {
	order := func(script string, parts ...string) {
		t.Helper()
		at := 0
		for _, part := range parts {
			i := strings.Index(script[at:], part)
			if i < 0 {
				t.Fatalf("no %q after byte %d of\n%s", part, at, script)
			}
			at += i + len(part)
		}
	}
	order(prepareScript(13, []string{"pg_trgm", "unaccent"}), `GRANT CREATE ON DATABASE :"db" TO :"role";`, `ALTER SCHEMA public OWNER TO :"role";`,
		`SET ROLE :"role";`, `CREATE EXTENSION "pg_trgm" WITH SCHEMA public;`, `CREATE EXTENSION "unaccent" WITH SCHEMA public;`, `RESET ROLE;`,
		`ALTER FUNCTION public.unaccent(text) IMMUTABLE;`, `ALTER FUNCTION public.unaccent(text) OWNER TO :"role";`)
	if s := prepareScript(12, []string{"uuid-ossp"}); strings.Contains(s, "SET ROLE") || !strings.Contains(s, `CREATE EXTENSION "uuid-ossp"`) ||
		strings.Contains(s, "ALTER FUNCTION") {
		t.Errorf("on 12:\n%s", s)
	}
}
