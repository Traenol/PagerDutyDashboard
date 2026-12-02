# PagerDuty Readiness Dashboard

Local-only Go web app (binds to 127.0.0.1) that reviews PagerDuty on-call readiness. Initial version, not a release.

    go run .          # or: go build && ./pdreadiness.exe
    open http://127.0.0.1:8765

- **API key:** `PAGERDUTY_API_KEY` in `.env` (see `.env.example`), or the Settings tab (saved to `settings.json`, git-ignored). Read-only access is enough.
- **Metrics:** Notification Readiness, Escalation Redundancy, Holiday Coverage, Schedule Completeness (Red < 60%, Amber < 95%, Green >= 95%), plus Team Readiness (pass/fail, 100% to pass) and an informational Services tab.
- **Scope:** optional team include list, plus exclusion lists for users, teams and services (PagerDuty IDs). Excluded items are left out of all calculations and exports.
- **Dates:** season start, target date and holiday windows are MM-DD-YYYY in Settings; Schedule Completeness runs from the season start.
- **Download Report:** an Excel workbook with a Summary sheet and one sheet per metric listing the items that need fixing, with manager emails.
- Only v3 schedules are evaluated.
