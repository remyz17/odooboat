"""Odooboat helper (ADR 0008 §12).

Embedded in the odooboat binary and copied into every environment image at
/opt/odooboat/helper, never into base images, so its protocol always matches
the binary. Standard library only, written for the oldest Python version of
the matrix.

    python -I odooboat_helper.py check --series 18.0 --postgres-major 16

prints a JSON report and exits 1 when a check fails.

    python -I odooboat_helper.py ready --url http://127.0.0.1:8069/web/health

makes one request from inside the container and prints a JSON report; it
exits 1 when the server is not ready yet. The caller polls (ADR 0009 §5).

    python -I odooboat_helper.py create --config CONF --staging-role ROLE < request.json

creates a database owned by ROLE until odooboat publishes it, verifies it,
installs the requested modules, and prints a JSON report; it exits 1 when
the database is not what was requested (ADR 0012 §5, A2, A3).

    python -I odooboat_helper.py module --config CONF --request request.json

installs, updates or uninstalls modules through ir.module.module in this
process, and prints one JSON result with Odoo's warnings as data on the
original stdout; anything else written to stdout goes to stderr. It exits 1
when the action was refused or raised (ADR 0013 §5, A1).

    python -I odooboat_helper.py test --config CONF --request request.json

installs or updates modules with their tests enabled, through Odoo's own
server, and prints one JSON result: counts, failures with their location,
and skips. It exits 1 unless every module loaded and no test failed (ADR
0014 §4, A1).
"""

import argparse
import importlib.util
import json
import logging
import os
import re
import signal
import subprocess
import sys
import threading
import time
import traceback
import urllib.error
import urllib.request

PROTOCOL = 1
SOURCE_ROOT = "/opt/odoo"
COMMUNITY = os.path.join(SOURCE_ROOT, "community")

# Same reading as internal/source.ReadSeries: one top-level assignment.
VERSION_INFO = re.compile(
    r"""^version_info[ \t]*=[ \t]*\([ \t]*(\d+|'saas~\d+'|"saas~\d+")[ \t]*,[ \t]*(\d+)[ \t]*,""",
    re.MULTILINE,
)
PG_DUMP_VERSION = re.compile(r"\(PostgreSQL\) (\d+)(?:\.\d+)?")


def read_series(community):
    """Return the series of a community tree, or None if it has no release.py."""
    path = os.path.join(community, "odoo", "release.py")
    try:
        with open(path, encoding="utf-8") as handle:
            content = handle.read()
    except FileNotFoundError:
        return None
    matches = VERSION_INFO.findall(content)
    if len(matches) != 1:
        raise ValueError("%s: expected one version_info assignment, found %d" % (path, len(matches)))
    major, minor = matches[0]
    return "%s.%s" % (major.strip("'\""), minor)


def odoo_outside_sources():
    """Return where odoo is importable from outside the source root, if anywhere."""
    spec = importlib.util.find_spec("odoo")
    if spec is None:
        return None
    locations = list(spec.submodule_search_locations or []) or [spec.origin or ""]
    outside = [p for p in locations if not os.path.realpath(p).startswith(SOURCE_ROOT + os.sep)]
    return outside[0] if outside else None


def pg_dump_major():
    output = subprocess.run(["pg_dump", "--version"], check=True, capture_output=True, text=True).stdout
    match = PG_DUMP_VERSION.search(output)
    if not match:
        raise ValueError("unrecognised pg_dump version: %r" % output.strip())
    return int(match.group(1))


def check(series, postgres_major, community=COMMUNITY):
    report = {
        "protocol": PROTOCOL,
        "python": "%d.%d" % sys.version_info[:2],
        "problems": [],
    }
    problems = report["problems"]

    location = odoo_outside_sources()
    if location:
        problems.append("odoo is importable outside %s: %s" % (SOURCE_ROOT, location))

    try:
        report["postgresClient"] = pg_dump_major()
        if report["postgresClient"] != postgres_major:
            problems.append("pg_dump is PostgreSQL %d, expected %d" % (report["postgresClient"], postgres_major))
    except (OSError, subprocess.CalledProcessError, ValueError) as error:
        problems.append("pg_dump: %s" % error)

    # Sources are present only in embedded mode; mounted ones arrive at run time.
    try:
        detected = read_series(community)
    except ValueError as error:
        problems.append(str(error))
        detected = None
    if detected is not None:
        report["series"] = detected
        if detected != series:
            problems.append("community source is series %s, expected %s" % (detected, series))
    return report


def ready(url, timeout=5.0):
    """Report whether url answers 200. Never raises for a server not up yet."""
    report = {"protocol": PROTOCOL, "ready": False}
    try:
        with urllib.request.urlopen(url, timeout=timeout) as response:
            report["status"] = response.status
    except urllib.error.HTTPError as error:
        report["status"] = error.code
    except (urllib.error.URLError, OSError, ValueError) as error:
        report["error"] = str(getattr(error, "reason", error))
    report["ready"] = report.get("status") == 200
    return report


def series_of(latest_version):
    """The series of a module version: its first two components."""
    parts = (latest_version or "").split(".")
    return "%s.%s" % (parts[0], parts[1]) if len(parts) >= 2 else ""


