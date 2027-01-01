package cli

import (
	"context"
	"strings"

	"github.com/spf13/cobra"

	"github.com/remyz17/odooboat/internal/app"
)

func newModuleCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "module",
		Short: "Install, update, uninstall, or test Odoo modules in the running environment",
		Long: "Install, update and uninstall stop Odoo, run the operation in a temporary\n" +
			"container built like Odoo's, then start Odoo again, whatever the outcome. The\n" +
			"result lists the modules that changed and the warnings and errors Odoo logged.\n" +
			"Test runs in such a container too, by default without stopping Odoo.",
		Args: cobra.NoArgs,
	}
	cmd.AddCommand(
		newModuleActionCommand(deps, global, app.ModuleActionInstall, "Install modules and the modules they depend on",
			func(s ModuleService) moduleFunc { return s.ModuleInstall }),
		newModuleActionCommand(deps, global, app.ModuleActionUpdate, "Update installed modules, as odoo -u does",
			func(s ModuleService) moduleFunc { return s.ModuleUpdate }),
		newModuleActionCommand(deps, global, app.ModuleActionUninstall, "Uninstall modules and the modules that depend on them",
			func(s ModuleService) moduleFunc { return s.ModuleUninstall }),
		newModuleTestCommand(deps, global),
	)
	return cmd
}

// moduleArgs accepts one or more module names.
func moduleArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return usageErrorf(cmd, "expected at least one module name")
	}
	for _, name := range args {
		if !app.ValidModuleName(name) {
			return usageErrorf(cmd, "invalid module name %q: names match %s", name, app.ModuleNameRule)
		}
	}
	return nil
}

type moduleFunc func(context.Context, app.ModuleRequest) (app.ModuleResult, error)

func newModuleActionCommand(deps Dependencies, global *globalFlags, action app.ModuleAction, short string,
	operation func(ModuleService) moduleFunc) *cobra.Command {
	var database string
	var yes bool
	cmd := &cobra.Command{
		Use:   string(action) + " MODULE...",
		Short: short,
		Args:  moduleArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			req := app.ModuleRequest{Selector: global.selector(cmd, deps), Database: database, Modules: args,
				Wait: lockWait, Reporter: global.reporter()}
			if action == app.ModuleActionUninstall {
				req.Confirm = confirmer(deps, global, yes, "uninstall")
			}
			result, err := operation(deps.modules())(cmd.Context(), req)
			if err != nil && !result.Ran {
				global.warn(result.Warnings) // what changed before the refusal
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

func newModuleTestCommand(deps Dependencies, global *globalFlags) *cobra.Command {
	var database, tags string
	var demo, keep bool
	cmd := &cobra.Command{
		Use:   "test MODULE...",
		Short: "Run the tests of modules, on a throwaway database by default",
		Long: "Run the Python and HTTP tests of modules. By default the modules are installed on\n" +
			"a new database, dropped at the end, and Odoo keeps running meanwhile.\n\n" +
			"With --database, the tests run on that database, where the modules must be\n" +
			"installed: it is updated, and Odoo is stopped during the run.\n\n" +
			"Only the modules that the run installs or updates are tested: --tags cannot select\n" +
			"tests of another module already installed on the --database.\n\n" +
			"Tests that need a browser are skipped, and the result lists them. A run without\n" +
			"any test fails.",
		Args: moduleArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case cmd.Flags().Changed("tags") && strings.TrimSpace(tags) == "":
				return usageErrorf(cmd, "--tags needs a value, such as /sale:TestSale.test_total")
			case database != "" && keep:
				return usageErrorf(cmd, "--keep applies to a throwaway database, not to -d")
			case database != "" && demo:
				return usageErrorf(cmd, "--demo applies to a throwaway database, not to -d")
			}
			result, err := deps.modules().ModuleTest(cmd.Context(), app.ModuleTestRequest{Selector: global.selector(cmd, deps),
				Database: database, Modules: args, Tags: tags, Demo: demo, Keep: keep, Wait: lockWait, Reporter: global.reporter()})
			if err != nil && !result.Ran {
				global.warn(result.Warnings) // what changed before the refusal
				return err
			}
			if printErr := global.print(deps, result, moduleTestText(result), result.Warnings); printErr != nil {
				return printErr
			}
			return err
		},
	}
	cmd.Flags().StringVarP(&database, "database", "d", "", "database to update and test instead of a throwaway one")
	cmd.Flags().StringVar(&tags, "tags", "", "tests to run, in Odoo's --test-tags syntax; default: those of the modules")
	cmd.Flags().BoolVar(&demo, "demo", false, "create the throwaway database with demo data")
	cmd.Flags().BoolVar(&keep, "keep", false, "keep the throwaway database after the run")
	addOverrideFlags(cmd)
	return cmd
}
