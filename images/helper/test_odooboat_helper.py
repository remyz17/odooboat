"""Helper test suite. CI runs it on every published base image (ADR 0008 §12):

    python -I -m unittest discover -s /path/to/images/helper
"""

import io
import json
import os
import signal
import stat
import subprocess
import sys
import tempfile
import types
import unittest
from unittest import mock

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import odooboat_helper as helper  # noqa: E402


def write(path, content, mode=0o644):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as handle:
        handle.write(content)
    os.chmod(path, mode)


class ReadSeries(unittest.TestCase):
    def tree(self, release):
        root = tempfile.mkdtemp()
        self.addCleanup(lambda: __import__("shutil").rmtree(root))
        write(os.path.join(root, "odoo", "release.py"), release)
        return root

    def test_series(self):
        self.assertEqual(helper.read_series(self.tree("version_info = (18, 0, 0, FINAL, 0, '')\n")), "18.0")
        self.assertEqual(helper.read_series(self.tree("version_info = ('saas~18', 1, 0, FINAL, 0, '')\n")), "saas~18.1")

    def test_comments_are_ignored(self):
        release = "# version_info = (6, 1, 0)\nversion_info = (17, 0, 0, FINAL, 0, '')\n"
        self.assertEqual(helper.read_series(self.tree(release)), "17.0")

    def test_missing_and_ambiguous(self):
        self.assertIsNone(helper.read_series(tempfile.gettempdir() + "/odooboat-no-such-tree"))
        with self.assertRaises(ValueError):
            helper.read_series(self.tree("version_info = (17, 0)\nversion_info = (18, 0)\n"))


class Check(unittest.TestCase):
    def setUp(self):
        self.bin = tempfile.mkdtemp()
        self.addCleanup(lambda: __import__("shutil").rmtree(self.bin))
        self.path = mock.patch.dict(os.environ, {"PATH": self.bin + os.pathsep + os.environ.get("PATH", "")})
        self.path.start()
        self.addCleanup(self.path.stop)

    def fake_pg_dump(self, version_line):
        write(os.path.join(self.bin, "pg_dump"), "#!/bin/sh\necho '%s'\n" % version_line, 0o755 | stat.S_IXUSR)

    def test_matching_client(self):
        self.fake_pg_dump("pg_dump (PostgreSQL) 16.4 (Debian 16.4-1.pgdg120+2)")
        report = helper.check("18.0", 16, community="/nonexistent")
        self.assertEqual(report["problems"], [])
        self.assertEqual(report["postgresClient"], 16)
        self.assertEqual(report["protocol"], helper.PROTOCOL)

    def test_client_mismatch(self):
        self.fake_pg_dump("pg_dump (PostgreSQL) 15.8")
        report = helper.check("18.0", 16, community="/nonexistent")
        self.assertIn("pg_dump is PostgreSQL 15, expected 16", report["problems"])

    def test_embedded_series_mismatch(self):
        self.fake_pg_dump("pg_dump (PostgreSQL) 16.4")
        root = tempfile.mkdtemp()
        self.addCleanup(lambda: __import__("shutil").rmtree(root))
        write(os.path.join(root, "odoo", "release.py"), "version_info = (17, 0, 0, FINAL, 0, '')\n")
        report = helper.check("18.0", 16, community=root)
        self.assertEqual(report["series"], "17.0")
        self.assertIn("community source is series 17.0, expected 18.0", report["problems"])

    def test_odoo_importable_outside_sources(self):
        self.fake_pg_dump("pg_dump (PostgreSQL) 16.4")
        with mock.patch.object(helper, "odoo_outside_sources", return_value="/venv/site-packages/odoo"):
            report = helper.check("18.0", 16, community="/nonexistent")
        self.assertTrue(any("importable" in p for p in report["problems"]))

    def test_missing_pg_dump(self):
        os.environ["PATH"] = self.bin
        report = helper.check("18.0", 16, community="/nonexistent")
        self.assertTrue(any(p.startswith("pg_dump:") for p in report["problems"]))