def creation_call(db_module):
    """Pick the creation function the series offers (ADR 0012 A2.1).

    20.0 has odoo.modules.db.create with keyword-only arguments; 16.0 to
    19.0 have odoo.service.db.exp_create_database. Return the module that
    holds _create_empty_database and a call taking (name, request).
    """
    if hasattr(db_module, "create"):
        def call(name, req):
            return db_module.create(name, demo=req["demo"], user_login=req["login"],
                                    user_password=req["password"], lang=req["language"],
                                    country_code=req["country"])
    else:
        def call(name, req):
            return db_module.exp_create_database(name, req["demo"], req["language"], req["password"],
                                                 req["login"], req["country"])
    return db_module, call


def hide_on_create(module, hide):
    """Run hide(name) right after Odoo's own CREATE DATABASE (ADR 0012 A3).

    Return a state whose "hidden" says whether the wrapper ran: it only
    works while Odoo looks the function up as a module global, so every
    creation checks it.
    """
    original = module._create_empty_database
    state = {"hidden": False}

    def create_empty_database(name, *args, **kwargs):
        result = original(name, *args, **kwargs)
        hide(name)
        state["hidden"] = True
        return result

    module._create_empty_database = create_empty_database
    return state


def hidden_problems(state):
    return [] if state["hidden"] else ["database was not hidden during creation"]


def run_install(cmd, popen=subprocess.Popen, set_handler=signal.signal):
    """Run the module installation and own its lifetime.

    The child keeps the helper's stderr, so Odoo's log reaches odooboat. A
    SIGTERM or SIGINT to the helper stops the child before the helper
    exits: Odoo's prefork server (workers > 0) only queues SIGTERM, and a
    child left running would keep writing a database odooboat reported
    as interrupted.
    """
    child = popen(cmd, stdout=subprocess.DEVNULL)

    def stop(signum, frame):
        child.terminate()
        try:
            child.wait(timeout=5)
        except subprocess.TimeoutExpired:
            child.kill()
            child.wait()
        raise SystemExit(128 + signal.SIGTERM)

    set_handler(signal.SIGTERM, stop)
    set_handler(signal.SIGINT, stop)
    return child.wait()


def creation_problems(req, state):
    """Compare a created database with its request (ADR 0012 A2.2)."""
    problems = []
    base_state, base_demo, _ = state["base"]
    if base_state != "installed":
        problems.append("base is %s, expected installed" % base_state)
    if bool(base_demo) != bool(req["demo"]):
        problems.append("demo data is %s, expected %s" % ("on" if base_demo else "off", "on" if req["demo"] else "off"))
    if state["login"] != req["login"]:
        problems.append("admin login is %r, expected %r" % (state["login"], req["login"]))
    if req["language"] not in state["active_langs"]:
        problems.append("language %s is not active" % req["language"])
    elif state["admin_lang"] != req["language"]:
        problems.append("admin language is %s, expected %s" % (state["admin_lang"], req["language"]))
    country = req.get("country")
    if country and (state["country"] or "").upper() != country.upper():
        problems.append("company country is %s, expected %s" % (state["country"] or "none", country))
    return problems


def module_problems(requested, states):
    """Name each requested module that is not installed; Odoo exits 0 for an
    unknown module name, so only the state counts."""
    return ["module %s is %s, expected installed" % (m, states.get(m, "unknown"))
            for m in requested if m != "base" and states.get(m) != "installed"]


def install_command(python, config_path, name, modules, odoo_args):
    """The odoo-bin command that completes a created database, or None.

    base is never passed to -i: base is installed by creation, and on
    16.0 to 18.0, whose command line loads demo data by default, -i base
    would load base's demo data into a database created without it.
    """
    extra = [m for m in modules if m != "base"]
    if not extra and not odoo_args:
        return None
    cmd = [python, os.path.join(COMMUNITY, "odoo-bin"), "-c", config_path, "-d", name]
    if extra:
        cmd += ["-i", ",".join(extra)]
    return cmd + ["--stop-after-init", "--no-http"] + list(odoo_args)


def create_database(req, config_path, staging_role):
    """Create, verify and complete database req["name"]; never drops it."""
    sys.path.insert(0, COMMUNITY)
    import odoo
    import odoo.api
    import odoo.modules.registry
    import odoo.sql_db
    import odoo.tools
    from psycopg2 import sql

    config = odoo.tools.config
    config.parse_config(["-c", config_path])
    # exp_create_database refuses to run without it; this process only.
    config["list_db"] = True
    try:
        import odoo.modules.db as db_module
        if not hasattr(db_module, "create"):
            raise ImportError
    except ImportError:
        import odoo.service.db as db_module
    module, call = creation_call(db_module)

    def hide(name):
        db = odoo.sql_db.db_connect(config.get("db_system") or "postgres")
        with db.cursor() as cr:
            cr._cnx.autocommit = True
            cr.execute(sql.SQL("ALTER DATABASE {} OWNER TO {}").format(sql.Identifier(name), sql.Identifier(staging_role)))

    hidden = hide_on_create(module, hide)
    name = req["name"]
    call(name, req)

    def read_state():
        registry = odoo.modules.registry.Registry(name)
        with registry.cursor() as cr:
            env = odoo.api.Environment(cr, odoo.api.SUPERUSER_ID, {})
            base = env["ir.module.module"].search([("name", "=", "base")])
            admin = env.ref("base.user_admin")
            company = env.ref("base.main_company")
            cr.execute("SELECT name, state FROM ir_module_module")
            states = dict(cr.fetchall())
            current = {
                "base": (base.state, base.demo, base.latest_version),
                "login": admin.login, "admin_lang": admin.lang,
                "active_langs": env["res.lang"].search([]).mapped("code"),
                "country": company.country_id.code or None,
            }
        return current, states

    current, _ = read_state()
    report = {"protocol": PROTOCOL, "ok": False, "series": series_of(current["base"][2]), "problems": []}
    problems = report["problems"]
    problems.extend(hidden_problems(hidden))
    problems.extend(creation_problems(req, current))
    cmd = install_command(sys.executable, config_path, name, req["modules"], req["odoo_args"])
    if not problems and cmd:
        # A separate process, as an operator would run it; the registry of
        # this one is not reused.
        odoo.sql_db.close_db(name)
        odoo.modules.registry.Registry.delete(name)
        code = run_install(cmd)
        if code != 0:
            problems.append("module installation exited %d" % code)
        # The installation must not have changed what creation set, demo
        # data first.
        current, states = read_state()
        problems.extend(creation_problems(req, current))
        problems.extend(module_problems(req["modules"], states))
    odoo.sql_db.close_all()
    report["ok"] = not problems
    return report


