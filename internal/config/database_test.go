package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidDatabaseName(t *testing.T) {
	for _, tc := range []struct {
		name string
		want bool
	}{
		{"demo", true},
		{"a1", true},
		{"prod-2024.01_b", true},
		{"ob-test-x", true},
		{"", false},
		{"a", false},
		{"-demo", false},
		{".demo", false},
		{"de mo", false},
		{"de/mo", false},
		{"dé", false},
		{`we"ird`, false},
	} {
		if got := ValidDatabaseName(tc.name); got != tc.want {
			t.Errorf("ValidDatabaseName(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestReservedDatabasePrefix(t *testing.T) {
	for name, want := range map[string]string{
		"ob-test-1":    "ob-test-",
		"ob-restore-x": "ob-restore-",
		"ob-tests":     "",
		"demo":         "",
	} {
		if got := ReservedDatabasePrefix(name); got != want {
			t.Errorf("ReservedDatabasePrefix(%q) = %q, want %q", name, got, want)
		}
	}
}

// resolveWithLocal writes a project document and, when local is not empty,
// a local document beside it, then resolves environment env.
func resolveWithLocal(t *testing.T, project, local, env string) (Result, error) {
	t.Helper()
	dir := t.TempDir()
	projectPath := filepath.Join(dir, ProjectFileName)
	if err := os.WriteFile(projectPath, []byte(project), 0o600); err != nil {
		t.Fatal(err)
	}
	if local != "" {
		if err := os.WriteFile(filepath.Join(dir, LocalFileName), []byte(local), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	userPath := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(userPath, []byte(validUserDocument), 0o600); err != nil {
		t.Fatal(err)
	}
	return Resolve(Options{WorkingDir: dir, ProjectPath: projectPath, UserConfigPath: userPath, EnvironmentName: env})
}

func TestResolveDatabaseName(t *testing.T) {
	staging := "environments:\n  staging:\n    database:\n      name: env-db\n"
	for _, tc := range []struct {
		name, project, local, env string
		want                      string
		winner                    SourceKind
	}{
		{name: "not authored", project: projectWith("", ""), want: "", winner: SourceDefault},
		{name: "project", project: projectWith("  database:\n    name: demo\n", ""), want: "demo", winner: SourceProject},
		{name: "environment overlay wins over project",
			project: projectWith("  database:\n    name: demo\n", staging), env: "staging", want: "env-db", winner: SourceEnvironment},
		{name: "local project wins over environment overlay",
			project: projectWith("  database:\n    name: demo\n", staging), env: "staging",
			local: "schema: 1\nproject:\n  database:\n    name: local-db\n", want: "local-db", winner: SourceLocal},
		{name: "local environment overlay wins over everything",
			project: projectWith("  database:\n    name: demo\n", staging), env: "staging",
			local: "schema: 1\nproject:\n  database:\n    name: local-db\nenvironments:\n  staging:\n    database:\n      name: local-env-db\n",
			want:  "local-env-db", winner: SourceLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := resolveWithLocal(t, tc.project, tc.local, tc.env)
			if err != nil {
				t.Fatal(err)
			}
			if got := result.Config.Database.Name; got != tc.want {
				t.Errorf("database.name = %q, want %q", got, tc.want)
			}
			if got, ok := result.Config.Lookup(FieldDatabaseName); !ok || got != tc.want {
				t.Errorf("Lookup(database.name) = %q, %v, want %q", got, ok, tc.want)
			}
			if got := result.Provenance[FieldDatabaseName].Winner.Kind; got != tc.winner {
				t.Errorf("provenance kind = %q, want %q", got, tc.winner)
			}
		})
	}
}

func TestValidateDatabaseName(t *testing.T) {
	for _, tc := range []struct {
		name, project, local string
		class                error
		path, want           string // path: the authored location, file:line:column
	}{
		{name: "project rule", project: projectWith("  database:\n    name: \"-x\"\n", ""), class: ErrAuthored,
			path: ProjectFileName + ":7:5", want: "database name must match Odoo's rule ^[a-zA-Z0-9][a-zA-Z0-9_.-]+$"},
		{name: "project reserved prefix", project: projectWith("  database:\n    name: ob-test-1\n", ""), class: ErrAuthored,
			path: ProjectFileName + ":7:5", want: `database name must not start with the reserved prefix "ob-test-"`},
		{name: "environment overlay", project: projectWith("", "environments:\n  dev:\n    database:\n      name: ob-restore-1\n"),
			class: ErrAuthored, path: ProjectFileName + ":9:7", want: `reserved prefix "ob-restore-"`},
		{name: "local project", project: projectWith("", ""), local: "schema: 1\nproject:\n  database:\n    name: \"-x\"\n",
			class: ErrAuthored, path: LocalFileName + ":4:5", want: "database name must match Odoo's rule"},
		{name: "local environment", project: projectWith("", ""),
			local: "schema: 1\nenvironments:\n  dev:\n    database:\n      name: ob-test-2\n",
			class: ErrAuthored, path: LocalFileName + ":5:7", want: `reserved prefix "ob-test-"`},
		{name: "create arrives with step 2", project: projectWith("  database:\n    create: {}\n", ""),
			class: ErrDecode, want: `unknown field "create"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveWithLocal(t, tc.project, tc.local, "")
			if !errors.Is(err, tc.class) {
				t.Fatalf("err = %v, want class %v", err, tc.class)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
			if tc.path != "" && !strings.Contains(err.Error(), tc.path) {
				t.Errorf("err = %v, want path %q", err, tc.path)
			}
		})
	}
}
