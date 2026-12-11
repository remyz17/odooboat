package cli

import (
	"context"

	"github.com/spf13/cobra"

	"github.com/remyz17/odooboat/internal/app"
)

func newModuleCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "module",
		Short: "Install, update, or uninstall Odoo modules on a database of the running environment",
		Long: "Module operations stop Odoo, run the operation in a temporary container built\n" +
			"like Odoo's, then start Odoo again, whatever the outcome. The result lists the\n" +
			"modules that changed and the warnings and errors Odoo logged.",
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(
		newModuleActionCommand(deps, global, app.ModuleActionInstall, "Install modules and the modules they depend on",
			func(s ModuleService) moduleFunc { return s.ModuleInstall }),
		newModuleActionCommand(deps, global, app.ModuleActionUpdate, "Update installed modules, as odoo -u does",
			func(s ModuleService) moduleFunc { return s.ModuleUpdate }),
		newModuleActionCommand(deps, global, app.ModuleActionUninstall, "Uninstall modules and the modules that depend on them",
			func(s ModuleService) moduleFunc { return s.ModuleUninstall }),
	)
	return cmd
}

type moduleFunc func(context.Context, app.ModuleRequest) (app.ModuleResult, error)

func newModuleActionCommand(deps Dependencies, global *globalFlags, action app.ModuleAction, short string,
	operation func(ModuleService) moduleFunc) *cobra.Command {
	var database string
	var yes bool
	cmd := &cobra.Command{
		Use:   string(action) + " MODULE...",
		Short: short,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return usageErrorf(cmd, "expected at least one module name")
			}
			for _, name := range args {
				if !app.ValidModuleName(name) {
					return usageErrorf(cmd, "invalid module name %q: names match %s", name, app.ModuleNameRule)
				}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			req := app.ModuleRequest{Selector: global.selector(cmd, deps), Database: database, Modules: args,
				Wait: lockWait, Reporter: global.reporter()}
			if action == app.ModuleActionUninstall {
				req.Confirm = confirmer(deps, global, yes, "uninstall")
			}
			result, err := operation(deps.modules())(cmd.Context(), req)
			if err != nil && !result.Ran {
				return err
			}
			if printErr := global.print(deps, result, moduleText(result), result.Warnings); printErr != nil {
				return printErr
			}
			return err
		},
	}
	cmd.Flags().StringVarP(&database, "database", "d", "", "database to act on; default: database.name, else the only one")
	if action == app.ModuleActionUninstall {
		cmd.Long = "Uninstall modules, and the installed modules that depend on them, deleting their\n" +
			"data. The command lists them and asks for confirmation on a terminal; without\n" +
			"one, --yes is required."
		cmd.Flags().BoolVar(&yes, "yes", false, "uninstall without asking for confirmation")
	}
	addOverrideFlags(cmd)
	return cmd
}