class Ready(unittest.TestCase):
    def serve(self, status):
        import http.server
        import threading

        class Handler(http.server.BaseHTTPRequestHandler):
            def do_GET(self):  # noqa: N802
                self.send_response(status)
                self.end_headers()
                self.wfile.write(b'{"status": "pass"}')

            def log_message(self, *args):
                pass

        server = http.server.HTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        return "http://127.0.0.1:%d/web/health" % server.server_address[1]

    def test_ready(self):
        report = helper.ready(self.serve(200))
        self.assertEqual(report, {"protocol": 1, "ready": True, "status": 200})

    def test_error_status_is_not_ready(self):
        report = helper.ready(self.serve(503))
        self.assertFalse(report["ready"])
        self.assertEqual(report["status"], 503)

    def test_unreachable_is_not_ready(self):
        import socket

        with socket.socket() as probe:
            probe.bind(("127.0.0.1", 0))
            port = probe.getsockname()[1]
        report = helper.ready("http://127.0.0.1:%d/web/health" % port, timeout=1)
        self.assertFalse(report["ready"])
        self.assertIn("error", report)
        self.assertNotIn("status", report)

    def test_exit_code(self):
        ready, unavailable = self.serve(200), self.serve(503)
        with mock.patch("sys.stdout"):
            self.assertEqual(helper.main(["ready", "--url", ready]), 0)
            self.assertEqual(helper.main(["ready", "--url", unavailable]), 1)



def request(**overrides):
    req = {"name": "demo", "modules": ["base"], "demo": False, "language": "en_US", "country": None,
           "login": "admin", "password": "pw", "odoo_args": []}
    req.update(overrides)
    return req


def state(**overrides):
    s = {"base": ("installed", False, "18.0.1.3"), "login": "admin", "admin_lang": "en_US",
         "active_langs": ["en_US"], "country": None}
    s.update(overrides)
    return s


class CreationCall(unittest.TestCase):
    def test_service_shape(self):
        service = mock.Mock(spec=["exp_create_database", "_create_empty_database"])
        module, call = helper.creation_call(service)
        self.assertIs(module, service)
        call("demo", request())
        service.exp_create_database.assert_called_once_with("demo", False, "en_US", "pw", "admin", None)

    def test_modules_shape(self):
        modules = mock.Mock(spec=["create", "exp_create_database", "_create_empty_database"])
        _, call = helper.creation_call(modules)
        call("demo", request(country="BE"))
        modules.create.assert_called_once_with("demo", demo=False, user_login="admin", user_password="pw",
                                               lang="en_US", country_code="BE")
        modules.exp_create_database.assert_not_called()


class HideOnCreate(unittest.TestCase):
    def test_hides_after_the_original(self):
        calls = []
        module = types.SimpleNamespace(_create_empty_database=lambda name: calls.append(("create", name)))
        helper.hide_on_create(module, lambda name: calls.append(("hide", name)))
        module._create_empty_database("x")
        self.assertEqual(calls, [("create", "x"), ("hide", "x")])

    def test_failed_original_is_not_hidden(self):
        hidden = []

        def boom(name):
            raise RuntimeError("exists")

        module = types.SimpleNamespace(_create_empty_database=boom)
        helper.hide_on_create(module, hidden.append)
        with self.assertRaises(RuntimeError):
            module._create_empty_database("x")
        self.assertEqual(hidden, [])


class CreationProblems(unittest.TestCase):
    def test_matching(self):
        self.assertEqual(helper.creation_problems(request(), state()), [])

    def test_each_mismatch(self):
        cases = [
            (request(), state(base=("to install", False, "18.0.1.3")), "base is to install, expected installed"),
            (request(demo=True), state(), "demo data is off, expected on"),
            (request(login="jdoe"), state(), "admin login is 'admin', expected 'jdoe'"),
            (request(language="fr_FR"), state(admin_lang="fr_FR"), "language fr_FR is not active"),
            (request(language="fr_FR"), state(active_langs=["fr_FR"]), "admin language is en_US, expected fr_FR"),
            (request(country="ZZ"), state(), "company country is none, expected ZZ"),
        ]
        for req, st, want in cases:
            with self.subTest(want=want):
                self.assertEqual(helper.creation_problems(req, st), [want])

    def test_country_ignores_case(self):
        self.assertEqual(helper.creation_problems(request(country="BE"), state(country="be")), [])


