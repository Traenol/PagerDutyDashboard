// Health tab and the ServiceNow settings box. Uses $, H and esc from index.html.
(() => {
  let st = null, timer = null;
  const chip = s => `<span class="chip ${s === 'green' || s === 'amber' || s === 'red' ? s : ''}">${esc({ green: 'Green', amber: 'Amber', red: 'Red', na: 'n/a', info: 'Info' }[s] || s)}</span>`;
  const pct = v => v == null ? 'n/a' : v.toFixed(1) + '%';
  const when = t => t ? new Date(t).toLocaleString() : '';
  const link = (u, text) => /^https:\/\//.test(u || '') ? `<a href="${esc(u)}" target="_blank" rel="noopener">${esc(text)}</a>` : esc(text);
  const fail = m => { $('h-err').textContent = m || ''; };

  async function refresh() {
    clearTimeout(timer);
    try {
      const r = await fetch('/api/health/state');
      st = await r.json();
      render();
    } catch (e) { fail('Cannot load the health state: ' + e.message); }
    if (st && st.running) timer = setTimeout(refresh, 2000);
  }

  function trendChart(t) {
    const pts = (t.points || []).filter(p => p.score != null);
    if (pts.length < 2) return '<p class="muted">The trend appears once the check has run on two different days. It shows the last 90 days.</p>';
    const W = 640, Hh = 180, L = 36, R = 12, T = 10, B = 24;
    const x = i => L + (W - L - R) * i / (pts.length - 1), y = v => T + (Hh - T - B) * (1 - v / 100);
    const line = pts.map((p, i) => `${i ? 'L' : 'M'}${x(i).toFixed(1)},${y(p.score).toFixed(1)}`).join(' ');
    const grid = [0, 50, 100].map(v => `<line x1="${L}" x2="${W - R}" y1="${y(v)}" y2="${y(v)}" stroke="var(--line)"/><text x="${L - 6}" y="${y(v) + 4}" text-anchor="end">${v}</text>`).join('');
    const dots = pts.map((p, i) => `<circle cx="${x(i).toFixed(1)}" cy="${y(p.score).toFixed(1)}" r="3" fill="var(--accent)"><title>${esc(p.date)}: ${p.score}%</title></circle>`).join('');
    const change = t.change == null ? '' : ` · ${t.change >= 0 ? '+' : ''}${t.change} points over the period`;
    return `<figure style="margin:0"><figcaption><b>Health score, last ${t.days} days</b><span class="muted">${change}</span></figcaption>
      <svg viewBox="0 0 ${W} ${Hh}" style="width:100%;max-width:${W}px" role="img" aria-label="Health score over the last 90 days">${grid}
      <path d="${line}" fill="none" stroke="var(--accent)" stroke-width="2"/>${dots}
      <text x="${L}" y="${Hh - 6}">${esc(pts[0].date)}</text><text x="${W - R}" y="${Hh - 6}" text-anchor="end">${esc(pts[pts.length - 1].date)}</text></svg></figure>`;
  }

  function checkHTML(c) {
    const rows = (c.items || []).slice(0, 300);
    const delta = c.delta == null || c.delta === 0 ? '' : ` <small class="${c.delta > 0 ? 'err' : ''}">${c.delta > 0 ? '▲' : '▼'} ${Math.abs(c.delta)} since the last run</small>`;
    const count = c.pct == null ? '' : `${c.failing} of ${c.total} failing · ${pct(c.pct)} pass`;
    const body = rows.length ? `<div class="tw"><table><thead><tr><th>Item</th><th>Detail</th></tr></thead><tbody>${rows.map(i => `<tr><td>${link(i.url, i.name)}</td><td>${esc(i.detail)}</td></tr>`).join('')}</tbody></table></div>${(c.items || []).length > 300 || c.failing > (c.items || []).length ? `<div class="muted">Showing the first ${rows.length}; the Excel report has the full list.</div>` : ''}` : '<div class="muted">Nothing to list.</div>';
    return `<details class="box" ${c.status === 'red' ? 'open' : ''}><summary style="cursor:pointer">${chip(c.status)} <b>${esc(c.title)}</b> <span class="muted">${esc(count)}${esc(c.note ? (count ? ' · ' : '') + c.note : '')}</span>${delta}</summary>
      <p class="muted">${esc(c.definition)}</p>${c.pct == null && !rows.length ? '' : body}</details>`;
  }

  function render() {
    $('h-run').disabled = !!st.running;
    $('h-dl').disabled = !st.report;
    $('h-log').classList.toggle('hide', !st.running && !(st.logs || []).length);
    $('h-log').textContent = (st.logs || []).join('\n');
    fail(st.error);
    const r = st.report;
    $('h-meta').textContent = st.running ? 'Running…' : r ? `Last run ${when(r.generated_at)} · Red below ${r.red_below}%, Amber below ${r.amber_below}% passing` : 'Not run yet.';
    if (!r) { $('h-view').innerHTML = `<div class="box muted">Click “Run health check”.${st.snow_ready ? '' : ' ServiceNow is not set up, so only PagerDuty is checked (see Settings).'}</div>`; return; }
    const tiles = [{ name: 'Overall', status: r.overall, pct: r.score }, ...r.sections].map(s =>
      `<div class="card static ${s.status}"><div class="n">${esc(s.name)}</div><div class="p">${s.pct == null ? 'n/a' : pct(s.pct)}</div><div class="d">${esc({ green: 'Green', amber: 'Amber', red: 'Red', na: 'Nothing checked' }[s.status] || s.status)}</div></div>`).join('');
    const warn = (r.warnings || []).map(w => `<div class="err">${esc(w)}</div>`).join('');
    const sections = r.sections.map(s => `<h3>${esc(s.name)} ${chip(s.status)}</h3>${r.checks.filter(c => c.section === s.name).map(checkHTML).join('') || '<div class="muted">No checks.</div>'}`).join('');
    $('h-view').innerHTML = `<div class="cards">${tiles}</div>${warn}<div class="box">${trendChart(st.trend || {})}</div>${sections}`;
  }

  $('h-run').onclick = async () => {
    fail('');
    const r = await fetch('/api/health/run', { method: 'POST', headers: H });
    if (!r.ok) { fail((await r.json()).error); return; }
    refresh();
  };
  $('h-dl').onclick = () => { location.href = '/api/health/export.xlsx'; };

  // ---- ServiceNow settings ----
  const kinds = [['users', 'Users', 'email'], ['groups', 'Assignment groups', 'name'], ['cis', 'CIs', 'name']];
  async function loadSnow() {
    const c = await (await fetch('/api/health/snow')).json();
    $('sn-url').value = c.url || ''; $('sn-user').value = c.user || ''; $('sn-pass').value = '';
    $('sn-passinfo').textContent = c.password_set ? '(a password is saved)' : '(none saved)';
    $('sn-tables').innerHTML = `<div class="tw"><table><thead><tr><th>Records</th><th>Table</th><th>PagerDuty ID field</th><th>Compared field</th><th>Query</th></tr></thead><tbody>${kinds.map(([k, label]) => {
      const t = c[k] || {};
      return `<tr><td>${esc(label)}</td>${['table', 'id_field', 'match_field', 'query'].map(f => `<td><input type="text" id="sn-${k}-${f}" value="${esc(t[f] || '')}"></td>`).join('')}</tr>`;
    }).join('')}</tbody></table></div>`;
  }
  const snowBody = () => {
    const b = { url: $('sn-url').value.trim(), user: $('sn-user').value.trim(), password: $('sn-pass').value };
    kinds.forEach(([k]) => { b[k] = {}; ['table', 'id_field', 'match_field', 'query'].forEach(f => b[k][f] = $(`sn-${k}-${f}`).value.trim()); });
    return b;
  };
  $('sn-save').onclick = async () => {
    $('sn-msg').textContent = '';
    const r = await fetch('/api/health/snow', { method: 'PUT', headers: H, body: JSON.stringify(snowBody()) });
    const d = await r.json();
    if (!r.ok) { $('sn-msg').textContent = d.error; $('sn-msg').className = 'err'; return; }
    $('sn-msg').className = 'muted'; $('sn-msg').textContent = 'Saved.';
    loadSnow();
  };
  $('sn-test').onclick = async () => {
    $('sn-msg').className = 'muted'; $('sn-msg').textContent = 'Testing…';
    const d = await (await fetch('/api/health/snow-test', { method: 'POST', headers: H })).json();
    $('sn-msg').className = d.ok ? 'muted' : 'err'; $('sn-msg').textContent = d.message;
  };

  document.addEventListener('tabchange', e => {
    if (e.detail === 'health') refresh();
    if (e.detail === 'set') loadSnow();
  });
})();
