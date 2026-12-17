// Responder Drill and Audit Log pages. Uses $, H and esc from index.html.
(() => {
  let st = null, viewId = '', dry = false, shown = '', busy = false, timer = null, skew = 0, teamsLoaded = false;

  const when = t => t ? new Date(t).toLocaleString() : '';
  const mins = s => s == null ? 'n/a' : (s / 60).toFixed(1) + ' min';
  const pct = v => v == null ? 'n/a' : v.toFixed(1) + '%';
  const link = (u, text) => /^https:\/\//.test(u || '') ? `<a href="${esc(u)}" target="_blank" rel="noopener">${esc(text)}</a>` : esc(text);
  const table = (cols, rows, empty) => `<div class="tw"><table><thead><tr>${cols.map(c => `<th>${esc(c)}</th>`).join('')}</tr></thead><tbody>${
    rows.map(r => `<tr>${r.map(c => `<td>${c}</td>`).join('')}</tr>`).join('') || `<tr><td colspan="${cols.length}" class="muted">${esc(empty || 'None')}</td></tr>`}</tbody></table></div>`;
  const btn = (id, text, cls, off) => `<button class="${cls || 'sec'}" data-act="${id}" ${off ? 'disabled' : ''}>${esc(text)}</button>`;
  const fail = msg => { $('d-err').textContent = msg || ''; if (msg) $('d-err').scrollIntoView({ block: 'nearest' }); };

  // ask shows a modal and resolves to the value of the button pressed ('' if dismissed).
  function ask(title, html, choices) {
    const dlg = $('d-dialog');
    dlg.innerHTML = `<form method="dialog"><h3>${esc(title)}</h3>${html}<p>${choices.map(([v, t, c]) => `<button class="${c || 'sec'}" value="${v}">${esc(t)}</button>`).join(' ')} <button class="sec" value="">Close</button></p></form>`;
    dlg.returnValue = '';
    dlg.showModal();
    return new Promise(done => dlg.addEventListener('close', () => done(dlg.returnValue), { once: true }));
  }

  async function call(path, body) {
    busy = true; shown = ''; render(); fail('');
    try {
      const r = await fetch('/api/drill/' + path, { method: 'POST', headers: H, body: JSON.stringify(body || {}) });
      const d = await r.json();
      if (!r.ok) { fail(d.error || 'failed (' + r.status + ')'); return null; }
      return d;
    } catch (e) {
      fail('Could not reach the program (is it still running?)'); return null;
    } finally {
      busy = false; shown = ''; await refresh();
    }
  }

  async function refresh() {
    clearTimeout(timer);
    try {
      const r = await fetch(`/api/drill/state?id=${encodeURIComponent(viewId)}${dry ? '&dry=1' : ''}`);
      if (!r.ok) throw new Error(await r.text());
      st = await r.json();
      skew = new Date(st.now) - Date.now();
      $('d-offline').textContent = '';
      render();
    } catch (e) {
      $('d-offline').textContent = 'Cannot load the drill state: ' + e.message;
    }
    const running = st && st.drill && (st.drill.phases || []).some(p => ['creating', 'waiting', 'reviewing'].includes(p.status));
    if (!$('v-drill').classList.contains('hide') || running) timer = setTimeout(refresh, running ? 4000 : 15000);
  }

  // ---- new drill form ----
  async function loadTeams() {
    if (teamsLoaded) return;
    teamsLoaded = true; // reloaded when the tab is opened again
    const keep = new Set(picked().map(i => i.value));
    if (!keep.size) $('d-teams').innerHTML = '<span class="muted">Loading teams…</span>';
    const r = await fetch('/api/drill/teams');
    const d = await r.json();
    if (!r.ok) { $('d-teams').innerHTML = `<span class="err">${esc(d.error)}</span>`; return; }
    $('d-teams').innerHTML = d.map(t => `<label class="check"><input type="checkbox" value="${esc(t.id)}" data-name="${esc(t.name)}"> ${esc(t.name)} <small>${esc(t.id)}</small></label>`).join('') || '<span class="muted">None of the configured team IDs exist.</span>';
    document.querySelectorAll('#d-teams input').forEach(i => i.checked = keep.has(i.value));
    preview();
  }

  const picked = () => [...document.querySelectorAll('#d-teams input:checked')];

  function preview() {
    const team = picked()[0] ? picked()[0].dataset.name : 'Team name';
    const name = $('d-template').value.replaceAll('<RunLabel>', $('d-label').value.trim()).replaceAll('<EPName>', 'Example escalation policy').replaceAll('<TeamName>', team).replace(/[\/\\<>&]/g, '-');
    $('d-preview').textContent = name.trim() ? 'Preview: ' + name : 'The convention is empty.';
  }

  const lineList = id => $(id).value.split('\n').map(s => s.trim()).filter(Boolean);
  function schedule() {
    return { mode: $('d-mode').value, start_date: $('d-sdate').value.trim(), end_date: $('d-edate').value.trim(),
      days: [...document.querySelectorAll('#d-days input:checked')].map(i => +i.value), ranges: lineList('d-ranges'), windows: lineList('d-windows') };
  }
  function showSchedule() {
    const m = $('d-mode').value;
    $('d-sched').classList.toggle('hide', !m);
    $('d-weekly').classList.toggle('hide', m !== 'weekly');
    $('d-exact').classList.toggle('hide', m !== 'exact');
  }

  // where "now" falls relative to a scheduled phase's start window
  function slotState(p) {
    if (!p || !p.planned_start) return '';
    const now = Date.now() + skew;
    return now < new Date(p.planned_start) ? 'early' : now > new Date(p.start_by) ? 'missed' : 'open';
  }
  const planned = p => p && p.planned_start ? when(p.planned_start) : '';

  // ---- drill view ----
  function render() {
    if (!st) return;
    const d = st.drill;
    const showForm = !st.active_id && !dry;
    $('d-new').classList.toggle('hide', !showForm);
    if (showForm && !$('v-drill').classList.contains('hide')) loadTeams();

    const key = JSON.stringify([d, st.active_id, st.history, dry, busy, d && (d.phases || []).map(slotState)]);
    if (key !== shown) { // redraw only on change, to keep scroll positions
      shown = key;
      const scroll = [...document.querySelectorAll('#d-view .tw')].map(e => e.scrollTop);
      $('d-view').innerHTML = (st.history.length ? `<p>View drill: <select id="d-hist">${st.history.map(h => `<option value="${esc(h.id)}" ${!dry && d && d.id === h.id ? 'selected' : ''}>${esc(h.id)} — ${esc(h.status)}</option>`).join('')}</select></p>` : '') + (d ? drillHTML(d) : '');
      document.querySelectorAll('#d-view .tw').forEach((e, i) => e.scrollTop = scroll[i] || 0);
    }
    tick();
  }

  function drillHTML(d) {
    const phases = d.phases || [];
    const live = d.id === st.active_id && !dry;
    const running = phases.find(p => ['creating', 'waiting', 'reviewing'].includes(p.status));
    const next = phases.find(p => p.status === 'pending');
    const ran = phases.some(p => p.status !== 'pending');
    const off = busy || !!d.ending;
    const slot = slotState(next);
    const sim = dry && !!d.simulation;
    const status = sim ? 'mock drill (simulated: nothing was created, paged or saved)' : dry ? 'dry run (nothing was created or saved)' : d.ending ? 'ending…' : d.status;

    const pendingOverlaps = (d.plan.overlaps || []).filter(o => !o.accepted).length;
    let buttons = '';
    if (dry) buttons = btn('close-dry', sim ? 'Close mock drill' : 'Close dry run');
    else if (live) {
      if (d.status === 'awaiting approval') buttons = btn('approve', 'Approve plan', 'act', off || pendingOverlaps > 0) + (d.config.imported_from ? '' : btn('regenerate', 'Regenerate', 'sec', off)) + (ran ? '' : btn('discard', 'Discard', 'sec', off));
      if (d.status === 'approved') buttons = btn('start', next ? `Start phase ${next.number}` : 'Start phase', 'act', off || !!running || !next || slot === 'early' || slot === 'missed') + ((slot === 'missed' || slot === 'early') && !running && next ? btn('start-late', `Start phase ${next.number} now`, 'act', off) : '') + btn('replan', 'Re-plan remaining phases', 'sec', off || !!running || !next);
      if (d.status !== 'planning' && (ran || d.status === 'approved')) buttons += btn('end', 'End drill', 'sec', off);
    }
    if (!dry && !st.active_id && d.status === 'ended') buttons += btn('add-phases', 'Add phases…', 'act', busy) + btn('scope', 'Check scope', 'sec', busy);
    if (live && !running && (d.status === 'approved' || d.status === 'awaiting approval')) buttons += btn('scope', 'Check scope', 'sec', off);
    buttons += btn('x-plan', 'Export plan');
    if (!dry) buttons += btn('x-report', 'Export report') + btn('rebuild', 'Rebuild report', 'sec', off || !!running);
    if (sim) buttons += btn('x-report', 'Export simulated report', 'act');

    let html = `<div class="box"><h3 style="margin-top:0">Drill ${sim ? 'simulation' : dry ? 'preview' : esc(d.id)} — ${esc(status)}</h3>
      <div class="muted">Teams: ${esc((d.config.team_names || []).join(', '))} · Names: <code>${esc(d.config.name_template)}</code> · Run label: ${esc(d.config.run_label || '—')} · From: ${esc(d.config.from_email || '—')}</div>
      <div class="muted">Phases: ${d.config.phase_count ? `exactly ${d.config.phase_count}, spread evenly` : 'as few as possible'} · up to ${d.config.phase_size || st.phase_size} policies per phase</div>
      ${d.config.imported_from ? `<div class="muted">Imported from ${esc(d.config.imported_from)}: only the escalation policies in that file are drilled.</div>` : ''}
      ${d.config.schedule ? `<div class="muted">Schedule: ${esc(scheduleText(d.config.schedule))}</div>` : ''}
      ${live && !running && next && next.planned_start ? `<div class="${slot === 'missed' ? 'err' : ''}">Next: phase ${next.number}, planned ${esc(planned(next))}, start by ${esc(when(next.start_by))}${slot === 'missed' ? ' — this slot was missed. Start it now anyway, or re-plan the remaining phases.' : slot === 'open' ? ' — open now' : ' — not open yet (it can be started early)'}</div>` : ''}
      ${live && d.status === 'awaiting approval' && pendingOverlaps ? `<div class="err">${pendingOverlaps === 1 ? '1 overlap needs' : pendingOverlaps + ' overlaps need'} a decision before the plan can be approved (see Overlaps below).</div>` : ''}
      ${d.end_note ? `<div>${esc(d.end_note)}</div>` : ''}${d.error ? `<div class="err">Problem: ${esc(d.error)}</div>` : ''}
      ${busy ? '<div class="muted">Working…</div>' : ''}<p class="btns">${buttons}</p></div>`;
    if (running) html += runningHTML(d, running);
    if (sim) html += '<div class="box err"><b>SIMULATED.</b> The responses below are invented to show what the report looks like. Nobody was paged.</div>';
    if (!dry || sim) html += reportHTML(d);
    if (sim) html += simHTML(d);
    html += overlapHTML(d, live && d.status === 'awaiting approval' && !off);
    html += planHTML(d, live && (d.status === 'awaiting approval' || d.status === 'approved') && !off && !running);
    return html;
  }

  // people who would be paged by more than one policy of a phase
  function overlapHTML(d, editable) {
    const os = d.plan.overlaps || [];
    if (!os.length) return '';
    const count = k => os.filter(o => o.kind === k).length;
    const lvl = e => e.level1 ? 'level 1' : 'higher level';
    // the policies involved, grouped by team, with their decisions
    const eps = new Map();
    for (const o of os) for (const e of o.eps) {
      const cur = eps.get(e.ep_id) || { ...e, people: [], worst: 2 };
      cur.people.push(`${o.user.name} (${lvl(e)}, phase ${o.phase})`);
      cur.worst = Math.min(cur.worst, o.kind.startsWith('level 1 on more') ? 0 : o.kind.startsWith('level 1') ? 1 : 2);
      eps.set(e.ep_id, cur);
    }
    const teams = new Map();
    for (const e of eps.values()) { if (!teams.has(e.team_name)) teams.set(e.team_name, []); teams.get(e.team_name).push(e); }
    const ids = list => esc(list.map(e => e.ep_id).join(','));
    const act = (a, text, list, cls) => editable ? `<button class="${cls || 'sec'}" data-act="${a}" data-ids="${ids(list)}">${esc(text)}</button>` : '';
    const teamRows = [...teams.entries()].sort((a, b) => a[0].localeCompare(b[0])).map(([team, list]) => {
      const open = list.filter(e => !e.accepted);
      return [esc(team), `${list.length - open.length} of ${list.length} accepted`,
        (open.length ? act('ov-accept', 'Accept all for team', open) : '') + (list.length - open.length ? act('ov-undo', 'Undo all', list.filter(e => e.accepted)) : '')];
    });
    const epRows = [...eps.values()].sort((a, b) => a.worst - b.worst || a.team_name.localeCompare(b.team_name) || a.name.localeCompare(b.name)).map(e => [
      esc(e.name), esc(e.team_name), esc(e.people.join('; ')),
      e.accepted ? 'Accepted' : '<span class="err">Needs a decision</span>',
      (e.accepted ? act('ov-undo', 'Undo', [e]) : act('ov-accept', 'Accept', [e], 'act')) + act('ov-remove', 'Remove from drill', [e])]);
    return `<div class="box"><h3 style="margin-top:0">Overlaps</h3>
      <p>${os.length === 1 ? '1 person' : os.length + ' people'} would be paged by more than one policy in the same phase, because the schedule has no arrangement without it.
      Level 1 overlaps are avoided first, then level 1 with a higher level: <b>${count('level 1 on more than one policy')}</b> at level 1 on more than one policy,
      <b>${count('level 1 on one policy, higher level on another')}</b> at level 1 and a higher level, <b>${count('higher levels only')}</b> at higher levels only.</p>
      <p class="muted">To avoid them, re-plan with a later end date or more time windows. Otherwise accept each policy involved (one at a time or by team), or remove it from the drill; removed policies count as failed.</p>
      <h4>By team</h4>${table(['Team', 'Decided', ''], teamRows)}
      <h4>Policies</h4>${table(['Escalation policy', 'Team', 'Shared people', 'Decision', ''], epRows)}
      <h4>People</h4>${table(['Phase', 'Planned start', 'Person', 'Kind', 'Policies'], os.map(o => [o.phase, esc(when(o.planned_start)), esc(o.user.name),
        `<span class="${o.kind.startsWith('level 1 on more') ? 'err' : ''}">${esc(o.kind)}</span>`, o.eps.map(e => `${esc(e.name)} <small>(${esc(e.team_name)}, ${lvl(e)})</small>`).join('<br>')]))}</div>`;
  }

  function scheduleText(s) {
    const days = ['Sun', 'Mon', 'Tue', 'Wed', 'Thu', 'Fri', 'Sat'];
    const detail = s.mode === 'weekly' ? `${(s.days || []).map(d => days[d]).join(', ')} ${(s.ranges || []).join(', ')}` : s.mode === 'exact' ? (s.windows || []).join('; ') : '24x7';
    return `${s.start_date} to ${s.end_date}, ${detail} (${s.time_zone})`;
  }

  function runningHTML(d, p) {
    const items = p.items || [];
    return `<div class="box"><h3 style="margin-top:0">Phase ${p.number} — ${esc(p.status)}</h3>
      <p>${items.length} escalation policies selected · ${items.filter(i => i.incident_id).length} incidents created ·
      ${p.status === 'waiting' && d.id === st.active_id && !dry ? btn('review-now', 'End this phase now', 'sec', busy || !!d.ending) + ' ' : ''}${p.status === 'waiting' ? `<b id="d-clock" data-due="${esc(p.review_due_at)}"></b> until review (${esc(when(p.review_due_at))})` : p.status === 'reviewing' ? 'review in progress' : 'creating services and incidents'}</p>
      ${table(['Escalation policy', 'Team', 'Service', 'Incident', 'Status', 'Problems'], items.map(i => [esc(i.ep_name), esc(i.team_name),
        link(i.service_url, i.service_id ? i.service_name : '—'), link(i.incident_url, i.incident_id || '—'), esc(i.incident_status || '—'),
        `<span class="err">${esc([i.create_error, i.gather_error, i.resolve_error, i.cleanup_error].filter(Boolean).join('; '))}</span>`]))}</div>`;
  }

  function reportHTML(d) {
    const r = d.report;
    const phaseList = table(['Phase', 'Planned', 'Status', 'EPs', 'Incidents', 'Started', 'Ended'], (d.phases || []).map(p => [p.number, esc(planned(p) || '—'), esc(p.status), p.ep_ids.length, (p.items || []).filter(i => i.incident_id).length, esc(when(p.started_at)), esc(when(p.ended_at))]), 'No phases');
    if (!r) return `<div class="box">${phaseList}</div>`;
    const o = r.overall;
    const card = m => `<div class="card static ${m.status === 'na' ? 'na' : m.status}"><div class="n">${esc(m.name)}</div><div class="p">${esc(m.value)}</div><div class="d">Target ${esc(m.target)}<br>${esc(m.detail)}</div></div>`;
    const chip = (t, key, text) => `<span class="chip ${t.status[key]}">${esc(text)}</span>`;
    const count = n => `<span class="chip ${n ? 'red' : 'green'}">${n}</span>`;
    const result = { green: 'Met', red: 'Missed', amber: 'Review', na: 'n/a', '': '' };
    return `<div class="muted">Report saved ${esc(when(r.generated_at))} · metrics cover reviewed phases</div>
      <div class="cards">${(r.success || []).map(card).join('')}</div>
      <div class="box"><h3 style="margin-top:0">Diagnostic metrics</h3>${table(['Metric', 'Value', 'Target', 'Result', 'Detail'],
        (r.diagnostics || []).map(m => [esc(m.name), esc(m.value), esc(m.target), m.status ? `<span class="chip ${m.status}">${result[m.status]}</span>` : '', esc(m.detail)]))}
      <h4>Notification channels</h4>${table(['Channel', 'Sent', 'Failed', 'Failure statuses', 'Responders reached', 'First acknowledgements'],
        (r.channels || []).map(c => [esc(c.channel), c.sent, c.failed ? `<span class="chip red">${c.failed}</span>` : 0, esc(c.failure_statuses), c.reached, c.acks]))}</div>
      <div class="box"><h4 style="margin-top:0">Teams</h4>${table(['Team', 'Coverage', 'Acknowledged', 'MTTA', 'Within 5 min', 'Unanswered', 'Escalation effectiveness', 'Failed EPs', 'Failure reasons'],
        r.teams.map(t => [esc(t.team), chip(t, 'coverage', pct(t.coverage)), chip(t, 'acked', pct(t.pct_acked)), chip(t, 'mtta', mins(t.mtta_seconds)), chip(t, 'timely', pct(t.pct_timely)),
          chip(t, 'unanswered', pct(t.pct_unanswered)), chip(t, 'effective', pct(t.pct_effective)), count(t.failed_eps), t.fail_reasons.map(esc).join('<br>')]))}
      <p class="muted">${o.incidents} incidents created · ${o.responders} responders notified · ${o.ackers} acknowledged at least one · ${r.eps_run} EPs run in ${r.phases_run} phases · ${r.cleanup_failures} cleanup failures</p>
      <h4>Phases</h4>${phaseList}
      <h4>Notification failures</h4>${(r.notify_failures || []).length ? table(['Phase', 'Team', 'Escalation policy', 'Incident', 'User', 'User email', 'Contact method', 'Error message'],
        r.notify_failures.map(n => [n.phase, esc(n.team), esc(n.ep), n.incident_url ? `<a href="${esc(n.incident_url)}" target="_blank" rel="noopener">${esc(n.incident_id)}</a>` : esc(n.incident_id), esc(n.user), esc(n.user_email), esc(n.method), `<span class="err">${esc(n.error)}</span>`])) : '<p class="muted">None.</p>'}
      <h4>Failures</h4>${table(['Kind', 'Phase', 'Team', 'Escalation policy', 'Service ID', 'Service', 'Error'],
        r.failures.map(f => [esc(f.kind), f.phase || 'plan', esc(f.team), esc(f.ep), esc(f.service_id), esc(f.service_name), `<span class="err">${esc(f.error)}</span>`]))}</div>`;
  }

  // how the invented results compare with what the report calculated
  function simHTML(d) {
    return `<div class="box"><h3 style="margin-top:0">Simulation check</h3>
      <p class="muted">Expected values are worked out from the script, separately from the report's calculations.</p>
      ${table(['Metric', 'Expected from script', 'Reported', 'Match'], d.simulation.checks.map(c => [esc(c.metric), esc(c.expected), esc(c.reported), `<span class="chip ${c.match ? 'green' : 'red'}">${c.match ? 'Yes' : 'NO'}</span>`]))}
      <h4>Script</h4>${table(['Team', 'Escalation policy', 'Scenario', 'Expected result'], d.simulation.script.map(x => [esc(x.team), esc(x.ep), esc(x.scenario), esc(x.expected)]))}</div>`;
  }

  const LEFT_OUT = 'left out of the drill by the operator';

  function planHTML(d, canEdit) {
    const eps = [...(d.plan.eps || [])].sort((a, b) => a.phase - b.phase || a.name.localeCompare(b.name));
    if (!eps.length) return '';
    const failed = eps.filter(e => e.fail_reason);
    const phases = d.phases || [];
    const open = phases.filter(p => p.status === 'pending');
    // move a policy out of its phase into another one that has not run, or out of the drill
    const mover = e => {
      if (!canEdit || (e.fail_reason && e.fail_reason !== LEFT_OUT)) return '';
      const here = e.fail_reason ? 0 : e.phase;
      const opts = open.filter(p => p.number !== here).map(p => `<option value="${p.number}">${e.fail_reason ? 'Add to' : 'Move to'} phase ${p.number}${d.config.schedule ? ' (' + esc(planned(p)) + ')' : ''}</option>`).join('');
      if (!here && !e.fail_reason) return '';
      if (!opts && e.fail_reason) return '';
      return `<select data-mv="${esc(e.ep_id)}" data-name="${esc(e.name)}" data-from="${here}"><option value="">Change…</option>${opts}${e.fail_reason ? '' : '<option value="out">Leave out of the drill</option>'}</select>`;
    };
    return `<div class="box"><h3 style="margin-top:0">Drill plan</h3>
      <p>${phases.length} phases: ${phases.map(p => `phase ${p.number} has ${p.ep_ids.length}`).join(', ') || 'none'} · ${failed.length} failed EPs · seed ${esc(d.plan.seed)}${d.plan.approved_at ? ' · approved ' + esc(when(d.plan.approved_at)) : ''}</p>
      ${(d.plan.changes || []).length ? `<h4 class="err">Changed since the imported file</h4><div class="tw">${d.plan.changes.map(n => `<div>${esc(n)}</div>`).join('')}</div>` : ''}
      ${d.plan.coverage ? `<p><b>${esc(d.plan.coverage)}</b></p>` : ''}
      ${d.config.schedule ? `<h4>Phase times</h4>${table(['Phase', 'Planned start', 'Start no later than', 'EPs'], phases.map(p => [p.number, esc(planned(p)), esc(when(p.start_by)), p.ep_ids.length]))}` : ''}
      ${(d.plan.notes || []).length ? `<h4>Why some phases are short</h4><div class="tw">${d.plan.notes.map(n => `<div>${esc(n)}</div>`).join('')}</div>` : ''}
      ${canEdit ? '<p class="muted">Use <b>Change…</b> on a row to move a policy to a later phase, or leave it out of the drill and add it to a phase later. Phases that have run cannot be changed, and the plan must be approved again after a change.</p>' : ''}
      <h4>Failed escalation policies</h4>${table(['Escalation policy', 'Team', 'Reason', ...(canEdit ? ['Change'] : [])], failed.map(e => [link(e.url, e.name), esc(e.team_name), esc(e.fail_reason), ...(canEdit ? [mover(e)] : [])]))}
      <h4>All escalation policies</h4>${table(['Phase', 'Escalation policy', 'Team', 'Service to be created', ...(d.config.schedule ? ['Level 1'] : []), 'Users who could be paged', ...(canEdit ? ['Change'] : [])],
        eps.map(e => [e.fail_reason ? '<span class="err">failed</span>' : e.phase, link(e.url, e.name), esc(e.team_name), esc(e.fail_reason ? '' : e.service_name), ...(d.config.schedule ? [esc((e.primary || []).map(u => u.name).join(', '))] : []), esc((e.users || []).map(u => u.name).join(', ')), ...(canEdit ? [mover(e)] : [])]))}</div>`;
  }

  function tick() {
    const c = $('d-clock');
    if (!c) return;
    const left = Math.max(0, Math.round((new Date(c.dataset.due) - Date.now() - skew) / 1000));
    c.textContent = `${Math.floor(left / 60)}:${String(left % 60).padStart(2, '0')}`;
  }
  setInterval(tick, 1000);

  // ---- actions ----
  const actions = {
    async approve(d) {
      const c = await ask('Approve this drill plan?', `<p><b>This drill sends real pages to real people.</b></p><ul><li>Teams: ${esc(d.config.team_names.join(', '))}</li>
        <li>Naming convention: <code>${esc(d.config.name_template)}</code></li><li>Phases: ${d.phases.length}</li>${(d.plan.overlaps || []).length ? `<li><b>${d.plan.overlaps.length === 1 ? '1 person' : d.plan.overlaps.length + ' people'} may be paged by more than one policy in the same phase</b> (accepted overlaps).</li>` : ''}${d.config.schedule && d.phases.length ? `<li>First planned ${esc(planned(d.phases.find(p => p.status === 'pending')))}, last ${esc(planned(d.phases[d.phases.length - 1]))}. Each is started by hand.</li>` : ''}</ul><p>Phase membership is locked once approved. Moving a policy to another phase later needs a new approval.</p>`, [['yes', 'Approve: real pages will go out', 'act']]);
      if (c === 'yes') call('approve', { seed: d.plan.seed, confirm: true });
    },
    regenerate() { call('regenerate'); },
    async discard() { if (await ask('Discard this drill?', '<p>Nothing has been run.</p>', [['yes', 'Discard', 'act']]) === 'yes') call('discard'); },
    async start(d) {
      const p = d.phases.find(p => p.status === 'pending');
      if (await ask(`Start phase ${p.number}?`, `<p><b>${p.ep_ids.length} escalation policies will be paged now.</b> On-calls are not checked again: responders may get several pages at once.</p>`, [['yes', 'Start and page', 'act']]) === 'yes') call('start');
    },
    async 'start-late'(d) {
      const p = d.phases.find(p => p.status === 'pending');
      const early = slotState(p) === 'early';
      const why = early ? `This phase is planned for ${esc(when(p.planned_start))}.` : `This phase should have started by ${esc(when(p.start_by))}.`;
      if (await ask(`Start phase ${p.number} now, ${early ? 'before' : 'after'} its slot?`, `<p><b>${why} ${p.ep_ids.length} escalation policies will be paged now.</b></p><p>The plan is not re-planned: the same policies are paged, but whoever is on call now gets the pages, and on-calls are not checked again. Later phases keep their own slots${early ? '' : ', and this phase has to finish first (about 90 minutes)'}.</p>`, [['yes', early ? 'Start early and page' : 'Start late and page', 'act']]) === 'yes') call('start', early ? { early: true } : { late: true });
    },
    async 'review-now'(d) {
      const p = d.phases.find(p => p.status === 'waiting');
      if (!p) return;
      if (await ask(`End phase ${p.number} early?`, `<p><b>The wait for responders ends now.</b> The phase is reviewed, its incidents are resolved and its services removed straight away, as they would be when the timer ran out (${esc(when(p.review_due_at))}).</p><p>Responders who have not yet acknowledged show as not reached in the report, and this cannot be undone. The next phase can then be started early.</p>`, [['yes', 'End phase now', 'act']]) === 'yes') call('review-now');
    },
    async scope(d) {
      const r = await call('scope', { id: d.id });
      if (!r) return;
      const rows = l => `<ul>${l.map(x => `<li>${esc(x.name)} <small>(${esc(x.team)})</small></li>`).join('')}</ul>`;
      const gone = r.remove || [], kept = r.keep || [];
      const html = (gone.length ? `<p><b>${gone.length} escalation ${gone.length === 1 ? 'policy has' : 'policies have'} left the selected teams and ${gone.length === 1 ? 'was' : 'were'} never tested.</b> ${gone.length === 1 ? 'It' : 'They'} will no longer be paged or counted towards coverage.</p>${rows(gone)}` : '<p>Every untested policy in the plan is still in the selected teams.</p>') +
        (kept.length ? `<p>${kept.length} no longer in scope but already tested, so ${kept.length === 1 ? 'its' : 'their'} results stay:</p>${rows(kept)}` : '') +
        (gone.length && d.status === 'approved' ? '<p>Removing a policy from an unrun phase of an approved plan means the plan must be approved again.</p>' : '');
      if (!gone.length) { await ask('Scope check', html, []); return; }
      if (await ask('Scope check', html, [['yes', 'Remove from the plan', 'act']]) === 'yes') call('scope', { id: d.id, apply: true });
    },
    async 'add-phases'(d) {
      // the latest result per policy, from the report
      const last = {};
      ((d.report && d.report.incidents) || []).forEach(i => { const k = i.ep_id || i.ep; if (!last[k] || i.phase >= last[k].phase) last[k] = i; }); // reports from before ep_id was added match by name
      const cat = ep => {
        const i = last[ep.ep_id] || last[ep.name];
        if (!i) return ['none', ep.fail_reason || 'not tested'];
        return ['acknowledged', 'resolved without acknowledgement'].includes(i.outcome) ? ['answered', i.outcome] : ['unanswered', i.outcome || 'no answer'];
      };
      const eps = (d.plan.eps || []).map(ep => ({ ep, c: cat(ep) }));
      const n = k => eps.filter(x => x.c[0] === k).length;
      const list = eps.map((x, k) => `<label class="check"><input type="checkbox" data-ep="${esc(x.ep.ep_id)}" data-cat="${x.c[0]}"> ${esc(x.ep.name)} <small>${esc(x.ep.team_name)} · ${esc(x.c[1])}</small></label>`).join('');
      const days = [['Sun', 0], ['Mon', 1], ['Tue', 2], ['Wed', 3], ['Thu', 4], ['Fri', 5], ['Sat', 6]].map(([t, v]) => `<label class="check day"><input type="checkbox" value="${v}" ${v > 0 && v < 6 ? 'checked' : ''}> ${t}</label>`).join('');
      const html = `<p>Choose the policies to page again. The earlier phases and their results stay; this adds new phases to the same drill and every incident counts in the numbers (coverage counts each policy once). Phases that never ran are replaced, and unchosen policies from them are left out. The plan must be approved again.</p>
        <p><button type="button" class="sec" data-pick="unanswered">Unanswered (${n('unanswered')})</button> <button type="button" class="sec" data-pick="none">Not tested (${n('none')})</button> <button type="button" class="sec" data-pick="">Clear</button></p>
        <div class="tw" style="max-height:240px;overflow:auto" id="a-eps">${list || '<span class="muted">No policies in this drill.</span>'}</div>
        <label for="a-mode">Schedule <small>(dates and times use the Settings time zone)</small></label>
        <select id="a-mode"><option value="">No schedule: start phases at any time</option><option value="24x7">24x7 between two dates</option><option value="weekly">Chosen weekdays and hours</option><option value="exact">Exact windows</option></select>
        <div id="a-sched" class="hide"><div class="row"><div><label for="a-sdate">Start date (MM-DD-YYYY)</label><input type="text" id="a-sdate"></div><div><label for="a-edate">End date (MM-DD-YYYY, inclusive)</label><input type="text" id="a-edate"></div></div>
        <div id="a-weekly" class="hide"><label>Days</label><div id="a-days">${days}</div><label for="a-ranges">Time ranges <small>(one per line, HH:MM-HH:MM, at least 90 minutes)</small></label><textarea id="a-ranges" style="min-height:60px">09:00-17:00</textarea></div>
        <div id="a-exact" class="hide"><label for="a-windows">Windows <small>(one per line: MM-DD-YYYY HH:MM-HH:MM, at least 90 minutes)</small></label><textarea id="a-windows"></textarea></div></div>`;
      const dlg = $('d-dialog');
      const shown = ask('Add phases to this drill', html, [['yes', 'Add phases', 'act']]);
      const sync = () => {
        const m = $('a-mode').value;
        $('a-sched').classList.toggle('hide', !m);
        $('a-weekly').classList.toggle('hide', m !== 'weekly');
        $('a-exact').classList.toggle('hide', m !== 'exact');
      };
      $('a-mode').onchange = sync;
      dlg.querySelectorAll('[data-pick]').forEach(b => b.onclick = () => dlg.querySelectorAll('#a-eps input').forEach(i => i.checked = !!b.dataset.pick && i.dataset.cat === b.dataset.pick));
      if (await shown !== 'yes') return;
      const ids = [...dlg.querySelectorAll('#a-eps input:checked')].map(i => i.dataset.ep);
      if (!ids.length) { fail('Choose at least one escalation policy.'); return; }
      const mode = $('a-mode').value;
      const sc = { mode, start_date: $('a-sdate').value.trim(), end_date: $('a-edate').value.trim(), days: [...document.querySelectorAll('#a-days input:checked')].map(i => +i.value), ranges: lineList('a-ranges'), windows: lineList('a-windows') };
      call('add-phases', { id: d.id, ep_ids: ids, schedule: sc });
    },
    async replan(d) {
      const s = d.config.schedule;
      const fields = !s ? '' : `<label for="r-edate">End date (MM-DD-YYYY)</label><input type="text" id="r-edate" value="${esc(s.end_date)}">` +
        (s.mode === 'exact' ? `<label for="r-windows">Windows</label><textarea id="r-windows">${esc((s.windows || []).join('\n'))}</textarea>` : '');
      if (await ask('Re-plan remaining phases?', '<p>All unrun escalation policies are planned again and the plan must be approved again.</p>' + fields, [['yes', 'Re-plan', 'act']]) !== 'yes') return;
      call('replan', s ? { schedule: { ...s, end_date: $('r-edate').value.trim(), windows: $('r-windows') ? lineList('r-windows') : s.windows } } : {});
    },
    async end(d) {
      const running = d.phases.find(p => ['creating', 'waiting', 'reviewing'].includes(p.status));
      const choices = !running ? [['review', 'End drill', 'act']]
        : running.status === 'reviewing' ? [['review', 'Finish the review, then end', 'act']]
        : [['review', 'Run review and cleanup now, then end', 'act'], ['cancel', 'Cancel: resolve incidents and remove services']];
      const mode = await ask('End this drill?', '<p>The drill becomes read-only and unused escalation policies are not run.</p>', choices);
      if (mode) call('end', { mode });
    },
    'ov-accept'(d, ids) { call('overlap', { action: 'accept', ep_ids: ids }); },
    'ov-undo'(d, ids) { call('overlap', { action: 'undo', ep_ids: ids }); },
    async 'ov-remove'(d, ids) {
      if (await ask('Remove from the drill?', '<p>The policy is not drilled and counts as a failed escalation policy. This cannot be undone without regenerating the plan.</p>', [['yes', 'Remove', 'act']]) === 'yes') call('overlap', { action: 'remove', ep_ids: ids });
    },
    'close-dry'() { dry = false; shown = ''; refresh(); },
    'x-plan'(d) { location.href = `/api/drill/plan.xlsx?id=${encodeURIComponent(d.id)}${dry ? '&dry=1' : ''}`; },
    'x-report'(d) { location.href = `/api/drill/report.xlsx?id=${encodeURIComponent(d.id)}${dry ? '&dry=1' : ''}`; },
    rebuild(d) { call('rebuild', { id: d.id }); },
  };

  $('d-view').addEventListener('click', e => { const a = e.target.dataset.act; if (a && st.drill) actions[a](st.drill, (e.target.dataset.ids || '').split(',').filter(Boolean)); });
  $('d-view').addEventListener('change', async e => {
    const sel = e.target, id = sel.dataset.mv;
    if (!id || !sel.value) return;
    const to = sel.value === 'out' ? 0 : +sel.value, name = sel.dataset.name, from = +sel.dataset.from;
    sel.value = '';
    const what = to === 0 ? `leave <b>${esc(name)}</b> out of the drill` : from ? `move <b>${esc(name)}</b> from phase ${from} to phase ${to}` : `add <b>${esc(name)}</b> to phase ${to}`;
    const c = await ask('Change the plan?', `<p>This will ${what}. Nothing is paged. The plan goes back to awaiting approval, and you must approve it again before any phase can start.</p>`, [['yes', 'Change the plan', 'act']]);
    if (c === 'yes') call('move', { ep_ids: [id], phase: to });
  });
  $('d-view').addEventListener('change', e => { if (e.target.id === 'd-hist') { viewId = e.target.value; dry = false; shown = ''; refresh(); } });

  $('d-new').addEventListener('input', preview);
  $('d-mode').onchange = showSchedule;
  showSchedule();

  // setting .checked fires no input event, so refresh the preview by hand
  const checkAll = on => { document.querySelectorAll('#d-teams input').forEach(i => i.checked = on); preview(); };
  $('d-all').onclick = () => checkAll(true);
  $('d-none').onclick = () => checkAll(false);
  const generate = async simulate => {
    for (const id of ['d-count', 'd-size']) {
      const v = $(id).value.trim();
      if (v && !/^[1-9][0-9]*$/.test(v)) { fail(`${id === 'd-count' ? 'Number of phases' : 'Policies per phase'} must be a whole number above 0, or blank.`); return; }
    }
    const isDry = simulate || $('d-dry').checked;
    const button = $(simulate ? 'd-mock' : 'd-generate'), label = button.textContent;
    button.disabled = true; button.textContent = simulate ? 'Running mock drill…' : 'Generating plan…';
    const ok = await call('plan', { team_ids: picked().map(i => i.value), name_template: $('d-template').value, run_label: $('d-label').value, from_email: $('d-from').value, dry_run: isDry, simulate, schedule: schedule(), phase_count: +$('d-count').value.trim() || 0, phase_size: +$('d-size').value.trim() || 0 });
    button.disabled = false; button.textContent = label;
    if (ok) { dry = isDry; viewId = ''; shown = ''; refresh(); }
  };
  $('d-generate').onclick = () => generate(false);
  $('d-mock').onclick = () => generate(true);

  let mockImport = false;
  $('d-import').onclick = () => { mockImport = false; $('d-file').click(); };
  $('d-import-mock').onclick = () => { mockImport = true; $('d-file').click(); };
  $('d-file').onchange = async () => {
    const file = $('d-file').files[0];
    if (!file) return;
    const body = new FormData();
    body.append('file', file);
    body.append('from_email', $('d-from').value);
    const mock = mockImport;
    if (mock) body.append('simulate', '1');
    const button = $(mock ? 'd-import-mock' : 'd-import'), label = button.textContent;
    $('d-file').value = ''; // so the same file can be chosen again
    button.disabled = true; button.textContent = mock ? 'Running mock drill…' : 'Importing…'; fail('');
    try {
      const r = await fetch('/api/drill/import', { method: 'POST', headers: { 'X-Requested-With': H['X-Requested-With'] }, body });
      const d = await r.json();
      if (!r.ok) fail(d.error || 'failed (' + r.status + ')');
      else { dry = mock; viewId = ''; shown = ''; }
    } catch (e) {
      fail('Could not reach the program (is it still running?)');
    }
    button.disabled = false; button.textContent = label;
    await refresh();
  };

  // ---- audit log ----
  async function audit() {
    const r = await fetch('/api/audit'), d = await r.json();
    if (!r.ok) { $('a-view').innerHTML = `<p class="err">${esc(d.error)}</p>`; return; }
    $('a-view').innerHTML = `<p class="muted">${d.length} entries, newest first${d.length > 1000 ? ' (first 1000 shown; the export has all)' : ''}</p>` +
      table(['Time', 'Actor', 'Action', 'Drill', 'Phase', 'Target', 'Result', 'Detail'], d.slice(-1000).reverse().map(a => [esc(when(a.time)), esc(a.actor), esc(a.action), esc(a.drill), a.phase || '', esc(a.target),
        `<span class="${a.result === 'ok' ? '' : 'err'}">${esc(a.result)}</span>`, esc(a.detail)]), 'Nothing logged yet');
  }
  $('a-refresh').onclick = audit;
  $('a-export').onclick = () => { location.href = '/api/audit.xlsx'; };

  document.addEventListener('tabchange', e => {
    if (e.detail === 'drill') { shown = ''; teamsLoaded = false; refresh(); }
    if (e.detail === 'audit') audit();
  });
})();