class ModuleProblems(unittest.TestCase):
    def test_unknown_and_base(self):
        self.assertEqual(helper.module_problems(["base", "sale", "nope"], {"sale": "installed"}),
                         ["module nope is unknown, expected installed"])

    def test_not_installed(self):
        self.assertEqual(helper.module_problems(["sale"], {"sale": "to install"}),
                         ["module sale is to install, expected installed"])


class SeriesOf(unittest.TestCase):
    def test_series(self):
        self.assertEqual(helper.series_of("18.0.1.3"), "18.0")
        self.assertEqual(helper.series_of(""), "")


class CreateMain(unittest.TestCase):
    def run_main(self, stdin):
        out = io.StringIO()
        with mock.patch("sys.stdin", io.StringIO(stdin)), mock.patch("sys.stdout", out):
            code = helper.main(["create", "--config", "/c.conf", "--staging-role", "odooboat_staging"])
        return code, json.loads(out.getvalue())

    def test_exception_is_a_problem(self):
        with mock.patch.object(helper, "create_database", side_effect=RuntimeError("boom")):
            code, report = self.run_main(json.dumps(request()))
        self.assertEqual(code, 1)
        self.assertEqual(report, {"protocol": 1, "ok": False, "series": "", "problems": ["creation raised: RuntimeError: boom"]})

    def test_report_passes_through(self):
        ok = {"protocol": 1, "ok": True, "series": "18.0", "problems": []}
        with mock.patch.object(helper, "create_database", return_value=ok) as create:
            code, report = self.run_main(json.dumps(request()))
        self.assertEqual((code, report), (0, ok))
        create.assert_called_once_with(request(), "/c.conf", "odooboat_staging")


class ReadRecords(unittest.TestCase):
    def test_records(self):
        root = tempfile.mkdtemp()
        self.addCleanup(lambda: __import__("shutil").rmtree(root))
        write(os.path.join(root, "demo.json"), '{"schema": 1, "origin": {"kind": "created"}}')
        write(os.path.join(root, "bad.json"), "{")
        write(os.path.join(root, "list.json"), "[]")
        write(os.path.join(root, "notes.txt"), "{}")
        write(os.path.join(root, ".demo.json.tmp"), "{}")
        os.makedirs(os.path.join(root, "x.json"))
        records = helper.read_records(root)
        self.assertEqual(records["demo"], {"schema": 1, "origin": {"kind": "created"}})
        self.assertIsNone(records["bad"])
        self.assertIsNone(records["list"])
        self.assertEqual(sorted(records), ["bad", "demo", "list"])

    def test_missing_directory(self):
        self.assertEqual(helper.read_records("/nonexistent/odooboat/datasets"), {})

    def test_main(self):
        out = io.StringIO()
        with mock.patch.object(helper, "read_records", return_value={"demo": None}), mock.patch("sys.stdout", out):
            code = helper.main(["records", "--dir", "/d"])
        self.assertEqual((code, json.loads(out.getvalue())), (0, {"protocol": 1, "records": {"demo": None}}))


class InstallCommand(unittest.TestCase):
    def test_base_is_never_reinstalled(self):
        # -i base on 16.0-18.0, whose command line loads demo data by
        # default, loads base's demo data into a database created without.
        cmd = helper.install_command("/py", "/c.conf", "demo", ["base", "product", "crm"], [])
        self.assertEqual(cmd, ["/py", helper.COMMUNITY + "/odoo-bin", "-c", "/c.conf", "-d", "demo",
                               "-i", "product,crm", "--stop-after-init", "--no-http"])

    def test_odoo_args_without_modules(self):
        cmd = helper.install_command("/py", "/c.conf", "demo", ["base"], ["--log-level=debug"])
        self.assertNotIn("-i", cmd)
        self.assertEqual(cmd[-1], "--log-level=debug")

    def test_nothing_to_do(self):
        self.assertIsNone(helper.install_command("/py", "/c.conf", "demo", ["base"], []))