IDENTITY_KEYS = ("database.secret", "database.uuid", "database.create_date", "web.base.url")


# The random keys must differ from the source's; the others are
# regenerated to values a source may already hold.
RANDOM_IDENTITY_KEYS = ("database.secret", "database.uuid")


def adapt_problems(before, after, neutralize, reset, neutralized_value, expected=None):
    """Check what adapt was asked to do (ADR 0012 A1.2, A2.3). expected maps
    each identity key to the value written."""
    problems = []
    if neutralize and str(neutralized_value).lower() != "true":
        problems.append("database.is_neutralized is %s, expected true"
                        % ("unset" if neutralized_value is None else neutralized_value))
    if reset:
        problems.extend("%s did not change" % k for k in RANDOM_IDENTITY_KEYS if before.get(k) == after.get(k))
        for k in IDENTITY_KEYS:
            if expected is not None and after.get(k) != expected.get(k):
                problems.append("%s is %s, expected %s" % (k, after.get(k), expected.get(k)))
    return problems


def param_setter(model):
    """The method that writes a system parameter: 20.0 removed set_param,
    and its own init writes with set_str."""
    return getattr(model, "set_str", None) or model.set_param


def _import_odoo():
    sys.path.insert(0, COMMUNITY)
    import odoo
    import odoo.api
    import odoo.modules.registry
    import odoo.sql_db
    import odoo.tools
    return odoo


def _load_odoo(config_path):
    odoo = _import_odoo()
    odoo.tools.config.parse_config(["-c", config_path])
    odoo.tools.config["list_db"] = True
    return odoo


def adapt_database(config_path, name, neutralize, reset):
    """Neutralize database name when asked, then give it a new identity
    when asked, while it is still hidden from Odoo (ADR 0012 A1.1)."""
    odoo = _load_odoo(config_path)
    import odoo.modules.neutralize

    def params():
        with odoo.sql_db.db_connect(name).cursor() as cr:
            cr.execute("SELECT key, value FROM ir_config_parameter WHERE key IN %s OR key = 'database.is_neutralized'",
                       (IDENTITY_KEYS + ("database.is_neutralized",),))
            return dict(cr.fetchall())

    before = params()
    written = None
    if neutralize:
        # On a cursor, before any registry loads, as Odoo's own restore does.
        with odoo.sql_db.db_connect(name).cursor() as cr:
            odoo.modules.neutralize.neutralize_database(cr)
    if reset:
        from odoo.addons.base.models.ir_config_parameter import _default_parameters
        registry = odoo.modules.registry.Registry(name)
        with registry.cursor() as cr:
            env = odoo.api.Environment(cr, odoo.api.SUPERUSER_ID, {})
            written = {}
            for key in IDENTITY_KEYS:
                written[key] = str(_default_parameters[key]())
                param_setter(env["ir.config_parameter"].sudo())(key, written[key])
        odoo.modules.registry.Registry.delete(name)
    after = params()
    odoo.sql_db.close_all()
    problems = adapt_problems(before, after, neutralize, reset, after.get("database.is_neutralized"), written)
    return {"protocol": PROTOCOL, "ok": not problems,
            "neutralized": bool(neutralize) and not any(p.startswith("database.is_neutralized") for p in problems),
            "problems": problems}


def manifest_function(service_db, modules_db):
    """Odoo's own backup manifest function: odoo.modules.db._dump_db_manifest
    on 20.0, odoo.service.db.dump_db_manifest before. Same fields on every
    series (spike)."""
    if modules_db is not None and hasattr(modules_db, "_dump_db_manifest"):
        return modules_db._dump_db_manifest
    return service_db.dump_db_manifest


def database_manifest(config_path, name):
    """The manifest Odoo's database manager writes for database name."""
    odoo = _load_odoo(config_path)
    try:
        import odoo.modules.db as modules_db
    except ImportError:
        modules_db = None
    service_db = None
    if modules_db is None or not hasattr(modules_db, "_dump_db_manifest"):
        import odoo.service.db as service_db
    fn = manifest_function(service_db, modules_db)
    try:
        with odoo.sql_db.db_connect(name).cursor() as cr:
            return fn(cr)
    finally:
        odoo.sql_db.close_all()


