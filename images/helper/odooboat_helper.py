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
"""

import argparse
import importlib.util
import json
import os
import re
import signal
import subprocess
import sys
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


def _load_odoo(config_path):
    sys.path.insert(0, COMMUNITY)
    import odoo
    import odoo.api
    import odoo.modules.registry
    import odoo.sql_db
    import odoo.tools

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
    args = parser.parse_args(argv)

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
