package main

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/xuri/excelize/v2"
)

var statusFill = map[string]string{"red": "FFC7CE", "amber": "FFEB9C", "green": "C6EFCE", "na": "E7E6E6", "info": "DDEBF7", "pass": "C6EFCE", "fail": "FFC7CE"}

// Shared look of every exported workbook.
func headStyle(f *excelize.File) (int, error) {
	return f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true, Color: "FFFFFF"}, Fill: excelize.Fill{Type: "pattern", Color: []string{"305496"}, Pattern: 1}})
}

func titleStyle(f *excelize.File) (int, error) {
	return f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true, Size: 14}})
}

func wrapStyle(f *excelize.File) (int, error) {
	return f.NewStyle(&excelize.Style{Alignment: &excelize.Alignment{Vertical: "top", WrapText: true}})
}

func fillStyles(f *excelize.File) (map[string]int, error) {
	out := map[string]int{}
	for k, v := range statusFill {
		st, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}, Fill: excelize.Fill{Type: "pattern", Color: []string{v}, Pattern: 1},
			Alignment: &excelize.Alignment{Vertical: "top", WrapText: true}})
		if err != nil {
			return nil, err
		}
		out[k] = st
	}
	return out, nil
}

// withReviewColumns appends the manual review columns without changing t.
// reviews, when given, lines up with the rows and supplies the decisions made
// in the app; otherwise every row is Pending.
func withReviewColumns(t Table, reviews []ReviewRow) Table {
	out := Table{Name: t.Name, Columns: append(append([]string(nil), t.Columns...), "Review Status", "Review Comments")}
	for i, r := range t.Rows {
		status, note := "Pending", ""
		if i < len(reviews) {
			status, note = reviewLabel[reviews[i].Status], reviews[i].Note
		}
		out.Rows = append(out.Rows, append(append([]any(nil), r...), status, note))
	}
	return out
}

