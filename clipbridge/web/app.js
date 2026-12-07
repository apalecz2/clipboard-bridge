/* clipbridge frontend: one socket, one textarea, a few files. */
(function () {
  'use strict';

  var $ = function (id) { return document.getElementById(id); };

  var el = {
    login: $('login'),
    loginForm: $('login-form'),
    loginPassword: $('login-password'),
    loginSubmit: $('login-submit'),
    loginError: $('login-error'),
    app: $('app'),
    conn: $('conn'),
    connLabel: $('conn-label'),
    text: $('text'),
    textMeta: $('text-meta'),
    sync: $('sync-state'),
    copy: $('copy'),
    clear: $('clear'),
    files: $('files'),
    filesEmpty: $('files-empty'),
    filesMeta: $('files-meta'),
    pick: $('pick'),
    fileInput: $('file-input'),
    history: $('history'),
    historyEmpty: $('history-empty'),
    historyMeta: $('history-meta'),
    logout: $('logout'),
    dropVeil: $('drop-veil'),
    qrOpen: $('qr-open'),
    qrVeil: $('qr-veil'),
    qrCode: $('qr-code'),
    qrUrl: $('qr-url'),
    qrClose: $('qr-close'),
    toasts: $('toasts')
  };

  // clientId is generated per tab and attached to everything this client
  // sends. When a broadcast comes back carrying it, the frame is ignored --
  // without that the textarea is overwritten mid-keystroke by the echo of
  // what was just typed.
  var clientId = (crypto.randomUUID ? crypto.randomUUID() : String(Math.random()).slice(2));

  var state = {
    ws: null,
    lastSeq: 0,
    backoff: 1000,
    retryTimer: null,
    pingTimer: null,
    sendTimer: null,
    files: new Map(),
    history: [],
    historyCap: 20,
    current: { content: '', createdAt: new Date().toISOString() },
    dragDepth: 0,
    stopped: false
  };

  var DEBOUNCE_MS = 200;
  var PING_MS = 30000;
  var BACKOFF_MAX = 30000;

  /* --- helpers ------------------------------------------------------------- */

  function humanBytes(n) {
    if (n < 1024) return n + ' B';
    var units = ['KiB', 'MiB', 'GiB'];
    var i = -1;
    do { n /= 1024; i++; } while (n >= 1024 && i < units.length - 1);
    return n.toFixed(n < 10 ? 1 : 0) + ' ' + units[i];
  }

  function duration(ms) {
    if (ms <= 0) return 'expired';
    var s = Math.floor(ms / 1000);
    var m = Math.floor(s / 60);
    if (m >= 60) return Math.floor(m / 60) + 'h ' + (m % 60) + 'm';
    if (m > 0) return m + 'm ' + String(s % 60).padStart(2, '0') + 's';
    return s + 's';
  }

  function ago(iso) {
    var ms = Date.now() - new Date(iso).getTime();
    if (ms < 60000) return Math.max(0, Math.floor(ms / 1000)) + 's ago';
    if (ms < 3600000) return Math.floor(ms / 60000) + 'm ago';
    return Math.floor(ms / 3600000) + 'h ago';
  }

  function toast(message, kind, sticky) {
    var node = document.createElement('div');
    node.className = 'toast' + (kind ? ' ' + kind : '');
    node.textContent = message;
    el.toasts.appendChild(node);
    if (!sticky) {
      setTimeout(function () { node.remove(); }, 4200);
      return null;
    }
    return node;
  }

  function errorMessage(payloadText, fallback) {
    try {
      var parsed = JSON.parse(payloadText);
      if (parsed && parsed.error) return parsed.error;
    } catch (e) { /* not JSON, use the fallback */ }
    return fallback;
  }

  /* --- auth ---------------------------------------------------------------- */

  function showGate() {
    state.stopped = true;
    closeSocket();
    el.app.hidden = true;
    el.login.hidden = false;
    el.loginPassword.focus();
  }

  function showApp() {
    state.stopped = false;
    el.login.hidden = true;
    el.app.hidden = false;
    connect();
  }

  function probe() {
    fetch('/api/auth/me', { credentials: 'same-origin' }).then(function (res) {
      if (!res.ok) { showGate(); return; }
      return res.json().then(function (me) {
        // With REQUIRE_LOGIN=false there is no session to end.
        el.logout.hidden = me && me.loginRequired === false;
      }, function () { /* older server: keep the button */ }).then(showApp);
    }).catch(function () { showGate(); });
  }

  el.loginForm.addEventListener('submit', function (ev) {
    ev.preventDefault();
    el.loginError.hidden = true;
    el.loginSubmit.disabled = true;
    fetch('/api/auth/login', {
      method: 'POST',
      credentials: 'same-origin',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ password: el.loginPassword.value })
    }).then(function (res) {
      return res.text().then(function (body) { return { ok: res.ok, body: body }; });
    }).then(function (r) {
      el.loginSubmit.disabled = false;
      if (!r.ok) {
        el.loginError.textContent = errorMessage(r.body, 'Could not sign in');
        el.loginError.hidden = false;
        return;
      }
      el.loginPassword.value = '';
      state.lastSeq = 0;
      showApp();
    }).catch(function () {
      el.loginSubmit.disabled = false;
      el.loginError.textContent = 'Network error';
      el.loginError.hidden = false;
    });
  });

  el.logout.addEventListener('click', function () {
    fetch('/api/auth/logout', { method: 'POST', credentials: 'same-origin' })
      .then(function () { showGate(); })
      .catch(function () { showGate(); });
  });

  /* --- socket -------------------------------------------------------------- */

  function setConn(stateName, label) {
    el.conn.dataset.state = stateName;
    el.connLabel.textContent = label;
  }

  function closeSocket() {
    if (state.pingTimer) { clearInterval(state.pingTimer); state.pingTimer = null; }
    if (state.retryTimer) { clearTimeout(state.retryTimer); state.retryTimer = null; }
    if (state.ws) {
      state.ws.onclose = null;
      state.ws.onerror = null;
      state.ws.onmessage = null;
      state.ws.onopen = null;
      try { state.ws.close(); } catch (e) { /* already gone */ }
      state.ws = null;
    }
  }

  function connect() {
    if (state.stopped) return;
    if (state.ws && (state.ws.readyState === WebSocket.OPEN || state.ws.readyState === WebSocket.CONNECTING)) return;

    setConn('connecting', 'connecting');
    var proto = location.protocol === 'https:' ? 'wss:' : 'ws:';
    var ws;
    try {
      ws = new WebSocket(proto + '//' + location.host + '/ws');
    } catch (e) {
      scheduleRetry();
      return;
    }
    state.ws = ws;

    ws.onopen = function () {
      state.backoff = 1000;
      setConn('open', 'connected');
      state.pingTimer = setInterval(function () {
        send({ type: 'ping', clientId: clientId, seq: 0 });
      }, PING_MS);
    };

    ws.onmessage = function (ev) {
      var frame;
      try { frame = JSON.parse(ev.data); } catch (e) { return; }
      handleFrame(frame);
    };

    ws.onclose = function () {
      if (state.pingTimer) { clearInterval(state.pingTimer); state.pingTimer = null; }
      state.ws = null;
      setConn('closed', 'offline');
      // A socket refused because the session expired must not become an
      // infinite reconnect loop against a 401.
      fetch('/api/auth/me', { credentials: 'same-origin' }).then(function (res) {
        if (!res.ok) { showGate(); return; }
        scheduleRetry();
      }).catch(scheduleRetry);
    };

    ws.onerror = function () { /* onclose follows and handles it */ };
  }

  function scheduleRetry() {
    if (state.stopped || state.retryTimer) return;
    var wait = state.backoff + Math.floor(Math.random() * 400);
    state.retryTimer = setTimeout(function () {
      state.retryTimer = null;
      connect();
    }, wait);
    state.backoff = Math.min(state.backoff * 2, BACKOFF_MAX);
  }

  function send(frame) {
    if (!state.ws || state.ws.readyState !== WebSocket.OPEN) return false;
    state.ws.send(JSON.stringify(frame));
    return true;
  }

  // A laptop that slept has a socket that is dead but not yet closed; retry as
  // soon as the tab is looked at again rather than waiting out the backoff.
  document.addEventListener('visibilitychange', function () {
    if (document.visibilityState !== 'visible' || state.stopped) return;
    if (!state.ws || state.ws.readyState > WebSocket.OPEN) {
      state.backoff = 1000;
      if (state.retryTimer) { clearTimeout(state.retryTimer); state.retryTimer = null; }
      connect();
    }
  });
  window.addEventListener('online', function () {
    if (state.stopped) return;
    state.backoff = 1000;
    connect();
  });

  /* --- frames -------------------------------------------------------------- */

  function handleFrame(frame) {
    if (!frame || typeof frame.type !== 'string') return;

    if (frame.type === 'pong') return;

    if (frame.type === 'ack') {
      state.lastSeq = Math.max(state.lastSeq, frame.seq || 0);
      setSync('synced');
      return;
    }

    if (frame.type === 'error') {
      toast((frame.payload && frame.payload.message) || 'server error', 'err');
      setSync('idle');
      return;
    }

    // Frames this client caused are echoes; applying them would clobber the
    // caret. Stale frames after a reconnect are dropped by sequence number.
    if (frame.clientId && frame.clientId === clientId) return;
    if (frame.type !== 'snapshot' && frame.seq && frame.seq <= state.lastSeq) return;
    if (frame.seq) state.lastSeq = frame.seq;

    switch (frame.type) {
      case 'snapshot':
        applySnapshot(frame.payload || {});
        break;
      case 'text':
        applyText((frame.payload && frame.payload.content) || '');
        break;
      case 'file':
        if (frame.payload) {
          state.files.set(frame.payload.id, frame.payload);
          renderFiles();
        }
        break;
      case 'expire':
        if (frame.payload) expireFile(frame.payload.id);
        break;
    }
  }

  function applySnapshot(snap) {
    state.lastSeq = snap.seq || 0;
    // The server's ring is authoritative; the local mirror is only there to
    // keep the strip current between snapshots.
    state.history = (snap.history || []).slice();
    state.historyCap = Math.max(state.historyCap, state.history.length);
    state.current = { content: snap.text || '', createdAt: new Date().toISOString() };
    applyText(snap.text || '', true);
    state.files.clear();
    (snap.files || []).forEach(function (f) { state.files.set(f.id, f); });
    renderFiles();
    renderHistory();
  }

  // commitText mirrors the server's ring rule: the value being replaced is
  // pushed onto the history, newest last, and nothing is pushed for a no-op.
  function commitText(content) {
    if (content === state.current.content) return;
    if (state.current.content !== '') {
      state.history.push({
        content: state.current.content,
        seq: state.lastSeq,
        createdAt: state.current.createdAt
      });
      if (state.history.length > state.historyCap) {
        state.history = state.history.slice(state.history.length - state.historyCap);
      }
    }
    state.current = { content: content, createdAt: new Date().toISOString() };
    renderHistory();
  }

  function applyText(content, skipCommit) {
    if (!skipCommit) commitText(content);
    if (el.text.value === content) return;
    // Keep the caret where it was if the edit was ahead of it, so a remote
    // update while typing is survivable.
    var start = el.text.selectionStart;
    var end = el.text.selectionEnd;
    var atEnd = start === el.text.value.length && end === start;
    el.text.value = content;
    if (document.activeElement === el.text) {
      if (atEnd) {
        el.text.selectionStart = el.text.selectionEnd = content.length;
      } else {
        var pos = Math.min(start, content.length);
        var pos2 = Math.min(end, content.length);
        el.text.selectionStart = pos;
        el.text.selectionEnd = pos2;
      }
    }
    updateTextMeta();
  }

  /* --- text ---------------------------------------------------------------- */

  function setSync(kind) {
    el.sync.dataset.state = kind === 'idle' ? 'idle' : kind;
    el.sync.textContent = kind === 'pending' ? 'syncing' : (kind === 'synced' ? 'synced' : '');
  }

  function updateTextMeta() {
    var n = el.text.value.length;
    el.textMeta.textContent = n === 1 ? '1 char' : n.toLocaleString() + ' chars';
  }

  function queueSend() {
    setSync('pending');
    updateTextMeta();
    if (state.sendTimer) clearTimeout(state.sendTimer);
    state.sendTimer = setTimeout(function () {
      state.sendTimer = null;
      commitText(el.text.value);
      var ok = send({
        type: 'text',
        clientId: clientId,
        seq: 0,
        payload: { content: el.text.value }
      });
      if (!ok) setSync('idle');
    }, DEBOUNCE_MS);
  }

  el.text.addEventListener('input', queueSend);

  el.copy.addEventListener('click', function () {
    var value = el.text.value;
    if (!value) { toast('Nothing to copy', 'warn'); return; }
    writeClipboard(value).then(function () {
      toast('Copied', 'ok');
    }).catch(function () {
      el.text.select();
      toast('Press Ctrl+C to copy', 'warn');
    });
  });

  el.clear.addEventListener('click', function () {
    el.text.value = '';
    queueSend();
    el.text.focus();
  });

  function writeClipboard(value) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      return navigator.clipboard.writeText(value);
    }
    return Promise.reject(new Error('clipboard unavailable'));
  }

  /* --- files --------------------------------------------------------------- */

  function renderFiles() {
    var list = Array.from(state.files.values()).sort(function (a, b) {
      return new Date(a.createdAt) - new Date(b.createdAt);
    });

    el.files.replaceChildren();
    list.forEach(function (f) { el.files.appendChild(fileNode(f)); });

    el.filesEmpty.hidden = list.length > 0;
    var total = list.reduce(function (sum, f) { return sum + (f.size || 0); }, 0);
    el.filesMeta.textContent = list.length ? list.length + ' · ' + humanBytes(total) : '';
    tick();
  }

  function fileNode(f) {
    var li = document.createElement('li');
    li.className = 'file';
    li.dataset.id = f.id;

    var top = document.createElement('div');
    top.className = 'file-top';

    var link = document.createElement('a');
    link.className = 'file-name';
    link.href = '/api/file/' + encodeURIComponent(f.id);
    link.textContent = f.name;
    link.title = f.name;
    link.setAttribute('download', f.name);
    top.appendChild(link);

    var size = document.createElement('span');
    size.className = 'file-size';
    size.textContent = humanBytes(f.size || 0);
    top.appendChild(size);

    var bar = document.createElement('div');
    bar.className = 'file-bar';
    var fill = document.createElement('div');
    fill.className = 'file-fill';
    bar.appendChild(fill);

    var foot = document.createElement('div');
    foot.className = 'file-foot';
    var left = document.createElement('span');
    left.className = 'file-left';
    foot.appendChild(left);

    var copyBtn = document.createElement('button');
    copyBtn.type = 'button';
    copyBtn.className = 'file-copy';
    copyBtn.textContent = 'copy link';
    copyBtn.addEventListener('click', function () {
      writeClipboard(location.origin + '/api/file/' + encodeURIComponent(f.id))
        .then(function () { toast('Link copied', 'ok'); })
        .catch(function () { toast('Could not copy link', 'err'); });
    });
    foot.appendChild(copyBtn);

    li.append(top, bar, foot);
    return li;
  }

  function expireFile(id) {
    var f = state.files.get(id);
    state.files.delete(id);
    var node = el.files.querySelector('[data-id="' + CSS.escape(id) + '"]');
    if (node) {
      node.classList.add('dead');
      var left = node.querySelector('.file-left');
      if (left) left.textContent = 'expired';
      // Leave it visible for a moment so a greyed-out link is the last thing
      // seen, rather than a row vanishing under the cursor.
      setTimeout(function () { node.remove(); renderFiles(); }, 4000);
    } else if (f) {
      renderFiles();
    }
  }

  // tick refreshes every countdown once a second.
  function tick() {
    var now = Date.now();
    state.files.forEach(function (f) {
      var node = el.files.querySelector('[data-id="' + CSS.escape(f.id) + '"]');
      if (!node || node.classList.contains('dead')) return;

      var created = new Date(f.createdAt).getTime();
      var expires = new Date(f.expiresAt).getTime();
      var span = Math.max(1, expires - created);
      var remaining = expires - now;
      var pct = Math.max(0, Math.min(100, (remaining / span) * 100));

      var fill = node.querySelector('.file-fill');
      if (fill) fill.style.width = pct.toFixed(1) + '%';
      var left = node.querySelector('.file-left');
      if (left) left.textContent = remaining > 0 ? duration(remaining) + ' left' : 'expiring';
      node.classList.toggle('expiring', remaining > 0 && remaining < 60000);
      if (remaining <= 0) node.classList.add('dead');
    });
  }
  setInterval(tick, 1000);

  /* --- history ------------------------------------------------------------- */

  function renderHistory() {
    var items = state.history.slice().reverse();
    el.history.replaceChildren();

    items.forEach(function (entry) {
      var li = document.createElement('li');
      li.className = 'history-item';

      var btn = document.createElement('button');
      btn.type = 'button';
      btn.className = 'history-btn';
      btn.title = 'Restore this value';

      var text = document.createElement('span');
      text.className = 'history-text';
      text.textContent = entry.content.replace(/\s+/g, ' ').trim() || '(blank)';

      var age = document.createElement('span');
      age.className = 'history-age';
      age.textContent = ago(entry.createdAt);

      btn.append(text, age);
      btn.addEventListener('click', function () {
        el.text.value = entry.content;
        queueSend();
        el.text.focus();
        toast('Restored', 'ok');
      });

      li.appendChild(btn);
      el.history.appendChild(li);
    });

    el.historyEmpty.hidden = items.length > 0;
    el.historyMeta.textContent = items.length ? String(items.length) : '';
  }

  /* --- upload -------------------------------------------------------------- */

  function upload(file) {
    return new Promise(function (resolve) {
      var fd = new FormData();
      fd.append('file', file, file.name || 'clipboard-file');

      var note = toast('Uploading ' + (file.name || 'file') + '…', null, true);
      var xhr = new XMLHttpRequest();
      xhr.open('POST', '/api/upload');
      xhr.withCredentials = true;

      xhr.upload.addEventListener('progress', function (ev) {
        if (!note || !ev.lengthComputable) return;
        var pct = Math.round((ev.loaded / ev.total) * 100);
        note.textContent = 'Uploading ' + (file.name || 'file') + ' — ' + pct + '%';
      });

      xhr.addEventListener('load', function () {
        if (note) note.remove();
        if (xhr.status === 401) { showGate(); resolve(false); return; }
        if (xhr.status < 200 || xhr.status >= 300) {
          toast(errorMessage(xhr.responseText, 'Upload failed (' + xhr.status + ')'), 'err');
          resolve(false);
          return;
        }
        try {
          var meta = JSON.parse(xhr.responseText);
          state.files.set(meta.id, meta);
          renderFiles();
        } catch (e) { /* the broadcast will carry it anyway */ }
        toast('Shared ' + (file.name || 'file'), 'ok');
        resolve(true);
      });

      xhr.addEventListener('error', function () {
        if (note) note.remove();
        toast('Upload failed', 'err');
        resolve(false);
      });

      xhr.send(fd);
    });
  }

  // Sequential: two large uploads racing each other into the total cap means
  // one of them fails for no good reason.
  function uploadAll(files) {
    var queue = Array.prototype.slice.call(files);
    return queue.reduce(function (chain, file) {
      return chain.then(function () { return upload(file); });
    }, Promise.resolve());
  }

  el.pick.addEventListener('click', function () { el.fileInput.click(); });
  el.fileInput.addEventListener('change', function () {
    if (el.fileInput.files.length) uploadAll(el.fileInput.files);
    el.fileInput.value = '';
  });

  // A screenshot pasted with Ctrl+V arrives as a real File, so it uploads with
  // no file picker at all. This is the highest-value interaction in the app.
  document.addEventListener('paste', function (ev) {
    if (el.login.hidden === false) return;
    var data = ev.clipboardData;
    if (!data) return;
    var files = Array.prototype.filter.call(data.files || [], function (f) { return f && f.size > 0; });
    if (!files.length) return;
    ev.preventDefault();
    uploadAll(files);
  });

  ['dragenter', 'dragover'].forEach(function (name) {
    document.addEventListener(name, function (ev) {
      if (!ev.dataTransfer || Array.prototype.indexOf.call(ev.dataTransfer.types, 'Files') < 0) return;
      ev.preventDefault();
      if (name === 'dragenter') state.dragDepth++;
      el.dropVeil.hidden = false;
    });
  });

  document.addEventListener('dragleave', function () {
    state.dragDepth = Math.max(0, state.dragDepth - 1);
    if (state.dragDepth === 0) el.dropVeil.hidden = true;
  });

  document.addEventListener('drop', function (ev) {
    if (!ev.dataTransfer || !ev.dataTransfer.files.length) return;
    ev.preventDefault();
    state.dragDepth = 0;
    el.dropVeil.hidden = true;
    uploadAll(ev.dataTransfer.files);
  });

  /* --- QR ------------------------------------------------------------------ */

  el.qrOpen.addEventListener('click', function () {
    var url = location.origin + '/';
    el.qrCode.replaceChildren();
    var svg = window.QR && window.QR.svg(url);
    if (svg) {
      el.qrCode.appendChild(svg);
    } else {
      var fallback = document.createElement('p');
      fallback.textContent = 'URL too long to encode';
      el.qrCode.appendChild(fallback);
    }
    el.qrUrl.textContent = url;
    el.qrVeil.hidden = false;
  });

  function closeQR() { el.qrVeil.hidden = true; }
  el.qrClose.addEventListener('click', closeQR);
  el.qrVeil.addEventListener('click', function (ev) { if (ev.target === el.qrVeil) closeQR(); });
  document.addEventListener('keydown', function (ev) {
    if (ev.key === 'Escape' && !el.qrVeil.hidden) closeQR();
  });

  /* --- go ------------------------------------------------------------------ */

  setSync('idle');
  updateTextMeta();
  probe();
})();
