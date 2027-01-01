---
name: odooboat
description: Runs and tests Odoo locally with the odooboat CLI. Starts an environment, installs, updates and tests modules, runs Odoo shell scripts and SQL, reads logs, and creates, clones, restores and exports databases. Use when a project has an odooboat.yaml, when the user mentions odooboat, or when a change to an Odoo module must be tried or tested in a project that uses odooboat.
license: Apache-2.0
compatibility: Requires the odooboat CLI and a running Docker engine reached through a local unix socket.
---

# Odooboat

`odooboat` runs an Odoo environment (one Odoo and one PostgreSQL container) described by a committed `odooboat.yaml`. Run it from the project directory or any directory below it. Do not start Odoo, `docker`, or `docker compose` by hand for such a project.

`odooboat COMMAND --help` is the reference for flags. This page says how to work with them.

## Start

```bash
odooboat config validate     # is odooboat.yaml usable? changes nothing
odooboat status -o json      # what is running? changes nothing
odooboat up -o json          # start, or apply a changed configuration
odooboat db list -o json     # databases, and which one is the default
```

- `up` can be run again at any time. If it exits 7 because an image is missing, run `odooboat up --pull`. The first start downloads and builds images: allow at least 10 minutes, or run it in the background.
- `up` creates a database only when the project sets `database.create`. Otherwise run `odooboat db create NAME -i module_a,module_b`. The login and password are `admin` unless set.
- Take the Odoo address from `url` in the result. **The port changes each time Odoo restarts**, so read it again after every `up` or `module` command, unless the environment sets `httpPort`.
- If the project has no `odooboat.yaml`, or `config validate` fails, read [references/configuration.md](references/configuration.md).

## Change a module, then try it

Sources are mounted, so files edited on the host are already in the container. The running Odoo process still has the old code, and **`up` does not reload it**.

1. Test first. This uses a new database that is dropped at the end, and leaves the running Odoo and its databases alone:

   ```bash
   odooboat module test my_module -o json
   ```

2. When the tests pass, load the change in the running environment:

   ```bash
   odooboat module update my_module -o json     # already installed
   odooboat module install my_module -o json    # new module
   ```

`update` is needed for every kind of change, Python included: it is what restarts Odoo with the new code. Keep this order: a module that cannot be imported fails both, but after a failed `update` the running Odoo may not serve its database any more, which `problems` then says. Fix the code and run `module update` again.

Useful options of `module test`:

- `--tags /my_module:TestClass.test_method` runs part of the tests, in Odoo's `--test-tags` syntax.
- `--demo` loads demo data. `--keep` keeps the database to look into a failure; drop it afterwards with `db drop`.
- `-d DATABASE` tests on an existing database instead. It updates that database and stops Odoo during the run, so use it only when the user wants that.

## Read the result

Use `-o json`: the result is on stdout, progress and errors are JSON lines on stderr. The last stderr line of a failed command has `code`, `message`, and often a `hint` naming the command to run next.

For `module` commands, stdout holds a result even when the command fails. Read it before the logs:

- `ok`: whether it worked.
- `error`: the exception that stopped the run, with its traceback.
- `failures` (test): one entry per failed test, with `file`, `line`, `message`, `traceback`.
- `messages`: warnings and errors Odoo logged.
- `totals.run` (test): how many tests ran. When none did, the command fails with "no test ran": the module has no tests, or Odoo does not find them. With several modules, `warnings` names those without tests.
- `skips` (test): tests that need a browser are skipped. Say so when they matter to the change.

| Exit | Meaning | What to do |
| --- | --- | --- |
| 1 | Tests, module, database, or confirmation failed, or no test ran | Read the result and the `code` |
| 2 | Wrong usage | `--help` |
| 3 | Invalid configuration | [references/configuration.md](references/configuration.md) |
| 4 | Workspace state problem | `odooboat workspace show`, then `odooboat environment show` |
| 5 | Docker not reachable or not supported | Check that the engine runs and the runtime connection |
| 7 | Image missing or build failed | `up --pull` if it is missing, else read the build output |
| 8 | Odoo sources missing or of another series | Check `odoo.source` |
| 9 | Name conflict or incompatible data | Follow the hint; do not delete volumes to get past it |
| 10 | Odoo or PostgreSQL did not become ready | `error` in the result, then `odooboat logs odoo` |
| 11 | Environment not running | `odooboat up` |
| 125 | `exec`, `shell` or `psql` failed in odooboat itself | Read stderr |

`exec`, `shell` and `psql` otherwise return the exit code of the command they ran, and do not accept `-o`.

## Look inside

```bash
# Odoo shell: pipe a script, "env" is defined
odooboat shell -- --log-level=warn <<'PY'
print(env["res.partner"].search_count([]))
PY

odooboat psql -- -c "select name, state from ir_module_module where state = 'installed'"
odooboat logs odoo --since 10m
odooboat exec -- ls /opt/odooboat/addons
```

- A shell script is **rolled back** at the end. Call `env.cr.commit()` only when the change must stay.
- `shell`, `psql` and `module install|update|uninstall` use `database.name`, or the only database. With several, pass `-d NAME`.
- Do not use `logs --follow`: it does not end by itself.

## Databases

```bash
odooboat db clone dev dev-try                    # copy before a risky operation
odooboat db restore prod-copy backup.zip         # Odoo zip or pg_dump -Fc, neutralized by default
odooboat db export dev dev.zip
```

`db clone` ends the open sessions of the source for a moment. Keep neutralization on for a backup from production: without it, the copy can send real mail and run real scheduled actions.

## Ask the user first

These destroy data and cannot be undone. Without a terminal they refuse to run unless given `--yes`; that refusal is not a reason to add it. Add `--yes` only when the user asked for that exact operation, or for something you created yourself in this session:

- `db drop NAME`
- `db restore NAME FILE --replace`
- `module uninstall MODULE`, which also removes the modules that depend on it

`down` stops the environment and keeps the data. Run it when the user asks, not as cleanup.

## Several environments

A project can define other environments under `environments`, for example another Odoo version. `--env NAME` selects one, on every command; the default is `default`. Each has its own containers and databases.