class HiddenFlag(unittest.TestCase):
    def test_reports_whether_it_fired(self):
        module = types.SimpleNamespace(_create_empty_database=lambda name: None)
        state = helper.hide_on_create(module, lambda name: None)
        self.assertFalse(state["hidden"])
        module._create_empty_database("x")
        self.assertTrue(state["hidden"])

    def test_problem_when_not_hidden(self):
        self.assertEqual(helper.hidden_problems({"hidden": False}), ["database was not hidden during creation"])
        self.assertEqual(helper.hidden_problems({"hidden": True}), [])


class RunInstall(unittest.TestCase):
    def test_terminate_stops_the_child(self):
        handlers = {}
        child = mock.Mock()
        calls = []

        def wait(timeout=None):
            # The first wait is interrupted by SIGTERM; the child then stops.
            calls.append(timeout)
            if len(calls) == 1:
                handlers[signal.SIGTERM](signal.SIGTERM, None)
            return -15

        child.wait.side_effect = wait

        with self.assertRaises(SystemExit) as raised:
            helper.run_install(["odoo-bin"], popen=lambda cmd, **kw: child,
                               set_handler=lambda sig, h: handlers.__setitem__(sig, h))
        self.assertEqual(raised.exception.code, 143)
        child.terminate.assert_called_once_with()

    def test_child_inherits_stderr(self):
        seen = {}

        def popen(cmd, **kw):
            seen.update(kw)
            return mock.Mock(**{"wait.return_value": 0})

        self.assertEqual(helper.run_install(["odoo-bin"], popen=popen, set_handler=lambda sig, h: None), 0)
        self.assertNotIn("stderr", seen)
        self.assertEqual(seen.get("stdout"), subprocess.DEVNULL)


KEYS = ("database.secret", "database.uuid", "database.create_date", "web.base.url")


class AdaptProblems(unittest.TestCase):
    before = {k: "old-" + k for k in KEYS}
    after = {k: "new-" + k for k in KEYS}

    def test_all_good(self):
        self.assertEqual(helper.adapt_problems(self.before, self.after, True, True, "True", self.after), [])

    def test_keys_unchanged(self):
        # A source created by odooboat already has Odoo's default web.base.url,
        # and create_date can fall in the same second: only the random keys
        # must change; every key must hold what was written.
        self.assertEqual(helper.adapt_problems(self.before, self.before, False, True, None, self.before),
                         ["database.secret did not change", "database.uuid did not change"])

    def test_written_value_not_kept(self):
        expected = dict(self.after, **{"web.base.url": "http://localhost:8069"})
        self.assertEqual(helper.adapt_problems(self.before, self.after, False, True, None, expected),
                         ["web.base.url is new-web.base.url, expected http://localhost:8069"])

    def test_not_neutralized(self):
        self.assertEqual(helper.adapt_problems(self.before, self.after, True, False, None),
                         ["database.is_neutralized is unset, expected true"])

    def test_nothing_asked(self):
        self.assertEqual(helper.adapt_problems(self.before, self.before, False, False, "false"), [])

    def test_identity_keys(self):
        self.assertEqual(helper.IDENTITY_KEYS, KEYS)


class AdaptMain(unittest.TestCase):
    def run_main(self, argv):
        out = io.StringIO()
        with mock.patch("sys.stdout", out):
            code = helper.main(argv)
        return code, json.loads(out.getvalue())

    def test_exception_is_a_problem(self):
        with mock.patch.object(helper, "adapt_database", side_effect=RuntimeError("boom")):
            code, report = self.run_main(["adapt", "--config", "/c", "--db", "x", "--reset-identity"])
        self.assertEqual((code, report), (1, {"protocol": 1, "ok": False, "neutralized": False,
                                              "problems": ["adapt raised: RuntimeError: boom"]}))

    def test_arguments(self):
        ok = {"protocol": 1, "ok": True, "neutralized": False, "problems": []}
        with mock.patch.object(helper, "adapt_database", return_value=ok) as adapt:
            code, report = self.run_main(["adapt", "--config", "/c", "--db", "x", "--reset-identity"])
        self.assertEqual((code, report), (0, ok))
        adapt.assert_called_once_with("/c", "x", False, True)


