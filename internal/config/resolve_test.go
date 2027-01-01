package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func resolveFixture(t *testing.T, env string, patch InvocationPatch) Result {
	t.Helper()
	root := fixtureRoot(t)
	result, err := Resolve(Options{
		WorkingDir:      filepath.Join(root, "project"),
		UserConfigPath:  filepath.Join(root, "user.yaml"),
		EnvironmentName: env,
		Patch:           patch,
	})
	if err != nil {
		t.Fatalf("resolve %q: %v", env, err)
	}
	return result
}

func addonPath(t *testing.T, cfg ResolvedConfig, name string) string {
	t.Helper()
	for _, addon := range cfg.Addons {
		if addon.Name == name {
			return addon.Path
		}
	}
	t.Fatalf("addon %q not found in %+v", name, cfg.Addons)
	return ""
}

func addonEnabled(t *testing.T, cfg ResolvedConfig, name string) bool {
	t.Helper()
	for _, addon := range cfg.Addons {
		if addon.Name == name {
			return addon.Enabled
		}
	}
	t.Fatalf("addon %q not found", name)
	return false
}

func TestResolveDefaultEnvironment(t *testing.T) {
	root := fixtureRoot(t)
	cfg := resolveFixture(t, "", InvocationPatch{}).Config

	if cfg.EnvironmentName != DefaultEnvironment {
		t.Errorf("environment = %q, want %q", cfg.EnvironmentName, DefaultEnvironment)
	}
	if cfg.OdooVersion != "18.0" {
		t.Errorf("odooVersion = %q, want 18.0", cfg.OdooVersion)
	}
	// Python is not authored: the matrix default for 18.0 applies. Postgres is
	// authored by the project and overrides the matrix default.
	if cfg.Python != "3.12" || cfg.Postgres != 15 {
		t.Errorf("python, postgres = %q, %d, want 3.12, 15", cfg.Python, cfg.Postgres)
	}
	if len(cfg.Unsupported) != 0 || cfg.Unsupported == nil {
		t.Errorf("unsupported = %#v, want an empty list", cfg.Unsupported)
	}
	// The project authors community; the local document adds enterprise.
	source := cfg.Odoo.Source
	if source.Mode != SourceModeMount ||
		source.Community == nil || source.Community.Path != filepath.Join(root, "odoo", "community") ||
		source.Enterprise == nil || source.Enterprise.Path != filepath.Join(root, "odoo", "enterprise") {
		t.Errorf("odoo source = %+v", source)
	}
	// The local document overrides the project-level connection.
	if cfg.RuntimeConnection.Name != "local" || cfg.RuntimeConnection.Kind != RuntimeKindDocker {
		t.Errorf("runtimeConnection = %+v, want local/docker", cfg.RuntimeConnection)
	}
	// The user document authors the socket, so it resolves against the user
	// document's directory, not the project's.
	if want := "unix://" + filepath.Join(root, "sockets", "docker.sock"); cfg.RuntimeConnection.Socket != want {
		t.Errorf("socket = %q, want %q", cfg.RuntimeConnection.Socket, want)
	}
	if want := []string{"requests", "pandas"}; !reflect.DeepEqual(cfg.PythonPackages, want) {
		t.Errorf("pythonPackages = %v, want %v", cfg.PythonPackages, want)
	}
	if addonEnabled(t, cfg, "extra") {
		t.Error("addon extra should be disabled in the default environment")
	}
	if got, want := cfg.Odoo.Options["workers"], "2"; got != want {
		t.Errorf("workers = %q, want %q", got, want)
	}
	if cfg.Odoo.MasterPassword.Kind != SecretKindEnv || cfg.Odoo.MasterPassword.Ref != "ODOOBOAT_MASTER_PASSWORD" {
		t.Errorf("masterPassword = %+v, want an env reference", cfg.Odoo.MasterPassword)
	}
	if cfg.Preferences.Output != OutputYAML || cfg.Preferences.Color {
		t.Errorf("preferences = %+v, want yaml output and color disabled", cfg.Preferences)
	}
}

