# PagerDuty Readiness Dashboard

Local-only Go web app (binds to 127.0.0.1) that reviews PagerDuty on-call readiness. Initial version, not a release.

    go run .          # or: go build && ./pdreadiness.exe
    open http://127.0.0.1:8765

- **API key:** `PAGERDUTY_API_KEY` in `.env` (see `.env.example`), or the Settings tab (saved to `settings.json`, git-ignored). Read-only access is enough, except for Responder Drill (see below).
- **Metrics:** Notification Readiness, Escalation Redundancy, Holiday Coverage, Schedule Completeness (Red < 60%, Amber < 95%, Green >= 95%), plus Team Readiness (teams fully ready ÷ teams in scope, same colours).
- **Scope:** optional team include list, plus exclusion lists for users, teams and services (PagerDuty IDs). Excluded items are left out of all calculations and exports.
- **Email-only teams:** team IDs whose members can only be notified by email. Those teams need no SMS/phone/push rule. A responder only on email-only teams counts as ready for Notification Readiness. A responder who is also on other teams is still checked for those teams: if they have no SMS/phone/push rule they are listed as not ready, with only the other teams shown. In Team Readiness, an email-only team always passes the notifications part, while the user's other teams are checked as usual. The teams stay in every other metric.
- **Exclusions sheet:** the Excel report ends with an Exclusions sheet. It lists only the exclusion settings the run used: excluded users, teams and services, email-only teams, and excluded base roles. Each row has its name, plus email for users, as found in PagerDuty. The team include list is not on it.
- **Dates:** season start, target date and holiday windows are MM-DD-YYYY in Settings; Schedule Completeness runs from the season start. Holiday Coverage only checks holiday time between the season start and target date: a window partly outside is trimmed, and one entirely outside is ignored. In both metrics, time that has already passed counts as covered: a gap that is over is neither scored nor listed, and a gap still open is counted and shown from the time of the run.
- **Download Report:** an Excel workbook with a Summary sheet, the burndown charts (when turned on), and one sheet per metric listing the items that need fixing, with manager emails. The Holiday Coverage and Schedule Completeness sheets end with `Review Status` (filled as Pending) and `Review Comments` for manual review.
- **Policies without a service:** escalation policies on in-scope teams that no in-scope service uses are listed under the metric cards. Check the ones to count (with Select all / none) and save: they are then included in every metric, with their team counted as one service for Holiday Coverage and Schedule Completeness hours. The choice is saved in `settings.json`. The Excel report lists them on its own sheet.
- **Schedule and holiday review:** on the Schedule Completeness and Holiday Coverage tabs, set each listed row to Exempt or Non-Exempt. Schedule rows are per policy; holiday rows are per policy and holiday window (matched by window name, so a decision carries over to next season). The two are reviewed separately. Exempt rows count as 100% complete in the score (the row still shows its actual coverage). Anything not yet reviewed is Pending, and a decision goes back to Pending if the policy gains a new level-1 schedule. Decisions are saved in `schedule_reviews.json` (git-ignored) next to `settings.json`; copy it when moving to another machine.
- **Burndown:** off by default; turn on **Show burndown charts** in Settings to show the charts (and the import controls below) on the Readiness Review page and in the Excel report. History is saved whether or not they are shown: every successful run saves that day's results to `readiness_history.json` (git-ignored; copy it with `schedule_reviews.json` when moving machines). A later run on the same day replaces that day, and so does a review decision; earlier days never change. History is kept per season (season start and target date), and the page shows the season of the current report. Each metric gets a chart of remaining work (responders not ready, policies without redundancy, uncovered hours, teams not ready), the total on a right-hand axis so scope changes are visible, and covers the whole season, day by day, up to the target date. An ideal line runs from the first saved day to zero on the season start, or on the target date when history only begins after the season start. A dotted projected line continues the trend of the last 3 weeks of saved days, and each metric is marked **On track** (done, or projected to finish by that deadline), **Late** (projected to finish after it but by the target date) or **Behind** (not going down, or not finishing this season). A projection needs two saved days. The Excel report adds a Burndown sheet with one native Excel line chart per metric, drawn from the Burndown data sheet.
- **Earlier results:** under the burndown charts, **Import reports or CSV…** takes several files at once. Hollow chart points (and the Source column of the Burndown data sheet) mark imported days. A day saved by a review run in this app is never replaced by an import; a day imported earlier is, and within one import the latest result for a day wins.
  - **Reports from this app** (`.xlsx`): only the Summary sheet is read (Generated date, Season window, and each metric's numerator and denominator). The numbers are as the app calculated them then, so days from before a fix or feature (holiday windows outside the season, Exempt reviews, service-less policies) can step up or down.
  - **Results from before the app** (`.csv`): **Download manual CSV template** gives the columns and one row per metric for the season in Settings. One row per metric per day: `date` (MM-DD-YYYY; Excel's M/D/YYYY also works), `metric` (name as on the cards), `total`, and one of `remaining` (work left), `done`, or `percent` (complete). `season_start` and `target_date` may be left blank for the season in Settings. Leave out metrics you have no number for; their lines join over the missing days. Rows with problems are listed and skipped; the rest import.
- Only v3 schedules are evaluated.

## Manager emails (ServiceNow list)

Put a `manager_list.csv` exported from ServiceNow next to the program (the exe's folder, or the working directory). Columns used:

- `x_pd_integration_pagerduty_team` – PagerDuty team ID
- `manager.email` – manager email
- `manager.x_pd_integration_pagerduty_id` – manager PagerDuty ID (a manager listed in the excluded users is skipped)

When the file exists it supplies every "Manager emails" column in the report and the export (a team can have several rows/managers). A team missing from the file gets an empty manager field. When the file does not exist, the PagerDuty team members with the team role of manager are used instead. The file is git-ignored. Team Readiness still checks for a PagerDuty team-role manager.

## Health

The **Health** tab checks the whole PagerDuty account (it ignores the team lists in Settings) and, when ServiceNow is set up, how ServiceNow records map to PagerDuty. It makes no changes in PagerDuty or ServiceNow: PagerDuty is only read (GET), apart from two read-only analytics queries that PagerDuty requires to be sent as POST, and ServiceNow is only read through its Table API. **Run health check** reads everything (a few minutes on a large account), shows the results, and can be downloaded as Excel.

Each check shows how many items fail, a Red/Amber/Green status from the Settings thresholds (any failure keeps a check from being green), and the failing items with links. A check with no items to test shows n/a.

- **Paging safety:** policies in use (used by a service) with nobody on call at the first level now; policies in use with a first-level gap in the next 14 days; users on call in the next 14 days who have fewer than 2 different contact methods, not turned off, in their high urgency notification rules.
- **Configuration hygiene:** teams with fewer than 2 members or no member with the manager role on the team; policies no service uses; policies in use with only one escalation level.
- **Live operations:** triggered incidents older than 30 minutes that nobody acknowledged; the 30-day mean time to acknowledge and resolve, and the ten busiest services, from PagerDuty analytics (information only; shown as unavailable if the account has no analytics access).
- **ServiceNow mapping:** for each kind of record that is switched on (users, assignment groups as PagerDuty teams, CIs as PagerDuty services); records with no PagerDuty ID are skipped, since not every record is onboarded): IDs that do not exist in PagerDuty, IDs shared by more than one record (allowed for assignment groups), records whose email (users) or name (groups, CIs) differs from PagerDuty, and PagerDuty users, teams or services that no ServiceNow record points at.

**ServiceNow setup** is on the Settings tab: the instance address, a read-only service account, and for each kind of record the table, the field that holds the PagerDuty ID, the field compared with PagerDuty, and an optional encoded query (for example `active=true`). A blank table switches that check off; the CI table has to be chosen. **Test connection** makes a one-row read. The password is kept in `servicenow.json` (not committed), is never shown again, and is sent only to that address; the app refuses plain http except on localhost and refuses redirects to another host.

The **trend** is the average passing rate of all checks, saved once a day (a later run the same day replaces it) and shown for the last 90 days, with the change in failing items since the previous day next to each check. The last run is also kept in `health_last.json` so the page has results after a restart.

## Responder Drill

The **Responder Drill** tab pages on-call responders through temporary PagerDuty services and reports how they responded. **A real run sends real pages.**

**Setup**
- The API key needs write access (the other tabs only need read access).
- List the team IDs that may be drilled under "Only include these teams" on the Settings tab. Only these can be selected.
- Have a PagerDuty user email ready; incidents are created and resolved as that user (PagerDuty credits the resolve to it).

**Flow**
1. Generate a plan (try **Dry run** first: read-only calls, nothing saved except an audit entry). Name placeholders: `<RunLabel>`, `<EPName>`, `<TeamName>`.
2. Review, then **Approve**. Phases hold up to 20 escalation policies (set **Policies per phase** to change it), and no user is in two policies of one phase. Set **Number of phases** to use exactly that many, spread evenly; if that leaves no way to keep people apart, the overlaps are listed for a decision as below. A plan is refused, with the numbers needed, if the policies do not fit in phases × per phase. Without a schedule, on-call means anyone on call from now through the next 90 minutes.
   - **Schedule (optional):** pick a start and end date (up to 90 days) and either 24x7, chosen weekdays and hours, or exact windows, in the Settings time zone. Windows are cut into 2-hour slots. Each policy is placed in a slot using who is on call then, so nobody is in two policies of one phase, and the plan favours reaching as many different people as possible: level 1 on-calls first, then all levels, then fewer phases. If the slots leave no other way, someone may be put in two policies of one phase: the plan avoids level 1 overlaps first, then level 1 with a higher level, and lists every overlap by phase, person, policy and team. Each policy involved must be accepted (one at a time or for a whole team) or removed from the drill before the plan can be approved. A plan is only refused when the slots cannot hold all the policies at 20 per phase.
   - A scheduled phase is still started by hand, from its planned time until 30 minutes after. If a slot is missed, either **Re-plan remaining phases** (where the end date can be extended) and approve again, or **Start phase N now** to run that phase immediately without re-planning. The late start asks for confirmation, keeps the approved plan, pages the same policies, and is written to the audit log as started late. On-calls are not checked again, so whoever is on call at that moment gets the pages, and later phases keep their own slots (a phase must finish, about 90 minutes, before the next can start).
   - **Ending a phase early and starting the next early:** while a phase is waiting for responders, **End this phase now** skips the rest of the wait (after confirmation) and reviews, resolves and cleans up that phase straight away, exactly as when the 90 minutes are up; responders who had not acted yet show as not reached, and the drill itself stays open. A phase that is still creating its incidents cannot be ended. When the next scheduled phase is not open yet, **Start phase N now** starts it early, with the same confirmation and the same caveat that on-calls are not checked again. Both are written to the audit log ("phase end early", and the phase start marked as early or late).
3. **Start** each phase by hand. Once the plan is approved, on-calls are not checked again: responders are told they may get several pages at once.
4. Each policy gets a temporary high-urgency service (no integrations) and one incident. Service timeouts are left at PagerDuty's defaults, and escalation is not touched.
5. After 90 minutes: data is gathered and saved, the report is built and saved, open incidents are resolved, and the services are deleted.
6. **End drill** to finish. It retries any cleanup that failed.

The program must be running (and the computer awake) for the review to happen on time; otherwise it runs at the next start. After a restart, work continues from the saved state.

**Running a plan you exported earlier:** on the Responder Drill tab, **Import plan file** takes a file made with Export plan, including one from a dry run. Enter the PagerDuty user email first. Only the escalation policies in the file are drilled, with the same service names, phases and planned times, so teams or policies added since are left out. The imported drill still needs approval, and each phase is started by hand. On-calls are read again at import: the page lists anyone who can now be paged but was not in the file, and any policy that can no longer be drilled. An imported plan cannot be regenerated. If a time slot is missed, re-planning only rearranges the imported policies.

Both the plan export and the drill report have an **EP users** sheet: everyone on each escalation policy in the drill (direct targets, schedule members and team targets), with name and email, whether or not they are on call during a phase. The plan's "Users who could be paged" column, by contrast, only covers the phase's time window. The list is taken when the drill is planned, so a drill planned before this sheet existed needs planning again to fill it.

### Drill report metrics

Each metric is marked Met or Missed against a fixed target (the Red and Amber thresholds in Settings are for the Readiness Review only).

| Success metric | Definition | Target |
|---|---|---|
| Drill Coverage | in-scope escalation policies with a test incident ÷ all policies in the drill plan, including failed and removed ones | 100% |
| Acknowledgment Rate | incidents acknowledged ÷ incidents reviewed | ≥95% |
| MTTA | average time from trigger to first acknowledgement | ≤5 minutes |
| Timely Acknowledgment Rate | acknowledged within 5 minutes ÷ incidents reviewed | ≥90% |
| Unanswered Escalation Rate | neither acknowledged nor resolved by a responder after every level and repeat ran out ÷ incidents reviewed. A policy that takes longer than the 90-minute review window is shown as still escalating instead | 0% |

| Diagnostic metric | Definition | Target |
|---|---|---|
| Escalation Level at Acknowledgment | level being paged when first acknowledged (1, 2, 3, 4+) | baseline, mostly level 1 |
| Responder Acknowledgment Method | phone, SMS, mobile app, web or other | baseline |
| Notification Channel Effectiveness | per channel: sent, failed (with PagerDuty's status), responders reached, acknowledgements | baseline |
| Escalation Policy Effectiveness | of incidents that escalated before anyone acknowledged, those where a different person was successfully notified | 100% |

**Rebuild report** recalculates a drill from its saved incident logs. For a drill planned before escalation rules were recorded, it uses the policies' current rules.

**Mock drill:** "Run mock drill (simulated)" plans the selected teams' policies like a dry run, invents responses covering each case (late, escalated, unanswered, failed delivery, not created) and shows the full report, with an Export button. Nobody is paged, nothing is saved, people appear as placeholders and the report is marked SIMULATED. "Run mock drill from a plan file" does the same for a file made with Export plan, with its policies, phases and planned times; no email is needed. Its "Simulation check" sheet compares each metric with the value expected from the script.

**Changing the plan between phases:** on a plan that is awaiting approval or approved, with no phase running, each policy in a phase that has not run has a **Change…** menu: move it to another phase that has not run (for example out of the next phase and into a later one), or leave it out of the drill, and later add a left-out policy to a phase. Nothing is paged. The plan goes back to awaiting approval with a new seed, so it must be approved again before a phase can start. The people on call are read again (read-only) for the phase it moves to, in its time slot for a scheduled drill, and the move is refused if nobody is on call then, if the phase is full, or if it can no longer start. Overlaps the move creates must be accepted before approval. A phase left with no policies is dropped and the later ones renumber. Policies can only be moved between policies already in the plan, so teams added since an imported plan was made stay out. A left-out policy shows as a failed policy in the report. Each change is in the audit log.

**Adding phases to an ended drill:** on an ended drill (while no other drill is active), **Add phases…** picks policies to page again, with buttons for the unanswered ones and the ones never tested, and an optional schedule (a date and time block) like a new drill. The drill reopens as the same drill: earlier phases and results stay, the new phases are added after them, and the plan must be approved again before anything is paged. Phases that never ran are replaced, and policies from them that were not chosen are left out. Every incident counts in the numbers (so a retest adds to % acknowledged and MTTA rather than replacing the first try), while Drill Coverage counts each policy once. A chosen policy that has left the selected teams is refused. End the drill again when the new phases are done.

**Check scope:** on an ended drill, or one that is awaiting approval or approved with no phase running, **Check scope** reads the selected teams again (read-only) and lists the policies that are no longer in them. Untested ones can be removed after you confirm: they are no longer paged and no longer count towards Drill Coverage, and an approved plan that loses a policy from an unrun phase must be approved again. Policies that were already tested keep their results. Scope here means the teams chosen for the drill. Both actions are in the audit log.

**Notification failures:** every notification PagerDuty could not deliver is listed on the report page and on the "Notification failures" sheet: phase, team, escalation policy, incident, user, user email, contact method (type, with the phone number or address PagerDuty recorded) and the error PagerDuty gave (its status on the log entry, for example `address_not_allowed`). Emails are looked up from PagerDuty (read-only) when the incident data is gathered; for a drill gathered before this existed, Rebuild report fills them in.

**Metrics** cover reviewed incidents. An incident resolved by a responder without being acknowledged first counts as acknowledged: the resolve is used as the acknowledgement time, level and method, so it is in the Acknowledgment Rate, MTTA, Timely Acknowledgment, level, method and the unique responders who acknowledged (and it is never unanswered). It stays listed on the Incidents sheet with the outcome "resolved without acknowledgement" and the resolver's name, so you can send those people a reminder to acknowledge before resolving; the Activity sheet counts them. Incidents whose data could not be gathered are listed under failures and left out of the percentages.

**Data files** (`drill_data/`, git-ignored, contains names; the API key is never stored)
- `drills/<id>.json` – config, the names and emails of everyone on each policy, plan, phase state, service and incident IDs, gathered data and report
- `audit.jsonl` – audit log, one JSON entry per line (Audit Log tab, with Excel export)

Do not delete `drill_data/` while a drill is active: it is the record of which services to remove.

**Before the first real drill**, test with a team whose only escalation policy pages you, and check that the service gets the right team, the incident pages you, the report shows your notifications and acknowledgement, and the service is removed.