class ParamSetter(unittest.TestCase):
    def test_set_str_on_20(self):
        # 20.0 removed set_param; its own init uses set_str.
        model = mock.Mock(spec=["set_str"])
        self.assertIs(helper.param_setter(model), model.set_str)

    def test_set_param_before(self):
        model = mock.Mock(spec=["set_param"])
        self.assertIs(helper.param_setter(model), model.set_param)


class ManifestFunction(unittest.TestCase):
    def test_modules_db_on_20(self):
        modules = mock.Mock(spec=["_dump_db_manifest"])
        service = mock.Mock(spec=["dump_db_manifest"])
        self.assertIs(helper.manifest_function(service, modules), modules._dump_db_manifest)

    def test_service_db_before(self):
        modules = mock.Mock(spec=["create"])
        service = mock.Mock(spec=["dump_db_manifest"])
        self.assertIs(helper.manifest_function(service, modules), service.dump_db_manifest)
        self.assertIs(helper.manifest_function(service, None), service.dump_db_manifest)


class ManifestMain(unittest.TestCase):
    def run_main(self):
        out = io.StringIO()
        with mock.patch("sys.stdout", out):
            code = helper.main(["manifest", "--config", "/c", "--db", "demo"])
        return code, json.loads(out.getvalue())

    def test_ok(self):
        with mock.patch.object(helper, "database_manifest", return_value={"odoo_dump": "1"}) as fn:
            self.assertEqual(self.run_main(), (0, {"protocol": 1, "ok": True, "manifest": {"odoo_dump": "1"}, "problems": []}))
        fn.assert_called_once_with("/c", "demo")

    def test_exception(self):
        with mock.patch.object(helper, "database_manifest", side_effect=RuntimeError("boom")):
            self.assertEqual(self.run_main(), (1, {"protocol": 1, "ok": False, "manifest": None,
                                                   "problems": ["manifest raised: RuntimeError: boom"]}))


class ModuleOf(unittest.TestCase):
    def test_addon_loggers(self):
        self.assertEqual(helper.module_of("odoo.addons.sale.models.sale_order"), "sale")
        self.assertEqual(helper.module_of("odoo.addons.sale"), "sale")

    def test_other_loggers(self):
        for name in ("odoo.modules.loading", "py.warnings", "", "odoo.addons"):
            self.assertEqual(helper.module_of(name), "", name)


class MessageCollectorTest(unittest.TestCase):
    def test_identical_records_merge(self):
        c = helper.MessageCollector()
        for _ in range(3):
            c.add("warning", "odoo.addons.a", "x", "")
        self.assertEqual(c.messages(), [{"level": "warning", "logger": "odoo.addons.a", "module": "a",
                                         "message": "x", "traceback": "", "count": 3}])
        self.assertEqual(c.truncated, 0)

    def test_level_distinguishes(self):
        c = helper.MessageCollector()
        c.add("warning", "l", "x", "")
        c.add("error", "l", "x", "")
        self.assertEqual([m["level"] for m in c.messages()], ["warning", "error"])

    def test_limit(self):
        c = helper.MessageCollector(limit=2)
        for m in ("a", "b", "c", "a"):
            c.add("warning", "l", m, "")
        self.assertEqual([(m["message"], m["count"]) for m in c.messages()], [("a", 2), ("b", 1)])
        self.assertEqual(c.truncated, 1)

    def test_traceback_kept_whole(self):
        c = helper.MessageCollector()
        tb = "\n".join("line %d" % i for i in range(40))
        c.add("error", "l", "x", tb)
        self.assertEqual(c.messages()[0]["traceback"], tb)