def read_records(directory):
    """Read the dataset records of directory (ADR 0012 §3): name -> object,
    or None when the file is not a JSON object. Temporary files of a write
    in progress start with a dot and are skipped."""
    try:
        entries = sorted(os.listdir(directory))
    except FileNotFoundError:
        return {}
    records = {}
    for entry in entries:
        path = os.path.join(directory, entry)
        if entry.startswith(".") or not entry.endswith(".json") or not os.path.isfile(path):
            continue
        try:
            with open(path, encoding="utf-8") as handle:
                record = json.load(handle)
        except (OSError, ValueError):
            record = None
        records[entry[:-len(".json")]] = record if isinstance(record, dict) else None
    return records


MESSAGE_LIMIT = 200

MODULE_METHODS = {
    "install": "button_immediate_install",
    "update": "button_immediate_upgrade",
    "uninstall": "button_immediate_uninstall",
}


# How Odoo's core names the module a message is about, from 16.0 to 20.0
# (odoo/modules/*.py and ir_module.py).
CORE_MODULE = re.compile(
    r"^module (\w+): "
    r"|^Module (\w+) demo data failed"
    r"|^The module (\w+) has an incompatible version"
    r"|^Couldn't load module (\w+)"
    r"|^Missing `\w+` key in manifest for '(\w+)'"
    r"|^The models .* have no access rules in module (\w+),"
    r"|^File .* is imported twice in module (\w+) ")

# What logging.captureWarnings writes: the file, the line, the category.
WARNING_PATH = re.compile(r"^(.+?):\d+: \w+: ")


def module_of(logger_name, message="", addons_paths=()):
    """The module a record is about: the one Odoo's core names in message,
    the one whose file raised a Python warning, or the one of a logger under
    odoo.addons.<name>; else ""."""
    if logger_name.startswith("odoo.modules.") or logger_name == "odoo.addons.base.models.ir_module":
        match = CORE_MODULE.match(message)
        if match:
            return match.group(match.lastindex)
    if logger_name == "py.warnings":
        match = WARNING_PATH.match(message)
        return module_of_path(match.group(1), addons_paths) if match else ""
    parts = logger_name.split(".")
    if len(parts) >= 3 and parts[0] == "odoo" and parts[1] == "addons":
        return parts[2]
    return ""


def module_of_path(path, addons_paths):
    """The module of addons_paths that holds the file path, else ""."""
    inside = [path[len(root):] for root in (p.rstrip("/") + "/" for p in addons_paths) if path.startswith(root)]
    if not inside:
        return ""
    name, slash, _ = min(inside, key=len).partition("/")  # of nested paths, the deepest
    return name if slash else ""


class MessageCollector:
    """Records merged on (level, logger, message), in order of first
    appearance; at most limit distinct ones are kept, truncated counts the
    others (ADR 0013 §6)."""

    def __init__(self, limit=MESSAGE_LIMIT):
        self.limit = limit
        self.truncated = 0
        self._kept = {}
        self._dropped = set()

    def add(self, level, logger, message, traceback_text):
        key = (level, logger, message)
        kept = self._kept.get(key)
        if kept is not None:
            kept["count"] += 1
            return
        if len(self._kept) >= self.limit:
            if key not in self._dropped:
                self._dropped.add(key)
                self.truncated += 1
            return
        addons_paths = getattr(sys.modules.get("odoo.addons"), "__path__", ())
        self._kept[key] = {"level": level, "logger": logger, "module": module_of(logger, message, addons_paths),
                           "message": message, "traceback": traceback_text, "count": 1}

    def messages(self):
        return list(self._kept.values())


class CaptureHandler(logging.Handler):
    """Feeds WARNING and above to a collector. The level name comes from the
    number: Odoo's colored formatter rewrites record.levelname."""

    def __init__(self, collector, level=logging.WARNING):
        logging.Handler.__init__(self, level)
        self.collector = collector

    def emit(self, record):
        try:
            text = ""
            if record.exc_info:
                text = "".join(traceback.format_exception(*record.exc_info)).rstrip("\n")
            self.collector.add(logging.getLevelName(record.levelno).lower(), record.name, record.getMessage(), text)
        except Exception:
            self.handleError(record)


def module_request_problems(action, requested, states, confirmed=(), downstream=()):
    """What makes a module request impossible, checked after update_list()
    and before any change (ADR 0013 §5 step 4). states maps the names
    known to the database to their state."""
    problems = []
    for name in requested:
        state = states.get(name)
        if action == "uninstall" and name == "base":
            problems.append("base cannot be uninstalled")
        elif state is None:
            problems.append("module %s is unknown" % name)
        elif action == "install" and state == "uninstallable":
            problems.append("module %s is not installable" % name)
        elif action == "update" and state != "installed":
            problems.append("module %s is not installed" % name)
    if action == "uninstall":
        extra = sorted(set(downstream) - set(confirmed) - set(requested))
        if extra:
            problems.append("uninstalling %s also uninstalls %s, which %s not confirmed"
                            % (", ".join(requested), ", ".join(extra), "was" if len(extra) == 1 else "were"))
    return problems


