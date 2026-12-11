package cli

import (
	"bufio"
	"context"
	"fmt"
	"strings"

	"github.com/remyz17/odooboat/internal/app"
)

// confirmer returns the confirmation a destructive operation asks before
// any change (ADR 0011 A1); verb names the operation in the hint. With yes
// it always confirms. Otherwise it asks
// on stderr only when stdin and stderr are both terminals, and fails
// naming --yes when they are not. Only y or yes, in any case, confirms.
func confirmer(deps Dependencies, global *globalFlags, yes bool, verb string) func(context.Context, string) (bool, error) {
	return func(ctx context.Context, question string) (bool, error) {
		if yes {
			return true, nil
		}
		terminal := deps.terminal()
		if !terminal.StdinIsTerminal() || !terminal.StderrIsTerminal() {
			return false, app.WithHint(fmt.Errorf("%w: no terminal to ask on", app.ErrNotConfirmed),
				"pass --yes to "+verb+" without confirmation")
		}
		if global.present != nil {
			global.present.Flush()
		}
		if _, err := fmt.Fprint(deps.Stderr, question+" [y/N] "); err != nil {
			return false, err
		}
		answers := make(chan string, 1)
		// The read cannot be cancelled: on an interrupt the goroutine stays
		// blocked until the process exits.
		go func() {
			line, _ := bufio.NewReader(deps.Stdin).ReadString('\n')
			answers <- line
		}()
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case line := <-answers:
			answer := strings.ToLower(strings.TrimSpace(line))
			return answer == "y" || answer == "yes", nil
		}
	}
}