func TestResolveEnvironmentOverlay(t *testing.T) {
	root := fixtureRoot(t)
	cfg := resolveFixture(t, "dev", InvocationPatch{}).Config

	if cfg.Python != "3.10" {
		t.Errorf("python = %q, want the environment overlay value 3.10", cfg.Python)
	}
	if cfg.OdooVersion != "18.0" || cfg.Postgres != 15 {
		t.Errorf("odooVersion, postgres = %q, %d, want the inherited 18.0, 15", cfg.OdooVersion, cfg.Postgres)
	}
	// The local environment overlay wins over the project environment overlay.
	if cfg.RuntimeConnection.Name != "remote" || cfg.RuntimeConnection.Kind != RuntimeKindPodman {
		t.Errorf("runtimeConnection = %+v, want remote/podman", cfg.RuntimeConnection)
	}
	if want := []string{"requests"}; !reflect.DeepEqual(cfg.PythonPackages, want) {
		t.Errorf("pythonPackages = %v, want the replaced list %v", cfg.PythonPackages, want)
	}
	// Keyed merge: local overrides one field of an inherited entry, the
	// environment overlay re-enables another entry.
	if want := filepath.Join(root, "local-core"); addonPath(t, cfg, "core") != want {
		t.Errorf("addons.core.path = %q, want %q", addonPath(t, cfg, "core"), want)
	}
	if !addonEnabled(t, cfg, "extra") {
		t.Error("addon extra should be re-enabled by the dev overlay")
	}
	if want := filepath.Join(root, "project", "addons", "extra"); addonPath(t, cfg, "extra") != want {
		t.Errorf("addons.extra.path = %q, want the inherited %q", addonPath(t, cfg, "extra"), want)
	}
	if got, want := cfg.Odoo.Options["workers"], "0"; got != want {
		t.Errorf("workers = %q, want the overlay value %q", got, want)
	}
	if got, want := cfg.Odoo.Options["limit_time_cpu"], "120"; got != want {
		t.Errorf("limit_time_cpu = %q, want the inherited %q", got, want)
	}
}

func TestResolveEmptyListClearsInheritedList(t *testing.T) {
	cfg := resolveFixture(t, "ci", InvocationPatch{}).Config
	if len(cfg.PythonPackages) != 0 {
		t.Errorf("pythonPackages = %v, want the list cleared by the ci overlay", cfg.PythonPackages)
	}
	if cfg.PythonPackages == nil {
		t.Error("pythonPackages should be an empty slice, not nil")
	}
}

func TestResolveInvocationPatchWins(t *testing.T) {
	python := "3.11"
	postgres := 16
	connection := "remote"
	cfg := resolveFixture(t, "dev", InvocationPatch{Python: &python, Postgres: &postgres, RuntimeConnection: &connection}).Config

	if cfg.Python != python || cfg.Postgres != postgres {
		t.Errorf("python, postgres = %q, %d, want the invocation values %q, %d", cfg.Python, cfg.Postgres, python, postgres)
	}
	if cfg.RuntimeConnection.Name != connection {
		t.Errorf("runtimeConnection = %q, want %q", cfg.RuntimeConnection.Name, connection)
	}
}

func TestResolveIsDeterministic(t *testing.T) {
	first := resolveFixture(t, "dev", InvocationPatch{})
	second := resolveFixture(t, "dev", InvocationPatch{})

	if !reflect.DeepEqual(first.Config, second.Config) {
		t.Errorf("resolved config differs between runs:\n%+v\n%+v", first.Config, second.Config)
	}
	if !reflect.DeepEqual(first.Provenance, second.Provenance) {
		t.Error("provenance differs between runs")
	}
}