def module_outcome(action, requested, ok, before, after):
    """The outcome of one module, from its (state, version) before and after
    the run; None is a module the database did not know."""
    state_before, version_before = before or ("", "")
    state_after, version_after = after or ("", "")
    if state_after == "installed" and state_before != "installed":
        return "installed"
    if state_before == "installed" and state_after == "uninstalled":
        return "uninstalled"
    if state_before == "installed" and state_after == "installed" and (
            version_before != version_after or (action == "update" and requested and ok)):
        return "updated"
    if requested and not ok:
        return "failed"
    return "unchanged"


def module_reports(action, requested, ok, before, after):
    """The requested modules in request order, then every other module whose
    state or version changed, by name."""
    changed = sorted(n for n in set(before) | set(after) if n not in requested and before.get(n) != after.get(n))
    reports = []
    for name in list(requested) + changed:
        b, a = before.get(name), after.get(name)
        reports.append({
            "name": name, "requested": name in requested,
            "before": b[0] if b else "", "after": a[0] if a else "",
            "version_before": b[1] if b else "", "version_after": a[1] if a else "",
            "outcome": module_outcome(action, name in requested, ok, b, a),
        })
    return reports


def _module_states(cr):
    cr.execute("SELECT name, state, latest_version FROM ir_module_module")
    return {name: (state, version or "") for name, state, version in cr.fetchall()}


def run_module(config_path, request):
    """Installs, updates or uninstalls request["modules"] on
    request["database"] with the Apps screen's methods (ADR 0013 §5). No
    SIGTERM handler: the default disposition ends the process at once and
    PostgreSQL rolls back the open transaction (A1.2)."""
    odoo = _load_odoo(config_path)
    collector = MessageCollector()
    logging.getLogger().addHandler(CaptureHandler(collector))
    action, database = request["action"], request["database"]
    modules = list(request["modules"])
    confirmed = list(request.get("confirmed") or [])
    if action not in MODULE_METHODS:
        raise ValueError("unknown action %r" % action)

    before, problems, error = {}, [], None
    # Read before the registry: a module that fails to import makes
    # Registry() raise, and the report must still compare with the start.
    try:
        with odoo.sql_db.db_connect(database).cursor() as cr:
            before = _module_states(cr)
        registry = odoo.modules.registry.Registry(database)
        with registry.cursor() as cr:
            env = odoo.api.Environment(cr, odoo.api.SUPERUSER_ID, {})
            model = env["ir.module.module"]
            model.update_list()
            before = _module_states(cr)
            records = model.search([("name", "in", modules)])
            downstream = records.downstream_dependencies().mapped("name") if action == "uninstall" else []
            problems = module_request_problems(action, modules, {n: s for n, (s, _) in before.items()},
                                               confirmed, downstream)
            if not problems:
                getattr(records, MODULE_METHODS[action])()
    except Exception as exc:  # the action's failure is the result, never raised
        error = {"type": type(exc).__name__, "message": str(exc), "traceback": traceback.format_exc().rstrip("\n")}
    try:
        with odoo.sql_db.db_connect(database).cursor() as cr:
            after = _module_states(cr)
    finally:
        odoo.sql_db.close_all()
    ok = error is None and not problems
    return {"protocol": PROTOCOL, "ok": ok,
            "modules": module_reports(action, modules, ok, before, after),
            "messages": collector.messages(), "messages_truncated": collector.truncated,
            "error": error, "problems": problems}


def _error(exc):
    return {"type": type(exc).__name__, "message": str(exc),
            "traceback": "".join(traceback.format_exception(type(exc), exc, exc.__traceback__)).rstrip("\n")}


# The caller refuses a result over 8 MiB.
RESULT_LIMIT = 7 << 20
# What an error or a log message keeps of each of its texts.
TEXT_LIMIT = 100000


def bounded_json(report, limit):
    """report as JSON of at most limit bytes. Texts are cut, then the last
    messages, then the last failures, are dropped and counted."""
    report = dict(report)
    report["messages"] = [_cut(m) for m in report["messages"]]
    if report.get("error"):
        report["error"] = _cut(report["error"])
    text = json.dumps(report, sort_keys=True, ensure_ascii=False)
    for key in ("messages", "failures"):
        while report.get(key) and len(text.encode("utf-8", "backslashreplace")) > limit:
            dropped = (len(report[key]) + 7) // 8
            report[key] = report[key][:-dropped]
            report[key + "_truncated"] += dropped
            text = json.dumps(report, sort_keys=True, ensure_ascii=False)
    return text


def _cut(entry):
    return dict(entry, message=shorten(entry["message"], TEXT_LIMIT, "head"),
                traceback=shorten(entry["traceback"], TEXT_LIMIT, "tail"))


def _report_main(run, config_path, request_path, empty):
    """Writes what run(config_path, request) reports, with fd 1 pointed at
    fd 2, so that a print from Odoo or module code cannot corrupt the result
    written on the saved stdout. empty is the report run did not make; it is
    marked unfinished, because Odoo then may not have reset the states of
    the modules: it does so on an Exception, not on sys.exit()."""
    # A lone surrogate becomes \\udcxx, which is its JSON escape.
    out = os.fdopen(os.dup(1), "w", encoding="utf-8", errors="backslashreplace")
    sys.stdout.flush()
    os.dup2(2, 1)
    sys.stdout = sys.stderr
    try:
        with open(request_path, encoding="utf-8") as handle:
            request = json.load(handle)
        report = run(config_path, request)
    except (Exception, SystemExit) as exc:  # every failure is reported, never raised
        report = dict(empty, ok=False, unfinished=True, error=_error(exc))
    out.write(bounded_json(report, RESULT_LIMIT) + "\n")
    out.flush()
    return 0 if report["ok"] else 1


