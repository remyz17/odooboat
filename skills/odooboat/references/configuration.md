# Configure an Odooboat project

Read this when a project has no `odooboat.yaml`, or when `odooboat config validate` fails.

Three files, each with `schema: 1`:

| File | Holds | Committed |
| --- | --- | --- |
| `odooboat.yaml` | The project: Odoo version, addons, options | Yes |
| `odooboat.local.yaml`, beside it | Paths and choices of this machine | No |
| `config.yaml` in the user configuration directory | How to reach Docker | No |

The user configuration is `~/.config/odooboat/config.yaml` on Linux and `~/Library/Application Support/odooboat/config.yaml` on macOS. It is outside the project: tell the user before you create or change it.

## Runtime connection

`odooboat init` writes `runtimeConnection: local`, and that name must exist in the user configuration. "unknown runtime connection" means it does not. Use the Docker context that `docker context ls` marks as current:

```yaml
schema: 1
runtimeConnections:
  local:
    kind: docker
    context: default
```

`DOCKER_HOST` and `DOCKER_CONTEXT` are ignored. To name a socket instead of a context, write it as a URL, `socket: unix:///path/to/docker.sock`: a plain path passes `config validate` but fails on `up`.

Get the connection right before the first `up`. An environment stays bound to the connection it was first used with, and a later change is refused with exit 4 ("runtime binding conflicts"). If that happens, show the user `odooboat environment show` and let them decide.

## Project

```yaml
schema: 1

project:
  name: shop                     # lowercase letters, digits, ".", "-", "_"
  odooVersion: "18.0"            # 16.0 to 20.0, quoted
  runtimeConnection: local
  odoo:
    source:
      community:
        path: ../odoo            # a checkout of odoo/odoo on the same series
      # enterprise:
      #   path: ../enterprise
    options:                     # odoo.conf options, values are strings
      limit_time_cpu: "600"
  addons:
    custom:
      path: ./addons             # the directory that contains the modules
  pythonPackages:
    - requests
  database:
    name: dev                    # the default database
    create:                      # "up" creates it if it does not exist
      modules: [my_module]

environments:
  default:
    httpPort: 8069               # fixed port; allowed only under environments
```

- `odoo.source.community` is required to start Odoo. Instead of `path`, a source can be `git: URL` with `commit: FULL_SHA`; it is then copied into the image. Enterprise must use the same form as community.
- Relative paths start from the file that contains them. Put paths that differ between machines in `odooboat.local.yaml`, with the same structure.
- `python` and `postgres` have a default for each Odoo version. Set them only to match production.
- `pythonPackages` accepts names, extras and version specifiers, not URLs or pip options.
- Options that Odooboat manages, such as `db_host`, `addons_path`, `http_port` or `admin_passwd`, are refused under `odoo.options`. The error names the field to use.
- Secrets (`odoo.masterPassword`, `database.create.password`) take `env: VARIABLE` or `literal: value`. Use `env` in a committed file.
- If the project needs pgvector, set `postgresExtensions: [vector]`.

After a change, run `odooboat config validate`, then `odooboat up`. `odooboat config explain FIELD` tells which file a value comes from.