// BuildWorkbook builds the readiness workbook; burn, when given, adds the
// burndown charts and their data.
func BuildWorkbook(r *Report, burn *Burndown) ([]byte, error) {
	f := excelize.NewFile()
	defer f.Close()
	head, _ := headStyle(f)
	title, _ := titleStyle(f)
	fills, err := fillStyles(f)
	if err != nil {
		return nil, err
	}

	sum := "Summary"
	_ = f.SetSheetName("Sheet1", sum)
	set := func(sheet string, col, row int, v any) {
		cell, _ := excelize.CoordinatesToCellName(col, row)
		_ = f.SetCellValue(sheet, cell, v)
	}
	styleCells := func(sheet string, c1, r1, c2, r2, st int) {
		a, _ := excelize.CoordinatesToCellName(c1, r1)
		b, _ := excelize.CoordinatesToCellName(c2, r2)
		_ = f.SetCellStyle(sheet, a, b, st)
	}

	set(sum, 1, 1, "PagerDuty Readiness Review")
	styleCells(sum, 1, 1, 1, 1, title)
	set(sum, 1, 2, "Generated")
	set(sum, 2, 2, r.GeneratedAt)
	set(sum, 1, 3, "Season window")
	set(sum, 2, 3, r.Window)
	set(sum, 1, 4, "Thresholds")
	set(sum, 2, 4, fmt.Sprintf("Red < %.0f%%, Amber < %.0f%%, Green ≥ %.0f%%", r.RedBelow, r.AmberBelow, r.AmberBelow))
	row := 6
	for i, h := range []string{"Metric", "Percent", "Status", "Numerator", "Denominator", "Unit", "Note", "Definition"} {
		set(sum, i+1, row, h)
	}
	styleCells(sum, 1, row, 8, row, head)
	for _, m := range r.Metrics {
		row++
		set(sum, 1, row, m.Name)
		pct := fmt.Sprintf("%.1f%%", m.Pct)
		if m.Info {
			pct = "n/a"
		}
		set(sum, 2, row, pct)
		set(sum, 3, row, m.Status)
		set(sum, 4, row, m.Num)
		set(sum, 5, row, m.Den)
		set(sum, 6, row, m.Unit)
		set(sum, 7, row, m.Note)
		set(sum, 8, row, m.Definition)
		styleCells(sum, 2, row, 3, row, fills[m.Status])
	}
	row += 2
	for _, c := range r.Counts {
		set(sum, 1, row, c)
		row++
	}
	_ = f.SetColWidth(sum, "A", "A", 28)
	_ = f.SetColWidth(sum, "B", "F", 16)
	_ = f.SetColWidth(sum, "G", "H", 60)

	if err := addBurndown(f, burn, head, title); err != nil {
		return nil, err
	}
	wrap, _ := wrapStyle(f)
	for _, m := range r.Metrics {
		sh := m.Name
		_, _ = f.NewSheet(sh)
		t := m.Tables[0]
		if m.Key == "holiday" || m.Key == "completeness" {
			t = withReviewColumns(t, m.Reviews)
		}
		for i, c := range t.Columns {
			set(sh, i+1, 1, c)
		}
		styleCells(sh, 1, 1, len(t.Columns), 1, head)
		for ri, rr := range t.Rows {
			for i, v := range rr {
				set(sh, i+1, ri+2, v)
				if strings.HasSuffix(t.Columns[i], "URL") {
					if u, ok := v.(string); ok && strings.HasPrefix(u, "https://") && !strings.Contains(u, ";") {
						cell, _ := excelize.CoordinatesToCellName(i+1, ri+2)
						_ = f.SetCellHyperLink(sh, cell, u, "External")
					}
				}
			}
		}
		last := len(t.Rows) + 1
		styleCells(sh, 1, 2, len(t.Columns), last, wrap)
		for i, c := range t.Columns {
			n, _ := excelize.ColumnNumberToName(i + 1)
			w := 22.0
			switch {
			case c == "Review Comments" || c == "Reason" || strings.HasSuffix(c, "what's missing") || c == "Issues" || strings.HasSuffix(c, "URL") || strings.HasPrefix(c, "Gaps") || c == "Manager emails" || c == "Services" || c == "Teams" || c == "Level-1 v3 schedules":
				w = 45
			case c == "Policy":
				w = 36
			}
			_ = f.SetColWidth(sh, n, n, w)
		}
		lastCell, _ := excelize.CoordinatesToCellName(len(t.Columns), last)
		_ = f.AutoFilter(sh, "A1:"+lastCell, nil)
		_ = f.SetPanes(sh, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
	}
	if len(r.Serviceless) > 0 {
		sh := "Policies without a service"
		_, _ = f.NewSheet(sh)
		cols := []string{"Escalation policy", "Team", "Reason", "Included in metrics", "Escalation Policy URL"}
		for i, c := range cols {
			set(sh, i+1, 1, c)
			n, _ := excelize.ColumnNumberToName(i + 1)
			_ = f.SetColWidth(sh, n, n, 40)
		}
		styleCells(sh, 1, 1, len(cols), 1, head)
		for i, e := range r.Serviceless {
			inc := "No"
			if e.Included {
				inc = "Yes"
			}
			for j, v := range []any{e.Name, e.TeamName, e.Reason, inc, e.URL} {
				set(sh, j+1, i+2, v)
			}
			if strings.HasPrefix(e.URL, "https://") {
				cell, _ := excelize.CoordinatesToCellName(5, i+2)
				_ = f.SetCellHyperLink(sh, cell, e.URL, "External")
			}
		}
		last, _ := excelize.CoordinatesToCellName(len(cols), len(r.Serviceless)+1)
		_ = f.AutoFilter(sh, "A1:"+last, nil)
		_ = f.SetPanes(sh, &excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"})
	}
	addExclusions(f, r.Exclusions, head, wrap)
	var buf bytes.Buffer
	if err := f.Write(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
