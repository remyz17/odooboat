package cli

import (
	"strconv"
	"strings"

	"github.com/remyz17/odooboat/internal/app"
	"github.com/remyz17/odooboat/internal/cli/ui"
)

type dbListText app.DatabaseListResult

// stateWords are the text spellings of dataset states.
var stateWords = map[app.DatasetState]string{app.DatasetPreparing: "in preparation"}

func (d dbListText) RenderText(p *ui.Printer) error {
	p.Headline(d.Environment, "databases", ui.ToneNone)
	if len(d.Databases) == 0 {
		where := "the database manager at /web/database/manager"
		if d.URL != "" {
			where = "the database manager at " + d.URL + "/web/database/manager"
		}
		p.Rows([]string{"no databases yet; create one with " + where})
		return p.Err()
	}
	rows := [][]string{{"NAME", "SERIES", "STATE", "FROM", "DEFAULT"}}
	for _, db := range d.Databases {
		series := db.Series
		if series == "" {
			series = "—"
		}
		state := string(db.State)
		if word, ok := stateWords[db.State]; ok {
			state = word
		}
		mark := ""
		if db.Default {
			mark = "*"
		}
		from := "—"
		if db.Origin != nil {
			from = db.Origin.Kind
		}
		rows = append(rows, []string{db.Name, series, state, from, mark})
	}
	p.Rows(rows...)
	p.Warnings(d.Warnings)
	return p.Err()
}

type dbDropText app.DropDatabaseResult

func (d dbDropText) RenderText(p *ui.Printer) error {
	p.Headline(d.Name, "dropped", ui.ToneDone)
	rows := make([][]string, 0, len(d.Removed))
	for _, kind := range d.Removed {
		rows = append(rows, []string{string(kind), p.Styled(string(app.ActionRemoved), ui.ToneDone)})
	}
	p.Rows(rows...)
	return p.Err()
}

type dbCreateText app.CreateDatabaseResult

func (d dbCreateText) RenderText(p *ui.Printer) error {
	p.Headline(d.Name, "created", ui.ToneDone)
	demo := "off"
	if d.Demo {
		demo = "on"
	}
	rows := [][]string{{"series", d.Series}, {"modules", strings.Join(d.Modules, ", ")}, {"demo", demo}, {"language", d.Language}}
	if d.Country != "" {
		rows = append(rows, []string{"country", d.Country})
	}
	rows = append(rows, []string{"login", d.Login})
	if d.URL != "" {
		rows = append(rows, []string{"open", d.URL})
	}
	p.Rows(rows...)
	return p.Err()
}

type dbCloneText app.CloneDatabaseResult

func (d dbCloneText) RenderText(p *ui.Printer) error {
	p.Headline(d.Target, "cloned", ui.ToneDone)
	neutralized := "no"
	if d.Neutralized {
		neutralized = "yes"
	}
	rows := [][]string{{"from", d.Source}, {"series", d.Series}, {"neutralized", neutralized}}
	if d.URL != "" {
		rows = append(rows, []string{"open", d.URL})
	}
	p.Rows(rows...)
	return p.Err()
}

type dbRestoreText app.RestoreDatabaseResult

func (d dbRestoreText) RenderText(p *ui.Printer) error {
	p.Headline(d.Name, "restored", ui.ToneDone)
	word := func(b bool, yes, no string) string {
		if b {
			return yes
		}
		return no
	}
	rows := [][]string{
		{"from", d.fromText()},
		{"series", d.Series},
		{"filestore", word(d.Filestore, "yes", "empty")},
		{"neutralized", word(d.Neutralized, "yes", "no")},
		{"identity", d.Identity},
		{"replaced", word(d.Replaced, "yes", "no")},
	}
	if d.URL != "" {
		rows = append(rows, []string{"open", d.URL})
	}
	p.Rows(rows...)
	return p.Err()
}

func (d dbRestoreText) fromText() string {
	return d.Source + " (" + strings.Join(d.Formats, ", ") + ")"
}

type dbExportText app.ExportDatabaseResult

func (d dbExportText) RenderText(p *ui.Printer) error {
	p.Headline(d.Name, "exported", ui.ToneDone)
	p.Rows([]string{"file", d.File}, []string{"size", ui.Bytes(d.Size)},
		[]string{"files", strconv.Itoa(d.Files)}, []string{"series", d.Series})
	return p.Err()
}
