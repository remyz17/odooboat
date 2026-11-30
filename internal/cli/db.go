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
	cmd.AddCommand(newDBListCommand(deps, global))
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
