package main

import "fmt"

// HealthWorkbook is the Excel form of a Health report: a summary of the checks,
// every failing item, and the trend.
func HealthWorkbook(r *HealthReport, t HealthTrend) ([]byte, error) {
	sum := sheet{name: "Summary", cols: []string{"Section", "Check", "Status", "Passing %", "Failing", "Checked", "Change since last run", "Note", "Definition"}}
	for i, c := range r.Checks {
		var pct, change any = "n/a", ""
		if c.Pct != nil {
			pct = *c.Pct
		}
		if c.Delta != nil {
			change = fmt.Sprintf("%+d", *c.Delta)
		}
		sum.rows = append(sum.rows, []any{c.Section, c.Title, c.Status, pct, c.Failing, c.Total, change, c.Note, c.Definition})
		sum.fill(i, 2, c.Status)
	}
	items := sheet{name: "Items", cols: []string{"Section", "Check", "Item", "Detail", "Link"}}
	for _, c := range r.Checks {
		for _, it := range c.Items {
			items.rows = append(items.rows, []any{c.Section, c.Title, it.Name, it.Detail, it.URL})
		}
	}
	trend := sheet{name: "Trend", cols: []string{"Date", "Score %", "Status"}}
	for i, p := range t.Points {
		var s any = "n/a"
		if p.Score != nil {
			s = *p.Score
		}
		trend.rows = append(trend.rows, []any{p.Date, s, p.Status})
		trend.fill(i, 2, p.Status)
	}
	return workbook(sum, items, trend)
}