func TestResolveRelativePathsUseAuthoringDocument(t *testing.T) {
	base := filepath.Join("/tmp", "docs")
	tests := []struct {
		name string
		path string
		want string
	}{
		{name: "relative", path: "./addons", want: filepath.Join(base, "addons")},
		{name: "parent relative", path: "../shared", want: "/tmp/shared"},
		{name: "absolute is preserved", path: "/opt/addons", want: "/opt/addons"},
		{name: "empty stays empty", path: "", want: ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveRelative(base, tc.path); got != tc.want {
				t.Errorf("resolveRelative(%q, %q) = %q, want %q", base, tc.path, got, tc.want)
			}
		})
	}
}

func TestResolvePreferencesReadsOnlyUserConfig(t *testing.T) {
	dir := t.TempDir()
	user := filepath.Join(dir, "user.yaml")
	if err := os.WriteFile(user, []byte("schema: 1\npreferences:\n  output: json\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ProjectFileName), []byte("not: [valid"), 0o644); err != nil {
		t.Fatal(err)
	}
	prefs, err := ResolvePreferences(Options{WorkingDir: dir, UserConfigPath: user})
	if err != nil || prefs.Output != OutputJSON {
		t.Fatalf("prefs = %+v, %v", prefs, err)
	}
	if prefs, err := ResolvePreferences(Options{WorkingDir: dir, UserConfigPath: filepath.Join(dir, "missing.yaml")}); err == nil {
		t.Fatalf("missing explicit user config: prefs = %+v, want an error", prefs)
	}
}

func writeUser(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "user.yaml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPreferencesOutputDefaultsToText(t *testing.T) {
	prefs, err := ResolvePreferences(Options{WorkingDir: t.TempDir(), UserConfigPath: writeUser(t, "schema: 1\n")})
	if err != nil || prefs.Output != OutputText || !prefs.Color {
		t.Fatalf("preferences = %+v, %v; want text output and color", prefs, err)
	}
}

func TestPreferencesOutputAcceptsText(t *testing.T) {
	for output, wantErr := range map[string]bool{"text": false, "yaml": false, "json": false, "toml": true} {
		prefs, err := ResolvePreferences(Options{WorkingDir: t.TempDir(), UserConfigPath: writeUser(t, "schema: 1\npreferences:\n  output: "+output+"\n")})
		if wantErr {
			if err == nil || !strings.Contains(err.Error(), "one of text, yaml, json") {
				t.Errorf("%s: err = %v", output, err)
			}
			continue
		}
		if err != nil || prefs.Output != output {
			t.Errorf("%s: preferences = %+v, %v", output, prefs, err)
		}
	}
}

func TestResolveHTTPPort(t *testing.T) {
	dev := "environments:\n  dev:\n    httpPort: 8069\n"
	for _, tc := range []struct {
		name, project, local, env string
		want                      int
		winner                    SourceKind
	}{
		{name: "not authored", project: projectWith("", dev), want: 0, winner: SourceDefault},
		{name: "another environment keeps the engine's choice", project: projectWith("", dev+"  staging: {}\n"),
			env: "staging", want: 0, winner: SourceDefault},
		{name: "environment overlay", project: projectWith("", dev), env: "dev", want: 8069, winner: SourceEnvironment},
		{name: "local environment overlay wins", project: projectWith("", dev), env: "dev",
			local: "schema: 1\nenvironments:\n  dev:\n    httpPort: 18069\n", want: 18069, winner: SourceLocal},
		{name: "local 0 gives the choice back to the engine", project: projectWith("", dev), env: "dev",
			local: "schema: 1\nenvironments:\n  dev:\n    httpPort: 0\n", want: 0, winner: SourceLocal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := resolveWithLocal(t, tc.project, tc.local, tc.env)
			if err != nil {
				t.Fatal(err)
			}
			if result.Config.HTTPPort != tc.want {
				t.Errorf("httpPort = %d, want %d", result.Config.HTTPPort, tc.want)
			}
			if got := result.Provenance[FieldHTTPPort].Winner.Kind; got != tc.winner {
				t.Errorf("provenance kind = %q, want %q", got, tc.winner)
			}
		})
	}
}

func TestValidateHTTPPort(t *testing.T) {
	for _, tc := range []struct {
		name, project, local, want string
		class                      error
	}{
		{name: "above range", project: projectWith("", "environments:\n  dev:\n    httpPort: 70000\n"),
			want: ProjectFileName + ":8:5", class: ErrAuthored},
		{name: "negative in local", project: projectWith("", ""), local: "schema: 1\nenvironments:\n  dev:\n    httpPort: -1\n",
			want: LocalFileName + ":4:5", class: ErrAuthored},
		{name: "project level is unknown", project: projectWith("  httpPort: 8069\n", ""), want: "httpPort", class: ErrDecode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveWithLocal(t, tc.project, tc.local, "")
			if !errors.Is(err, tc.class) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %v containing %q", err, tc.class, tc.want)
			}
		})
	}
}

