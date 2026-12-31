package app

import (
	"archive/tar"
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
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/remyz17/odooboat/internal/envspec"
	"github.com/remyz17/odooboat/internal/runtime"
)

// fakeDatabase is one database of pgFake's cluster. latestVersion nil means
// a database without ir_module_module.
type fakeDatabase struct {
	owner            string
	allowConnections bool
	latestVersion    *string
	// empty is a database created from template0 and not loaded yet: the
	// only one, with the maintenance database, that a superuser session
	// may open (ADR 0015 §1).
	empty bool
	// template marks a finished template; extensions are what a preparation
	// created, in order.
	template   bool
	extensions []string
	// loader is the role that still owns what a load created.
	loader string
	// neutralized is the database's own mark, database.is_neutralized.
	neutralized bool
	// unreadable makes reading the series fail.
	unreadable bool
}

func odooDatabase(latest string) *fakeDatabase {
	return &fakeDatabase{owner: envspec.PostgresUser, allowConnections: true, latestVersion: &latest}
}

func plainDatabase() *fakeDatabase {
	return &fakeDatabase{owner: envspec.PostgresUser, allowConnections: true}
}

// sqlCall is one psql invocation pgFake answered.
type sqlCall struct {
	db     string
	script string
	vars   map[string]string
	user   string
	role   string
	cmd    []string
}

// pgFake answers the psql scripts and filestore commands of dataset
// operations from a model of the cluster and the Odoo data directory, so
// tests assert on what happened to the data rather than on command text.
type pgFake struct {
	dbs map[string]*fakeDatabase
	// filestores and records hold the dataset names whose filestore or
	// metadata record exists, independently of the database.
	filestores, records map[string]bool
	calls               []sqlCall
	// withoutVector is a server whose container predates pgvector's image.
	withoutVector bool
	// failOn makes a psql script or a command containing it fail, after
	// the script lines before it are applied.
	failOn string
	// unconverted plays a cluster of an earlier build, which has no role
	// postgres.
	unconverted bool
	// odooSuperuser makes odoo a superuser beside postgres; superPassword
	// says whether postgres has a password; stagingGranted whether odoo is
	// a member of the preparation role.
	odooSuperuser, superPassword, stagingGranted bool
	// testExit, when set, is the exit code of every test command, as when
	// the check itself fails.
	testExit int

	// roles holds the cluster roles created by scripts.
	roles map[string]bool
	// recordContent holds what record writes received, by dataset.
	recordContent map[string]string
	// createRequests are the requests the helper create command received.
	createRequests []map[string]any
	// createProblems makes the helper report a failed creation after
	// creating the database; createCrash makes it die without a report.
	createProblems []string
	createCrash    bool
	// helperStarted, when set, is closed when the helper create starts.
	helperStarted chan struct{}
	// onScript, when set, sees every psql script before it applies.
	onScript func(script string)

	// sessions counts the backends of each database; every count query
	// ends one, unless stuckSessions.
	sessions      map[string]int
	stuckSessions bool
	sessionPolls  int
	// adaptRequests are the helper adapt invocations; adaptProblems and
	// adaptCrash shape its answer; adaptStarted is closed when it starts.
	adaptRequests []adaptCall
	adaptProblems []string
	adaptCrash    bool
	adaptStarted  chan struct{}

	// loads records what each ob-restore- database was loaded with;
	// restoredVersion is the base version a load sets ("none": not Odoo);
	// loadFail makes a load fail.
	loads           map[string]string
	restoredVersion string
	loadFail        bool
	// preData is the SQL pg_restore prints for a custom dump's pre-data
	// section; preDataFail makes it fail.
	preData     string
	preDataFail bool
	// extracted lists the tar entries each filestore received.
	extracted map[string][]string
	// dumpFail and manifestFail make pg_dump and the helper manifest fail.
	dumpFail, manifestFail bool
	// tarExit is the exit code of tar -c (1: a file changed while read).
	tarExit int
	// modules is the ir_module_module table every database shares.
	modules map[string]*fakeModule
	// failStates makes reading the module states fail.
	failStates bool
	// helperCommands are the commands the image's helper knows.
	helperCommands []string
}

type adaptCall struct {
	db                string
	neutralize, reset bool
}

func newPGFake(dbs map[string]*fakeDatabase) *pgFake {
	return &pgFake{dbs: dbs, filestores: map[string]bool{}, records: map[string]bool{},
		roles: map[string]bool{}, recordContent: map[string]string{}, sessions: map[string]int{},
		loads: map[string]string{}, extracted: map[string][]string{}, helperCommands: []string{"module", "test"}}
}

// databases installs a pgFake over dbs on the fixture's engine.
func (f *lifecycleFixture) databases(dbs map[string]*fakeDatabase) *pgFake {
	fake := newPGFake(dbs)
	f.engine.execOutput = fake.exec
	f.engine.sessionOutput = fake.session
	return fake
}

