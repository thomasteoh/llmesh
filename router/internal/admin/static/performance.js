/* The Performance page: charts, tables and the request list, all drawn from
   /portal/api/performance and /portal/api/requests. What is chosen is kept in
   the address, so that a view can be linked to. Uses the formatters in admin.js. */
(function() {
  var page = document.getElementById('perf-page');
  if (!page) return;

  var KEYS = ['range', 'model', 'client', 'split', 'sort', 'outcome', 'from', 'to'];
  var state = {};
  new URLSearchParams(location.search).forEach(function(v, k) { if (KEYS.indexOf(k) >= 0) state[k] = v; });
  state.range = state.range || '24h';

  var NS = 'http://www.w3.org/2000/svg';
  var FAILED = { error: 'Error', limited: 'Rate limited', lost: 'Client lost', timeout: 'Timed out' };
  var byId = function(id) { return document.getElementById(id); };
  var tip = byId('pf-tip');
  var data = null, dataSeq = 0, listSeq = 0;
  var colours = {}; // series name -> palette slot, for as long as the page is open

  function el(tag, cls, text) {
    var e = document.createElement(tag);
    if (cls) e.className = cls;
    if (text !== undefined) e.textContent = text;
    return e;
  }
  function svgEl(tag, attrs, cls) {
    var e = document.createElementNS(NS, tag);
    for (var k in attrs) e.setAttribute(k, attrs[k]);
    if (cls) e.setAttribute('class', cls);
    return e;
  }
  function query(keys, extra) {
    var q = new URLSearchParams();
    keys.forEach(function(k) { if (state[k]) q.set(k, state[k]); });
    for (var k in extra || {}) q.set(k, extra[k]);
    return q.toString();
  }
  // A series keeps its colour when others come and go, so each takes the first
  // free slot the first time it is seen.
  function colour(name) {
    if (!(name in colours)) {
      var used = {}, i = 1;
      data.lines.forEach(function(l) { if (l.name in colours) used[colours[l.name]] = true; });
      while (used[i] && i < 8) i++;
      colours[name] = i;
    }
    return 'var(--chart-' + colours[name] + ')';
  }
  function fmt(key, v) {
    if (v === null || v === undefined) return '–';
    if (key === 'attempts') return fmtNum(v);
    if (key === 'generation' || key === 'prompt') return fmtRate(v);
    return v < 1 ? '0 ms' : fmtDur(v);
  }
  function when(ms, seconds) {
    var o = { day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' };
    if (seconds) o.second = '2-digit';
    return new Date(ms).toLocaleString(undefined, o);
  }
  function tick(ms) {
    var long = state.range === '7d' || state.range === '30d';
    return new Date(ms).toLocaleString(undefined, long ? { day: 'numeric', month: 'short' } : { hour: '2-digit', minute: '2-digit' });
  }
  function bucketStart(i) { return data.since + i * data.step_ms; }

  /* What a chart draws: [{name, color, values}], stacked bars for attempts. */
  function seriesFor(key) {
    var split = !!state.split;
    if (key === 'attempts' && !split) {
      var l = data.lines[0];
      if (!l) return [];
      return [
        { name: 'Finished', color: 'var(--chart-1)', values: l.attempts.map(function(n, i) { return n - l.failed[i] - l.stopped[i]; }) },
        { name: 'Stopped by the caller', color: 'var(--chart-other)', values: l.stopped },
        { name: 'Failed', color: 'var(--bad)', values: l.failed },
      ];
    }
    if (key === 'attempts') return data.lines.map(function(l) { return { name: l.name, color: colour(l.name), values: l.attempts }; });
    var pick = function(l, f) { return l.measures[key].map(function(s) { return s[f]; }); };
    if (split) return data.lines.map(function(l) { return { name: l.name, color: colour(l.name), values: pick(l, 'median') }; });
    if (!data.lines[0]) return [];
    return [
      { name: 'Median', color: 'var(--chart-1)', values: pick(data.lines[0], 'median') },
      { name: 'Slowest 5%', color: 'var(--chart-2)', values: pick(data.lines[0], 'tail') },
    ];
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

  function legend(box, series) {
    box.replaceChildren();
    series.forEach(function(s) {
      var item = el('span', 'legend-item'), sw = el('span', 'legend-swatch');
      sw.style.background = s.color;
      item.append(sw, el('span', '', s.name));
      box.append(item);
    });
  }

  function drawChart(panel) {
    var key = panel.dataset.chart, series = seriesFor(key), bars = key === 'attempts';
    var wrap = panel.querySelector('.perf-plot');
    if (!wrap) {
      wrap = el('div', 'perf-plot');
      wrap.tabIndex = 0;
      wrap.setAttribute('role', 'group');
      wrap.setAttribute('aria-label', panel.querySelector('h2').textContent + ' over time. Arrow keys read it, Enter lists the requests.');
      panel.append(wrap);
      if (bars) panel.append(el('div', 'usage-legend'));
      hover(wrap, key);
    }
    var W = Math.max(wrap.clientWidth, 200), H = 170, L = 62, R = 8, T = 8, B = 22, n = data.points;
    var svg = svgEl('svg', { width: W, height: H, 'aria-hidden': 'true' }, 'usage-chart perf-svg');
    var max = 0, any = false;
    for (var i = 0; i < n; i++) {
      var sum = 0;
      series.forEach(function(s) {
        var v = s.values[i];
        if (v === null) return;
        if (v > 0 || !bars) any = true;
        sum = bars ? sum + v : Math.max(sum, v);
      });
      max = Math.max(max, sum);
    }
    wrap.replaceChildren(svg);
    wrap.plot = null;
    if (!any) {
      wrap.append(el('div', 'usage-empty', 'Nothing measured in this period.'));
      return;
    }
    var step = niceStep(max || 1, key === 'ttft' || key === 'queue' || key === 'run');
    if (bars) step = Math.max(1, step);
    var top = Math.ceil((max || 1) / step) * step;
    var x = function(i) { return L + (W - L - R) * (i + 0.5) / n; };
    var y = function(v) { return T + (H - T - B) * (1 - v / top); };
    for (var g = 0; g <= top + step / 2; g += step) {
      svg.append(svgEl('line', { x1: L, x2: W - R, y1: y(g), y2: y(g) }, 'grid-line'));
      var t = svgEl('text', { x: L - 6, y: y(g) + 4, 'text-anchor': 'end' }, 'axis-label');
      t.textContent = g === 0 ? '0' : fmt(key, g).replace(' tok/s', '/s').replace('.0', '');
      svg.append(t);
    }
    var ticks = Math.max(2, Math.min(6, Math.floor((W - L) / 80)));
    for (var k = 0; k < ticks; k++) {
      var at = Math.floor(n * k / ticks);
      var tx = svgEl('text', { x: x(at), y: H - 6, 'text-anchor': k ? 'middle' : 'start' }, 'axis-label');
      tx.textContent = tick(bucketStart(at));
      svg.append(tx);
    }
    if (bars) {
      var bw = Math.max(1, (W - L - R) / n - 2);
      for (var b = 0; b < n; b++) {
        var base = 0;
        series.forEach(function(s) {
          if (!s.values[b]) return;
          var r = svgEl('rect', { x: x(b) - bw / 2, width: bw, y: y(base + s.values[b]), height: Math.max(1, y(base) - y(base + s.values[b])) }, 'bar');
          r.style.fill = s.color;
          svg.append(r);
          base += s.values[b];
        });
      }
    } else {
      // The tail first, so that the median is on top where they meet.
      series.slice().reverse().forEach(function(s) {
        var path = '', run = 0;
        var dot = function(i) {
          var c = svgEl('circle', { cx: x(i), cy: y(s.values[i]), r: 2.5 });
          c.style.fill = s.color;
          svg.append(c);
        };
        for (var i = 0; i <= n; i++) {
          var v = i < n ? s.values[i] : null;
          if (v === null) {
            // A point with a gap on either side has no line to show it.
            if (run === 1) dot(i - 1);
            run = 0;
            continue;
          }
          path += (run ? 'L' : 'M') + x(i).toFixed(1) + ' ' + y(v).toFixed(1);
          run++;
        }
        var line = svgEl('path', { d: path }, 'perf-line');
        line.style.stroke = s.color;
        svg.append(line);
      });
    }
    if (state.from) {
      var sel = Math.round((state.from - data.since) / data.step_ms);
      if (sel >= 0 && sel < n) svg.prepend(svgEl('rect', { x: x(sel) - (W - L - R) / n / 2, width: Math.max(3, (W - L - R) / n), y: T, height: H - T - B }, 'perf-selected'));
    }
    var cross = svgEl('line', { y1: T, y2: H - B, x1: 0, x2: 0, visibility: 'hidden' }, 'perf-cross');
    svg.append(cross);
    wrap.plot = { series: series, x: x, cross: cross, n: n, index: function(px) { return Math.max(0, Math.min(n - 1, Math.floor((px - L) / (W - L - R) * n))); } };
    if (bars) legend(panel.querySelector('.usage-legend'), state.split ? [] : series);
  }

  function hover(wrap, key) {
    var at = -1;
    function show(i, cx, cy) {
      var p = wrap.plot;
      if (!p) return;
      at = i;
      p.cross.setAttribute('x1', p.x(i));
      p.cross.setAttribute('x2', p.x(i));
      p.cross.setAttribute('visibility', 'visible');
      tip.replaceChildren(el('div', 'tip-title', when(bucketStart(i)) + ' to ' + new Date(bucketStart(i + 1)).toLocaleTimeString(undefined, { hour: '2-digit', minute: '2-digit' })));
      p.series.forEach(function(s) {
        var row = el('div', 'tip-row'), name = el('span', 'tip-name'), sw = el('span', 'tip-swatch');
        sw.style.background = s.color;
        name.append(sw, el('span', '', s.name));
        row.append(name, el('b', 'tip-val', fmt(key, s.values[i])));
        tip.append(row);
      });
      tip.style.display = 'block';
      tip.style.left = Math.max(4, Math.min(cx + 14, window.innerWidth - tip.offsetWidth - 8)) + 'px';
      tip.style.top = Math.max(4, Math.min(cy + 14, window.innerHeight - tip.offsetHeight - 8)) + 'px';
    }
    function hide() {
      at = -1;
      tip.style.display = 'none';
      if (wrap.plot) wrap.plot.cross.setAttribute('visibility', 'hidden');
    }
    function select(i) {
      if (!wrap.plot || i < 0) return;
      state.from = bucketStart(i);
      state.to = bucketStart(i + 1);
      changed(false);
      byId('pf-requests').scrollIntoView({ block: 'start' });
    }
    wrap.addEventListener('pointermove', function(e) { if (wrap.plot) show(wrap.plot.index(e.clientX - wrap.getBoundingClientRect().left), e.clientX, e.clientY); });
    wrap.addEventListener('pointerleave', hide);
    wrap.addEventListener('blur', hide);
    wrap.addEventListener('click', function(e) { if (wrap.plot) select(wrap.plot.index(e.clientX - wrap.getBoundingClientRect().left)); });
    wrap.addEventListener('keydown', function(e) {
      if (!wrap.plot) return;
      if (e.key === 'Enter') { select(at); return; }
      if (e.key === 'Escape') { hide(); return; }
      var d = e.key === 'ArrowRight' ? 1 : e.key === 'ArrowLeft' ? -1 : 0;
      if (!d) return;
      e.preventDefault();
      var i = at < 0 ? wrap.plot.n - 1 : Math.max(0, Math.min(wrap.plot.n - 1, at + d)), box = wrap.getBoundingClientRect();
      show(i, box.left + wrap.plot.x(i), box.top + 20);
      byId('live-region').textContent = tip.innerText;
    });
  }

  /* A cell is [label, text, class]. */
  function rows(table, list, cells, none) {
    var body = page.querySelector('[data-table="' + table + '"]');
    if (!body) return;
    body.replaceChildren();
    list.forEach(function(item) {
      var tr = el('tr');
      cells(item).forEach(function(c, i) {
        var td = el('td', i ? c[2] || 'num' : 'cell-name ' + (c[2] || ''));
        td.dataset.label = c[0];
        if (c[1] instanceof Node) td.append(c[1]); else td.textContent = c[1];
        tr.append(td);
      });
      body.append(tr);
    });
    if (!list.length) {
      var tr = el('tr', 'empty-row'), td = el('td', '', none);
      td.colSpan = 12;
      tr.append(td);
      body.append(tr);
    }
  }

  function summaryCells(table, label, filter) {
    return function(s) {
      var name = s.name;
      if (filter) {
        name = el('button', 'btn-link text-mono', s.name);
        name.type = 'button';
        name.title = 'Show only ' + s.name;
        name.onclick = function() { state[filter] = s.name; if (state.split === filter) state.split = ''; clearBucket(); changed(true); };
      }
      var m = s.measures, pct = s.failed / s.attempts * 100;
      return [[label, name], ['Attempts', fmtNum(s.attempts)],
        ['Failed', table === 'size' ? '–' : s.failed ? s.failed + ' (' + (pct < 1 ? '<1' : Math.round(pct)) + '%)' : '0', s.failed ? 'num bad' : 'num'],
        ['Generation', fmt('generation', m.generation.median)], ['Slowest 5%', fmt('generation', m.generation.tail)],
        ['First token', fmt('ttft', m.ttft.median)], ['Slowest 5%', fmt('ttft', m.ttft.tail)], ['Queue, slowest 5%', fmt('queue', m.queue.tail)],
        ['Prompt speed', fmt('prompt', m.prompt.median)], ['Cached', s.cached_pct === null ? '–' : Math.round(s.cached_pct) + '%']];
    };
  }

  function options(select, names, chosen) {
    if (!select) return;
    if (chosen && names.indexOf(chosen) < 0) names = names.concat(chosen);
    var want = [''].concat(names);
    // Rebuilding an open list would close it.
    if (Array.from(select.options, function(o) { return o.value; }).join('\n') !== want.join('\n')) {
      while (select.options.length > 1) select.remove(1);
      names.forEach(function(n) { select.add(new Option(n, n)); });
    }
    select.value = chosen || '';
  }

  function draw() {
    options(byId('pf-model'), data.models || [], state.model);
    options(byId('pf-client'), data.clients || [], state.client);
    var empty = !data.total.attempts;
    byId('pf-empty').hidden = !empty;
    byId('pf-body').hidden = empty;
    byId('pf-empty').textContent = data.keeps_log ? 'No requests in this period.' : 'The request log is off. Set request_log.keep_days in the router\'s config to record request timings.';
    if (empty) return;
    var notes = [];
    if (data.log_start) notes.push('The log starts at ' + when(data.log_start) + '.');
    if (data.dropped) notes.push('Charts show the busiest ' + data.lines.length + '; ' + data.dropped + ' more are in the table.');
    if (state.split) notes.push('Lines are medians.');
    if (data.router_timed > 0.01) notes.push(Math.max(1, Math.round(data.router_timed * 100)) + '% of speeds were timed by the router, because the model server did not report them.');
    byId('pf-note').textContent = notes.join(' ');
    byId('pf-attempts-hint').textContent = state.split ? 'Every attempt, however it ended.' : 'Every attempt, by how it ended.';
    legend(byId('pf-legend'), seriesFor('generation'));
    page.querySelectorAll('[data-chart]').forEach(drawChart);
    rows('model', data.by_model, summaryCells('model', 'Model', 'model'));
    rows('client', data.by_client, summaryCells('client', 'Client', 'client'));
    rows('size', data.by_size, summaryCells('size', 'Tokens'), 'No finished request reported its prompt size.');
    rows('load', data.by_load, summaryCells('load', 'Jobs'));
  }

  function fail(e) {
    byId('pf-error').textContent = 'Could not load the figures: ' + e.message;
    byId('pf-error').hidden = false;
  }
  function get(url) {
    return fetch(url).then(function(r) {
      if (!r.ok) return r.text().then(function(t) { throw new Error(t.trim() || r.status); });
      return r.json();
    });
  }

  function loadCharts() {
    var seq = ++dataSeq;
    page.classList.add('loading');
    return get('/portal/api/performance?' + query(['range', 'model', 'client', 'split'])).then(function(d) {
      if (seq !== dataSeq) return; // something else has been chosen since
      data = d;
      byId('pf-error').hidden = true;
      page.classList.remove('loading');
      draw();
    }).catch(function(e) { if (seq === dataSeq) { page.classList.remove('loading'); fail(e); } });
  }

  function loadList() {
    var seq = ++listSeq, sees = !!byId('pf-client'), keys = ['range', 'model', 'client', 'sort', 'outcome', 'from', 'to'];
    byId('pf-export').href = '/portal/api/requests?' + query(keys, { format: 'csv' });
    // On a phone each row is a block of lines.
    var limit = window.innerWidth < 700 ? 10 : 50;
    return get('/portal/api/requests?' + query(keys, { limit: limit })).then(function(d) {
      if (seq !== listSeq) return;
      rows('requests', d.requests, function(r) {
        var cells = [['Ended', when(r.at, true)], ['Model', r.model + (r.requested_as ? ' (as ' + r.requested_as + ')' : ''), 'text-mono cell-wrap']];
        if (sees) cells.push(['Client', r.client, 'cell-wrap']);
        var how = FAILED[r.outcome] || (r.outcome === 'stopped' ? 'Stopped' : 'Finished');
        if (r.status) how += ' ' + r.status;
        if (r.finish_reason === 'length') how += ', cut off';
        if (r.attempt > 1) how += ', try ' + r.attempt;
        cells.push(['User', r.user, 'cell-wrap'], ['Outcome', how, FAILED[r.outcome] ? 'bad' : ''],
          ['Queue', fmt('queue', r.queue_ms)], ['First token', r.ttft_ms ? fmt('ttft', r.ttft_ms) : '–'], ['Response', fmt('run', r.run_ms)],
          ['Prompt', fmtNum(r.prompt_tokens) + (r.cached_tokens ? ' (' + fmtNum(r.cached_tokens) + ' cached)' : '')], ['Answer', fmtNum(r.completion_tokens)],
          ['Generation', r.gen_tok_per_sec ? fmt('generation', r.gen_tok_per_sec) : '–'], ['Jobs', String(r.running)]);
        return cells;
      }, state.outcome ? 'No failed attempts in this period.' : 'Nothing to list.');
    }).catch(function(e) { if (seq === listSeq) fail(e); });
  }

  function clearBucket() { delete state.from; delete state.to; }

  // changed redraws after a choice. The charts are not affected by those that
  // concern only the list.
  function changed(charts) {
    controls();
    history.replaceState(null, '', location.pathname + '?' + query(KEYS));
    if (charts) loadCharts(); else if (data) draw();
    loadList();
  }

  function controls() {
    page.querySelectorAll('[data-range], [data-split]').forEach(function(b) {
      var on = 'range' in b.dataset ? b.dataset.range === state.range : b.dataset.split === (state.split || '');
      b.classList.toggle('active', on);
      b.setAttribute('aria-pressed', on);
    });
    byId('pf-sort').value = state.sort || 'recent';
    byId('pf-failed').checked = state.outcome === 'failed';
    byId('pf-bucket').hidden = !state.from;
    if (state.from) byId('pf-bucket').textContent = 'Only ' + when(+state.from) + ' to ' + when(+state.to) + ' ×';
  }

  page.addEventListener('click', function(e) {
    var b = e.target.closest('[data-range], [data-split]');
    if (!b) return;
    if ('range' in b.dataset) state.range = b.dataset.range; else state.split = b.dataset.split;
    clearBucket();
    changed(true);
  });
  ['model', 'client'].forEach(function(k) {
    var s = byId('pf-' + k);
    if (s) s.onchange = function() { state[k] = s.value; changed(true); };
  });
  byId('pf-sort').onchange = function() { state.sort = this.value === 'recent' ? '' : this.value; changed(false); };
  byId('pf-failed').onchange = function() { state.outcome = this.checked ? 'failed' : ''; changed(false); };
  byId('pf-bucket').onclick = function() { clearBucket(); changed(false); };

  var resizing;
  window.addEventListener('resize', function() { clearTimeout(resizing); resizing = setTimeout(function() { if (data) draw(); }, 100); });
  var refreshed = Date.now();
  setInterval(function() {
    // Not while hidden, nor while someone is reading a point. Days of requests
    // take the router a while to add up and change little, so less often then.
    if (document.hidden || tip.style.display === 'block') return;
    if (state.range.slice(-1) === 'd' && Date.now() - refreshed < 5 * 60000) return;
    refreshed = Date.now();
    loadCharts();
    if (!state.from) loadList();
  }, 30000);

  controls();
  loadCharts();
  loadList();
})();
