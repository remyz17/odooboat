package cli

import (
	"github.com/remyz17/odooboat/internal/app"
	"github.com/spf13/cobra"
	"path/filepath"
	"strings"
)

// newDBCommand groups the dataset commands (ADR 0012 §13): Odoo developers
// say db, the code says dataset.
func newDBCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "db",
		Short: "List and manage the databases of the running environment",
		Args:  noSubcommand,
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	cmd.AddCommand(newDBListCommand(deps, global), newDBCreateCommand(deps, global),
		newDBCloneCommand(deps, global), newDBRestoreCommand(deps, global),
		newDBExportCommand(deps, global), newDBDropCommand(deps, global))
	return cmd
}

func newDBListCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the environment's databases with their series and state, without changing anything",
		Long: "List the databases of the running environment. STATE is ready, throwaway (ob-test-),\n" +
			"in preparation (a clone or restore not yet finished), or closed (connections\n" +
			"disabled). FROM is how odooboat made it (created, cloned, restored), or — when\n" +
			"unknown. DEFAULT marks the database shell and psql use without -d.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := deps.datasets().ListDatabases(cmd.Context(), app.DatabaseListRequest{Selector: global.selector(cmd, deps)})
			if err != nil {
				return err
			}
			return global.print(deps, result, dbListText(result), nil)
		},
	}
	addOverrideFlags(cmd)
	return cmd
}

func newDBDropCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "drop NAME",
		Short: "Drop a database of the running environment with its filestore",
		Long: "Drop a database, its filestore and its odooboat record. The command asks for\n" +
			"confirmation on a terminal; without one, --yes is required. Odoo sessions on the\n" +
			"database are ended first. Running it again finishes a drop that failed part way.",
		Args: exactArgs(1, "the name of the database to drop"),
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := deps.datasets().DropDatabase(cmd.Context(), app.DropDatabaseRequest{
				Selector: global.selector(cmd, deps), Name: args[0], Wait: lockWait,
				Confirm: confirmer(deps, global, yes, "drop"), Reporter: global.reporter(),
			})
			if err != nil {
				return err
			}
			return global.print(deps, result, dbDropText(result), nil)
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "drop without asking for confirmation")
	addOverrideFlags(cmd)
	return cmd
}

func newDBCreateCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	var opts app.DatasetCreateOptions
	cmd := &cobra.Command{
		Use:   "create NAME [-- ODOO_ARGS...]",
		Short: "Create a database in the running environment, with the same options on every series",
		Long: "Create a database with base installed, no demo data, language en_US, and login\n" +
			"and password admin, unless options say otherwise. The database stays hidden from\n" +
			"Odoo until it is verified. A creation that fails is removed; one that is\n" +
			"interrupted is left in preparation, for odooboat db drop NAME.\n\n" +
			"ODOO_ARGS after -- reach the module installation as is, with no guarantee\n" +
			"across series.",
		Args: func(cmd *cobra.Command, args []string) error {
			names := args
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				names = args[:dash]
			}
			if len(names) != 1 {
				return usageErrorf(cmd, "expected %s", "the name of the database to create")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			var odooArgs []string
			if dash := cmd.ArgsLenAtDash(); dash >= 0 {
				odooArgs = args[dash:]
			}
			for i, m := range opts.Modules {
				opts.Modules[i] = strings.TrimSpace(m) // -i "sale, stock"
			}
			result, err := deps.datasets().CreateDatabase(cmd.Context(), app.CreateDatabaseRequest{
				Selector: global.selector(cmd, deps), Name: args[0], Options: opts, OdooArgs: odooArgs,
				Wait: lockWait, Reporter: global.reporter(),
			})
			if err != nil {
				return err
			}
			return global.print(deps, result, dbCreateText(result), nil)
		},
	}
	flags := cmd.Flags()
	flags.StringSliceVarP(&opts.Modules, "modules", "i", nil, "modules to install besides base, comma-separated or repeated")
	flags.BoolVar(&opts.Demo, "demo", false, "load demo data")
	flags.StringVar(&opts.Language, "language", "", "language of the database and its admin (default en_US)")
	flags.StringVar(&opts.Country, "country", "", "two-letter country of the main company")
	flags.StringVar(&opts.Login, "login", "", "login of the admin user (default admin)")
	flags.StringVar(&opts.Password, "password", "", "password of the admin user (default admin)")
	addOverrideFlags(cmd)
	return cmd
}

func newDBCloneCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	var neutralize bool
	cmd := &cobra.Command{
		Use:   "clone SOURCE TARGET",
		Short: "Copy a database of the running environment, with its filestore, under a new name",
		Long: "Copy a database and its filestore. The source is closed during the copy: its open\n" +
			"sessions are ended, so its users are interrupted, and it is reopened afterwards.\n" +
			"The copy gets a new database.secret, database.uuid, database.create_date and\n" +
			"web.base.url, and stays hidden from Odoo until it has them.\n" +
			"--neutralize runs Odoo's neutralization on the copy. An interrupted clone leaves\n" +
			"the copy in preparation, for odooboat db drop TARGET.",
		Args: exactArgs(2, "the source and target database names"),
		RunE: func(cmd *cobra.Command, args []string) error {
			// A second interrupt would exit before the source is reopened.
			if deps.Interrupts != nil {
				defer deps.Interrupts.Hold()()
			}
			result, err := deps.datasets().CloneDatabase(cmd.Context(), app.CloneDatabaseRequest{
				Selector: global.selector(cmd, deps), Source: args[0], Target: args[1], Neutralize: neutralize,
				Wait: lockWait, Reporter: global.reporter(),
			})
			if err != nil {
				return err
			}
			return global.print(deps, result, dbCloneText(result), nil)
		},
	}
	cmd.Flags().BoolVar(&neutralize, "neutralize", false, "run Odoo's neutralization on the copy")
	addOverrideFlags(cmd)
	return cmd
}

func newDBRestoreCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	var (
		filestore                                string
		replace, noNeutralize, keepIdentity, yes bool
	)
	cmd := &cobra.Command{
		Use:   "restore NAME FILE",
		Short: "Restore a backup into a database of the running environment",
		Long: "Restore an Odoo zip, or a pg_dump custom archive (-Fc) with an optional\n" +
			"--filestore given as a directory, a zip, a tar or a tar.gz. Formats are detected\n" +
			"from the content, never from the file extension. The backup is restored beside,\n" +
			"hidden from Odoo, then neutralized and given a new identity, unless\n" +
			"--no-neutralize or --keep-identity. An existing NAME is replaced only with\n" +
			"--replace, which asks for confirmation on a terminal and needs --yes otherwise.\n" +
			"A restore that fails leaves NAME untouched. The backup is loaded by a role of its\n" +
			"own, which has no right on the server.",
		Args: exactArgs(2, "the database name and the file to restore"),
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := deps.datasets().RestoreDatabase(cmd.Context(), app.RestoreDatabaseRequest{
				Selector: global.selector(cmd, deps), Name: args[0], File: hostPath(deps, args[1]),
				Filestore: hostPath(deps, filestore), Replace: replace, NoNeutralize: noNeutralize, KeepIdentity: keepIdentity,
				Confirm: confirmer(deps, global, yes, "replace"), Wait: lockWait, Reporter: global.reporter(),
			})
			if err != nil {
				return err
			}
			return global.print(deps, result, dbRestoreText(result), nil)
		},
	}
	flags := cmd.Flags()
	flags.StringVar(&filestore, "filestore", "", "the filestore of a pg_dump archive: a directory, zip, tar or tar.gz")
	flags.BoolVar(&replace, "replace", false, "replace an existing database of that name")
	flags.BoolVar(&noNeutralize, "no-neutralize", false, "do not run Odoo's neutralization")
	flags.BoolVar(&keepIdentity, "keep-identity", false, "keep the backup's database.secret, uuid, create_date and web.base.url")
	flags.BoolVar(&yes, "yes", false, "replace without asking for confirmation")
	addOverrideFlags(cmd)
	return cmd
}

// hostPath resolves a path given on the command line against the working
// directory; "" stays "".
func hostPath(deps Dependencies, p string) string {
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(deps.WorkingDir, p)
}

func newDBExportCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "export NAME FILE",
		Short: "Write a database of the running environment and its filestore as an Odoo zip",
		Long: "Write a database and its filestore as an Odoo zip, which odooboat db restore and\n" +
			"Odoo's database manager read. Odoo stays usable during the export, so the\n" +
			"filestore is read after the database snapshot, not frozen with it. An existing\n" +
			"FILE is replaced only with --force, and only once the new file is complete.",
		Args: exactArgs(2, "the database name and the file to write"),
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := deps.datasets().ExportDatabase(cmd.Context(), app.ExportDatabaseRequest{
				Selector: global.selector(cmd, deps), Name: args[0], File: hostPath(deps, args[1]), Force: force,
				Reporter: global.reporter(),
			})
			if err != nil {
				return err
			}
			return global.print(deps, result, dbExportText(result), nil)
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "replace an existing FILE")
	addOverrideFlags(cmd)
	return cmd
}