func (p *pgFake) exec(req runtime.ExecRequest) (string, int) {
	if len(req.Cmd) == 0 {
		return "", 0
	}
	if n := len(req.Cmd); n > 1 && req.Cmd[n-1] == "--help" && slices.Contains(req.Cmd, envspec.HelperPath) {
		if !slices.Contains(p.helperCommands, req.Cmd[n-2]) {
			return "invalid choice: '" + req.Cmd[n-2] + "'\n", 2
		}
		return "usage\n", 0
	}
	if slices.Contains(req.Cmd, envspec.HelperPath) && slices.Contains(req.Cmd, "records") {
		records := map[string]json.RawMessage{}
		for name := range p.records {
			raw := json.RawMessage(p.recordContent[name])
			if !json.Valid(raw) {
				raw = json.RawMessage("null")
			}
			records[name] = raw
		}
		out, _ := json.Marshal(map[string]any{"protocol": 1, "records": records})
		return string(out) + "\n", 0
	}
	if req.Cmd[0] == "sh" && len(req.Cmd) > 2 && req.Cmd[2] == filestoreExtractScript {
		dir := req.Cmd[len(req.Cmd)-1]
		r := tar.NewReader(req.Stdin)
		var names []string
		for {
			h, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "tar: " + err.Error() + "\n", 2
			}
			names = append(names, h.Name)
		}
		p.extracted[path.Base(dir)], p.filestores[path.Base(dir)] = names, true
		return "", 0
	}
	if req.Cmd[0] == "pg_dump" {
		db, _ := connection(req.Cmd[len(req.Cmd)-1])
		p.calls = append(p.calls, sqlCall{db: db, script: "pg_dump"})
		if p.onScript != nil {
			p.onScript("pg_dump")
		}
		if p.dumpFail {
			return "pg_dump: error: injected\n", 1
		}
		return "-- dump of " + db + "\nSET a;\n", 0
	}
	if req.Cmd[0] == "tar" && slices.Contains(req.Cmd, "-c") {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		w.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
		if p.filestores[path.Base(req.Cmd[slices.Index(req.Cmd, "-C")+1])] {
			w.WriteHeader(&tar.Header{Name: "./aa/", Typeflag: tar.TypeDir, Mode: 0o755})
			w.WriteHeader(&tar.Header{Name: "./aa/x", Typeflag: tar.TypeReg, Mode: 0o644, Size: 1})
			w.Write([]byte("1"))
		}
		w.Close()
		if p.tarExit >= 2 {
			return "tar: fatal\n", p.tarExit
		}
		if p.tarExit == 1 {
			// GNU tar still writes the archive; only the warning is on stderr.
			req.Stdout.Write(buf.Bytes())
			return "tar: ./aa: file changed as we read it\n", 1
		}
		return buf.String(), 0
	}
	if req.Cmd[0] == "pg_restore" && slices.Contains(req.Cmd, "--section=pre-data") {
		if p.preDataFail {
			return "pg_restore: error: injected\n", 1
		}
		return p.preData, 0
	}
	if req.Cmd[0] == "pg_restore" {
		var db string
		if i := slices.Index(req.Cmd, "-d"); i >= 0 {
			db, _ = connection(req.Cmd[i+1])
		}
		body, _ := io.ReadAll(req.Stdin)
		p.calls = append(p.calls, sqlCall{db: db, script: "pg_restore", cmd: req.Cmd})
		if p.onScript != nil {
			p.onScript("pg_restore")
		}
		return p.load(db, req.Cmd[slices.Index(req.Cmd, "-U")+1], string(body))
	}
	if req.Cmd[0] == "mv" {
		if p.failOn != "" && strings.Contains(strings.Join(req.Cmd, " ")+" ", p.failOn) {
			return "mv: injected failure\n", 1
		}
		src, dst := path.Base(req.Cmd[len(req.Cmd)-2]), path.Base(req.Cmd[len(req.Cmd)-1])
		if p.filestores[dst] {
			// mv -T onto a non-empty directory.
			return "mv: cannot overwrite '" + dst + "': Directory not empty\n", 1
		}
		if p.filestores[src] {
			delete(p.filestores, src)
			p.filestores[dst] = true
		}
		return "", 0
	}
	if req.Cmd[0] == "sh" && len(req.Cmd) > 2 && req.Cmd[2] == recordWriteScript {
		content, _ := io.ReadAll(req.Stdin)
		name := req.Cmd[len(req.Cmd)-1]
		p.recordContent[name], p.records[name] = string(content), true
		return "", 0
	}
	switch req.Cmd[0] {
	case "psql":
		return p.psql(req)
	case "test":
		if p.testExit != 0 {
			return "", p.testExit
		}
		if p.exists(req.Cmd[len(req.Cmd)-1]) {
			return "", 0
		}
		return "", 1
	case "cp":
		if p.failOn != "" && strings.Contains(strings.Join(req.Cmd, " ")+" ", p.failOn) {
			return "cp: injected failure\n", 1
		}
		src, dst := req.Cmd[len(req.Cmd)-2], req.Cmd[len(req.Cmd)-1]
		if p.filestores[path.Base(src)] {
			p.filestores[path.Base(dst)] = true
		}
		return "", 0
	case "rm":
		if p.failOn != "" && strings.Contains(strings.Join(req.Cmd, " "), p.failOn) {
			return "rm: injected failure\n", 1
		}
		p.remove(req.Cmd[len(req.Cmd)-1])
		return "", 0
	}
	return "", 0
}

// connection reads the value of -d as PostgreSQL's programs do: one that
// holds "=" is a connection string, whose user wins over -U.
func connection(value string) (db, user string) {
	if !strings.Contains(value, "=") {
		return value, ""
	}
	params := map[string]string{}
	for _, m := range regexp.MustCompile(`(\w+)=(?:'((?:[^'\\]|\\.)*)'|(\S*))`).FindAllStringSubmatch(value, -1) {
		params[m[1]] = regexp.MustCompile(`\\(.)`).ReplaceAllString(m[2], "$1") + m[3]
	}
	return params["dbname"], params["user"]
}

