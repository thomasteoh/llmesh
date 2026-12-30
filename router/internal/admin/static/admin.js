/* ─── Theme ─────────────────────────────────────────────────── */

function toggleTheme() {
  var next = document.documentElement.getAttribute('data-theme') === 'light' ? 'dark' : 'light';
  try { localStorage.setItem('llmesh-theme', next); } catch(e) {}
  document.documentElement.setAttribute('data-theme', next);
}

/* ─── Mobile nav ────────────────────────────────────────────── */

function setNavOpen(open) {
  var links = document.getElementById('nav-links');
  var btn = document.getElementById('nav-toggle');
  if (links) links.classList.toggle('open', open);
  if (btn) btn.setAttribute('aria-expanded', open ? 'true' : 'false');
}

function toggleNav() {
  var links = document.getElementById('nav-links');
  setNavOpen(!(links && links.classList.contains('open')));
}

/* ─── Panels chosen from a side list (settings, help) ────────────

   Each link carries data-tab-target or data-doc naming its panel, and is a
   plain anchor to it without scripting. data-tab-onactivate="logs" starts the
   log poller when that panel is shown. */

function setCurrent(link, siblings) {
  siblings.forEach(function(l) {
    l.classList.toggle('active', l === link);
    if (l === link) l.setAttribute('aria-current', 'page');
    else l.removeAttribute('aria-current');
  });
  var select = document.getElementById('panel-select');
  if (select && link) select.value = link.getAttribute('href');
}

function activateTab(link) {
  var targetId = link.getAttribute('data-tab-target');
  document.querySelectorAll('.tab-panel').forEach(function(p) { p.classList.toggle('active', p.id === targetId); });
  setCurrent(link, document.querySelectorAll('.tab-btn'));
  if (link.getAttribute('data-tab-onactivate') === 'logs') ensureLogsLoaded();
}

function showDoc(id) {
  var link = document.querySelector('.docs-link[data-doc="' + id + '"]');
  document.querySelectorAll('.docs-section').forEach(function(s) { s.classList.toggle('active', s.id === id); });
  setCurrent(link, document.querySelectorAll('.docs-link'));
  if (window.__renderDiagrams) window.__renderDiagrams();
}

/* showHash opens whatever a #fragment names: a panel, or something inside a
   closed panel or <details>. */
function showHash(hash) {
  var el = hash && document.getElementById(hash);
  if (!el) return;
  var tab = el.closest('.tab-panel'), doc = el.closest('.docs-section');
  if (tab) {
    var link = document.querySelector('.tab-btn[data-tab-target="' + tab.id + '"]');
    if (link) activateTab(link);
  }
  if (doc) showDoc(doc.id);
  for (var d = el.closest('details'); d; d = d.parentElement.closest('details')) d.open = true;
  if (el !== tab && el !== doc) el.scrollIntoView();
}

function goToHash(hash) {
  // Choosing the panel already open adds no step for Back to undo.
  if (window.location.hash !== '#' + hash) try { history.pushState(null, '', '#' + hash); } catch(e) {}
  showHash(hash);
}

if (window.addEventListener) window.addEventListener('popstate', function() {
  var hash = window.location.hash.slice(1);
  if (!followMoved(hash)) showHash(hash || firstPanel());
});

/* firstPanel is the first the side list offers, whatever order the panels are
   in. */
function firstPanel() {
  var link = document.querySelector('.tab-btn[data-tab-target], .docs-link[data-doc]');
  return link ? link.getAttribute('data-tab-target') || link.getAttribute('data-doc') : '';
}

/* movedPanels were sections of Settings and are now on the Account page, under
   the same ids. The server never sees a #fragment, so it is followed here. */
var movedPanels = ['tab-password', 'portal-tokens', 'portal-token-new'];

function followMoved(hash) {
  if (window.location.pathname !== '/portal/settings' || movedPanels.indexOf(hash) === -1) return false;
  window.location.replace('/portal/account#' + hash);
  return true;
}

/* openPanel is the panel on show, which the URL need not name: it names nothing
   on arrival, and #main after the skip link. */
function openPanel() {
  var p = document.querySelector('.tab-panel.active, .docs-section.active');
  return p ? p.id : '';
}

/* initPanelSelect offers the side list as a <select>, which the stylesheet
   shows in its place on a phone. Built from the list so there is one of it. */
function initPanelSelect() {
  var nav = document.querySelector('.settings-nav');
  if (!nav) return;
  var links = nav.querySelectorAll('a');
  if (links.length < 2) { nav.hidden = true; return; }
  var select = document.createElement('select');
  select.id = 'panel-select';
  select.className = 'panel-select';
  select.setAttribute('aria-label', nav.getAttribute('aria-label') || '');
  var group = select;
  Array.prototype.forEach.call(nav.children, function(c) {
    if (c.tagName === 'A') {
      var o = document.createElement('option');
      o.value = c.getAttribute('href');
      o.textContent = c.textContent;
      o.selected = c.classList.contains('active');
      group.appendChild(o);
    } else {
      group = document.createElement('optgroup');
      group.label = c.textContent;
      select.appendChild(group);
    }
  });
  select.addEventListener('change', function() { goToHash(select.value.slice(1)); });
  nav.parentNode.insertBefore(select, nav);
}

/* ─── Polling helper ─────────────────────────────────────────────
   poll(url, intervalMs, onData) fetches JSON on an interval, pausing
   while the browser tab is hidden. `url` may be a string or a function
   returning the current URL. Returns { tick, start, stop }. */

var _pollers = [];

function poll(url, intervalMs, onData) {
  var timer = null, busy = false, again = false, disposed = false;
  function resolveUrl() { return typeof url === 'function' ? url() : url; }
  function tick() {
    // One request at a time. setInterval does not wait, so a response slower
    // than the interval would otherwise overlap the next and the two could be
    // applied out of order, reviving rows the later one had already dropped.
    if (disposed) return;
    if (busy) { again = true; return; } // for what has been chosen since
    busy = true;
    fetch(resolveUrl())
      .then(function(r) { if (!r.ok) throw new Error('non-ok'); return r.json(); })
      // A response can land after the content it was written against has been
      // swapped out. Clearing the interval does not cancel a request already in
      // flight, so the callback has to check for itself.
      .then(function(d) { if (!disposed) onData(d); })
      .catch(function() {})
      .then(function() { busy = false; if (again) { again = false; tick(); } });
  }
  function start() { if (!timer) { tick(); timer = setInterval(tick, intervalMs); } }
  function stop() { if (timer) { clearInterval(timer); timer = null; } }
  function onVisibility() { if (document.hidden) stop(); else start(); }
  document.addEventListener('visibilitychange', onVisibility);
  // dispose is stop plus releasing the visibility listener, so a poller
  // belonging to replaced content does not linger and restart itself the next
  // time the tab is focused.
  var handle = {
    tick: tick, start: start, stop: stop,
    dispose: function() {
      disposed = true;
      stop();
      document.removeEventListener('visibilitychange', onVisibility);
    }
  };
  _pollers.push(handle);
  start();
  return handle;
}

/* stopPollers disposes every poller. Called before content is swapped, since
   the elements the running ones were written against are about to go away. */
function stopPollers() {
  _pollers.forEach(function(p) { p.dispose(); });
  _pollers = [];
  // Cached separately so it survives tab switches; clear it too or the next
  // visit to the logs tab restarts a poller that has been disposed.
  _logsPoller = null;
}

/* ─── Log viewer ─────────────────────────────────────────────── */

var _logsPoller = null;

function currentLogCat() {
  var b = document.querySelector('#log-cat-tabs .active');
  return b ? b.getAttribute('data-log-cat') : 'router';
}

function ensureLogsLoaded() {
  if (_logsPoller) { _logsPoller.start(); _logsPoller.tick(); return; }
  _logsPoller = poll(function() {
    return '/portal/api/logs?category=' + encodeURIComponent(currentLogCat()) + '&limit=200';
  }, 5000, renderLogs);
}

function renderLogs(data) {
  var container = document.getElementById('logs-container');
  if (!container) return;
  var wasAtBottom = container.scrollHeight - container.scrollTop <= container.clientHeight + 2;
  container.innerHTML = '';
  if (!data.entries || data.entries.length === 0) {
    var empty = document.createElement('div');
    empty.className = 'logs-empty';
    empty.textContent = 'No log entries yet.';
    container.appendChild(empty);
  } else {
    data.entries.forEach(function(e) {
      var row = document.createElement('div');
      row.className = 'log-row';

      var tEl = document.createElement('span');
      tEl.className = 'log-time';
      try { tEl.textContent = new Date(e.time).toLocaleTimeString(); }
      catch(_) { tEl.textContent = e.time || ''; }
      row.appendChild(tEl);

      var lvEl = document.createElement('span');
      lvEl.className = 'log-level ' + (e.level || '');
      lvEl.textContent = e.level || '';
      row.appendChild(lvEl);

      var msgEl = document.createElement('span');
      msgEl.className = 'log-msg';
      msgEl.textContent = e.msg || '';
      row.appendChild(msgEl);

      if (e.attrs && Object.keys(e.attrs).length > 0) {
        var attrEl = document.createElement('span');
        attrEl.className = 'log-attrs';
        var pairs = [];
        for (var k in e.attrs) {
          if (Object.prototype.hasOwnProperty.call(e.attrs, k)) pairs.push(k + '=' + e.attrs[k]);
        }
        attrEl.textContent = pairs.join(' ');
        attrEl.title = pairs.join('\n');
        row.appendChild(attrEl);
      }
      container.appendChild(row);
    });
    if (wasAtBottom) container.scrollTop = container.scrollHeight;
  }
  var lu = document.getElementById('logs-last-updated');
  if (lu) lu.textContent = 'updated ' + new Date().toLocaleTimeString();
}

/* ─── Clients filter + pagination ──────────────────────────── */