func resolveExtensions(t *testing.T, env, project string) (Result, error) {
	t.Helper()
	dir := t.TempDir()
	projectPath := filepath.Join(dir, ProjectFileName)
	userPath := filepath.Join(dir, "user.yaml")
	for path, content := range map[string]string{projectPath: project, userPath: validUserDocument} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Resolve(Options{WorkingDir: dir, ProjectPath: projectPath, UserConfigPath: userPath, EnvironmentName: env})
}

const extensionsHeader = "schema: 1\nproject:\n  name: demo\n  odooVersion: \"16.0\"\n  runtimeConnection: local\n"

func TestPostgresExtensions(t *testing.T) {
	asked := extensionsHeader + "  postgresExtensions: [vector]\nenvironments:\n  plain: {}\n  none:\n    postgresExtensions: []\n"
	silent := extensionsHeader + "environments:\n  own:\n    postgresExtensions: [vector]\n"
	for _, tc := range []struct {
		name, env, project string
		want               []string
	}{
		{"inherited", "plain", asked, []string{"vector"}},
		{"cleared", "none", asked, []string{}},
		{"set by the environment", "own", silent, []string{"vector"}},
		{"nothing set", DefaultEnvironment, silent, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := resolveExtensions(t, tc.env, tc.project)
			if err != nil {
				t.Fatal(err)
			}
			if got := result.Config.PostgresExtensions; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("postgresExtensions = %#v, want %#v", got, tc.want)
			}
			want := "[" + strings.Join(tc.want, ", ") + "]"
			if got, ok := result.Config.Lookup(FieldPostgresExtensions); !ok || got != want {
				t.Errorf("lookup = %q, %v, want %q", got, ok, want)
			}
		})
	}
}

func TestPostgresExtensionsRefused(t *testing.T) {
	const (
		unknown    = "PostgreSQL extension is not supported"
		tooOld     = "vector needs PostgreSQL 13 or later"
		tooOldHint = "set postgres to 13 or later, or remove vector from postgresExtensions"
	)
	versions := extensionsHeader + "  postgresExtensions: [vector]\nenvironments:\n  old:\n    postgres: 12\n  new:\n    postgres: 16\n"
	for _, tc := range []struct{ name, env, project, want, hint string }{
		{"unknown in the project", DefaultEnvironment, extensionsHeader + "  postgresExtensions: [postgis]\n", unknown, "supported: vector"},
		{"unknown in an environment", DefaultEnvironment, extensionsHeader + "environments:\n  dev:\n    postgresExtensions: [postgis]\n", unknown, "supported: vector"},
		{"PostgreSQL 12", "old", versions, tooOld, tooOldHint},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := resolveExtensions(t, tc.env, tc.project)
			if !errors.Is(err, ErrAuthored) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want ErrAuthored with %q", err, tc.want)
			}
			var field *FieldError
			if !errors.As(err, &field) || field.Hint != tc.hint {
				t.Errorf("error = %#v, want the hint %q", field, tc.hint)
			}
		})
	}
	if _, err := resolveExtensions(t, "new", versions); err != nil {
		t.Errorf("PostgreSQL 16: %v", err)
	}
}