class CaptureHandlerTest(unittest.TestCase):
    def setUp(self):
        import logging
        self.logging = logging
        self.collector = helper.MessageCollector()
        self.handler = helper.CaptureHandler(self.collector)
        self.logger = logging.getLogger("odooboat.test.capture")
        self.logger.setLevel(logging.DEBUG)
        self.logger.propagate = False
        self.logger.addHandler(self.handler)
        self.addCleanup(self.logger.removeHandler, self.handler)

    def test_info_is_ignored(self):
        self.logger.info("hello")
        self.assertEqual(self.collector.messages(), [])

    def test_warning(self):
        self.logger.warning("x %s", 1)
        m = self.collector.messages()[0]
        self.assertEqual((m["level"], m["message"], m["logger"]), ("warning", "x 1", "odooboat.test.capture"))

    def test_exception_traceback(self):
        try:
            raise ValueError("bad")
        except ValueError:
            self.logger.exception("boom")
        m = self.collector.messages()[0]
        self.assertEqual(m["level"], "error")
        self.assertIn("Traceback (most recent call last)", m["traceback"])

    def test_py_warnings(self):
        import warnings
        root = self.logging.getLogger("py.warnings")
        root.addHandler(self.handler)
        self.addCleanup(root.removeHandler, self.handler)
        self.logging.captureWarnings(True)
        self.addCleanup(self.logging.captureWarnings, False)
        with warnings.catch_warnings():
            warnings.simplefilter("always")
            warnings.warn("old", DeprecationWarning)
        self.assertEqual(self.collector.messages()[0]["logger"], "py.warnings")


class ModuleRequestProblems(unittest.TestCase):
    def test_install_unknown(self):
        self.assertEqual(helper.module_request_problems("install", ["x"], {}), ["module x is unknown"])

    def test_update_not_installed(self):
        self.assertEqual(helper.module_request_problems("update", ["x"], {"x": "uninstalled"}),
                         ["module x is not installed"])

    def test_uninstall_base(self):
        self.assertEqual(helper.module_request_problems("uninstall", ["base"], {"base": "installed"}, ["base"]),
                         ["base cannot be uninstalled"])

    def test_uninstall_unconfirmed_dependent(self):
        states = {"a": "installed", "b": "installed"}
        self.assertEqual(helper.module_request_problems("uninstall", ["a"], states, ["a"], ["b"]),
                         ["uninstalling a also uninstalls b, which was not confirmed"])
        self.assertEqual(helper.module_request_problems("uninstall", ["a"], states, ["a", "b"], ["b"]), [])


class ModuleOutcome(unittest.TestCase):
    def test_table(self):
        cases = [
            ("install", True, True, ("uninstalled", ""), ("installed", "1.0"), "installed"),
            ("install", True, True, None, ("installed", "1.0"), "installed"),
            ("update", True, True, ("installed", "1.0"), ("installed", "1.0"), "updated"),
            ("update", False, True, ("installed", "1.0"), ("installed", "1.1"), "updated"),
            ("uninstall", True, True, ("installed", "1.0"), ("uninstalled", "1.0"), "uninstalled"),
            ("install", True, False, ("uninstalled", ""), ("uninstalled", ""), "failed"),
            ("update", True, False, ("installed", "1.0"), ("installed", "1.0"), "failed"),
            ("install", True, True, ("installed", "1.0"), ("installed", "1.0"), "unchanged"),
        ]
        for action, requested, ok, before, after, want in cases:
            self.assertEqual(helper.module_outcome(action, requested, ok, before, after), want,
                             (action, requested, ok, before, after))