function initClientGroups() {
  var container = document.getElementById('groups-container');
  if (!container) return;

  var filterInput  = document.getElementById('client-filter');
  var summary      = document.getElementById('filter-summary');
  var prevBtn      = document.getElementById('prev-page');
  var nextBtn      = document.getElementById('next-page');
  var pageInfo     = document.getElementById('page-info');
  var paginationEl = document.getElementById('pagination-controls');
  var PER_PAGE     = 10;

  var allGroups = Array.from(container.querySelectorAll('.user-group'));
  var allClients = container.querySelectorAll('[data-client]').length;
  var filtered  = allGroups.slice();
  var currentPage = 0;

  function has(el, attr, q) {
    return (el.getAttribute(attr) || '').toLowerCase().indexOf(q) !== -1;
  }

  /* A query naming an owner shows all their clients; otherwise only the
     clients it matches, by name, token prefix or model. */
  function applyFilter() {
    var q = filterInput ? filterInput.value.trim().toLowerCase() : '';
    var shown = 0;
    filtered = allGroups.filter(function(g) {
      var whole = !q || has(g, 'data-username', q);
      var any = false;
      g.querySelectorAll('[data-client]').forEach(function(c) {
        var match = whole || has(c, 'data-search', q);
        c.hidden = !match;
        if (match) { any = true; shown++; }
      });
      return any || whole;
    });
    if (summary) summary.textContent = q ? shown + ' of ' + allClients + ' clients' : '';
    currentPage = 0;
    render();
  }

  function render() {
    _clientPage = currentPage;
    var start      = currentPage * PER_PAGE;
    var pageGroups = new Set(filtered.slice(start, start + PER_PAGE));
    var totalPages = Math.max(1, Math.ceil(filtered.length / PER_PAGE));

    allGroups.forEach(function(g) { g.hidden = !pageGroups.has(g); });
    if (pageInfo) pageInfo.textContent = 'Page ' + (currentPage + 1) + ' of ' + totalPages;
    if (prevBtn) prevBtn.disabled = currentPage === 0;
    if (nextBtn) nextBtn.disabled = currentPage >= totalPages - 1;
    if (paginationEl) paginationEl.style.display = totalPages > 1 ? '' : 'none';
  }

  if (filterInput) {
    // An action swaps the page's content, box included; keep the query so the
    // list stays narrowed after one.
    filterInput.value = _clientFilter;
    filterInput.addEventListener('input', function() { _clientFilter = filterInput.value; applyFilter(); });
  }

  window.changeClientPage = function(delta) {
    var totalPages = Math.max(1, Math.ceil(filtered.length / PER_PAGE));
    currentPage = Math.max(0, Math.min(totalPages - 1, currentPage + delta));
    render();
    container.scrollIntoView();
  };

  // The page too: an action on page two should not end on page one.
  var page = _clientPage;
  applyFilter();
  currentPage = Math.min(page, Math.max(0, Math.ceil(filtered.length / PER_PAGE) - 1));
  render();
}

var _clientFilter = '', _clientPage = 0;

/* ─── Dashboard polling ─────────────────────────────────────── */

function initDashboard() {
  // The Dashboard, or the Aliases page, which shows one of its regions.
  if (!document.getElementById('client-tbody') && !document.getElementById('alias-chains')) return;

  /* swapRegion replaces a region's contents with server-rendered markup.
     Skipped when the server sent what it sent last time, which is the usual
     case: a fleet that has not altered between polls costs no DOM work.
     Compared with the last markup received, not with innerHTML, which the
     browser normalises and so never equals it.
     Skipped too while keyboard focus is inside or a field there has been
     edited, since a swap would drop either.

     A region with an "<id>-card" wrapper has it hidden when there is nothing
     to show, and its "<id>-empty" note shown instead. */
  var last = {};
  function swapRegion(id, html) {
    var el = document.getElementById(id);
    // An empty string means the server failed to render, which is a reason to
    // leave the last good markup alone. A region with genuinely nothing to show
    // renders as whitespace, and is emptied or hidden rather than left stale.
    if (!el || typeof html !== 'string' || html === '') return;
    if (last[id] === html) return;
    if (el.contains(document.activeElement) || hasEdits(el)) return;
    last[id] = html;
    el.innerHTML = html;
    var none = html.trim() === '';
    var card = document.getElementById(id + '-card');
    if (card) {
      card.hidden = none;
      var section = card.closest('section');
      if (section && !none) section.hidden = false;
    }
    var empty = document.getElementById(id + '-empty');
    if (empty) empty.hidden = !none;
  }

  function onData(d) {
    var el;
    el = document.getElementById('req-count');      if (el) el.textContent = d.total_requests;
    el = document.getElementById('active-clients'); if (el) el.textContent = d.active_clients;
    el = document.getElementById('api-key-count');  if (el) el.textContent = d.api_key_count;
    el = document.getElementById('queue-count');    if (el) el.textContent = d.queue_count || '';

    // Which models are being served, and whether each alias target is
    // reachable, change as workers come and go — the same events the client
    // table below is polling for.
    swapRegion('active-models', d.active_models_html);
    swapRegion('alias-chains', d.alias_chains_html);

    swapRegion('queue-tbody', d.queue_rows_html);
    updateElapsed();

    swapRegion('client-tbody', d.client_rows_html);

    var lu = document.getElementById('last-updated');
    if (lu) lu.textContent = 'Updated ' + new Date().toLocaleTimeString();
  }

  poll('/portal/api/dashboard', 10000, onData);
}

/* ─── Live job stats polling ─────────────────────────────────── */

function initJobStats() {
  // Deliberately not gated on a job being present. Gating on the first render
  // meant a page opened while the fleet was idle never started polling at all,
  // so the first job to arrive was invisible until a manual reload.
  if (!document.querySelector('[data-conn-jobs]')) return;

  function buildStats(j, liveEl) {
    var parts = [];
    if (j.ttft_ms > 0) {
      parts.push('first token ' + (j.ttft_ms / 1000).toFixed(1) + 's');
    }
    if (j.delta_count > 0) {
      var tok = j.delta_count + ' tok';
      if (j.first_chunk_at) {
        var elapsedSec = (Date.now() - new Date(j.first_chunk_at).getTime()) / 1000;
        if (elapsedSec > 2) tok += ' · ' + Math.round(j.delta_count / elapsedSec) + ' t/s';
      }
      parts.push(tok);
    } else if (liveEl) {
      var w = liveEl.getAttribute('data-words');
      if (w && parseInt(w) > 0) parts.push(w + 'w in');
    }
    return parts.length ? ' · ' + parts.join(' · ') : '';
  }

  function knownIds() {
    return Array.from(document.querySelectorAll('[data-job-id]'))
      .map(function(el) { return el.getAttribute('data-job-id'); });
  }

  poll(function() {
    // Telling the server what is already on screen keeps it from re-rendering
    // markup for jobs that have not changed, which is nearly all of them.
    return '/portal/api/jobs?known=' + encodeURIComponent(knownIds().join(','));
  }, 2000, function(data) {
    if (!data || !data.jobs) return;

    var live = Object.create(null);
    data.jobs.forEach(function(j) {
      live[j.id] = true;
      var row = document.querySelector('[data-job-id="' + cssEscape(j.id) + '"]');
      if (!row) {
        // A job that started after this page rendered. The server sends it as
        // markup from the same template the page used, so there is one
        // definition of a job row rather than a second one living here.
        if (!j.html) return;
        // j.conn is the connection's ID, so this document-wide lookup lands on
        // exactly one container. Keyed on the name it would land on whichever
        // same-named machine happened to render first.
        var container = document.querySelector('[data-conn-jobs="' + cssEscape(j.conn) + '"]');
        if (!container) return;
        container.insertAdjacentHTML('beforeend', j.html);
        row = container.lastElementChild;
        if (!row) return;
      }
      row.classList.toggle('job-processing', j.phase === 'processing');
      row.classList.toggle('job-generating',  j.phase === 'generating');
      var liveEl = row.querySelector('.job-stats-live');
      if (liveEl) liveEl.textContent = buildStats(j, liveEl);
    });

    // Drop rows for jobs that have finished. Without this the list only ever
    // grew, and a page left open showed work that ended long ago.
    document.querySelectorAll('[data-job-id]').forEach(function(row) {
      if (!live[row.getAttribute('data-job-id')]) removeRow(row);
    });

    (data.connections || []).forEach(function(c) {
      var el = document.querySelector('[data-conn-capacity="' + cssEscape(c.conn) + '"]');
      if (el) el.textContent = c.in_flight + ' / ' + c.max_concurrent;
    });

    updateElapsed();
  });
}

/* ─── Live connections (clients page) ────────────────────────────
   Which clients are connected, so one starting or dropping shows without a
   reload. Separate from the jobs poll and slower, because connecting is a rarer
   event than a token arriving, and separate from the page render because that
   also summarises 24 hours of performance per machine — a query per client,
   over a window far too long to be worth re-reading every few seconds. */

function initConnections() {
  var container = document.getElementById('groups-container') ||
                  document.querySelector('[data-token-conns]');
  if (!container && !document.querySelector('[data-token-status]')) return;

  function knownConns() {
    return Array.from(document.querySelectorAll('[data-conn-row]'))
      .map(function(el) { return el.getAttribute('data-conn-row'); });
  }

  poll(function() {
    return '/portal/api/connections?known=' + encodeURIComponent(knownConns().join(','));
  }, 5000, function(data) {
    if (!data || !data.tokens) return;

    // Insert connections that appeared. Markup comes from the same conn-row
    // template the page was built from, so there is one definition of it.
    (data.new || []).forEach(function(c) {
      var conns = document.querySelector('[data-token-conns="' + cssEscape(c.token_hash) + '"]');
      if (!conns || conns.querySelector('[data-conn-row="' + cssEscape(c.id) + '"]')) return;
      conns.insertAdjacentHTML('beforeend', c.html);
    });

    data.tokens.forEach(function(t) {
      var live = Object.create(null);
      t.conns.forEach(function(n) { live[n] = true; });

      var conns = document.querySelector('[data-token-conns="' + cssEscape(t.token_hash) + '"]');
      if (conns) {
        // Drop connections that went away, and the jobs container that trails
        // each one — they are siblings, not nested.
        conns.querySelectorAll('[data-conn-row]').forEach(function(row) {
          if (live[row.getAttribute('data-conn-row')]) return;
          var jobs = conns.querySelector(
            '[data-conn-jobs="' + cssEscape(row.getAttribute('data-conn-row')) + '"]');
          if (jobs) removeRow(jobs);
          removeRow(row);
        });
      }

      var status = document.querySelector('[data-token-status="' + cssEscape(t.token_hash) + '"]');
      if (status) {
        var badge = status.querySelector('.badge');
        if (badge) {
          badge.className = 'badge ' + (t.status_class || '');
          badge.textContent = t.status_label || '';
        }
      }
      var seen = document.querySelector('[data-token-lastseen="' + cssEscape(t.token_hash) + '"]');
      if (seen) seen.textContent = t.last_seen ? 'last seen ' + t.last_seen : '';
    });
  });
}

