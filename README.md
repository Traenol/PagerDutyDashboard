# PagerDuty Readiness Dashboard

Local-only Go web app (binds to 127.0.0.1) that reviews PagerDuty on-call readiness. Initial version, not a release.

    go run .          # or: go build && ./pdreadiness.exe
    open http://127.0.0.1:8765

- **API key:** `PAGERDUTY_API_KEY` in `.env` (see `.env.example`), or the Settings tab (saved to `settings.json`, git-ignored). Read-only access is enough, except for Responder Drill (see below).
- **Metrics:** Notification Readiness, Escalation Redundancy, Holiday Coverage, Schedule Completeness (Red < 60%, Amber < 95%, Green >= 95%), plus Team Readiness (pass/fail, 100% to pass) and an informational Services tab.
- **Scope:** optional team include list, plus exclusion lists for users, teams and services (PagerDuty IDs). Excluded items are left out of all calculations and exports.
- **Dates:** season start, target date and holiday windows are MM-DD-YYYY in Settings; Schedule Completeness runs from the season start. Holiday Coverage only checks holiday time between the season start and target date: a window partly outside is trimmed, and one entirely outside is ignored.
- **Download Report:** an Excel workbook with a Summary sheet and one sheet per metric listing the items that need fixing, with manager emails. The Holiday Coverage and Schedule Completeness sheets end with `Review Status` (filled as Pending) and `Review Comments` for manual review.
- **Schedule and holiday review:** on the Schedule Completeness and Holiday Coverage tabs, set each listed row to Exempt or Non-Exempt. Schedule rows are per policy; holiday rows are per policy and holiday window (matched by window name, so a decision carries over to next season). The two are reviewed separately. Exempt rows count as 100% complete in the score (the row still shows its actual coverage). Anything not yet reviewed is Pending, and a decision goes back to Pending if the policy gains a new level-1 schedule. Decisions are saved in `schedule_reviews.json` (git-ignored) next to `settings.json`; copy it when moving to another machine.
- Only v3 schedules are evaluated.

## Manager emails (ServiceNow list)

Put a `manager_list.csv` exported from ServiceNow next to the program (the exe's folder, or the working directory). Columns used:

- `x_pd_integration_pagerduty_team` – PagerDuty team ID
- `manager.email` – manager email
- `manager.x_pd_integration_pagerduty_id` – manager PagerDuty ID (a manager listed in the excluded users is skipped)

When the file exists it supplies every "Manager emails" column in the report and the export (a team can have several rows/managers). A team missing from the file gets an empty manager field. When the file does not exist, the PagerDuty team members with the team role of manager are used instead. The file is git-ignored. Team Readiness still checks for a PagerDuty team-role manager.

## Responder Drill

The **Responder Drill** tab pages on-call responders through temporary PagerDuty services and reports how they responded. **A real run sends real pages.**

**Setup**
- The API key needs write access (the other tabs only need read access).
- List the team IDs that may be drilled under "Only include these teams" on the Settings tab. Only these can be selected.
- Have a PagerDuty user email ready; incidents are created and resolved as that user (PagerDuty credits the resolve to it).

**Flow**
1. Generate a plan (try **Dry run** first: read-only calls, nothing saved except an audit entry). Name placeholders: `<RunLabel>`, `<EPName>`, `<TeamName>`.
2. Review, then **Approve**. Phases hold up to 20 escalation policies, and no user is in two policies of one phase. Without a schedule, on-call means anyone on call from now through the next 90 minutes.
   - **Schedule (optional):** pick a start and end date (up to 90 days) and either 24x7, chosen weekdays and hours, or exact windows, in the Settings time zone. Windows are cut into 2-hour slots. Each policy is placed in a slot using who is on call then, so nobody is in two policies of one phase, and the plan favours reaching as many different people as possible: level 1 on-calls first, then all levels, then fewer phases. If everything does not fit, no plan is made.
   - A scheduled phase is still started by hand, from its planned time until 30 minutes after. If a slot is missed, **Re-plan remaining phases** (where the end date can be extended) and approve again.
3. **Start** each phase by hand. On-calls are checked again first; if they changed, nothing is created.
4. Each policy gets a temporary high-urgency service (no integrations) and one incident. Service timeouts are left at PagerDuty's defaults, and escalation is not touched.
5. After 90 minutes: data is gathered and saved, the report is built and saved, open incidents are resolved, and the services are deleted.
6. **End drill** to finish. It retries any cleanup that failed.

The program must be running (and the computer awake) for the review to happen on time; otherwise it runs at the next start. After a restart, work continues from the saved state.

The drill report uses the readiness colours, graded with the Red and Amber thresholds from Settings (taken when the drill is planned).

**Metrics** cover reviewed incidents. An incident resolved without being acknowledged counts as resolved, not acknowledged. Incidents whose data could not be gathered are listed under failures and left out of the percentages.

**Data files** (`drill_data/`, git-ignored, contains names; the API key is never stored)
- `drills/<id>.json` – config, plan, phase state, service and incident IDs, gathered data and report
- `audit.jsonl` – audit log, one JSON entry per line (Audit Log tab, with Excel export)

Do not delete `drill_data/` while a drill is active: it is the record of which services to remove.

**Before the first real drill**, test with a team whose only escalation policy pages you, and check that the service gets the right team, the incident pages you, the report shows your notifications and acknowledgement, and the service is removed.