class ModuleReports(unittest.TestCase):
    def test_requested_first_then_changed(self):
        before = {"b": ("uninstalled", ""), "a": ("uninstalled", ""), "z": ("uninstalled", ""),
                  "c": ("installed", "1.0"), "d": ("installed", "1.0")}
        after = {"b": ("installed", "1.0"), "a": ("installed", "1.0"), "z": ("installed", "2.0"),
                 "c": ("installed", "1.0"), "d": ("installed", "1.0")}
        reports = helper.module_reports("install", ["b", "d"], True, before, after)
        self.assertEqual([r["name"] for r in reports], ["b", "d", "a", "z"])
        self.assertEqual(reports[0], {"name": "b", "requested": True, "before": "uninstalled", "after": "installed",
                                      "version_before": "", "version_after": "1.0", "outcome": "installed"})
        self.assertEqual(reports[1]["outcome"], "unchanged")
        self.assertFalse(reports[2]["requested"])

    def test_absent_module(self):
        reports = helper.module_reports("install", ["n"], False, {}, {})
        self.assertEqual(reports, [{"name": "n", "requested": True, "before": "", "after": "", "version_before": "",
                                    "version_after": "", "outcome": "failed"}])


MODULE_MAIN = r"""
import sys
sys.path.insert(0, sys.argv[1])
import odooboat_helper as helper
def fake(config_path, request):
    print("noise")
    if request["action"] == "update":
        raise RuntimeError("boom")
    return {"protocol": 1, "ok": True, "modules": [], "messages": [], "messages_truncated": 0, "error": None, "problems": []}
helper.run_module = fake
sys.exit(helper.main(["module", "--config", "/c", "--request", sys.argv[2]]))
"""


class ModuleMain(unittest.TestCase):
    def run_main(self, action):
        with tempfile.TemporaryDirectory() as d:
            req = os.path.join(d, "request.json")
            write(req, json.dumps({"protocol": 1, "action": action, "database": "demo", "modules": ["a"]}))
            p = subprocess.run([sys.executable, "-I", "-c", MODULE_MAIN, os.path.dirname(os.path.abspath(helper.__file__)), req],
                               capture_output=True, text=True, timeout=60)
        return p

    def test_print_goes_to_stderr(self):
        p = self.run_main("install")
        self.assertEqual(p.returncode, 0, p.stderr)
        lines = p.stdout.splitlines()
        self.assertEqual(len(lines), 1, p.stdout)
        self.assertTrue(json.loads(lines[0])["ok"])
        self.assertIn("noise", p.stderr)

    def test_exception_is_the_error(self):
        p = self.run_main("update")
        self.assertEqual(p.returncode, 1, p.stderr)
        report = json.loads(p.stdout)
        self.assertFalse(report["ok"])
        self.assertEqual(report["error"]["type"], "RuntimeError")
        self.assertEqual(report["error"]["message"], "boom")
        self.assertIn("fake", report["error"]["traceback"])


class RunModuleRegistryFails(unittest.TestCase):
    """A broken import in any module makes Registry() raise: the states read
    before it must keep the report to the requested module, failed."""

    def test_report_keeps_the_requested_module(self):
        rows = [("base", "installed", "18.0.1.3"), ("web", "installed", "18.0.1.0"), ("my_mod", "installed", "18.0.1.0")]

        class Cursor:
            def __enter__(self):
                return self

            def __exit__(self, *exc):
                return False

            def execute(self, *args):
                pass

            def fetchall(self):
                return rows

        def registry(name):
            raise ImportError("No module named 'missing'")

        fake = types.SimpleNamespace(
            sql_db=types.SimpleNamespace(db_connect=lambda db: types.SimpleNamespace(cursor=Cursor), close_all=lambda: None),
            modules=types.SimpleNamespace(registry=types.SimpleNamespace(Registry=registry)),
            api=types.SimpleNamespace(SUPERUSER_ID=1))
        import logging
        before = list(logging.getLogger().handlers)
        self.addCleanup(lambda: setattr(logging.getLogger(), "handlers", before))
        with mock.patch.object(helper, "_load_odoo", return_value=fake):
            report = helper.run_module("/c", {"action": "update", "database": "demo", "modules": ["my_mod"]})
        self.assertFalse(report["ok"])
        self.assertEqual(report["error"]["type"], "ImportError")
        self.assertEqual([(m["name"], m["outcome"]) for m in report["modules"]], [("my_mod", "failed")])


if __name__ == "__main__":
    unittest.main()