def module_main(config_path, request_path):
    return _report_main(run_module, config_path, request_path,
                        {"protocol": PROTOCOL, "modules": [], "messages": [], "messages_truncated": 0, "problems": []})


# What a failure keeps of its message and traceback: one test comparing two
# large documents must not cost the whole result (ADR 0014 A2).
FAILURE_LIMIT = 200
FAILURE_NAME_LIMIT = 500  # a subtest's name holds its parameters; also for skip reasons
FAILURE_MESSAGE_LIMIT = 2000
FAILURE_TRACEBACK_LIMIT = 16000

# The kinds of failure and the count each one adds to.
FAILURE_COUNTS = {"failure": "failed", "error": "errors"}

RESULT_HOOKS = ("startTest", "stopTest", "addSuccess", "addSkip", "addError", "addFailure", "logError",
                "getErrorCallerInfo", "_exc_info_to_string")

MODULE_TEST_SUMMARY = re.compile(r"^Module \S+: \d+ failures, \d+ errors of \d+ tests$")


def test_filter(modules, tags):
    """The --test-tags of a run: the tests of the requested modules, unless
    the caller chose."""
    return tags or ",".join("/" + name for name in modules)


def test_arguments(config_path, request):
    """The command line odoo-bin would get. Tests need the threaded server.
    request["update"] are the modules already installed: 19.0 and 20.0 do
    nothing for them with -i, and -i base loads demo data before 19.0."""
    update = request["update"]
    install = [name for name in request["modules"] if name not in update]
    actions = (["-i", ",".join(install)] if install else []) + (["-u", ",".join(update)] if update else [])
    return ["-c", config_path, "-d", request["database"]] + actions + [
            "--test-tags", test_filter(request["modules"], request["tags"]),
            "--stop-after-init", "--workers", "0"]


def test_name(test_id):
    """(module, name) of a unittest id: Class.method, with the parameters of
    a subtest, or Class.setUpClass for a class-level event. An id outside
    odoo.addons is its own name."""
    path, _, params = test_id.partition(" ")
    hook = ""
    if params.startswith("(odoo.addons."):
        path, hook, params = params.strip("()"), path, ""
    parts = path.split(".")
    if parts[:2] != ["odoo", "addons"] or len(parts) < 5:
        return "", test_id
    name = "%s.%s" % (parts[-1], hook) if hook else ".".join(parts[-2:])
    return parts[2], name + (" " + params if params else "")


def shorten(text, limit, keep):
    """text cut to limit characters, keeping its head or its tail."""
    if len(text) <= limit:
        return text
    mark = "[… %d characters cut]" % (len(text) - limit)
    return text[:limit] + mark if keep == "head" else mark + text[-limit:]


def is_test_summary(logger, message):
    """Whether a record only repeats the outcome of tests (ADR 0014 A1.5)."""
    if logger == "odoo.tests.result":
        return True
    return logger == "odoo.modules.loading" and bool(
        MODULE_TEST_SUMMARY.match(message) or message.startswith("At least one test failed"))


class TestRecorder:
    """The outcomes of a run, counted per test method: Odoo's own totals
    count each subtest and each retry (ADR 0014 A1.3)."""

    def __init__(self, limit=FAILURE_LIMIT):
        self.limit = limit
        self.phase = ""
        self.failures = []
        self.failures_truncated = 0
        self.skips = {}  # reason -> names
        self.reporting = threading.local()  # .active while Odoo logs a failure
        self._methods = {}
        self._class_events = []  # (module, count key)

    def start(self, test_id):
        # A test starts again on a retry, whose first failure is not
        # recorded, or when it runs in both phases: the worst outcome counts.
        method = self._methods.setdefault(test_id, {"outcomes": set(), "duration": 0.0})
        method["started"] = time.monotonic()

    def stop(self, test_id):
        method = self._methods[test_id]
        method["duration"] += time.monotonic() - method["started"]

    def passed(self, test_id):
        self._methods[test_id]["outcomes"].add("passed")

    def skipped(self, test_id, reason):
        module, name = test_name(test_id)
        self.skips.setdefault(shorten(str(reason), FAILURE_NAME_LIMIT, "head"), []).append(
            shorten(name, FAILURE_NAME_LIMIT, "head"))
        self._add(test_id, module, "skipped")

    def failed(self, test_id, method_id, kind, file, line, message, traceback_text):
        module, name = test_name(test_id)
        self._add(method_id, module, FAILURE_COUNTS[kind])
        if len(self.failures) >= self.limit:
            self.failures_truncated += 1
            return
        self.failures.append({"test": shorten(name, FAILURE_NAME_LIMIT, "head"), "module": module, "phase": self.phase, "kind": kind, "file": file, "line": line,
                              "message": shorten(message, FAILURE_MESSAGE_LIMIT, "head"),
                              "traceback": shorten(traceback_text, FAILURE_TRACEBACK_LIMIT, "tail")})

    def _add(self, method_id, module, outcome):
        if method_id in self._methods:
            self._methods[method_id]["outcomes"].add(outcome)
        else:
            self._class_events.append((module, outcome))

    def modules(self):
        """The modules something was recorded for."""
        names = {test_name(test_id)[0] for test_id in self._methods}
        return (names | {module for module, _ in self._class_events}) - {""}

    def counts(self, module=None):
        """The counts of module, or of the whole run."""
        counts = {"run": 0, "passed": 0, "failed": 0, "errors": 0, "skipped": 0, "duration": 0.0}
        for test_id, method in self._methods.items():
            if module is not None and test_name(test_id)[0] != module:
                continue
            counts["run"] += 1
            counts["duration"] += method["duration"]
            for outcome in ("errors", "failed", "skipped", "passed"):  # the worst one counts
                if outcome in method["outcomes"]:
                    counts[outcome] += 1
                    break
        for owner, outcome in self._class_events:
            if module is None or owner == module:
                counts[outcome] += 1
        counts["duration"] = round(counts["duration"], 2)
        return counts


