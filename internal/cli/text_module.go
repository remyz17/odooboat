package cli

import (
	"github.com/remyz17/odooboat/internal/app"
	"github.com/remyz17/odooboat/internal/cli/ui"
)

type moduleText app.ModuleResult

func (m moduleText) RenderText(p *ui.Printer) error {
	if m.OK {
		p.Headline(m.Database, string(m.Action)+" done", ui.ToneDone)
	} else {
		p.Headline(m.Database, string(m.Action)+" failed", ui.ToneFailed)
	}
	p.Warnings(m.Warnings)
	return p.Err()
}
