package cli

import (
	"github.com/remyz17/odooboat/internal/app"
	"github.com/spf13/cobra"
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
	cmd.AddCommand(newDBListCommand(deps, global), newDBDropCommand(deps, global))
	return cmd
}

func newDBListCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the environment's databases with their series and state, without changing anything",
		Long: "List the databases of the running environment. STATE is ready, throwaway (ob-test-),\n" +
			"in preparation (a clone or restore not yet finished), or closed (connections\n" +
			"disabled). DEFAULT marks the database shell and psql use without -d.",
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
				Confirm: confirmer(deps, global, yes), Reporter: global.reporter(),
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
