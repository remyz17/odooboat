package cli

import (
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/remyz17/odooboat/internal/app"
	"github.com/remyz17/odooboat/internal/cli/ui"
)

type moduleText app.ModuleResult

var moduleActionDone = map[app.ModuleAction]string{
	app.ModuleActionInstall: "installed", app.ModuleActionUpdate: "updated", app.ModuleActionUninstall: "uninstalled",
}

// RenderText shows the modules, then the messages of the modules the
// result lists, then a count of the others per module (ADR 0013 A1.4).
func (m moduleText) RenderText(p *ui.Printer) error {
	if m.OK {
		p.Headline(m.Database, moduleActionDone[m.Action], ui.ToneDone)
	} else {
		p.Headline(m.Database, string(m.Action)+" failed", ui.ToneFailed)
	}
	var rows [][]string
	if m.URL != "" {
		rows = append(rows, []string{"url", m.URL})
	}
	for _, r := range m.Modules {
		tone := ui.ToneDone
		switch r.Outcome {
		case "failed":
			tone = ui.ToneFailed
		case "unchanged":
			tone = ui.ToneIdle
		}
		state := r.Before + " → " + r.After
		if r.Before == r.After {
			state = r.After
		}
		version := ""
		if r.VersionBefore != r.VersionAfter {
			version = strings.TrimPrefix(r.VersionBefore+" → "+r.VersionAfter, " → ")
		}
		row := []string{r.Name, p.Styled(r.Outcome, tone), state, version}
		if version == "" {
			row = row[:3]
		}
		rows = append(rows, row)
	}
	p.Rows(rows...)

	listed := map[string]bool{}
	for _, r := range m.Modules {
		listed[r.Name] = true
	}
	writeOutcome(p, listed, m.Messages, m.MessagesTruncated, m.Error, m.Problems)
	p.Warnings(m.Warnings)
	return p.Err()
}

// otherModulesShown bounds the line that counts the other messages.
const otherModulesShown = 8

// writeOutcome writes what Odoo logged for the listed modules, a count of
// the other messages per module, then the error and the problems.
func writeOutcome(p *ui.Printer, listed map[string]bool, messages []app.ModuleMessage, truncated int,
	failure *app.ModuleError, problems []string) {
	others := map[string]int{}
	for _, msg := range messages {
		if !listed[msg.Module] {
			others[msg.Module] += msg.Count
			continue
		}
		writeMessage(p, msg)
	}
	if len(others) > 0 {
		names := make([]string, 0, len(others))
		for name := range others {
			names = append(names, name)
		}
		sort.Slice(names, func(i, j int) bool {
			if others[names[i]] != others[names[j]] {
				return others[names[i]] > others[names[j]]
			}
			return names[i] < names[j]
		})
		// Odoo warns about every manifest of the addons path: the modules
		// with the most messages are enough here.
		rest, more := 0, len(names)-otherModulesShown
		if more > 0 {
			for _, name := range names[otherModulesShown:] {
				rest += others[name]
			}
			names = names[:otherModulesShown]
		}
		parts := make([]string, len(names))
		for i, name := range names {
			label := name
			if label == "" {
				label = "(no module)"
			}
			parts[i] = label + " " + strconv.Itoa(others[name])
		}
		if more > 0 {
			parts = append(parts, fmt.Sprintf("%s %d", map[bool]string{true: "1 more module", false: strconv.Itoa(more) + " more modules"}[more == 1], rest))
		}
		writeLine(p, "other messages: "+strings.Join(parts, ", "))
	}
	if truncated > 0 {
		writeLine(p, fmt.Sprintf("%d more distinct messages were dropped; -o json has the 200 kept", truncated))
	}
	if failure != nil {
		writeLine(p, p.Styled("error", ui.ToneFailed)+" "+failure.Type+": "+failure.Message)
		writeBlock(p, failure.Traceback)
	}
	for _, problem := range problems {
		writeLine(p, p.Styled("problem", ui.ToneFailed)+" "+problem)
	}
}

func writeMessage(p *ui.Printer, msg app.ModuleMessage) {
	tone := ui.ToneWarn
	if slices.Contains([]string{"error", "critical"}, msg.Level) {
		tone = ui.ToneFailed
	}
	text := p.Styled(msg.Level, tone) + " " + msg.Logger + ": " + msg.Message
	if msg.Count > 1 {
		text += fmt.Sprintf(" (%d times)", msg.Count)
	}
	writeLine(p, text)
	writeBlock(p, msg.Traceback)
}

// writeLine writes one line of the result, indented as rows are.
func writeLine(p *ui.Printer, text string) {
	first, rest, _ := strings.Cut(text, "\n")
	p.Rows([]string{first})
	writeBlock(p, rest)
}

// writeBlock writes a block such as a traceback two spaces deeper than a
// line.
func writeBlock(p *ui.Printer, block string) {
	if block == "" {
		return
	}
	for _, l := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
		p.Rows([]string{"  " + l})
	}
}