func (p *pgFake) psql(req runtime.ExecRequest) (string, int) {
	call := sqlCall{vars: map[string]string{}, user: req.User}
	for i := 0; i < len(req.Cmd)-1; i++ {
		switch req.Cmd[i] {
		case "-d":
			call.db = req.Cmd[i+1]
		case "-U":
			call.role = req.Cmd[i+1]
		case "-v":
			if k, v, ok := strings.Cut(req.Cmd[i+1], "="); ok && k != "ON_ERROR_STOP" {
				call.vars[k] = v
			}
		}
	}
	db, user := connection(call.db)
	call.db = db
	if user != "" {
		call.role = user
	}
	if req.Stdin != nil {
		script, _ := io.ReadAll(req.Stdin)
		call.script = string(script)
	}
	p.calls = append(p.calls, call)
	if p.onScript != nil {
		p.onScript(call.script)
	}

	if p.unconverted && call.role == envspec.SuperUser {
		return "psql: error: connection to server on socket \"/var/run/postgresql/.s.PGSQL.5432\" failed: FATAL:  role \"postgres\" does not exist\n", 2
	}
	if call.db != maintenanceDatabase {
		d, ok := p.dbs[call.db]
		if ok && !d.empty && call.role == envspec.SuperUser {
			return "psql: error: superuser session in dataset \"" + call.db + "\"\n", 2
		}
		if !ok || !d.allowConnections {
			return "psql: error: FATAL: database \"" + call.db + "\" does not exist or does not allow connections\n", 2
		}
	}
	if out, code, ok := p.moduleSQL(call); ok {
		return out, code
	}
	if strings.Contains(call.script, "database.is_neutralized") {
		if p.dbs[call.db].neutralized {
			return "t\n", 0
		}
		return "f\n", 0
	}
	if call.script == seriesScript && p.dbs[call.db].unreadable {
		return "ERROR: injected\n", 3
	}
	if call.script == clusterStateScript {
		return p.clusterState(call.vars["template"]), 0
	}
	if call.script == rolesScript {
		p.roles[call.vars["odoo"]], p.roles[call.vars["staging"]] = true, true
		p.superPassword, p.stagingGranted = false, true
		return "", 0
	}
	if strings.Contains(call.script, "pg_available_extensions") {
		if p.withoutVector {
			return "f\n", 0
		}
		return "t\n", 0
	}
	for _, m := range createdExtensionRe.FindAllStringSubmatch(call.script, -1) {
		if call.role != envspec.SuperUser {
			return "ERROR: permission denied to create extension\n", 1
		}
		p.dbs[call.db].extensions = append(p.dbs[call.db].extensions, m[1])
	}
	if strings.HasPrefix(call.db, "ob-restore-") && strings.HasPrefix(call.script, "\\restrict ") {
		return p.load(call.db, call.role, call.script)
	}
	script := call.script
	failed := false
	if p.failOn != "" {
		if i := strings.Index(script, p.failOn); i >= 0 {
			script, failed = script[:i], true
		}
	}
	name := call.vars["name"]
	if strings.Contains(script, "ALLOW_CONNECTIONS false") {
		if d, ok := p.dbs[name]; ok {
			d.allowConnections = false
		}
	}
	if strings.Contains(script, "IS_TEMPLATE true") {
		p.dbs[name].template = true
	}
	if strings.Contains(script, "DROP DATABASE") {
		delete(p.dbs, name)
	}
	if strings.Contains(script, "RENAME TO") {
		from, to := call.vars["from"], call.vars["to"]
		p.dbs[to] = p.dbs[from]
		delete(p.dbs, from)
	}
	if strings.Contains(script, "ALLOW_CONNECTIONS true") {
		if d, ok := p.dbs[name]; ok {
			d.allowConnections = true
		}
	}
	if strings.Contains(script, "TEMPLATE template0") {
		p.dbs[name] = &fakeDatabase{owner: call.vars["role"], allowConnections: true, empty: true}
	} else if strings.Contains(script, `TEMPLATE :"source"`) {
		source, target := call.vars["source"], call.vars["target"]
		src, ok := p.dbs[source]
		if !ok || src.allowConnections || p.sessions[source] > 0 {
			return "ERROR: source database \"" + source + "\" is being accessed by other users\n", 1
		}
		p.dbs[target] = &fakeDatabase{owner: call.vars["role"], allowConnections: true, latestVersion: src.latestVersion, neutralized: src.neutralized}
	}
	if strings.Contains(script, "count(*) FROM pg_stat_activity") {
		p.sessionPolls++
		n := p.sessions[name]
		if n > 0 && !p.stuckSessions {
			p.sessions[name] = n - 1
		}
		return fmt.Sprintf("%d\n", n), 0
	}
	if strings.Contains(script, `CREATE ROLE :"name"`) {
		p.roles[name] = true
	}
	if strings.Contains(script, "REASSIGN OWNED") {
		if d := p.dbs[call.db]; call.role == envspec.PostgresUser && d.loader == call.vars["loader"] {
			d.loader = ""
		}
	}
	if strings.Contains(script, "DROP ROLE") {
		for _, d := range p.dbs {
			if d.loader == name {
				return "ERROR: role \"" + name + "\" cannot be dropped because some objects depend on it\n", 1
			}
		}
		delete(p.roles, name)
	}
	if strings.Contains(script, "OWNER TO") {
		if d, ok := p.dbs[name]; ok {
			d.owner = call.vars["owner"]
		}
	}
	if failed {
		return "ERROR: injected\n", 1
	}
	switch {
	case strings.Contains(script, "json_agg"):
		return p.listing(), 0
	case strings.Contains(script, "to_regclass"):
		if v := p.dbs[call.db].latestVersion; v != nil {
			return *v + "\n", 0
		}
		return "", 0
	}
	return "", 0
}

var createdExtensionRe = regexp.MustCompile(`CREATE EXTENSION "([^"]+)"`)

// clusterState answers clusterStateScript.
func (p *pgFake) clusterState(template string) string {
	super, state := "f", "missing"
	if p.odooSuperuser {
		super = "t"
	}
	if d, ok := p.dbs[template]; ok {
		switch {
		case d.owner != envspec.SuperUser:
			state = "foreign"
		case d.template:
			state = "ready"
		default:
			state = "interrupted"
		}
	}
	return super + "|" + state + "\n"
}