class TestCaptureHandler(CaptureHandler):
    """Leaves out what the recorder already has, and keeps apart the
    exception Odoo logs, and never raises, when a database does not load."""

    def __init__(self, collector, recorder):
        CaptureHandler.__init__(self, collector)
        self.recorder = recorder
        self.error = None

    def emit(self, record):
        if getattr(self.recorder.reporting, "active", False):
            return
        try:
            message = record.getMessage()
        except Exception:  # a malformed call must not raise in the code under test
            self.handleError(record)
            return
        if (record.name == "odoo.service.server" and record.levelno == logging.CRITICAL
                and record.exc_info and record.exc_info[1] is not None):
            self.error = _error(record.exc_info[1])
            return
        if not is_test_summary(record.name, message):
            CaptureHandler.emit(self, record)


def missing_hooks(result_class, loader, server):
    """The names observe_tests and run_tests rely on that this Odoo lacks."""
    missing = ["OdooTestResult." + name for name in RESULT_HOOKS if not hasattr(result_class, name)]
    if not hasattr(loader, "make_suite"):
        missing.append("loader.make_suite")
    if not hasattr(server, "start"):
        missing.append("server.start")
    return missing


def _failure_location(result, test, err):
    """(file, line) of a failure, relative to its module: the line in the
    test method, as Odoo finds it, else the last one in the module."""
    module, _ = test_name(test.id())
    package = sys.modules.get("odoo.addons." + module)
    root = os.path.join(list(package.__path__)[0], "") if package else None
    info = result.getErrorCallerInfo(err, test)
    if info:
        path, line = info[0], info[1]
    else:
        frames = traceback.extract_tb(err[2])
        own = [frame for frame in frames if root and frame.filename.startswith(root)] or frames
        if not own:
            return "", 0
        path, line = own[-1].filename, own[-1].lineno
    if root and path.startswith(root):
        path = path[len(root):]
    return path, line


def observe_tests(recorder, result_class, loader):
    """Tells recorder what Odoo's test result sees, without changing it."""
    def before(name, note):
        original = getattr(result_class, name)

        def method(self, *args):
            note(self, *args)
            return original(self, *args)
        setattr(result_class, name, method)

    def failed(kind):
        def note(result, test, err):
            if result._soft_fail:  # Odoo runs the test again
                return
            case = test
            while getattr(case, "test_case", None):
                case = case.test_case
            path, line = _failure_location(result, test, err)
            message = "".join(traceback.format_exception_only(err[0], err[1])).strip()
            recorder.failed(test.id(), case.id(), kind, path, line, message, result._exc_info_to_string(err, test))
        return note

    before("startTest", lambda result, test: recorder.start(test.id()))
    before("stopTest", lambda result, test: recorder.stop(test.id()))
    before("addSuccess", lambda result, test: recorder.passed(test.id()))
    before("addSkip", lambda result, test, reason: recorder.skipped(test.id(), reason))
    before("addFailure", failed("failure"))
    before("addError", failed("error"))

    log_error = result_class.logError

    def quiet_log_error(self, *args):
        recorder.reporting.active = True
        try:
            return log_error(self, *args)
        finally:
            recorder.reporting.active = False
    result_class.logError = quiet_log_error

    make_suite = loader.make_suite

    def observed_make_suite(module_names, position="at_install"):
        recorder.phase = position
        return make_suite(module_names, position)
    loader.make_suite = observed_make_suite


def build_test_report(recorder, requested, states, error, collector, problems=()):
    """The result of a run. An installed module proves nothing: 19.0 and
    20.0 commit that state before the tests run (ADR 0014 A1.2)."""
    problems = list(problems)
    if error is None and not problems:
        problems = ["module %s is not installed after the run" % name
                    for name in requested if states.get(name, ("",))[0] != "installed"]
    modules = []
    for name in list(requested) + sorted(recorder.modules() - set(requested)):
        state, version = states.get(name, ("", ""))
        modules.append(dict(recorder.counts(name), name=name, requested=name in requested, state=state, version=version))
    skips = [{"reason": reason, "count": len(names), "tests": names} for reason, names in recorder.skips.items()]
    return {"protocol": PROTOCOL, "ok": error is None and not problems and not recorder.failures,
            "totals": recorder.counts(), "modules": modules,
            "failures": recorder.failures, "failures_truncated": recorder.failures_truncated,
            "skips": sorted(skips, key=lambda s: (-s["count"], s["reason"])),
            "messages": collector.messages(), "messages_truncated": collector.truncated,
            "error": error, "problems": problems}