/* removeRow drops a row a poll no longer lists. If the keyboard was in it, focus
   moves to the content rather than to the top of the page. */
function removeRow(row) {
  var held = row.contains(document.activeElement);
  row.remove();
  if (held) focusMain();
}

function focusMain() {
  var main = document.querySelector('main');
  if (main) main.focus({ preventScroll: true });
}

/* cssEscape quotes a value for use inside an attribute selector. Client names
   are user-chosen, so they can contain quotes and backslashes. */
function cssEscape(v) {
  return String(v == null ? '' : v).replace(/\\/g, '\\\\').replace(/"/g, '\\"');
}

/* ─── Usage & performance panel (dashboard) ──────────────────────
   Renders one chart as inline SVG (no external chart library) from two
   endpoints. Controls: range (24h/7d/30d/90d), grouping (model/user/key),
   metric.

   Count metrics (tokens/requests) come from /portal/api/usage and stack:
   each series is a slice of that bucket's total. Rate metrics (tok/s, TTFT)
   come from /portal/api/perf and cannot stack — two models each generating
   40 tok/s do not add up to 80 — so they draw as lines instead. Rate series
   also carry nulls for buckets with no traffic, where a line must break
   rather than dip to a zero that never happened. */

/* PERF_METRICS maps a metric id to its axis label. Membership doubles as the
   test for which endpoint and which chart style a metric needs. */
var PERF_METRICS = { gen_tps: 'tok/s', prompt_tps: 'tok/s', ttft: 'ms' };

function isPerfMetric(m) { return Object.prototype.hasOwnProperty.call(PERF_METRICS, m); }

var CHART_COLORS = ['--chart-1','--chart-2','--chart-3','--chart-4','--chart-5',
                    '--chart-6','--chart-7','--chart-8'];

function usageColor(i, name) {
  var v = name === 'other' ? '--chart-other' : CHART_COLORS[i % CHART_COLORS.length];
  return getComputedStyle(document.documentElement).getPropertyValue(v).trim() || '#888';
}

function fmtNum(n) {
  if (n >= 1e9) return (n / 1e9).toFixed(n >= 1e10 ? 0 : 1) + 'B';
  if (n >= 1e6) return (n / 1e6).toFixed(n >= 1e7 ? 0 : 1) + 'M';
  if (n >= 1e3) return (n / 1e3).toFixed(n >= 1e4 ? 0 : 1) + 'k';
  return String(n);
}

/* fmtDur renders a millisecond duration the way the Clients page does, so the
   same figure reads identically in both places. */
function fmtDur(ms) {
  if (!(ms > 0)) return '—';
  if (ms < 1000) return Math.round(ms) + ' ms';
  if (ms < 60000) return (ms / 1000).toFixed(1) + ' s';
  return (ms / 60000).toFixed(1) + ' min';
}

/* fmtRate renders a tokens-per-second figure. */
function fmtRate(v) {
  if (!(v > 0)) return '—';
  if (v >= 1000) return (v / 1000).toFixed(1) + 'k tok/s';
  if (v >= 100) return v.toFixed(0) + ' tok/s';
  return v.toFixed(1) + ' tok/s';
}

/* fmtMoney renders integer micro-units of the configured currency. Small amounts
   keep more decimals: a per-bucket cost rounded to two places would read as 0.00
   and look like the chart is broken. Mirrors FormatMoney in Go. */
function fmtMoney(micro) {
  var v = (micro || 0) / 1e6;
  if (!v) return '0.00';
  var av = Math.abs(v);
  if (av >= 1) return v.toFixed(2);
  if (av >= 0.01) return v.toFixed(4);
  return v.toFixed(6);
}

/* fmtMetricValue formats a chart/legend value for whichever metric is showing.
   The metric is passed in rather than read from state so a value can never be
   rendered in the unit of a metric the data on screen is not for. */
/* ─── Chart periods ─────────────────────────────────────────── */

var MINUTE = 60000, HOUR = 60 * MINUTE, DAY = 24 * HOUR;
var STEP_NAMES = { '1m': 'minute', '5m': '5 minutes', '15m': '15 minutes', '30m': '30 minutes', '1h': 'hour',
  '3h': '3 hours', '6h': '6 hours', '1d': 'day', '7d': 'week' };

/* tzMinutes is this clock ahead of UTC, which charts are lined up with. */
function tzMinutes() { return -new Date().getTimezoneOffset(); }

/* fmtPeriod names the time from ms to ms + step. */
function fmtPeriod(ms, step) {
  var from = new Date(ms), to = new Date(ms + step), date = { weekday: 'short', day: 'numeric', month: 'short' }, time = { hour: '2-digit', minute: '2-digit' };
  var text = step === DAY ? from.toLocaleDateString(undefined, date)
    : step > DAY ? from.toLocaleDateString(undefined, date) + ' to ' + new Date(to - 1).toLocaleDateString(undefined, date)
    : from.toLocaleDateString(undefined, date) + ', ' + from.toLocaleTimeString(undefined, time) + ' to ' + to.toLocaleTimeString(undefined, time);
  return to > Date.now() ? text + ' (so far)' : text;
}

// niceStep picks an axis step of 1, 2 or 5 times a power of ten, or for times
// above a minute one that divides minutes and hours.
function niceStep(max, time) {
  var raw = max / 3;
  if (time && max > 60000) {
    var steps = [30, 60, 120, 300, 600, 1200, 1800, 3600];
    for (var i = 0; i < steps.length; i++) if (raw <= steps[i] * 1000) return steps[i] * 1000;
  }
  var p = Math.pow(10, Math.floor(Math.log10(raw))), m = raw / p;
  return (m <= 1 ? 1 : m <= 2 ? 2 : m <= 5 ? 5 : 10) * p;
}

/* timeTicks picks what to write under a chart: the points that begin on whole
   hours, days or weeks, as many as fit. Returns [{i, text}]. */
function timeTicks(since, step, n, width) {
  var every = [1, 5, 10, 15, 30, 60, 120, 180, 360, 720, 1440, 2880, 10080, 20160, 40320].map(function(m) { return m * MINUTE; });
  var room = Math.max(2, Math.floor(width / 72)), gap = every[every.length - 1];
  for (var k = 0; k < every.length; k++) {
    if (every[k] >= step && every[k] % step === 0 && n * step / every[k] <= room) { gap = every[k]; break; }
  }
  var monday = 4 * DAY, out = [];
  for (var i = 0; i < n; i++) {
    var ms = since + i * step;
    if ((ms + tzMinutes() * MINUTE - monday) % gap !== 0) continue;
    var d = new Date(ms);
    out.push({ i: i, text: gap >= DAY ? d.toLocaleDateString(undefined, n * step > 8 * DAY ? { day: 'numeric', month: 'short' } : { weekday: 'short', day: 'numeric' })
      : d.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' }) });
  }
  return out;
}

/* stepPath draws values as flat lines, each as wide as the time it covers, so
   that one with nothing on either side is still seen. left and y map a point's
   index and value to pixels; null is a gap. */
function stepPath(values, left, y) {
  var d = '', on = false;
  values.forEach(function(v, i) {
    if (v === null || v === undefined) { on = false; return; }
    d += (on ? 'V' : 'M' + left(i).toFixed(1) + ' ') + y(v).toFixed(1) + 'H' + left(i + 1).toFixed(1);
    on = true;
  });
  return d;
}

function fmtMetricValue(metric, v) {
  if (v === null || v === undefined) return '—';
  if (metric === 'ttft') return fmtDur(v);
  if (isPerfMetric(metric)) return fmtRate(v);
  if (metric === 'cost') return fmtMoney(v);
  return fmtNum(v);
}

function initUsage() {
  var svg = document.getElementById('usage-chart');
  if (!svg) return;

  // The steps offered for each range, the default first; the same list as the router's.
  var STEPS = { '24h': ['1h', '3h', '6h'], '7d': ['6h', '1h', '1d'], '30d': ['1d', '7d'], '90d': ['7d', '1d'] };
  var stepSelect = document.getElementById('usage-step');
  var state = { range: '7d', group: 'model', metric: 'tokens', data: null, perf: null };
  try {
    state.range  = localStorage.getItem('llmesh-usage-range')  || state.range;
    state.group  = localStorage.getItem('llmesh-usage-group')  || state.group;
    state.metric = localStorage.getItem('llmesh-usage-metric') || state.metric;
  } catch (e) {}
  if (!STEPS[state.range]) state.range = '7d';

  /* currentStep is remembered for each range, since one that suits a day does
     not suit a quarter. */
  var chosenStep = {};
  function currentStep() {
    var s = chosenStep[state.range];
    try { s = s || localStorage.getItem('llmesh-usage-step-' + state.range); } catch (e) {}
    return STEPS[state.range].indexOf(s) >= 0 ? s : STEPS[state.range][0];
  }

  /* chartData returns whichever payload backs the selected metric, or null when it
     has not arrived yet. The two share an envelope shape (range/buckets/series) so
     the renderer only has to branch on how values are read and drawn.

     A perf payload is only usable for the metric it was actually fetched for — its
     `values` are that metric's numbers, in that metric's unit. Two clicks in quick
     succession leave two requests in flight, and if they resolve out of order the
     held payload can be for the previous metric; rendering it would label tok/s as
     ms. The server echoes `metric` back precisely so this is checkable. */
  function chartData() {
    if (!isPerfMetric(state.metric)) return state.data;
    if (state.perf && (state.perf.step !== currentStep() || state.perf.range !== state.range)) return null;
    if (!state.perf || state.perf.metric !== state.metric) return null;
    return state.perf;
  }

  /* chartMetric is the metric the data on screen actually represents. Formatting
     reads this rather than state.metric so a value can never be rendered in the
     wrong unit. */
  function chartMetric() {
    var d = chartData();
    return d && d.metric ? d.metric : state.metric;
  }

  function syncButtons() {
    var names = STEPS[state.range].slice().sort(function(a, b) { return parseInt(a, 10) * (a.slice(-1) === 'd' ? 24 : 1) - parseInt(b, 10) * (b.slice(-1) === 'd' ? 24 : 1); });
    stepSelect.replaceChildren.apply(stepSelect, names.map(function(s) { return new Option('Per ' + STEP_NAMES[s], s); }));
    stepSelect.value = currentStep();
    [['usage-range','data-usage-range',state.range],
     ['usage-group','data-usage-group',state.group],
     ['usage-metric','data-usage-metric',state.metric]].forEach(function(cfg) {
      var wrap = document.getElementById(cfg[0]);
      if (!wrap) return;
      wrap.querySelectorAll('.seg-btn').forEach(function(b) {
        var on = b.getAttribute(cfg[1]) === cfg[2];
        b.classList.toggle('active', on);
        b.setAttribute('aria-pressed', on ? 'true' : 'false');
      });
    });
  }

  /* seriesValues returns one number (or null, for rates with no data) per bucket.
     Rate series arrive pre-computed in `values`, because a bucket's rate has to be
     derived from its summed tokens and summed time server-side and cannot be
     recovered from per-bucket averages. */
  function seriesValues(s) {
    var metric = chartMetric();
    if (isPerfMetric(metric)) return s.values;
    if (metric === 'requests') return s.requests;
    if (metric === 'cost') return s.cost_micro || [];
    return s.prompt_tokens.map(function(p, i) { return p + s.completion_tokens[i]; });
  }

  function render() {
    var d = chartData();
    var empty = document.getElementById('usage-empty');
    if (!d) {
      // No usable data for the selected metric — mid-fetch, or the fetch failed.
      // Clear rather than leave the previous metric's chart on screen under a
      // highlighted button, which would read as this metric's numbers.
      svg.innerHTML = '';
      var legend0 = document.getElementById('usage-legend');
      var totals0 = document.getElementById('usage-totals');
      if (legend0) legend0.innerHTML = '';
      if (totals0) totals0.innerHTML = '';
      if (empty) {
        empty.textContent = 'Loading…';
        empty.classList.remove('hidden');
      }
      return;
    }
    var metric = chartMetric();
    var perf = isPerfMetric(metric);
    var wrap = svg.parentElement;
    var W = Math.max(280, wrap.clientWidth);
    var H = 240;
    var padL = 58, padR = 6, padT = 8, padB = 22;
    svg.setAttribute('viewBox', '0 0 ' + W + ' ' + H);
    svg.removeAttribute('preserveAspectRatio');
    svg.innerHTML = '';

    var n = d.buckets.length;
    var series = d.series || [];
    // Bars stack, so the axis must reach the tallest total. Lines overlay, so it
    // only needs to reach the single largest value.
    var peaks = [];
    var anyData = false;
    for (var i = 0; i < n; i++) {
      var t = 0;
      series.forEach(function(s) {
        var v = seriesValues(s)[i];
        if (v === null || v === undefined) return;
        anyData = anyData || v > 0;
        if (perf) { t = Math.max(t, v); } else { t += v; }
      });
      peaks.push(t);
    }
    // The axis ends on a round number, with two to four lines on the way.
    var most = Math.max.apply(null, peaks), yStep = niceStep(most || 1, metric === 'ttft');
    if (!perf) yStep = Math.max(1, yStep);
    var maxV = Math.ceil((most || 1) / yStep) * yStep;

    if (empty) {
      empty.textContent = perf
        ? 'No performance data recorded in this period.'
        : 'No usage recorded in this period.';
      empty.classList.toggle('hidden', anyData);
    }

    var plotW = W - padL - padR, plotH = H - padT - padB;
    var ns = 'http://www.w3.org/2000/svg';

    for (var g = 0; g <= maxV + yStep / 2; g += yStep) {
      var y = yFor(g);
      var line = document.createElementNS(ns, 'line');
      line.setAttribute('class', 'grid-line');
      line.setAttribute('x1', padL); line.setAttribute('x2', W - padR);
      line.setAttribute('y1', y); line.setAttribute('y2', y);
      svg.appendChild(line);
      var lbl = document.createElementNS(ns, 'text');
      lbl.setAttribute('class', 'axis-label');
      lbl.setAttribute('x', padL - 6); lbl.setAttribute('y', y + 3.5);
      lbl.setAttribute('text-anchor', 'end');
      lbl.textContent = g === 0 ? '0' : fmtMetricValue(metric, g).replace(' tok/s', '/s').replace(/(\.\d*?)0+(?=\D|$)/, '$1').replace(/\.(?=\D|$)/, '');
      svg.appendChild(lbl);
    }

    var slot = plotW / n;
    var barW = Math.max(1, Math.min(slot * 0.72, 40));

    // A day or a week is named under its middle, an hour where it begins.
    var under = d.step_ms >= DAY ? slot / 2 : 0;
    timeTicks(Date.parse(d.buckets[0]), d.step_ms, n, plotW).forEach(function(t) {
      var at = padL + slot * t.i + under;
      var tx = document.createElementNS(ns, 'text');
      tx.setAttribute('class', 'axis-label');
      tx.setAttribute('x', at);
      tx.setAttribute('y', H - 7);
      tx.setAttribute('text-anchor', at > W - padR - 24 ? 'end' : 'middle');
      tx.textContent = t.text;
      svg.appendChild(tx);
    });

    function yFor(v) { return padT + plotH * (1 - v / maxV); }

    if (perf) {
      // A period with no requests is a gap, which is not the same as slow.
      series.forEach(function(s, si) {
        var path = document.createElementNS(ns, 'path');
        path.setAttribute('class', 'perf-line');
        path.setAttribute('d', stepPath(seriesValues(s) || [], function(i) { return padL + slot * i; }, yFor));
        path.style.stroke = usageColor(si, s.name);
        svg.appendChild(path);
      });
    } else {
      // Stacked bars.
      for (var b = 0; b < n; b++) {
        var yAcc = padT + plotH;
        var x = padL + slot * b + (slot - barW) / 2;
        series.forEach(function(s, si) {
          var v = seriesValues(s)[b];
          if (v <= 0) return;
          var h = (v / maxV) * plotH;
          yAcc -= h;
          var rect = document.createElementNS(ns, 'rect');
          // A gap between segments, unless the bar is too thin to spare one.
          rect.setAttribute('class', barW > 4 ? 'bar gapped' : 'bar');
          rect.setAttribute('x', x); rect.setAttribute('y', yAcc);
          rect.setAttribute('width', barW); rect.setAttribute('height', Math.max(h, 0.5));
          rect.setAttribute('fill', usageColor(si, s.name));
          svg.appendChild(rect);
        });
      }
    }

    // Transparent hover strips for the tooltip, added last so they sit on top.
    for (var hb = 0; hb < n; hb++) {
      var hover = document.createElementNS(ns, 'rect');
      hover.setAttribute('x', padL + slot * hb); hover.setAttribute('y', padT);
      hover.setAttribute('width', slot); hover.setAttribute('height', plotH);
      hover.setAttribute('fill', 'transparent');
      hover.setAttribute('data-bucket-idx', hb);
      svg.appendChild(hover);
    }

    svg.setAttribute('aria-label', series.length
      ? 'Usage over the last ' + d.range + '. The figures are in the list below.' : 'No data');

    // Legend + totals.
    var legend = document.getElementById('usage-legend');
    if (legend) {
      legend.innerHTML = '';
      series.forEach(function(s, si) {
        var item = document.createElement('span');
        item.className = 'legend-item';
        var sw = document.createElement('span');
        sw.className = 'legend-swatch';
        sw.style.background = usageColor(si, s.name);
        item.appendChild(sw);
        item.appendChild(document.createTextNode(s.name || '(none)'));
        var val = document.createElement('span');
        val.className = 'legend-val';
        // For rates the legend shows the window-wide figure, not a sum: adding
        // tokens/sec across buckets would be meaningless. Cost does sum, but the
        // two bases are added only here, where the split is already reported in
        // the totals row below.
        val.textContent = perf ? fmtMetricValue(metric, s.average)
          : metric === 'cost' ? fmtMoney((s.actual_cost_micro || 0) + (s.estimated_cost_micro || 0))
          : fmtNum(metric === 'requests' ? s.total_requests : s.total_tokens);
        item.appendChild(val);
        legend.appendChild(item);
      });
    }
    var totals = document.getElementById('usage-totals');
    if (totals) {
      totals.innerHTML = '';
      totals.hidden = perf;
      /* Each entry is [value, label]. */
      var cur = d.currency ? ' ' + d.currency : '';
      var parts;
      if (perf) {
        parts = []; // the line below has them
      } else if (metric === 'cost') {
        /* Charged and estimated are never summed into one headline figure. A
           modelled number added to a real invoice produces something that is
           neither, and it is the one mistake this feature exists to prevent. */
        parts = [[fmtMoney(d.totals.actual_cost_micro) + cur, 'charged'],
                 [fmtMoney(d.totals.estimated_cost_micro) + cur, 'estimated']];
      } else {
        parts = [[fmtNum(d.totals.requests), 'Requests'],
                 [fmtNum(d.totals.prompt_tokens), 'Prompt tokens'],
                 [fmtNum(d.totals.completion_tokens), 'Completion tokens']];
      }
      parts.forEach(function(pair) {
        var sp = document.createElement('span');
        var b = document.createElement('b');
        b.textContent = pair[0];
        sp.appendChild(b);
        sp.appendChild(document.createTextNode(' ' + pair[1]));
        totals.appendChild(sp);
      });
      /* Unpriced requests are only surfaced under the cost metric, where they
         are the reason a total may understate. Staying silent about them would
         make an incomplete figure look authoritative. */
      if (metric === 'cost' && d.totals.unpriced_requests > 0) {
        var warn = document.createElement('span');
        warn.className = 'usage-total-warn';
        warn.title = 'These requests ran on models with no rate configured, so they contribute nothing to the figures above. Set rates under Settings → Pricing.';
        var wb = document.createElement('b');
        wb.textContent = fmtNum(d.totals.unpriced_requests);
        warn.appendChild(wb);
        warn.appendChild(document.createTextNode(' requests unpriced'));
        totals.appendChild(warn);
      }
    }
  }

  /* renderPerfTiles fills the summary cards. They always reflect the selected
     range, whichever metric the chart happens to be showing. */
  function renderPerfTiles() {
    var p = state.perf;
    if (!p) return;
    var t = p.totals || {};
    function set(id, text) {
      var el = document.getElementById(id);
      if (el) el.textContent = text;
    }
    set('perf-gen-tps', fmtRate(t.gen_tokens_per_sec));
    set('perf-prompt-tps', fmtRate(t.prompt_tokens_per_sec));
    set('perf-ttft', fmtDur(t.avg_ttft_ms));
    set('perf-queue', fmtDur(t.avg_queue_ms));

    var label = document.getElementById('perf-window-label');
    if (label) {
      label.textContent = t.samples
        ? 'Speeds over ' + fmtNum(t.samples) + ' measured requests in the last ' + p.range + '.'
        : '';
    }
    var note = document.getElementById('perf-note');
    if (note) {
      if (!t.samples) {
        note.textContent = 'No completed requests in this period yet.';
      } else {
        var parts = ['Slowest first token ' + fmtDur(t.max_ttft_ms),
                     'slowest whole request ' + fmtDur(t.max_total_ms)];
        // Below 100% some samples were timed by the router from the outside
        // (dispatch to first token, first token to done) rather than reported by
        // the backend, which makes those speeds approximate.
        if (t.backend_measured_frac < 0.999) {
          parts.push(Math.round((1 - t.backend_measured_frac) * 100) +
                     '% timed by the router, so approximate');
        }
        note.textContent = parts.join(', ') + '.';
      }
    }
  }

  /* Tooltip */
  var tip = document.getElementById('usage-tip');
  svg.addEventListener('mousemove', function(e) {
    var d = chartData();
    if (!tip || !d) return;
    var t = e.target.closest('[data-bucket-idx]');
    if (!t) { tip.style.display = 'none'; return; }
    var b = parseInt(t.getAttribute('data-bucket-idx'), 10);
    tip.innerHTML = '';
    var title = document.createElement('div');
    title.className = 'tip-title';
    title.textContent = fmtPeriod(Date.parse(d.buckets[b]), d.step_ms);
    tip.appendChild(title);
    var any = false;
    (d.series || []).forEach(function(s, si) {
      var v = seriesValues(s)[b];
      if (v === null || v === undefined || !(v > 0)) return;
      any = true;
      var row = document.createElement('div');
      row.className = 'tip-row';
      var name = document.createElement('span');
      name.className = 'tip-name';
      var sw = document.createElement('span');
      sw.className = 'tip-swatch';
      sw.style.background = usageColor(si, s.name);
      name.appendChild(sw);
      name.appendChild(document.createTextNode(s.name || '(none)'));
      var val = document.createElement('span');
      val.className = 'tip-val';
      val.textContent = fmtMetricValue(chartMetric(), v);
      row.appendChild(name); row.appendChild(val);
      tip.appendChild(row);
    });
    if (!any) {
      var none = document.createElement('div');
      none.className = 'tip-row';
      none.textContent = isPerfMetric(chartMetric()) ? 'no data' : 'no usage';
      tip.appendChild(none);
    }
    tip.style.display = 'block';
    var tw = tip.offsetWidth, th = tip.offsetHeight;
    var xPos = Math.min(e.clientX + 14, window.innerWidth - tw - 8);
    var yPos = Math.min(e.clientY + 14, window.innerHeight - th - 8);
    tip.style.left = xPos + 'px';
    tip.style.top = yPos + 'px';
  });
  svg.addEventListener('mouseleave', function() { if (tip) tip.style.display = 'none'; });

  var usagePoller = poll(function() {
    return '/portal/api/usage?range=' + encodeURIComponent(state.range) + '&step=' + currentStep() + '&tz=' + tzMinutes() +
           '&group=' + encodeURIComponent(state.group);
  }, 60000, function(d) {
    state.data = d;
    if (!isPerfMetric(state.metric)) render();
  });

  // The performance endpoint is polled unconditionally: the summary tiles show
  // regardless of which metric the chart is on. Its `metric` parameter only
  // selects which series the chart half of the payload carries.
  var perfPoller = poll(function() {
    var m = isPerfMetric(state.metric) ? state.metric : 'gen_tps';
    return '/portal/api/perf?range=' + encodeURIComponent(state.range) + '&step=' + currentStep() + '&tz=' + tzMinutes() +
           '&group=' + encodeURIComponent(state.group) +
           '&metric=' + encodeURIComponent(m);
  }, 60000, function(d) {
    state.perf = d;
    renderPerfTiles();
    if (isPerfMetric(state.metric)) render();
  });

  stepSelect.addEventListener('change', function() {
    chosenStep[state.range] = stepSelect.value;
    try { localStorage.setItem('llmesh-usage-step-' + state.range, stepSelect.value); } catch (e) {}
    render();
    usagePoller.tick();
    perfPoller.tick();
  });

  document.addEventListener('click', function(e) {
    var rb = e.target.closest('[data-usage-range]');
    var gb = e.target.closest('[data-usage-group]');
    var mb = e.target.closest('[data-usage-metric]');
    if (!rb && !gb && !mb) return;
    if (rb) state.range = rb.getAttribute('data-usage-range');
    if (gb) state.group = gb.getAttribute('data-usage-group');
    if (mb) state.metric = mb.getAttribute('data-usage-metric');
    try {
      localStorage.setItem('llmesh-usage-range', state.range);
      localStorage.setItem('llmesh-usage-group', state.group);
      localStorage.setItem('llmesh-usage-metric', state.metric);
    } catch (err) {}
    syncButtons();
    // Render first so the chart reflects the new selection at once: switching to a
    // count metric draws immediately from data already held, and switching to a
    // rate metric clears to "Loading…" rather than leaving the previous metric's
    // chart under a highlighted button. Then refetch — a rate series is specific
    // to its metric, so unlike the usage chart it cannot be re-rendered in place.
    render();
    if (rb || gb) {
      usagePoller.tick();
      perfPoller.tick();
    } else if (isPerfMetric(state.metric)) {
      perfPoller.tick();
    }
  });

  var resizeTimer = null;
  window.addEventListener('resize', function() {
    clearTimeout(resizeTimer);
    resizeTimer = setTimeout(render, 150);
  });

  syncButtons();
}

/* ─── Click delegation ──────────────────────────────────────── */

document.addEventListener('click', function(e) {
  // Links into a panel of this page
  var panelLink = e.target.closest('[data-tab-target], [data-doc]');
  if (panelLink && !e.ctrlKey && !e.metaKey && !e.shiftKey) {
    e.preventDefault();
    goToHash(panelLink.getAttribute('data-tab-target') || panelLink.getAttribute('data-doc'));
    if (panelLink.hasAttribute('data-doc')) window.scrollTo(0, 0);
    return;
  }

  // The button in a page's header that opens the form under it
  var opener = e.target.closest('[data-opens]');
  if (opener && !e.ctrlKey && !e.metaKey && !e.shiftKey) {
    var target = document.getElementById(opener.getAttribute('data-opens'));
    if (target) {
      e.preventDefault();
      target.open = !target.open;
      var field = target.open && target.querySelector('input:not([type="hidden"]), select, textarea');
      if (field) field.focus();
    }
    return;
  }

  // Log category selector
  var logCatBtn = e.target.closest('[data-log-cat]');
  if (logCatBtn) {
    document.querySelectorAll('#log-cat-tabs button').forEach(function(t) {
      t.classList.toggle('active', t === logCatBtn);
      t.setAttribute('aria-pressed', t === logCatBtn ? 'true' : 'false');
    });
    if (_logsPoller) _logsPoller.tick();
    return;
  }

  var closeBtn = e.target.closest('.flash-close');
  if (closeBtn) { closeBtn.closest('.flash').remove(); focusMain(); return; }

  // Close mobile nav when clicking outside
  var navLinks = document.getElementById('nav-links');
  var navToggle = document.getElementById('nav-toggle');
  if (navLinks && navLinks.classList.contains('open') &&
      navToggle && !navLinks.contains(e.target) && !navToggle.contains(e.target)) {
    setNavOpen(false);
  }

  // Copy to clipboard via data-copy (literal text), data-copy-from (element
  // text/value), or data-copy-code (code block text).
  var copyBtn = e.target.closest('[data-copy]');
  if (copyBtn) { copyText(copyBtn.getAttribute('data-copy'), copyBtn); return; }

  var copyFromBtn = e.target.closest('[data-copy-from]');
  if (copyFromBtn) {
    var src = document.getElementById(copyFromBtn.getAttribute('data-copy-from'));
    if (src) copyText(src.textContent || src.value || '', copyFromBtn);
    return;
  }

  var codeBtn = e.target.closest('[data-copy-code]');
  if (codeBtn) {
    var codeEl = document.getElementById(codeBtn.getAttribute('data-copy-code'));
    if (codeEl) copyText(codeEl.textContent || '', codeBtn);
  }
});

/* syncPageAction tells assistive technology whether the header's button has its
   form open. The toggle event does not bubble, so it is caught going down. */
function syncPageAction() {
  document.querySelectorAll('[data-opens]').forEach(function(b) {
    var target = document.getElementById(b.getAttribute('data-opens'));
    b.setAttribute('role', 'button');
    if (target) b.setAttribute('aria-expanded', target.open ? 'true' : 'false');
  });
}

document.addEventListener('toggle', syncPageAction, true);

document.addEventListener('keydown', function(e) {
  // A link made into a button has to answer to the space bar too.
  if (e.key === ' ' && e.target.closest && e.target.closest('[data-opens]')) {
    e.preventDefault();
    e.target.click();
    return;
  }
  if (e.key !== 'Escape') return;
  var links = document.getElementById('nav-links');
  if (!links || !links.classList.contains('open')) return;
  setNavOpen(false);
  document.getElementById('nav-toggle').focus();
});

/* ─── Edited forms ───────────────────────────────────────────────
   A field is edited while it differs from what the page was rendered with, so
   putting the old value back leaves the form clean again. Two things use it:

   class="save-on-change" on a form hides its button until there is something to
   save.

   data-warn-unsaved on a form, for a long one, shows "Unsaved changes" beside
   its save button, marks its panel in the side list, and has the browser ask
   before the page is left. The attribute takes no value and needs no other
   markup. The button is the form's first submit button. Moving between panels
   of a page does not ask, because nothing is lost by it. */

function sameText(v) { return String(v == null ? '' : v).replace(/\r\n?/g, '\n'); }

function fieldEdited(f) {
  if (!f.name || f.type === 'hidden' || f.type === 'file') return false;
  if (f.type === 'checkbox' || f.type === 'radio') return f.checked !== f.defaultChecked;
  if (f.tagName === 'SELECT') {
    var options = Array.prototype.slice.call(f.options);
    if (f.type === 'select-one' && !options.some(function(o) { return o.defaultSelected; })) {
      // With none marked, the browser starts on the first that can be chosen.
      return f.selectedIndex > options.findIndex(function(o) { return !o.disabled; });
    }
    return options.some(function(o) { return o.selected !== o.defaultSelected; });
  }
  if (f.tagName !== 'INPUT' && f.tagName !== 'TEXTAREA') return false;
  if (f.type === 'submit' || f.type === 'button' || f.type === 'reset' || f.type === 'image') return false;
  // A number field holding something else reads as empty.
  if (f.validity && f.validity.badInput) return true;
  return sameText(f.value) !== sameText(f.defaultValue);
}

function formEdited(form) { return Array.prototype.some.call(form.elements || [], fieldEdited); }

function hasEdits(root) { return Array.prototype.some.call(root.querySelectorAll('form'), formEdited); }

function syncEdited(form) {
  var warn = form.hasAttribute('data-warn-unsaved');
  if (!warn && !form.classList.contains('save-on-change')) return;
  var edited = formEdited(form), was = form.classList.contains('dirty');
  form.classList.toggle('dirty', edited);
  if (!warn) return;
  var note = form.querySelector('.unsaved-note');
  if (!note) {
    var btn = Array.prototype.filter.call(form.elements, function(f) { return f.type === 'submit'; })[0];
    if (!btn) return;
    note = document.createElement('span');
    note.className = 'unsaved-note';
    note.textContent = 'Unsaved changes';
    btn.insertAdjacentElement('afterend', note);
  }
  note.hidden = !edited;
  if (edited && !was) announce('Unsaved changes');
  var panel = form.closest('.tab-panel');
  var link = panel && document.querySelector('.tab-btn[data-tab-target="' + panel.id + '"]');
  if (link) link.classList.toggle('has-unsaved', !!panel.querySelector('form[data-warn-unsaved].dirty'));
}

function syncAllEdited() { document.querySelectorAll('form').forEach(syncEdited); }

function onEdit(e) {
  var form = e.target && e.target.form;
  if (!form) return;
  form._saved = false;
  if (e.target.getAttribute('aria-invalid')) {
    e.target.removeAttribute('aria-invalid');
    e.target.removeAttribute('aria-describedby');
    var had = e.target.getAttribute('data-described');
    if (had) e.target.setAttribute('aria-describedby', had);
  }
  syncEdited(form);
}
document.addEventListener('input', onEdit);
document.addEventListener('change', onEdit);

if (window.addEventListener) {
  window.addEventListener('beforeunload', function(e) {
    // _saved: the server has taken this form, and the page is on its way to
    // showing that.
    var lost = Array.prototype.some.call(document.querySelectorAll('form[data-warn-unsaved]'),
      function(f) { return !f._saved && formEdited(f); });
    if (!lost) return;
    e.preventDefault();
    e.returnValue = '';
  });
  // Back and reload can bring typed values back after the page has been set up.
  window.addEventListener('pageshow', syncAllEdited);
}

/* announce speaks a message to screen readers without moving focus. */
function announce(text) {
  var live = document.getElementById('live-region');
  if (live) live.textContent = text;
}

/* copyText says it worked only once it has: on a page served over plain HTTP
   the clipboard API is missing and the fallback can be refused, and a tick
   there would send someone off to paste whatever they copied last. */
function copyText(text, btn) {
  if (navigator.clipboard) {
    navigator.clipboard.writeText(text).then(function() { copyFeedback(btn, true); },
      function() { copyFeedback(btn, fallbackCopy(text)); });
  } else {
    copyFeedback(btn, fallbackCopy(text));
  }
}

function copyFeedback(btn, ok) {
  announce(ok ? 'Copied' : 'Copy failed. Select the text and copy it yourself.');
  if (btn.hasAttribute('data-copy-state')) return; // still showing the last one
  var orig = btn.innerHTML;
  btn.setAttribute('data-copy-state', ok ? 'done' : 'failed');
  btn.textContent = ok ? 'Copied' : 'Copy failed';
  setTimeout(function() { btn.innerHTML = orig; btn.removeAttribute('data-copy-state'); }, ok ? 1200 : 3000);
}

function fallbackCopy(text) {
  var ta = document.createElement('textarea');
  var focused = document.activeElement;
  ta.value = text;
  ta.style.cssText = 'position:fixed;top:0;left:0;opacity:0;';
  document.body.appendChild(ta);
  ta.focus();
  ta.select();
  var ok = false;
  try { ok = document.execCommand('copy'); } catch(e) {}
  document.body.removeChild(ta);
  if (focused) focused.focus();
  return ok;
}

/* ─── Portal actions ─────────────────────────────────────────────
   Every action in the portal is a real form posting to a real endpoint, and
   still works with scripting off — the server answers those with the redirect
   it always has. What follows upgrades them: the post goes out by fetch, the
   server replies 204 with the destination, and only the page's content region
   is pulled and swapped. The sidebar, stylesheet, and scripts stay put, and so
   does the scroll position, which a reload threw away on every revoke. */

/* formKey identifies a form across renders: where it is, its action, and its
   hidden fields, which name the thing it acts on. The CSRF token says nothing
   about that, nor does a field marked data-state, which carries a setting along
   and changes with it. */
function formKey(form) {
  var within = form.closest('[id]');
  var key = (within ? within.getAttribute('id') : '') + ' ' + (form.getAttribute('action') || '');
  Array.prototype.forEach.call(form.elements || [], function(f) {
    if (f.type === 'hidden' && f.name !== '_csrf' && !f.hasAttribute('data-state')) key += '|' + f.name + '=' + f.value;
  });
  return key;
}

function findForm(root, key) {
  var same = Array.prototype.filter.call(root.querySelectorAll('form'), function(f) { return formKey(f) === key; });
  // Two alike cannot be told apart, and a policy draft put back in another
  // policy's editor is one click from overwriting it.
  return same.length === 1 ? same[0] : null;
}

/* pageState and restorePageState carry what the reader was doing over a swap:
   which <details> were open, which control had focus and where its cursor was. */
function pageState(main, sent) {
  var active = document.activeElement;
  var state = { open: [], form: null, index: -1, hadFocus: !!active && main.contains(active) };
  Array.prototype.forEach.call(main.querySelectorAll('details[id][open]'), function(d) {
    // The server decides about a page's own form when that is what was sent:
    // open again after an error, closed once it has done its job.
    var done = sent && d.classList.contains('action-panel') &&
      Array.prototype.some.call(d.querySelectorAll('form'), function(f) { return formKey(f) === sent.key; });
    if (!done) state.open.push(d.id);
  });
  if (state.hadFocus && active.form) {
    state.form = formKey(active.form);
    state.index = Array.prototype.indexOf.call(active.form.elements, active);
    // Null, or an error, for a field without a cursor.
    try { state.from = active.selectionStart; state.to = active.selectionEnd; } catch (e) {}
  } else if (state.hadFocus) {
    state.id = active.id;
  }
  return state;
}

function restorePageState(main, state) {
  state.open.forEach(function(id) {
    var d = document.getElementById(id);
    if (d) d.open = true;
  });
  if (!state.hadFocus) return;
  var form = state.form && findForm(main, state.form);
  var target = form ? form.elements[state.index] : state.id && document.getElementById(state.id);
  // The control may be gone, a revoked key's button say. Focus the content
  // rather than let it fall back to the top of the page.
  if (!target || target.disabled || target.offsetParent === null) target = main;
  target.focus({ preventScroll: true });
  if (target !== main && typeof state.from === 'number') {
    try { target.setSelectionRange(state.from, state.to); } catch (e) {}
  }
}

/* formValues and refillForm put back what someone typed when the server
   answered with an error, so a rejected policy need not be written again.
   Passwords are left out, as a browser would. */

function isPassword(f) {
  return f.type === 'password' || /password|one-time-code/.test(f.autocomplete || '');
}

function formValues(form) {
  return Array.prototype.map.call(form.elements || [], function(f) {
    return { name: f.name, type: f.type, value: f.value, checked: f.checked };
  });
}

function refillForm(main, key, values) {
  if (!main.querySelector('.form-error') && !document.querySelector('.flash.error')) return;
  var form = findForm(main, key);
  if (!form || form.elements.length !== values.length) return;
  values.forEach(function(v, i) {
    var f = form.elements[i];
    if (f.name !== v.name || f.type === 'hidden' || f.type === 'submit' || isPassword(f)) return;
    if (f.type === 'checkbox' || f.type === 'radio') f.checked = v.checked;
    else f.value = v.value;
    if (f.type === 'select-one') f.dispatchEvent(new Event('change'));
  });
  syncEdited(form);
  openAround(form);
}

function openAround(el) {
  for (var d = el.closest('details'); d; d = d.parentElement.closest('details')) d.open = true;
}

/* unsavedEdits and restoreEdits keep what was typed in the page's other forms
   when an action elsewhere replaces them. For the form that was sent, sent holds
   its key and values: only what was typed since then is kept.

   An edit goes back only to the same field of the same form. A form that has
   gone, or that cannot be told from another before or after the swap, gets
   nothing: a value in the wrong row is worse than one lost. */
function unsavedEdits(main, sent) {
  var out = [];
  Array.prototype.forEach.call(main.querySelectorAll('form'), function(form) {
    var key = formKey(form), mine = sent && key === sent.key;
    if (!mine && !formEdited(form)) return;
    if (findForm(main, key) !== form) return;
    var fields = [];
    Array.prototype.forEach.call(form.elements, function(f, i) {
      if (isPassword(f) || f.readOnly || f.disabled || !fieldEdited(f)) return;
      var was = mine && sent.values[i];
      if (was && was.name === f.name && was.value === f.value && was.checked === f.checked) return;
      fields.push({ at: fieldPlace(form, f), value: f.value, checked: f.checked });
    });
    if (fields.length) out.push({ key: key, fields: fields });
  });
  return out;
}

/* fieldPlace says which field of its form this is: a checkbox or radio button by
   its value, and any other by its name, if only one has it. */
function fieldPlace(form, f) { return { name: f.name, type: f.type, choice: isChoice(f) ? f.value : null }; }

function isChoice(f) { return f.type === 'checkbox' || f.type === 'radio'; }

function restoreEdits(main, edits) {
  edits.forEach(function(e) {
    var form = findForm(main, e.key);
    if (!form) return;
    e.fields.forEach(function(v) {
      var same = Array.prototype.filter.call(form.elements, function(f) {
        return f.name === v.at.name && f.type === v.at.type && (v.at.choice === null || f.value === v.at.choice);
      });
      if (same.length !== 1) return;
      var f = same[0];
      if (f.readOnly || f.disabled) return;
      if (isChoice(f)) {
        f.checked = v.checked;
      } else if (f.tagName === 'SELECT') {
        // The choice may have gone since.
        if (!Array.prototype.some.call(f.options, function(o) { return o.value === v.value && !o.disabled; })) return;
        f.value = v.value;
        f.dispatchEvent(new Event('change'));
      } else {
        f.value = v.value;
      }
    });
    syncEdited(form);
  });
}

/* ─── Refused forms ──────────────────────────────────────────────
   The server names the field an error is about in X-Portal-Field. That field is
   marked, described by the message and focused. An error about no one field takes
   the focus itself. */

function pageError(main, form) {
  return (form && form.querySelector('.form-error')) || document.querySelector('.flash.error') || main.querySelector('.form-error');
}

function pointToError(form, name, msg) {
  if (!msg) return;
  // The words alone, without the Dismiss button a banner carries.
  var text = msg;
  if (msg.classList.contains('flash')) {
    text = msg.querySelector('.flash-text');
    if (!text) {
      text = document.createElement('span');
      text.className = 'flash-text';
      while (msg.firstChild && !(msg.firstChild.classList && msg.firstChild.classList.contains('flash-close'))) text.appendChild(msg.firstChild);
      msg.insertBefore(text, msg.firstChild);
    }
  }
  if (!text.id) text.id = 'form-error-text';
  var field = name && form && Array.prototype.filter.call(form.elements, function(f) {
    return f.name === name && f.type !== 'hidden' && !f.disabled;
  })[0];
  if (field) {
    openAround(field);
    if (!field.getAttribute('aria-invalid')) {
      var had = field.getAttribute('aria-describedby') || '';
      field.setAttribute('data-described', had);
      field.setAttribute('aria-describedby', (had + ' ' + text.id).trim());
    }
    field.setAttribute('aria-invalid', 'true');
    field.focus();
    if (document.activeElement === field) return;
  }
  msg.setAttribute('tabindex', '-1');
  msg.focus();
}

/* showError puts a message in a banner without replacing the page, so nothing
   typed is lost. A success banner stays: it may hold a password shown once. */
function showError(form, text, field) {
  var main = document.querySelector('main');
  if (!main) return;
  document.querySelectorAll('.flash.error').forEach(function(f) { f.remove(); });
  var f = document.createElement('div');
  f.className = 'flash error';
  f.setAttribute('role', 'alert');
  f.textContent = text;
  main.parentNode.insertBefore(f, main);
  addFlashClose();
  pointToError(form, field, f);
}

/* notify confirms an action the server answered without a message of its own.
   It goes where the server's banners go, so the next swap clears it. */
function notify(text) {
  var main = document.querySelector('main');
  if (!text || !main || document.querySelector('.flash')) return;
  var f = document.createElement('div');
  f.className = 'flash success';
  f.textContent = text;
  main.parentNode.insertBefore(f, main);
  addFlashClose();
  announce(text);
}

/* addFlashClose gives every banner a way to dismiss it. None goes by itself:
   some hold a temporary password that is shown once. */
function addFlashClose() {
  document.querySelectorAll('.flash').forEach(function(f) {
    if (f.querySelector('.flash-close')) return;
    var b = document.createElement('button');
    b.type = 'button';
    b.className = 'flash-close btn-quiet';
    b.textContent = 'Dismiss';
    f.appendChild(b);
  });
}

var _swaps = 0;

/* swapMain replaces <main> with the same region of a rendered page, then re-runs
   the page setup so the new markup gets its handlers and pollers. Throws if
   either side is missing, which callers treat as "fall back to navigating".

   sent is the action this answers: its form's key, the values it was sent with,
   and how many swaps there had been by then. */
function swapMain(html, hash, sent) {
  var doc = new DOMParser().parseFromString(html, 'text/html');
  var next = doc.querySelector('main');
  var current = document.querySelector('main');
  if (!next || !current) throw new Error('no main');
  stopPollers();
  var kept = pageState(current, sent), edits = unsavedEdits(current, sent);
  // Another action was answered while this one was on its way. What that answer
  // showed once, a new key or a temporary password, has been on the page for a
  // moment at most, and this answer does not repeat it.
  var overtaken = !!sent && sent.swaps !== _swaps;
  var secrets = overtaken ? Array.prototype.slice.call(current.querySelectorAll('.new-key-banner')) : [];
  _swaps++;
  hash = hash || openPanel();
  current.innerHTML = next.innerHTML;
  secrets.reverse().forEach(function(b) { current.insertBefore(b, current.firstChild); });
  // The success and error banners sit beside <main>, not in it. Carry them
  // over too, or every message a form answers with — "Rule saved.", or the
  // validation error saying why nothing was — is dropped, and a stale one
  // from an earlier action lingers.
  var col = current.parentNode;
  var nextCol = next.parentNode;
  if (col) {
    Array.prototype.forEach.call(col.querySelectorAll(':scope > .flash'), function(f) {
      if (!overtaken || !f.classList.contains('success')) f.remove();
    });
  }
  if (col && nextCol) {
    Array.prototype.forEach.call(nextCol.querySelectorAll(':scope > .flash'), function(f) {
      col.insertBefore(document.importNode(f, true), current);
    });
  }
  initPage(hash);
  restoreEdits(current, edits);
  restorePageState(current, kept);
  // Forms still waiting for their own answer.
  Array.prototype.forEach.call(current.querySelectorAll('form'), function(f) {
    if (_sending[formKey(f)]) f.setAttribute('aria-busy', 'true');
  });
}

/* swapContent replaces <main> with the same region from url. */
function swapContent(url, sent, signal) {
  return fetch(url, { headers: { 'X-Portal-Fetch': '1' }, credentials: 'same-origin', signal: signal })
    .then(function(r) {
      if (!r.ok) throw new Error('non-ok');
      return r.text();
    })
    .then(function(html) {
      swapMain(html, url.indexOf('#') !== -1 ? url.slice(url.indexOf('#') + 1) : '', sent);
    });
}

/* The forms that have been sent and not yet answered, by key rather than by
   element, since an answer to another form may have replaced the element. */
var _sending = Object.create(null);

/* How long to wait for an answer. The slowest actions, those that contact
   another server, give up well before this. */
var ANSWER_TIMEOUT_MS = 60000;

var NO_ANSWER = 'No answer came back, so this may or may not have been done. Reload the page to check before trying again. ' +
  'If it made a key, token or secret you did not see, revoke it and make another.';

/* submitAction posts a form without navigating. submitter is the button that was
   used, whose own name and value are part of the form.

   It never posts twice. A form that got no answer may have been carried out, and
   sending it again would turn one "create key" into two, or into "already
   exists" with the key itself shown to no one. The person is told and decides. */
function submitAction(form, submitter) {
  var url = form.getAttribute('action') || window.location.pathname;
  var key = formKey(form), done = form.getAttribute('data-done');
  if (_sending[key]) return;
  var sent = { key: key, values: formValues(form), swaps: _swaps };
  var body = new FormData(form);
  if (submitter && submitter.name) body.append(submitter.name, submitter.value);
  // applied records that the server accepted the action.
  var applied = false;
  var abort = window.AbortController ? new AbortController() : null;
  var timer = setTimeout(function() { if (abort) abort.abort(); }, ANSWER_TIMEOUT_MS);
  var signal = abort ? abort.signal : undefined;

  _sending[key] = true;
  form.setAttribute('aria-busy', 'true');
  function live() { return findForm(document, key) || form; }
  function release() {
    delete _sending[key];
    form.removeAttribute('aria-busy');
    live().removeAttribute('aria-busy');
  }
  // The page stays usable until the browser has left it, so the form is held a
  // little longer. It is let go in the end, as the person may choose to stay.
  var leaving = false;
  function leave(go) {
    leaving = true;
    setTimeout(release, 5000);
    go();
  }

  return fetch(url, {
    method: 'POST',
    body: body,
    headers: { 'X-Portal-Fetch': '1' },
    credentials: 'same-origin',
    redirect: 'follow',
    signal: signal
  }).then(function(r) {
    var type = r.headers.get('Content-Type') || '';
    if (!r.ok && r.status !== 204) {
      // A refusal often says where to go instead: an expired session answers
      // 401 with the login page's address, because a 302 would be followed by
      // fetch and arrive as a perfectly good 200 holding the login form.
      var refusedTo = r.headers.get('X-Portal-Location');
      if (refusedTo) {
        leave(function() { window.location.href = refusedTo; });
        return null;
      }
      // The router gives its reasons as plain text. Anything else comes from
      // something in front of it, which may not know what the router did.
      if (type.indexOf('text/plain') === -1) {
        showError(live(), r.status >= 500 ? NO_ANSWER : 'This was refused, with status ' + r.status + '.');
        return null;
      }
      return r.text().then(function(text) {
        text = text.trim();
        // What a page left open too long gets, as well as a missing permission.
        if (text === 'forbidden') text = 'This was refused. You may not have permission, or the page may be out of date: reload it and try again.';
        showError(live(), text.charAt(0).toUpperCase() + text.slice(1), r.headers.get('X-Portal-Field'));
        return null;
      });
    }
    applied = true;
    // A handler that answers with a page instead of 204 is telling the caller
    // something the next GET cannot repeat: a secret rendered exactly once, or
    // the validation error explaining why nothing was created. Discarding that
    // body and re-fetching the page — which is what this did — threw away the
    // only copy of a new API key or client token, and swallowed every create
    // form error in silence. Showing it is also just what the same form posted
    // without scripting would have shown.
    if (r.status !== 204 && type.indexOf('text/html') !== -1) {
      return r.text().then(function(html) { return { html: html, field: r.headers.get('X-Portal-Field') }; });
    }
    // Several actions finish somewhere other than where they started, and some
    // carry a #tab the page has to re-select.
    return { dest: r.headers.get('X-Portal-Location') || window.location.pathname };
  }).then(function(res) {
    if (res === null) return; // refused: already navigated or explained

    if (res.html !== undefined) {
      // The URL stays put: the form posts to an endpoint, but the page that
      // came back is the one the form was already on.
      // Stay on the tab the form belongs to: the one its action names
      // ("…#tab-policies"), or failing that the one already open. Swapping in
      // the page with no tab reset every settings form to the first tab and
      // left its result out of sight.
      var hashAt = url.indexOf('#');
      var values = formValues(live());
      swapMain(res.html, hashAt !== -1 ? url.slice(hashAt + 1) : '', sent);
      var main = document.querySelector('main');
      refillForm(main, key, values);
      var now = findForm(main, key), problem = pageError(main, now);
      // A page may show an error of its own that this form has nothing to do
      // with, but never beside a message saying that the form was accepted.
      if (problem && (res.field || !document.querySelector('.flash.success'))) pointToError(now, res.field, problem);
      return;
    }

    form._saved = live()._saved = true;
    var dest = res.dest;
    if (stripHash(dest) !== stripHash(window.location.pathname + window.location.search)) {
      leave(function() { window.location.href = dest; });
      return;
    }
    // Past this point the action has already been applied. If refreshing the
    // content fails, reload — never re-post, or a failed refresh turns one
    // "create key" into two.
    return swapContent(dest, sent, signal).then(function() { notify(done); }).catch(function() {
      // Setting the address would only move to its #tab, not load it again.
      leave(function() {
        try { history.replaceState(null, '', dest); } catch (e) {}
        window.location.reload();
      });
    });
  }).catch(function() {
    if (!applied) {
      showError(live(), NO_ANSWER);
      return;
    }
    // Done, but the page saying so was lost, and with it any secret it showed.
    form._saved = live()._saved = true;
    try { window.sessionStorage.setItem('llmesh-lost-answer', '1'); } catch (e) {}
    leave(function() { window.location.reload(); });
  }).then(function() {
    clearTimeout(timer);
    if (!leaving) release();
  });
}

/* explainLostAnswer says, after the reload above, why the page reloaded. */
function explainLostAnswer() {
  try {
    if (!window.sessionStorage.getItem('llmesh-lost-answer')) return;
    window.sessionStorage.removeItem('llmesh-lost-answer');
  } catch (e) { return; }
  showError(null, 'The router accepted this, but its answer was cut off. If it made a key, token or secret you did not see, revoke it and make another.');
}

function stripHash(u) {
  var i = u.indexOf('#');
  return i === -1 ? u : u.slice(0, i);
}

/* A second click while the first is on its way is stopped before anything else
   sees it, so an action that asks for confirmation does not ask again. */
document.addEventListener('submit', function(e) {
  if (!(e.target instanceof HTMLFormElement) || !_sending[formKey(e.target)]) return;
  e.preventDefault();
  e.stopImmediatePropagation();
}, true);

/* Delegated so it covers rows added after load. An inline onsubmit confirm
   that returns false cancels the submit event but does not stop it reaching
   this listener, so a cancelled confirmation shows up only as
   defaultPrevented. Ignoring that posted every action the user had just
   declined — revoking, deleting, and disabling on Cancel. */
document.addEventListener('submit', function(e) {
  if (e.defaultPrevented) return;
  var form = e.target;
  if (!(form instanceof HTMLFormElement)) return;
  if ((form.getAttribute('method') || '').toUpperCase() !== 'POST') return;
  var action = form.getAttribute('action') || '';
  // Only portal actions. Anything posting elsewhere is left alone.
  if (action && action.charAt(0) !== '/') return;
  if (action && action.indexOf('/portal/') !== 0) return;
  // Logout must actually navigate: the session it is ending is the one the
  // swapped-in content would be fetched with.
  if (action.indexOf('/portal/logout') === 0) return;
  if (form.getAttribute('data-no-enhance') !== null) return;
  e.preventDefault();
  submitAction(form, e.submitter);
});

/* ─── Init ──────────────────────────────────────────────────── */

/* initPage wires up whatever content is currently in <main>. Runs at load and
   again after an action swaps the content in, so newly rendered markup gets the
   same handlers and pollers the server-rendered markup got.
   hash selects a settings tab or docs section, and defaults to the URL's. */
function initPage(hash) {
  initDependentFields();
  initDashboard();
  initUsage();
  initClientGroups();
  initJobStats();
  initConnections();

  addFlashClose();
  initPanelSelect();
  syncAllEdited();

  // Restore the settings or help panel the URL names, or open the first.
  if (hash === undefined) hash = window.location.hash.slice(1);
  if (followMoved(hash)) return;
  showHash(hash);
  if (!document.querySelector('.tab-panel.active, .docs-section.active')) showHash(firstPanel());
  syncPageAction();

  // Give every code block a copy button.
  document.querySelectorAll('.docs-code').forEach(function(el, i) {
    var id = 'code-block-' + i;
    el.id = id;
    var wrap = document.createElement('div');
    wrap.className = 'docs-code-wrap';
    el.parentNode.insertBefore(wrap, el);
    wrap.appendChild(el);
    var btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'btn-code-copy btn-secondary btn-xs';
    btn.setAttribute('data-copy-code', id);
    btn.textContent = 'Copy';
    wrap.appendChild(btn);
  });
}

document.addEventListener('DOMContentLoaded', function() { initPage(); explainLostAnswer(); });

/* The stylesheet hides an optimization option's numbers while the option is off,
   and their values are still sent. The browser refuses to send a form with an
   invalid field and cannot point at a hidden one, so an invalid number that has
   just been hidden goes back to the stored one. */
document.addEventListener('change', function(e) {
  if (!e.target.closest || !e.target.closest('.opt')) return;
  Array.prototype.forEach.call(e.target.form.elements, function(f) {
    if (f.type === 'number' && f.offsetParent === null && !f.checkValidity()) f.value = f.defaultValue;
  });
});

/* ─── Fields that depend on a choice ───────────────────────────
   <select data-shows="x-"> shows the element with id x-<value> and hides its
   other choices; [data-shown-with=<select id>] shows for any value but "". */

function initDependentFields() {
  document.querySelectorAll('select[data-shows]').forEach(function(sel) {
    function update() {
      Array.prototype.forEach.call(sel.options, function(o) {
        var el = document.getElementById(sel.getAttribute('data-shows') + o.value);
        if (el) el.hidden = o.value !== sel.value;
      });
      document.querySelectorAll('[data-shown-with="' + sel.id + '"]').forEach(function(el) { el.hidden = !sel.value; });
    }
    sel.addEventListener('change', update);
    update();
  });
}

/* ─── Elapsed time display ───────────────────────────────────── */

function formatElapsed(isoString) {
  var ms = Date.now() - new Date(isoString).getTime();
  if (ms < 1000) return '< 1s';
  var s = Math.floor(ms / 1000);
  var m = Math.floor(s / 60);
  s = s % 60;
  if (m > 0) return m + 'm ' + (s < 10 ? '0' : '') + s + 's';
  return s + 's';
}

function updateElapsed() {
  document.querySelectorAll('[data-since]').forEach(function(el) {
    el.textContent = formatElapsed(el.getAttribute('data-since'));
  });
}

(function() {
  // Runs unconditionally: rows arrive after load now, and gating on one being
  // present at startup left their timers frozen at an em-dash.
  updateElapsed();
  setInterval(updateElapsed, 1000);
})();