func (p *pgFake) listing() string {
	type row struct {
		Name             string `json:"name"`
		Owner            string `json:"owner"`
		AllowConnections bool   `json:"allowConnections"`
	}
	rows := []row{}
	for name, d := range p.dbs {
		if d.template {
			continue
		}
		rows = append(rows, row{name, d.owner, d.allowConnections})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
	out, _ := json.Marshal(rows)
	return string(out) + "\n"
}

// datasetOf maps a filestore or record path to its dataset and kind.
func datasetOf(p string) (name string, record bool) {
	if dir, file := path.Split(p); dir == path.Join(envspec.DataDir, "odooboat", "datasets")+"/" {
		return strings.TrimSuffix(file, ".json"), true
	}
	return path.Base(p), false
}

func (p *pgFake) exists(target string) bool {
	name, record := datasetOf(target)
	if record {
		return p.records[name]
	}
	return p.filestores[name]
}

func (p *pgFake) remove(target string) {
	name, record := datasetOf(target)
	if record {
		delete(p.records, name)
	} else {
		delete(p.filestores, name)
	}
}

// scriptsTo lists the psql scripts sent to database db.
func (p *pgFake) scriptsTo(db string) []string {
	var out []string
	for _, c := range p.calls {
		if c.db == db {
			out = append(out, c.script)
		}
	}
	return out
}

func TestDatasetState(t *testing.T) {
	for _, tc := range []struct {
		d    databaseInfo
		want DatasetState
	}{
		{databaseInfo{"demo", "odoo", true}, DatasetReady},
		{databaseInfo{"ob-test-1", "odoo", true}, DatasetThrowaway},
		// Hidden while a test run uses it: a throwaway dataset all the same.
		{databaseInfo{"ob-test-1", envspec.StagingRole, true}, DatasetThrowaway},
		{databaseInfo{"ob-test-1", envspec.StagingRole, false}, DatasetClosed},
		{databaseInfo{"ob-restore-1", "odoo", true}, DatasetPreparing},
		{databaseInfo{"demo", envspec.StagingRole, true}, DatasetPreparing},
		{databaseInfo{"ob-test-1", "odoo", false}, DatasetClosed},
	} {
		if got := datasetState(tc.d); got != tc.want {
			t.Errorf("datasetState(%+v) = %q, want %q", tc.d, got, tc.want)
		}
	}
}

func TestDefaultDatabase(t *testing.T) {
	demo, test := databaseInfo{"demo", "odoo", true}, databaseInfo{"ob-test-1", "odoo", true}
	staged := databaseInfo{"staged", envspec.StagingRole, true}
	for _, tc := range []struct {
		name       string
		configured string
		dbs        []databaseInfo
		want       string
		candidates []string
	}{
		{"configured present", "demo", []databaseInfo{demo, test}, "demo", nil},
		{"configured reserved present", "ob-test-1", []databaseInfo{demo, test}, "ob-test-1", nil},
		{"configured missing", "missing", []databaseInfo{demo}, "", nil},
		{"rule skips reserved and staging", "", []databaseInfo{demo, test, staged}, "demo", []string{"demo"}},
		{"rule with several", "", []databaseInfo{{"a", "odoo", true}, {"b", "odoo", true}}, "", []string{"a", "b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, candidates := defaultDatabase(tc.configured, tc.dbs)
			if got != tc.want || !slices.Equal(candidates, tc.candidates) {
				t.Fatalf("defaultDatabase = %q, %q, want %q, %q", got, candidates, tc.want, tc.candidates)
			}
		})
	}
}

func TestSeriesOf(t *testing.T) {
	for in, want := range map[string]string{"18.0.1.3": "18.0", "saas~18.2.1.3": "saas~18.2", "18": "", "": ""} {
		if got := seriesOf(in); got != want {
			t.Errorf("seriesOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDatabaseSelection(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	mixed := func() map[string]*fakeDatabase {
		closed := odooDatabase("18.0.1.3")
		closed.allowConnections = false
		staged := odooDatabase("18.0.1.3")
		staged.owner = envspec.StagingRole
		return map[string]*fakeDatabase{
			"demo": odooDatabase("18.0.1.3"), "ob-test-1": odooDatabase("18.0.1.3"),
			"ob-restore-2": odooDatabase("18.0.1.3"), "staged": staged, "closedOne": closed,
		}
	}
	shellDB := func(t *testing.T) string {
		t.Helper()
		cmd := f.lastSession().req.Cmd
		return cmd[len(cmd)-1]
	}

	t.Run("explicit", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{"x": odooDatabase("18.0.1.3")})
		events, err := f.shell("x")
		if err != nil {
			t.Fatal(err)
		}
		if len(events) != 0 {
			t.Fatalf("events with -d = %#v, want none", events)
		}
		for _, c := range fake.calls {
			if strings.Contains(c.script, "json_agg") {
				t.Fatalf("an explicit database was listed: %+v", c)
			}
		}
		if shellDB(t) != "x" {
			t.Fatalf("shell database = %q", shellDB(t))
		}
	})
	t.Run("rule skips reserved, staging and closed", func(t *testing.T) {
		fake := f.databases(mixed())
		events, err := f.shell("")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(events, []Event{DatabaseSelected{Name: "demo"}}) || shellDB(t) != "demo" {
			t.Fatalf("events = %#v, database %q, want demo", events, shellDB(t))
		}
		list := fake.calls[0]
		if list.db != maintenanceDatabase || list.user != postgresSystemUser || !strings.Contains(list.script, "NOT datistemplate") ||
			!strings.Contains(list.script, "datname <> 'postgres'") {
			t.Fatalf("listing call = %+v", list)
		}
	})
	t.Run("configured present", func(t *testing.T) {
		f.rewrite("  database:\n    name: other\n")
		defer f.rewrite("")
		dbs := mixed()
		dbs["other"] = odooDatabase("18.0.1.3")
		f.databases(dbs)
		events, err := f.shell("")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(events, []Event{DatabaseSelected{Name: "other"}}) || shellDB(t) != "other" {
			t.Fatalf("events = %#v, database %q, want other", events, shellDB(t))
		}
	})
	t.Run("configured missing", func(t *testing.T) {
		f.rewrite("  database:\n    name: missing\n")
		defer f.rewrite("")
		f.databases(mixed())
		_, err := f.shell("")
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), `"missing"`) || Hint(err) != "odooboat db list" {
			t.Fatalf("configured missing = %v (hint %q), want ErrDatabase naming it", err, Hint(err))
		}
	})
	t.Run("explicit beats a missing configured database", func(t *testing.T) {
		f.rewrite("  database:\n    name: missing\n")
		defer f.rewrite("")
		f.databases(mixed())
		if _, err := f.shell("demo"); err != nil || shellDB(t) != "demo" {
			t.Fatalf("shell -d demo = %v, database %q", err, shellDB(t))
		}
	})
	t.Run("none", func(t *testing.T) {
		f.databases(map[string]*fakeDatabase{"ob-test-1": odooDatabase("18.0.1.3")})
		_, err := f.shell("")
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "no database ready to use") || Hint(err) != "odooboat db list" {
			t.Fatalf("shell with only a throwaway database = %v (hint %q)", err, Hint(err))
		}
		f.databases(map[string]*fakeDatabase{})
		if _, err := f.shell(""); !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "has no database yet") || Hint(err) != "create one with odooboat db create NAME" {
			t.Fatalf("shell without databases = %v (hint %q)", err, Hint(err))
		}
		if _, err := f.psql(""); err != nil {
			t.Fatal(err)
		}
		if cmd := f.lastSession().req.Cmd; !slices.Equal(cmd[5:7], []string{"-d", "dbname='postgres'"}) {
			t.Fatalf("psql command = %q", cmd)
		}
	})
	t.Run("several", func(t *testing.T) {
		f.databases(map[string]*fakeDatabase{"a": odooDatabase("18.0.1.3"), "b": odooDatabase("18.0.1.3")})
		for _, run := range []func(string) ([]Event, error){f.shell, f.psql} {
			if _, err := run(""); !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), `"a"`) || !strings.Contains(err.Error(), `"b"`) {
				t.Fatalf("several databases = %v, want ErrDatabase listing a and b", err)
			}
		}
	})
	t.Run("listing fails", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.failOn = "json_agg"
		if _, err := f.shell(""); !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "injected") {
			t.Fatalf("failing listing = %v", err)
		}
	})
}

