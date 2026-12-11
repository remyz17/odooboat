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
	others := map[string]int{}
	for _, msg := range m.Messages {
		if !listed[msg.Module] {
			others[msg.Module] += msg.Count
			continue
		}
		m.message(p, msg)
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
		parts := make([]string, len(names))
		for i, name := range names {
			label := name
			if label == "" {
				label = "(no module)"
			}
			parts[i] = label + " " + strconv.Itoa(others[name])
		}
		m.line(p, "other messages: "+strings.Join(parts, ", "))
	}
	if m.MessagesTruncated > 0 {
		m.line(p, fmt.Sprintf("%d more distinct messages were dropped; -o json has the 200 kept", m.MessagesTruncated))
	}
	if m.Error != nil {
		m.line(p, p.Styled("error", ui.ToneFailed)+" "+m.Error.Type+": "+m.Error.Message)
		m.indented(p, m.Error.Traceback)
	}
	for _, problem := range m.Problems {
		m.line(p, p.Styled("problem", ui.ToneFailed)+" "+problem)
	}
	p.Warnings(m.Warnings)
	return p.Err()
}

func (moduleText) message(p *ui.Printer, msg app.ModuleMessage) {
	tone := ui.ToneWarn
	if slices.Contains([]string{"error", "critical"}, msg.Level) {
		tone = ui.ToneFailed
	}
	text := p.Styled(msg.Level, tone) + " " + msg.Logger + ": " + msg.Message
	if msg.Count > 1 {
		text += fmt.Sprintf(" (%d times)", msg.Count)
	}
	moduleText{}.line(p, text)
	moduleText{}.indented(p, msg.Traceback)
}

// line writes one line of the result, indented as rows are.
func (moduleText) line(p *ui.Printer, text string) {
	first, rest, _ := strings.Cut(text, "\n")
	p.Rows([]string{first})
	moduleText{}.indented(p, rest)
}

// indented writes a block such as a traceback two spaces deeper than a
// line.
func (moduleText) indented(p *ui.Printer, block string) {
	if block == "" {
		return
	}
	for _, l := range strings.Split(strings.TrimRight(block, "\n"), "\n") {
		p.Rows([]string{"  " + l})
	}
}