def _import_odoo_tests():
    """Only once the configuration is parsed: odoo.tests reads it."""
    import odoo.service.server
    from odoo.tests import loader
    from odoo.tests.result import OdooTestResult
    return OdooTestResult, loader, odoo.service.server


def run_tests(config_path, request):
    """Installs or updates request["modules"] with their tests enabled, as
    odoo-bin does, and reports what the tests gave (ADR 0014 §4)."""
    odoo = _import_odoo()
    odoo.tools.config.parse_config(test_arguments(config_path, request))
    # A user's filter would hide the dataset from HTTP tests.
    odoo.tools.config["dbfilter"] = ""
    recorder, collector = TestRecorder(), MessageCollector()
    result_class, loader, server = _import_odoo_tests()
    modules, database = list(request["modules"]), request["database"]
    problems = ["this Odoo has no %s, which odooboat needs to observe tests" % name
                for name in missing_hooks(result_class, loader, server)]
    if problems:
        return build_test_report(recorder, modules, {}, None, collector, problems)
    handler = TestCaptureHandler(collector, recorder)
    logging.getLogger().addHandler(handler)
    observe_tests(recorder, result_class, loader)

    code = server.start(preload=[database], stop=True)
    error = handler.error
    if error is None and code not in (0, None) and code < 0:
        error = {"type": "RuntimeError", "message": "Odoo could not initialize the database", "traceback": ""}
    if error is None and code and not recorder.failures:
        problems = ["Odoo reports a failed test that odooboat did not observe; see its log"]
    try:
        with odoo.sql_db.db_connect(database).cursor() as cr:
            states = _module_states(cr)
    finally:
        odoo.sql_db.close_all()
    return build_test_report(recorder, modules, states, error, collector, problems)


def test_main(config_path, request_path):
    empty = build_test_report(TestRecorder(), [], {}, None, MessageCollector())
    return _report_main(run_tests, config_path, request_path, empty)


def main(argv=None):
    parser = argparse.ArgumentParser(prog="odooboat_helper")
    commands = parser.add_subparsers(dest="command", required=True)
    check_parser = commands.add_parser("check", help="verify an environment image")
    check_parser.add_argument("--series", required=True)
    check_parser.add_argument("--postgres-major", type=int, required=True)
    ready_parser = commands.add_parser("ready", help="probe an HTTP endpoint once")
    ready_parser.add_argument("--url", required=True)
    ready_parser.add_argument("--timeout", type=float, default=5.0)
    create_parser = commands.add_parser("create", help="create a dataset; the request is JSON on stdin")
    create_parser.add_argument("--config", required=True)
    create_parser.add_argument("--staging-role", required=True)
    records_parser = commands.add_parser("records", help="read the dataset records of a directory")
    records_parser.add_argument("--dir", required=True)
    adapt_parser = commands.add_parser("adapt", help="neutralize a dataset and give it a new identity")
    adapt_parser.add_argument("--config", required=True)
    adapt_parser.add_argument("--db", required=True)
    adapt_parser.add_argument("--neutralize", action="store_true")
    adapt_parser.add_argument("--reset-identity", action="store_true")
    manifest_parser = commands.add_parser("manifest", help="print Odoo's backup manifest of a dataset")
    manifest_parser.add_argument("--config", required=True)
    manifest_parser.add_argument("--db", required=True)
    module_parser = commands.add_parser("module", help="install, update or uninstall modules; the request is a JSON file")
    module_parser.add_argument("--config", required=True)
    module_parser.add_argument("--request", required=True)
    test_parser = commands.add_parser("test", help="run the tests of modules; the request is a JSON file")
    test_parser.add_argument("--config", required=True)
    test_parser.add_argument("--request", required=True)
    args = parser.parse_args(argv)

    if args.command == "test":
        return test_main(args.config, args.request)
    if args.command == "module":
        return module_main(args.config, args.request)
    if args.command == "manifest":
        try:
            report = {"protocol": PROTOCOL, "ok": True, "manifest": database_manifest(args.config, args.db), "problems": []}
        except Exception as error:  # every failure is reported, never raised
            report = {"protocol": PROTOCOL, "ok": False, "manifest": None,
                      "problems": ["manifest raised: %s: %s" % (type(error).__name__, error)]}
        failed = not report["ok"]
    elif args.command == "adapt":
        try:
            report = adapt_database(args.config, args.db, args.neutralize, args.reset_identity)
        except Exception as error:  # every failure is reported, never raised
            report = {"protocol": PROTOCOL, "ok": False, "neutralized": False,
                      "problems": ["adapt raised: %s: %s" % (type(error).__name__, error)]}
        failed = not report["ok"]
    elif args.command == "records":
        report = {"protocol": PROTOCOL, "records": read_records(args.dir)}
        failed = False
    elif args.command == "create":
        try:
            report = create_database(json.load(sys.stdin), args.config, args.staging_role)
        except Exception as error:  # every failure is reported, never raised
            report = {"protocol": PROTOCOL, "ok": False, "series": "",
                      "problems": ["creation raised: %s: %s" % (type(error).__name__, error)]}
        failed = not report["ok"]
    elif args.command == "ready":
        report = ready(args.url, args.timeout)
        failed = not report["ready"]
    else:
        report = check(args.series, args.postgres_major)
        failed = bool(report["problems"])
    json.dump(report, sys.stdout, sort_keys=True)
    sys.stdout.write("\n")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