func TestShellSeriesCheck(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	f.databases(map[string]*fakeDatabase{
		"current": odooDatabase("18.0.1.3"), "older": odooDatabase("17.0.1.3"),
		"plain": plainDatabase(), "uninstalled": odooDatabase(""),
	})
	sessions := func() int { return len(f.engine.sessionCalls) }

	if _, err := f.shell("current"); err != nil {
		t.Fatalf("same series: %v", err)
	}
	before := sessions()
	_, err := f.shell("older")
	if !errors.Is(err, ErrIncompatibleData) || !strings.Contains(err.Error(), "17.0") || !strings.Contains(err.Error(), "18.0") {
		t.Fatalf("other series = %v, want ErrIncompatibleData naming 17.0 and 18.0", err)
	}
	for _, db := range []string{"plain", "uninstalled"} {
		if _, err := f.shell(db); !errors.Is(err, ErrIncompatibleData) || !strings.Contains(err.Error(), "not an Odoo database") {
			t.Fatalf("%s = %v, want not an Odoo database", db, err)
		}
	}
	if sessions() != before {
		t.Fatalf("a refused shell started a session")
	}
	if _, err := f.psql("older"); err != nil {
		t.Fatalf("psql does not check the series: %v", err)
	}
}

func TestSQLNamesAreVariables(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	for _, name := range []string{`we"ird`, "it's"} {
		fake := f.databases(map[string]*fakeDatabase{name: odooDatabase("18.0.1.3")})
		if _, err := f.shell(name); err != nil {
			t.Fatalf("shell -d %s: %v", name, err)
		}
		scripts := fake.scriptsTo(name)
		if len(scripts) != 1 {
			t.Fatalf("scripts to %s = %q, want the series query", name, scripts)
		}
		if strings.Contains(scripts[0], name) {
			t.Fatalf("the name %s was spliced into SQL: %q", name, scripts[0])
		}
	}
}

func (f *lifecycleFixture) list() (DatabaseListResult, error) {
	return f.service.ListDatabases(context.Background(), DatabaseListRequest{Selector: f.selector})
}

func TestListDatabases(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	first := f.mustUp()
	staged := plainDatabase()
	staged.owner = envspec.StagingRole
	shut := odooDatabase("18.0.1.3")
	shut.allowConnections = false
	fake := f.databases(map[string]*fakeDatabase{
		"demo": odooDatabase("18.0.1.3"), "legacy": odooDatabase("16.0.1.3"), "ob-test-1": odooDatabase("18.0.1.3"),
		"staged": staged, "shut": shut,
	})

	result, err := f.list()
	if err != nil {
		t.Fatal(err)
	}
	want := []DatasetInfo{
		{Name: "demo", Series: "18.0", State: DatasetReady},
		{Name: "legacy", Series: "16.0", State: DatasetReady},
		{Name: "ob-test-1", Series: "18.0", State: DatasetThrowaway},
		{Name: "shut", State: DatasetClosed},
		{Name: "staged", State: DatasetPreparing},
	}
	if !slices.Equal(result.Databases, want) {
		t.Fatalf("databases = %+v\nwant %+v", result.Databases, want)
	}
	if result.Environment != "default" || result.URL != first.URL {
		t.Fatalf("environment, url = %q, %q", result.Environment, result.URL)
	}
	if scripts := fake.scriptsTo("shut"); len(scripts) != 0 {
		t.Fatalf("a closed database was queried: %q", scripts)
	}
	wantWarning := `database "shut" is closed to connections; reopen it with: odooboat psql -d postgres -- -c 'ALTER DATABASE "shut" ALLOW_CONNECTIONS true'`
	if !slices.Contains(result.Warnings, wantWarning) {
		t.Fatalf("warnings = %q", result.Warnings)
	}

	f.rewrite("  database:\n    name: legacy\n")
	result, err = f.list()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range result.Databases {
		if d.Default != (d.Name == "legacy") {
			t.Fatalf("with database.name legacy: %+v", result.Databases)
		}
	}

	f.rewrite("")
	result, err = f.list()
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range result.Databases {
		if d.Default {
			t.Fatalf("two ready databases and no configuration marked %q as default", d.Name)
		}
	}
}

// One database that cannot be read does not hide the others.
func TestListDatabasesUnreadableSeries(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	broken := odooDatabase("18.0.1.3")
	broken.unreadable = true
	f.databases(map[string]*fakeDatabase{"broken": broken, "demo": odooDatabase("18.0.1.3")})
	result, err := f.list()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Databases) != 2 || result.Databases[0].Series != "" || result.Databases[1].Series != "18.0" {
		t.Errorf("databases = %+v", result.Databases)
	}
	if !slices.ContainsFunc(result.Warnings, func(w string) bool {
		return strings.Contains(w, `the series of database "broken" could not be read`) && strings.Contains(w, "injected")
	}) {
		t.Errorf("warnings = %q", result.Warnings)
	}
}

