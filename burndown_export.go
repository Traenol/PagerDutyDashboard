package main

import (
	"fmt"
	"time"

	"github.com/xuri/excelize/v2"
)

const (
	burnSheet = "Burndown"
	burnData  = "Burndown data"

	colorRemaining = "305496"
	colorTotal     = "A5A5A5"
	colorIdeal     = "ED7D31"
	colorAhead     = "70AD47" // projected trend: on track
	colorLate      = "BF8F00"
	colorBehind    = "C00000"
)

// addBurndown adds the Burndown sheet (one native line chart per metric) and
// the Burndown data sheet the charts are drawn from.
func addBurndown(f *excelize.File, b *Burndown, head, title int) error {
	if b == nil {
		return nil
	}
	if _, err := f.NewSheet(burnSheet); err != nil {
		return err
	}
	set := func(sheet string, col, row int, v any) {
		cell, _ := excelize.CoordinatesToCellName(col, row)
		_ = f.SetCellValue(sheet, cell, v)
	}
	cell := func(col, row int) string {
		c, _ := excelize.CoordinatesToCellName(col, row)
		return c
	}
	_ = f.SetCellValue(burnSheet, "A1", "Readiness burndown")
	_ = f.SetCellStyle(burnSheet, "A1", "A1", title)
	season := fmt.Sprintf("Season %s to %s. Remaining work per metric, one saved day per run day (a later run on the same day replaces it).", b.SeasonStart, b.TargetDate)
	if b.HasIdeal {
		season += fmt.Sprintf(" The ideal line reaches zero on %s. The projected line follows the trend of the last 3 weeks.", usDate(b.Deadline))
	}
	_ = f.SetCellValue(burnSheet, "A2", season)
	if b.Note != "" {
		_ = f.SetCellValue(burnSheet, "A3", b.Note)
	}
	if len(b.Dates) == 0 || len(b.Metrics) == 0 {
		return nil
	}

	// data sheet: Date, then Remaining / Total / Ideal per metric
	if _, err := f.NewSheet(burnData); err != nil {
		return err
	}
	dateStyle, _ := f.NewStyle(&excelize.Style{CustomNumFmt: strPtr("mm-dd-yyyy")})
	set(burnData, 1, 1, "Date")
	for i, d := range b.Dates {
		t, _ := time.Parse(dayLayout, d)
		set(burnData, 1, i+2, t)
	}
	_ = f.SetCellStyle(burnData, "A2", cell(1, len(b.Dates)+1), dateStyle)
	last := len(b.Dates) + 1
	col := 2
	type cols struct{ rem, tot, ideal, proj int }
	where := make([]cols, len(b.Metrics))
	put := func(c int, name string, vals []*float64) {
		set(burnData, c, 1, name)
		for i, v := range vals {
			if v != nil {
				set(burnData, c, i+2, *v)
			}
		}
	}
	for mi, m := range b.Metrics {
		where[mi].rem = col
		put(col, m.Name+" remaining", m.Remaining)
		put(col+1, m.Name+" total", m.Total)
		where[mi].tot = col + 1
		col += 2
		if m.Ideal != nil {
			put(col, m.Name+" ideal", m.Ideal)
			where[mi].ideal = col
			col++
		}
		if m.Projected != nil {
			put(col, m.Name+" projected", m.Projected)
			where[mi].proj = col
			col++
		}
	}
	srcName := map[string]string{sourceRun: "Review run", sourceReport: "Imported report", sourceManual: "Entered by hand"}
	set(burnData, col, 1, "Source")
	for i, s := range b.Sources {
		set(burnData, col, i+2, srcName[s])
	}
	col++
	_ = f.SetCellStyle(burnData, "A1", cell(col-1, 1), head)
	_ = f.SetColWidth(burnData, "A", "A", 12)
	lastCol, _ := excelize.ColumnNumberToName(col - 1)
	_ = f.SetColWidth(burnData, "B", lastCol, 18)
	_ = f.SetPanes(burnData, &excelize.Panes{Freeze: true, XSplit: 1, YSplit: 1, TopLeftCell: "B2", ActivePane: "bottomRight"})

	ref := func(c int) string {
		n, _ := excelize.ColumnNumberToName(c)
		return fmt.Sprintf("'%s'!$%s$2:$%s$%d", burnData, n, n, last)
	}
	name := func(c int) string {
		n, _ := excelize.ColumnNumberToName(c)
		return fmt.Sprintf("'%s'!$%s$1", burnData, n)
	}
	cats := ref(1)
	line := func(c int, color string, width float64) excelize.ChartSeries {
		return excelize.ChartSeries{Name: name(c), Categories: cats, Values: ref(c),
			Fill:   excelize.Fill{Type: "pattern", Color: []string{color}, Pattern: 1},
			Line:   excelize.ChartLine{Width: width},
			Marker: excelize.ChartMarker{Symbol: "none"}}
	}
	// the verdicts first, so the answer is visible without reading the charts
	set(burnSheet, 1, 5, "Metric")
	set(burnSheet, 4, 5, "Outlook")
	_ = f.SetCellStyle(burnSheet, "A5", "L5", head)
	outlookFill := map[string]int{}
	for k, c := range statusFill {
		outlookFill[k], _ = f.NewStyle(&excelize.Style{Fill: excelize.Fill{Type: "pattern", Color: []string{c}, Pattern: 1}})
	}
	for i, m := range b.Metrics {
		set(burnSheet, 1, 6+i, m.Name)
		set(burnSheet, 4, 6+i, m.OutlookText)
		_ = f.SetCellStyle(burnSheet, cell(4, 6+i), cell(12, 6+i), outlookFill[m.Outlook])
	}
	chartRow := 7 + len(b.Metrics)
	zero := 0.0
	for mi, m := range b.Metrics {
		series := []excelize.ChartSeries{line(where[mi].rem, colorRemaining, 2.5)}
		if where[mi].ideal != 0 {
			series = append(series, line(where[mi].ideal, colorIdeal, 1.5))
		}
		if c := where[mi].proj; c != 0 {
			colour := map[string]string{"green": colorAhead, "amber": colorLate, "red": colorBehind}[m.Outlook]
			series = append(series, line(c, colour, 2))
		}
		// a marker on the saved days, so that a single one still shows
		series[0].Marker = excelize.ChartMarker{Symbol: "circle", Size: 4}
		anchor := cell(1+(mi%2)*11, chartRow+(mi/2)*18) // two charts per row
		// the total (scope) is much larger than what is left: its own right axis
		total := &excelize.Chart{
			Type:   excelize.Line,
			Series: []excelize.ChartSeries{line(where[mi].tot, colorTotal, 1.25)},
			YAxis:  excelize.ChartAxis{Secondary: true, Minimum: &zero, Title: []excelize.RichTextRun{{Text: "total"}}},
		}
		err := f.AddChart(burnSheet, anchor, &excelize.Chart{
			Type:         excelize.Line,
			Series:       series,
			Title:        []excelize.RichTextRun{{Text: m.Name}},
			Legend:       excelize.ChartLegend{Position: "bottom"},
			Dimension:    excelize.ChartDimension{Width: 620, Height: 340},
			XAxis:        excelize.ChartAxis{NumFmt: excelize.ChartNumFmt{CustomNumFmt: "mm-dd"}},
			YAxis:        excelize.ChartAxis{MajorGridLines: true, Minimum: &zero, Title: []excelize.RichTextRun{{Text: m.Unit + " remaining"}}},
			ShowBlanksAs: "span", // join over days a metric has no data
		}, total)
		if err != nil {
			return fmt.Errorf("burndown chart %s: %w", m.Name, err)
		}
	}
	return nil
}

func strPtr(s string) *string { return &s }
