# Odooboat

Odooboat runs Odoo development environments on your machine, from a definition you commit with your project. One command builds the image, starts PostgreSQL and Odoo, and creates the database. The same file gives the same environment to your teammates, your CI and your coding agents.

```console
$ odooboat up
$ odooboat module test sale_custom
$ odooboat db restore staging backup.zip
```

> [!WARNING]
> Odooboat is in alpha. A later version may refuse the environments and databases made with this one. Keep a copy of what matters with `odooboat db export`.

- **Odoo 16.0 to 20.0**, Community and Enterprise, each with the Python and PostgreSQL versions it supports.
- **Your Odoo sources**, mounted from a local checkout or pinned to a Git commit.
- **Databases with their filestore**: create, clone, restore, export and drop.
- **Modules**: install, update, uninstall, and test on a throwaway database.
- **Made for scripts and agents too**: JSON or YAML results, documented exit codes, and no prompt without a terminal.

## Requirements

- macOS or Linux, on amd64 or arm64. The Windows binaries are published but cannot run environments yet; the Linux binary under WSL 2 should work, but is not tested.
- Docker, reachable through a local Unix socket. Podman and Apple container are not supported yet.
- Git.
- An Odoo source: a local checkout, or a repository your Git can fetch.

## Install

Download the archive for your system from [GitHub Releases](https://github.com/remyz17/odooboat/releases), or, with Go 1.27.1 or later:

```sh
go install github.com/remyz17/odooboat/cmd/odooboat@latest
```

## Quick start

**1. Tell Odooboat how to reach Docker.** This is done once per machine, in `~/.config/odooboat/config.yaml` on Linux or `~/Library/Application Support/odooboat/config.yaml` on macOS:

```yaml
schema: 1

runtimeConnections:
  local:
    kind: docker
    context: default
```

`context` is a name listed by `docker context ls`; with Docker Desktop it is usually `desktop-linux`. You can give `socket: /path/to/docker.sock` instead.

**2. Define the project.** In your project directory, `odooboat init` creates a minimal `odooboat.yaml`. Complete it with your Odoo source, your addons and a database:

```yaml
schema: 1

project:
  name: my-project
  odooVersion: "18.0"
  runtimeConnection: local
  odoo:
    source:
      community:
        path: ../odoo          # a checkout of odoo/odoo, branch 18.0
  addons:
    custom:
      path: ./addons           # a directory that contains modules
  database:
    name: demo
    create:
      modules: [contacts]
```

**3. Start it.**

```sh
odooboat up --pull
```

`--pull` lets Odooboat download the base and PostgreSQL images; it never does so without it. When the command returns, Odoo is ready at the URL it prints, and you can log in as `admin` with the password `admin`.

`odooboat down` stops the environment and keeps its data. The next `odooboat up` brings it back.

## Everyday commands

| Command | What it does |
| --- | --- |
| `odooboat up` | Start the environment, or apply what changed in its definition |
| `odooboat status` | Show its containers, volumes and URL |
| `odooboat logs -f` | Follow Odoo's logs; `logs postgres` for PostgreSQL |
| `odooboat shell` | Open Odoo's shell |
| `odooboat psql` | Open `psql` |
| `odooboat exec -- COMMAND` | Run a command in the Odoo container |
| `odooboat down` | Remove the containers and the network, keep the data |

`odooboat COMMAND --help` describes every option.

### Modules

```sh
odooboat module install sale_custom
odooboat module update sale_custom
odooboat module uninstall sale_custom
odooboat module test sale_custom
```

`module test` installs the modules on a new database, runs their tests and drops it, while Odoo keeps running. Select tests with `--tags`, in the syntax of Odoo's `--test-tags`, or use `--database` to test on an existing database. Tests that need a browser are skipped, and the result lists them. The command fails when no test ran.

### Databases

```sh
odooboat db list
odooboat db create demo2 --modules sale,stock --demo
odooboat db clone demo demo-copy
odooboat db export demo demo.zip
odooboat db restore staging backup.zip
odooboat db drop demo-copy
```

`db restore` reads an Odoo zip, or a `pg_dump -Fc` archive with an optional `--filestore`. The restored database is neutralized and gets a new identity, unless you ask otherwise. It replaces an existing database only with `--replace`.

`db clone` closes the source database during the copy, which ends its open sessions.

## Configuration

| File | Purpose | Commit it? |
| --- | --- | --- |
| `odooboat.yaml` | The project definition, shared by everyone | Yes |
| `odooboat.local.yaml` | Overrides for one machine, such as source paths | No |
| `config.yaml`, in your user directory | Runtime connections and output preferences | No |

Relative paths start from the file that contains them.

A project can define several environments. Each one overrides the project's settings, and `--env` selects it:

```yaml
schema: 1

project:
  name: my-project
  odooVersion: "18.0"
  postgres: 16
  runtimeConnection: local
  pythonPackages:
    - requests
  postgresExtensions: [vector]       # pgvector, PostgreSQL 13 and later
  odoo:
    source:
      community:                     # embedded in the image, at this commit
        git: https://github.com/odoo/odoo.git
        commit: 0123456789abcdef0123456789abcdef01234567
    masterPassword:
      env: ODOO_MASTER_PASSWORD      # the name of an environment variable
    options:                         # written to odoo.conf
      workers: "0"

environments:
  dev:
    httpPort: 8069                   # otherwise Docker chooses a port, new at each start
  next:
    odooVersion: "19.0"
    odoo:
      source:
        community:
          path: ../odoo-19
```

```sh
odooboat --env dev up
```

Enterprise is declared the same way, under `odoo.source.enterprise`. Community and Enterprise are either both mounted with `path` or both embedded with `git` and `commit`.

To see what Odooboat resolved, and which file each value comes from:

```sh
odooboat config validate
odooboat config show
odooboat config explain postgres
```

### Supported versions

| Odoo | Python | PostgreSQL |
| --- | --- | --- |
| 16.0 | **3.10**, 3.11, 3.12 | 12 to 17 |
| 17.0 | 3.10, **3.11**, 3.12 | 12 to 17 |
| 18.0 | 3.10, 3.11, **3.12** | 12 to 17 |
| 19.0 | 3.10, 3.11, **3.12** | 13 to 17 |
| 20.0 | **3.12** | 16, 17 |

The default Python is in bold. The default PostgreSQL is 16 for every version.

## Scripts and agents

Coding agents can learn to use Odooboat from its [skill](skills/odooboat):

```sh
npx skills add remyz17/odooboat
```

For scripts and agents alike:

- `--output json` or `--output yaml` prints the result as data on stdout. Progress and errors go to stderr, and `--progress json` makes them data too.
- Commands that delete or replace data ask for confirmation on a terminal. Without one, they refuse unless you pass `--yes`.
- `shell` and `psql` read a script on stdin. Odoo's shell rolls the script back unless it calls `env.cr.commit()`.
- Each Git worktree has its own environments, so several branches can run side by side. Leave `httpPort` unset for that.

Exit codes:

| Code | Meaning |
| --- | --- |
| 0 | Success |
| 1 | The operation failed, including failed tests |
| 2 | Wrong usage |
| 3 | Invalid or missing configuration |
| 4 | Local state error |
| 5 | Docker is unavailable, or lacks a feature |
| 7 | An image is missing, invalid or failed to build |
| 8 | An Odoo source is invalid, or does not match the version |
| 9 | Conflict with existing resources or data |
| 10 | Odoo or PostgreSQL did not become ready |
| 11 | The environment is not running |
| 130 | Stopped by a second Ctrl-C; the first one lets the command clean up |

`exec`, `shell` and `psql` return the exit code of the command they run, and 125 when Odooboat itself fails.

## Development

```sh
go build ./cmd/odooboat
go test ./...
```

The base images are built from [`images/`](images); [`images/matrix.yaml`](images/matrix.yaml) is the source of the supported versions.

## License

[Apache License 2.0](LICENSE). Odooboat does not distribute Odoo; its Community and Enterprise editions have their own licenses.