func TestListDatabasesConfiguredMissing(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "  database:\n    name: missing\n")
	f.mustUp()
	for name, dbs := range map[string]map[string]*fakeDatabase{
		"others exist": {"demo": odooDatabase("18.0.1.3")},
		"none exists":  {},
	} {
		f.databases(dbs)
		result, err := f.list()
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(result.Warnings, `database.name is "missing", which does not exist; create it with: odooboat db create missing`) {
			t.Errorf("%s: warnings = %q", name, result.Warnings)
		}
	}
}

func TestListDatabasesNotRunning(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	if _, err := f.list(); !errors.Is(err, ErrNotRunning) || Hint(err) != "run odooboat up" {
		t.Fatalf("before up = %v (hint %q), want ErrNotRunning", err, Hint(err))
	}
	f.mustUp()
	if _, err := f.service.Down(context.Background(), DownRequest{Selector: f.selector, Wait: WaitOptions{Policy: WaitFailFast}}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.list(); !errors.Is(err, ErrNotRunning) {
		t.Fatalf("after down = %v, want ErrNotRunning", err)
	}
}

// dropper records the confirmation questions and answers with answer.
type dropper struct {
	questions []string
	answer    bool
	err       error
}

func (d *dropper) confirm(_ context.Context, question string) (bool, error) {
	d.questions = append(d.questions, question)
	return d.answer, d.err
}

func (f *lifecycleFixture) drop(name string, confirm func(context.Context, string) (bool, error)) (DropDatabaseResult, error) {
	return f.service.DropDatabase(context.Background(), DropDatabaseRequest{
		Selector: f.selector, Name: name, Wait: WaitOptions{Policy: WaitFailFast}, Confirm: confirm})
}

func TestDropDatabase(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	fresh := func() *pgFake {
		fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3"), "ob-test-1": odooDatabase("18.0.1.3")})
		fake.filestores["demo"], fake.records["demo"] = true, true
		return fake
	}

	t.Run("removes the database, filestore and record", func(t *testing.T) {
		fake, yes := fresh(), &dropper{answer: true}
		result, err := f.drop("demo", yes.confirm)
		if err != nil {
			t.Fatal(err)
		}
		if want := []ResourceKind{ResourceDatabase, ResourceFilestore, ResourceDatasetRecord}; !slices.Equal(result.Removed, want) {
			t.Fatalf("removed = %v, want %v", result.Removed, want)
		}
		if _, ok := fake.dbs["demo"]; ok || fake.filestores["demo"] || fake.records["demo"] {
			t.Fatalf("demo left: db %v, filestore %v, record %v", fake.dbs["demo"], fake.filestores["demo"], fake.records["demo"])
		}
		if !slices.Equal(yes.questions, []string{`Drop database "demo" and its filestore?`}) {
			t.Fatalf("questions = %q", yes.questions)
		}
	})
	t.Run("only what exists", func(t *testing.T) {
		fake := f.databases(map[string]*fakeDatabase{})
		fake.filestores["gone"] = true
		result, err := f.drop("gone", (&dropper{answer: true}).confirm)
		if err != nil || !slices.Equal(result.Removed, []ResourceKind{ResourceFilestore}) {
			t.Fatalf("drop gone = %v, %v", result.Removed, err)
		}
		for _, c := range fake.calls {
			if strings.Contains(c.script, "DROP DATABASE") {
				t.Fatal("a missing database was dropped")
			}
		}
	})
	t.Run("nothing exists", func(t *testing.T) {
		fresh()
		ask := &dropper{answer: true}
		_, err := f.drop("nope", ask.confirm)
		if !errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), `has no database "nope"`) || Hint(err) != "odooboat db list" {
			t.Fatalf("drop nope = %v (hint %q)", err, Hint(err))
		}
		if len(ask.questions) != 0 {
			t.Fatal("asked to drop nothing")
		}
	})
	t.Run("not confirmed", func(t *testing.T) {
		for name, confirm := range map[string]func(context.Context, string) (bool, error){
			"declined": (&dropper{answer: false}).confirm, "nil": nil,
		} {
			fake := fresh()
			if _, err := f.drop("demo", confirm); !errors.Is(err, ErrNotConfirmed) {
				t.Fatalf("%s: err = %v, want ErrNotConfirmed", name, err)
			}
			if _, ok := fake.dbs["demo"]; !ok || !fake.filestores["demo"] || !fake.records["demo"] {
				t.Fatalf("%s: something was removed", name)
			}
		}
	})
	t.Run("confirmation fails", func(t *testing.T) {
		fake := fresh()
		boom := errors.New("boom")
		if _, err := f.drop("demo", (&dropper{err: boom}).confirm); !errors.Is(err, boom) {
			t.Fatalf("err = %v, want boom", err)
		}
		if _, ok := fake.dbs["demo"]; !ok {
			t.Fatal("dropped after a failed confirmation")
		}
	})
	t.Run("invalid name", func(t *testing.T) {
		fake := fresh()
		if _, err := f.drop("-x", (&dropper{answer: true}).confirm); !errors.Is(err, ErrDatabase) {
			t.Fatalf("err = %v, want ErrDatabase", err)
		}
		if len(fake.calls) != 0 {
			t.Fatalf("an invalid name reached psql: %+v", fake.calls)
		}
	})
	t.Run("reserved name", func(t *testing.T) {
		fake := fresh()
		if _, err := f.drop("ob-test-1", (&dropper{answer: true}).confirm); err != nil {
			t.Fatal(err)
		}
		if _, ok := fake.dbs["ob-test-1"]; ok {
			t.Fatal("ob-test-1 not dropped")
		}
	})
	t.Run("drop fails after closing, a second drop finishes", func(t *testing.T) {
		fake := fresh()
		fake.failOn = "DROP DATABASE"
		_, err := f.drop("demo", (&dropper{answer: true}).confirm)
		if !errors.Is(err, ErrDatabase) {
			t.Fatalf("err = %v, want ErrDatabase", err)
		}
		if d, ok := fake.dbs["demo"]; !ok || d.allowConnections || !fake.filestores["demo"] {
			t.Fatalf("after a failed DROP: db %+v, filestore %v", d, fake.filestores["demo"])
		}
		if !strings.Contains(err.Error(), `database "demo" is left closed to connections`) ||
			!strings.Contains(Hint(err), "odooboat db drop demo") {
			t.Fatalf("failed DROP = %v (hint %q), want it to say demo is closed and how to finish", err, Hint(err))
		}
		fake.failOn = ""
		if _, err := f.drop("demo", (&dropper{answer: true}).confirm); err != nil {
			t.Fatal(err)
		}
		if _, ok := fake.dbs["demo"]; ok || fake.filestores["demo"] || fake.records["demo"] {
			t.Fatal("second drop left something")
		}
	})
	t.Run("a failing existence check is an error, not absence", func(t *testing.T) {
		fake := fresh()
		fake.testExit = 127
		if _, err := f.drop("demo", (&dropper{answer: true}).confirm); err == nil {
			t.Fatal("drop succeeded although the filestore could not be checked")
		}
		if _, ok := fake.dbs["demo"]; !ok || !fake.filestores["demo"] {
			t.Fatal("something was removed after a failed check")
		}
	})
	t.Run("errors do not claim a selection failed", func(t *testing.T) {
		fresh()
		_, err := f.drop("-x", (&dropper{answer: true}).confirm)
		if strings.Contains(err.Error(), "selection") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("partial failure", func(t *testing.T) {
		fake := fresh()
		fake.failOn = "filestore"
		_, err := f.drop("demo", (&dropper{answer: true}).confirm)
		var partial *PartialError
		if !errors.As(err, &partial) || !strings.Contains(partial.Completed(), "database removed") {
			t.Fatalf("err = %v, want a PartialError naming the removed database", err)
		}
		if hint := Hint(err); !strings.Contains(hint, "odooboat db drop demo") || strings.Contains(hint, "up") {
			t.Fatalf("partial hint = %q, want db drop again", hint)
		}
		if _, ok := fake.dbs["demo"]; ok {
			t.Fatal("the database should be gone")
		}
	})
}

func TestDropDatabaseUnbound(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	before := snapshotState(t, f.root)
	if _, err := f.drop("demo", (&dropper{answer: true}).confirm); !errors.Is(err, ErrNotRunning) || Hint(err) != "run odooboat up" {
		t.Fatalf("unbound drop = %v (hint %q), want ErrNotRunning", err, Hint(err))
	}
	if after := snapshotState(t, f.root); after != before {
		t.Fatalf("an unbound drop wrote workspace state:\nbefore %q\nafter  %q", before, after)
	}
}

// snapshotState lists the files under root's workspace state directories,
// with their content.
func snapshotState(t *testing.T, root string) string {
	t.Helper()
	var files []string
	for _, dir := range []string{filepath.Join(root, ".odooboat"), filepath.Join(root, ".git", "odooboat")} {
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				content, _ := os.ReadFile(p)
				files = append(files, p+"="+string(content))
			}
			return nil
		})
	}
	return strings.Join(files, "\n")
}

