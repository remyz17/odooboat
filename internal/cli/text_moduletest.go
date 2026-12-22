package cli

import (
	"fmt"
	"strings"

	"github.com/remyz17/odooboat/internal/app"
	"github.com/remyz17/odooboat/internal/cli/ui"
)

type moduleTestText app.ModuleTestResult

// classHook ends the name of a failure or skip of a whole class, whose
// tests never started (ADR 0014 A1.3).
const classHook = ".setUpClass"

// RenderText shows the counts of each module, then the failures and the
// skips, then what Odoo logged (ADR 0014 §5).
func (m moduleTestText) RenderText(p *ui.Printer) error {
	switch {
	case m.OK:
		p.Headline(m.Database, "tests passed", ui.ToneDone)
	case m.Error != nil || len(m.Problems) > 0 || len(m.Failures) == 0:
		p.Headline(m.Database, "test run failed", ui.ToneFailed)
	default:
		p.Headline(m.Database, "tests failed", ui.ToneFailed)
	}
	var rows [][]string
	if m.URL != "" {
		rows = append(rows, []string{"url", m.URL})
	}
	listed := map[string]bool{}
	for _, r := range m.Modules {
		listed[r.Name] = true
		row := []string{r.Name, testCounts(r.TestCounts)}
		if r.Run > 0 {
			row = append(row, fmt.Sprintf("%.1fs", r.Duration))
		}
		rows = append(rows, row)
	}
	p.Rows(rows...)

	for _, f := range m.Failures {
		label := "FAIL"
		if f.Kind == "error" {
			label = "ERROR"
		}
		where := fmt.Sprintf("%s:%d", f.File, f.Line)
		if len(m.Modules) > 1 { // File is relative to the module
			where = f.Module + "/" + where
		}
		writeLine(p, p.Styled(label, ui.ToneFailed)+" "+f.Test+"   "+where)
		if strings.HasSuffix(f.Test, classHook) {
			writeBlock(p, "the tests of this class did not run")
		}
		writeBlock(p, f.Message)
		writeBlock(p, f.Traceback)
	}
	if m.FailuresTruncated > 0 {
		writeLine(p, fmt.Sprintf("%d more failures were dropped", m.FailuresTruncated))
	}
	for _, s := range m.Skips {
		writeLine(p, fmt.Sprintf("skipped %d: %s", s.Count, s.Reason))
		for _, name := range s.Tests {
			if class, ok := strings.CutSuffix(name, classHook); ok {
				writeBlock(p, class+": the tests of this class did not run")
			}
		}
	}
	writeOutcome(p, listed, m.Messages, m.MessagesTruncated, m.Error, m.Problems)
	p.Warnings(m.Warnings)
	return p.Err()
}

// testCounts words the counts that are not zero: "41 passed, 1 failed".
func testCounts(c app.TestCounts) string {
	var parts []string
	for _, part := range []struct {
		n    int
		word string
	}{{c.Passed, "passed"}, {c.Failed, "failed"}, {c.Errors, "errors"}, {c.Skipped, "skipped"}} {
		switch {
		case part.n == 1 && part.word == "errors":
			parts = append(parts, "1 error")
		case part.n > 0:
			parts = append(parts, fmt.Sprintf("%d %s", part.n, part.word))
		}
	}
	if len(parts) == 0 {
		return "no tests"
	}
	return strings.Join(parts, ", ")
}