// session answers started sessions: the helper create command, or any
// other command as exec answers it.
func (p *pgFake) session(req runtime.ExecRequest) (stdout, stderr string, code int) {
	if slices.Contains(req.Cmd, envspec.HelperPath) && slices.Contains(req.Cmd, "create") {
		return p.helperCreate(req)
	}
	if slices.Contains(req.Cmd, envspec.HelperPath) && slices.Contains(req.Cmd, "adapt") {
		return p.helperAdapt(req)
	}
	if slices.Contains(req.Cmd, envspec.HelperPath) && slices.Contains(req.Cmd, "manifest") {
		if p.manifestFail {
			return "", "Traceback\nRuntimeError: injected\n", 2
		}
		return `{"protocol":1,"ok":true,"manifest":{"major_version":"18.0","odoo_dump":"1"},"problems":[]}` + "\n", "", 0
	}
	out, code := p.exec(req)
	if code != 0 {
		return "", out, code
	}
	return out, "", 0
}

// helperCreate plays the helper create command: it creates the database
// hidden with its filestore, as Odoo does, then reports.
func (p *pgFake) helperCreate(req runtime.ExecRequest) (stdout, stderr string, code int) {
	var request map[string]any
	if req.Stdin != nil {
		body, _ := io.ReadAll(req.Stdin)
		_ = json.Unmarshal(body, &request)
	}
	p.createRequests = append(p.createRequests, request)
	if p.helperStarted != nil {
		close(p.helperStarted)
	}
	if p.createCrash {
		return "", "Traceback (most recent call last):\nImportError: boom\n", 2
	}
	name, _ := request["name"].(string)
	p.dbs[name] = &fakeDatabase{owner: envspec.StagingRole, allowConnections: true, latestVersion: ptr("18.0.1.3")}
	p.filestores[name] = true
	report := map[string]any{"protocol": 1, "ok": len(p.createProblems) == 0, "series": "18.0", "problems": p.createProblems}
	if report["problems"] == nil {
		report["problems"] = []string{}
	}
	out, _ := json.Marshal(report)
	if len(p.createProblems) > 0 {
		return string(out) + "\n", "odoo: CREATE DATABASE failed\n", 1
	}
	return string(out) + "\n", "", 0
}

func ptr[T any](v T) *T { return &v }

func TestListDatabasesProvenance(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	first := f.mustUp()
	fake := f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3"), "manual": odooDatabase("18.0.1.3")})
	fake.records["demo"], fake.recordContent["demo"] = true, `{"schema":1,"origin":{"kind":"created","time":"2026-12-01T10:00:00Z"},"series":"18.0"}`
	fake.records["gone"], fake.recordContent["gone"] = true, `{"schema":1,"origin":{"kind":"cloned","time":"2026-12-01T10:00:00Z"}}`

	result, err := f.list()
	if err != nil {
		t.Fatal(err)
	}
	origins := map[string]*DatasetOrigin{}
	for _, d := range result.Databases {
		origins[d.Name] = d.Origin
	}
	if o := origins["demo"]; o == nil || o.Kind != "created" || o.Time.IsZero() {
		t.Errorf("demo origin = %+v", o)
	}
	if o := origins["manual"]; o != nil {
		t.Errorf("manual origin = %+v, want unknown", o)
	}
	if _, listed := origins["gone"]; listed || len(result.Databases) != 2 {
		t.Errorf("databases = %+v", result.Databases)
	}
	if len(result.Warnings) != 0 {
		t.Errorf("warnings = %q", result.Warnings)
	}

	f.engine.containers[f.name(first, runtime.RoleOdoo)].State = runtime.ContainerExited
	result, err = f.list()
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Databases) != 2 || result.Databases[0].Origin != nil ||
		!slices.Equal(result.Warnings, []string{"dataset records could not be read; provenance is unknown"}) {
		t.Fatalf("with odoo stopped: %+v, warnings %q", result.Databases, result.Warnings)
	}
}

// helperAdapt plays the helper adapt command.
func (p *pgFake) helperAdapt(req runtime.ExecRequest) (stdout, stderr string, code int) {
	call := adaptCall{neutralize: slices.Contains(req.Cmd, "--neutralize"), reset: slices.Contains(req.Cmd, "--reset-identity")}
	if i := slices.Index(req.Cmd, "--db"); i >= 0 && i+1 < len(req.Cmd) {
		call.db = req.Cmd[i+1]
	}
	p.adaptRequests = append(p.adaptRequests, call)
	if p.adaptStarted != nil {
		close(p.adaptStarted)
	}
	if p.adaptCrash {
		return "", "Traceback (most recent call last):\nImportError: boom\n", 2
	}
	if d := p.dbs[call.db]; d != nil && call.neutralize {
		d.neutralized = true
	}
	report := map[string]any{"protocol": 1, "ok": len(p.adaptProblems) == 0, "neutralized": call.neutralize,
		"problems": append([]string{}, p.adaptProblems...)}
	out, _ := json.Marshal(report)
	if len(p.adaptProblems) > 0 {
		return string(out) + "\n", "odoo: adapt failed\n", 1
	}
	return string(out) + "\n", "", 0
}

// load plays psql or pg_restore loading an ob-restore- database.
// load plays the load of a backup, which only the role made for it may do.
func (p *pgFake) load(db, role, body string) (string, int) {
	if role != db || !p.roles[role] {
		return "FATAL: role \"" + role + "\" may not load \"" + db + "\"\n", 2
	}
	p.loads[db] = body
	if p.loadFail {
		p.dbs[db].empty, p.dbs[db].loader = false, role
		return "psql:<stdin>:12: ERROR:  injected\n", 3
	}
	if d, ok := p.dbs[db]; ok {
		d.empty, d.loader = false, role
		switch p.restoredVersion {
		case "none":
		case "":
			d.latestVersion = ptr("18.0.1.3")
		default:
			d.latestVersion = ptr(p.restoredVersion)
		}
	}
	return "", 0
}

func TestRoleFor(t *testing.T) {
	for db, want := range map[string]string{"postgres": "postgres", "prod": "odoo", "ob-restore-1": "odoo", "odooboat_template": "odoo"} {
		if got := roleFor(db); got != want {
			t.Errorf("roleFor(%q) = %q, want %q", db, got, want)
		}
	}
}

// Every command starts in the maintenance database, so a cluster of an
// earlier build is recognised there.
func TestUnconvertedCluster(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	f.databases(map[string]*fakeDatabase{"demo": odooDatabase("18.0.1.3")}).unconverted = true
	_, err := f.list()
	if !errors.Is(err, ErrIncompatibleData) || errors.Is(err, ErrDatabase) || !strings.Contains(err.Error(), "was made by an earlier odooboat") ||
		Hint(err) != "use the odooboat build that made it, or convert the cluster (ADR 0015 §6)" {
		t.Fatalf("err = %v (hint %q)", err, Hint(err))
	}
}

// A function of a dataset may rename Odoo's other databases, so a name read
// from the cluster never becomes a connection string, which could name the
// superuser (ADR 0015 §1).
func TestDatabaseNameIsNotAConnectionString(t *testing.T) {
	for _, name := range []string{"dbname=prod user=postgres", "postgresql://postgres@/prod", `it's a \ name`} {
		if db, user := connection(connectTo(name)); db != name || user != "" {
			t.Errorf("connectTo(%q) = %q, read as database %q, user %q", name, connectTo(name), db, user)
		}
	}

	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	const hostile = "dbname=prod user=postgres"
	closed := odooDatabase("18.0.1.3")
	closed.allowConnections = false
	fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("18.0.1.3"), hostile: odooDatabase("18.0.1.3"), "x'; id; '": closed})
	result, err := f.service.ListDatabases(context.Background(), DatabaseListRequest{Selector: f.selector})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Databases) != 3 || len(fake.scriptsTo(hostile)) != 1 {
		t.Errorf("databases %+v, scripts to the renamed one %d", result.Databases, len(fake.scriptsTo(hostile)))
	}
	if w := strings.Join(result.Warnings, "\n"); !strings.Contains(w, "closed to connections") || strings.Contains(w, "ALTER DATABASE") {
		t.Errorf("a command to paste must not hold such a name: %q", w)
	}
}

// A leftover's name leads to its filestore: one that is no dataset name
// could lead to another's.
func TestLeftoverThrowawayWithInvalidName(t *testing.T) {
	f := newLifecycle(t, newResourceEngine(t), "")
	f.mustUp()
	const hostile = "ob-test-/../prod"
	leftover, invalid := odooDatabase("18.0.1.3"), odooDatabase("18.0.1.3")
	leftover.owner, invalid.owner = envspec.StagingRole, envspec.StagingRole
	fake := f.databases(map[string]*fakeDatabase{"prod": odooDatabase("18.0.1.3"), "ob-test-1": leftover, hostile: invalid})
	fake.filestores["prod"] = true
	b, release, err := f.service.connectBound(context.Background(), f.selector)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	pg, err := b.running(context.Background(), runtime.RolePostgres)
	if err != nil {
		t.Fatal(err)
	}
	odoo, err := b.running(context.Background(), runtime.RoleOdoo)
	if err != nil {
		t.Fatal(err)
	}
	if err := b.removeLeftoverThrowaways(context.Background(), pg, odoo, newTracker(nil)); err != nil {
		t.Fatal(err)
	}
	if fake.dbs["ob-test-1"] != nil || fake.dbs[hostile] == nil || !fake.filestores["prod"] {
		t.Errorf("databases %v, filestores %v", fake.dbs, fake.filestores)
	}
}
