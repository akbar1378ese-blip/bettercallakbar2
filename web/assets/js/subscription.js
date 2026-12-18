(function () {
  'use strict';

  var root = document.getElementById('sub-root');
  if (!root) return;

  var reduceMotion = !!(window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches);

  // ---------------------------------------------------------------- locale/RTL
  function readCookie(name) {
    var parts = (document.cookie || '').split(';');
    for (var i = 0; i < parts.length; i++) {
      var kv = parts[i].trim().split('=');
      if (kv[0] === name) return decodeURIComponent(kv.slice(1).join('='));
    }
    return '';
  }
  var langCookie = readCookie('lang');
  if (langCookie) {
    var normLang = langCookie.replace(/_/g, '-');
    document.documentElement.lang = normLang;
    var primary = normLang.toLowerCase().split('-')[0];
    if (primary === 'fa' || primary === 'ar' || primary === 'he' || primary === 'iw' || primary === 'ur') {
      document.documentElement.dir = 'rtl';
    }
  }

  // ---------------------------------------------------------------- data
  function num(v) {
    var n = parseInt(v || '0', 10);
    return isNaN(n) ? 0 : n;
  }
  var data = {
    sId: root.getAttribute('data-sid') || '',
    subUrl: root.getAttribute('data-sub-url') || '',
    subJsonUrl: root.getAttribute('data-sub-json-url') || '',
    subClashUrl: root.getAttribute('data-sub-clash-url') || '',
    expireMs: num(root.getAttribute('data-expire')) * 1000,
    lastOnlineMs: num(root.getAttribute('data-last-online')),
    downloadByte: num(root.getAttribute('data-download-byte')),
    uploadByte: num(root.getAttribute('data-upload-byte')),
    totalByte: num(root.getAttribute('data-total-byte')),
    datepicker: root.getAttribute('data-datepicker') || 'gregorian',
    labelActive: root.getAttribute('data-label-active') || '',
    labelInactive: root.getAttribute('data-label-inactive') || '',
    labelUnlimited: root.getAttribute('data-label-unlimited') || '',
  };
  if (data.lastOnlineMs > 0 && data.lastOnlineMs < 10000000000) {
    data.lastOnlineMs *= 1000;
  }

  // ---------------------------------------------------------------- theme palettes
  var PALETTES = [
    { a1: '#7c3aed', a2: '#d946ef', ac: '#a78bfa', on: '#ffffff', name: 'Purple' },
    { a1: '#059669', a2: '#84cc16', ac: '#34d399', on: '#ffffff', name: 'Green' },
    { a1: '#d97706', a2: '#facc15', ac: '#fbbf24', on: '#1b1200', name: 'Gold' },
  ];
  var palIdx = 0;
  try {
    var savedPal = parseInt(localStorage.getItem('subpal'), 10);
    if (savedPal >= 0 && savedPal < PALETTES.length) palIdx = savedPal;
  } catch (e) { /* storage may be blocked */ }

  // ---------------------------------------------------------------- dates
  function formatDate(ms) {
    if (!ms || ms <= 0) return '-';
    var d = new Date(ms);
    if (isNaN(d.getTime())) return '-';
    try {
      var opts = {
        year: 'numeric', month: '2-digit', day: '2-digit',
        hour: '2-digit', minute: '2-digit', hour12: false,
      };
      if (data.datepicker === 'jalalian') {
        return new Intl.DateTimeFormat('fa-IR-u-ca-persian', opts).format(d);
      }
      var tag = document.documentElement.lang || navigator.language || 'en-US';
      return new Intl.DateTimeFormat(tag, opts).format(d);
    } catch (e) {
      return d.toLocaleString();
    }
  }

  // ---------------------------------------------------------------- status
  function computeStatus() {
    var now = Date.now();
    var expired = data.expireMs > 0 && now >= data.expireMs;
    var used = data.downloadByte + data.uploadByte;
    var over = data.totalByte > 0 && used >= data.totalByte;
    if (expired || over) return { key: 'inactive', label: data.labelInactive };
    if (data.totalByte <= 0) return { key: 'unlimited', label: data.labelUnlimited };
    return { key: 'active', label: data.labelActive };
  }

  var pill = document.getElementById('status-pill');
  var statusText = document.getElementById('status-text');
  var st = computeStatus();
  if (pill && statusText) {
    statusText.textContent = st.label;
    pill.classList.remove('is-inactive', 'is-unlimited');
    if (st.key === 'inactive') pill.classList.add('is-inactive');
    if (st.key === 'unlimited') pill.classList.add('is-unlimited');
  }

  // ---------------------------------------------------------------- expiry / last online
  var expiryDate = document.getElementById('expiry-date');
  var expirySub = document.getElementById('expiry-sub');
  var expiryStat = document.getElementById('stat-expiry');
  var expiryRing = document.getElementById('expiry-ring');
  var expiryArc = document.getElementById('expiry-arc');
  if (data.expireMs > 0) {
    if (expiryDate) expiryDate.textContent = formatDate(data.expireMs);
    var leftMs = data.expireMs - Date.now();
    var daysLeft = Math.max(0, Math.ceil(leftMs / 86400000));
    if (expirySub) expirySub.textContent = leftMs > 0 ? daysLeft + ' d' : '';
    if (expiryRing && expiryArc) {
      expiryRing.classList.add('show');
      var frac = leftMs > 0 ? Math.max(0, Math.min(1, daysLeft / 30)) : 0;
      var paintExpiry = function () {
        expiryArc.style.strokeDasharray = (frac * 100).toFixed(2) + ' 100';
      };
      if (window.requestAnimationFrame) {
        requestAnimationFrame(function () { requestAnimationFrame(paintExpiry); });
      } else {
        paintExpiry();
      }
      if (daysLeft <= 3) expiryArc.classList.add('is-danger');
    }
    if (expiryStat) {
      if (leftMs <= 0) expiryStat.classList.add('is-danger');
      else if (daysLeft <= 3) expiryStat.classList.add('is-warn');
    }
  }
  var lastOnlineEl = document.getElementById('last-online');
  if (lastOnlineEl) {
    lastOnlineEl.textContent = data.lastOnlineMs > 0 ? formatDate(data.lastOnlineMs) : '-';
  }

  // ---------------------------------------------------------------- charts
  var usedBytes = data.downloadByte + data.uploadByte;
  var unlimited = data.totalByte <= 0;
  var pct = unlimited ? 100 : Math.max(0, Math.min(100, (usedBytes / data.totalByte) * 100));
  var ringArc = document.getElementById('usage-ring');
  var pctEl = document.getElementById('usage-pct');
  var donutSvg = document.getElementById('donut-svg');
  var stop1 = document.getElementById('s1');
  var stop2 = document.getElementById('s2');

  function ringColors() {
    if (!unlimited && pct >= 90) return ['#fb7185', '#f87171'];
    if (!unlimited && pct >= 70) return ['#fbbf24', '#fb923c'];
    var p = PALETTES[palIdx];
    return [p.a1, p.a2];
  }
  function paintRingColors() {
    var c = ringColors();
    if (stop1) stop1.style.stopColor = c[0];
    if (stop2) stop2.style.stopColor = c[1];
    if (donutSvg) donutSvg.style.setProperty('--c2', c[1]);
  }
  function countUp(el, to) {
    if (reduceMotion || to <= 0) {
      el.textContent = Math.round(to) + '%';
      return;
    }
    var t0 = (window.performance && performance.now) ? performance.now() : Date.now();
    function step(now) {
      var k = Math.min(1, (now - t0) / 1200);
      var e = 1 - Math.pow(1 - k, 3);
      el.textContent = Math.round(to * e) + '%';
      if (k < 1) window.requestAnimationFrame(step);
    }
    window.requestAnimationFrame(step);
  }
  function paintCharts() {
    if (ringArc) {
      ringArc.style.strokeDasharray = (unlimited ? 100 : pct).toFixed(2) + ' 100';
    }
    if (pctEl) {
      if (unlimited) pctEl.textContent = '∞';
      else countUp(pctEl, pct);
    }
    var base = data.totalByte > 0 ? data.totalByte : Math.max(data.downloadByte, data.uploadByte, 1);
    var dlBar = document.getElementById('bar-dl');
    var ulBar = document.getElementById('bar-ul');
    if (dlBar) dlBar.style.width = Math.max(0, Math.min(100, (data.downloadByte / base) * 100)).toFixed(2) + '%';
    if (ulBar) ulBar.style.width = Math.max(0, Math.min(100, (data.uploadByte / base) * 100)).toFixed(2) + '%';
  }
  paintRingColors();
  if (window.requestAnimationFrame) {
    requestAnimationFrame(function () { requestAnimationFrame(paintCharts); });
  } else {
    paintCharts();
  }

  var remainedStat = document.getElementById('stat-remained');
  if (remainedStat && data.totalByte > 0) {
    var leftRatio = (data.totalByte - usedBytes) / data.totalByte;
    if (leftRatio <= 0) remainedStat.classList.add('is-danger');
    else if (leftRatio <= 0.15) remainedStat.classList.add('is-warn');
  }

  // ---------------------------------------------------------------- palette switcher
  var palBox = document.getElementById('pal');
  function applyPalette() {
    var p = PALETTES[palIdx];
    var s = document.documentElement.style;
    s.setProperty('--a1', p.a1);
    s.setProperty('--a2', p.a2);
    s.setProperty('--ac', p.ac);
    s.setProperty('--on', p.on);
    if (palBox) {
      var btns = palBox.querySelectorAll('button');
      for (var i = 0; i < btns.length; i++) {
        btns[i].setAttribute('aria-pressed', i === palIdx ? 'true' : 'false');
      }
    }
    paintRingColors();
  }
  if (palBox) {
    PALETTES.forEach(function (p, i) {
      var b = document.createElement('button');
      b.type = 'button';
      b.title = p.name + ' theme';
      b.setAttribute('aria-label', p.name + ' theme');
      b.style.background = 'linear-gradient(135deg,' + p.a1 + ',' + p.a2 + ')';
      b.addEventListener('click', function () {
        palIdx = i;
        try { localStorage.setItem('subpal', String(i)); } catch (e) { /* ignore */ }
        applyPalette();
      });
      palBox.appendChild(b);
    });
  }
  applyPalette();

  // ---------------------------------------------------------------- toast & copy
  var toast = document.getElementById('sub-toast');
  var toastTimer = null;
  function showToast(symbol) {
    if (!toast) return;
    toast.textContent = symbol;
    toast.classList.add('show');
    clearTimeout(toastTimer);
    toastTimer = setTimeout(function () { toast.classList.remove('show'); }, 1600);
  }

  function copyText(text) {
    if (!text) return Promise.resolve(false);
    if (navigator.clipboard && window.isSecureContext) {
      return navigator.clipboard.writeText(text).then(function () { return true; }).catch(function () {
        return legacyCopy(text);
      });
    }
    return Promise.resolve(legacyCopy(text));
  }
  function legacyCopy(text) {
    try {
      var ta = document.createElement('textarea');
      ta.value = text;
      ta.setAttribute('readonly', '');
      ta.style.position = 'fixed';
      ta.style.top = '-1000px';
      ta.style.opacity = '0';
      document.body.appendChild(ta);
      ta.select();
      ta.setSelectionRange(0, text.length);
      var ok = document.execCommand('copy');
      document.body.removeChild(ta);
      return ok;
    } catch (e) {
      return false;
    }
  }
  function handleCopy(btn, text) {
    copyText(text).then(function (ok) {
      showToast(ok ? '✓' : '✗');
      if (!ok || !btn) return;
      btn.classList.add('copied');
      setTimeout(function () { btn.classList.remove('copied'); }, 1400);
    });
  }

  // ---------------------------------------------------------------- QR codes
  function drawQR(id, value) {
    var el = document.getElementById(id);
    if (!el || !value) return;
    try {
      if (typeof QRious === 'undefined') return;
      new QRious({
        element: el,
        value: value,
        size: 352,
        level: 'M',
        background: '#ffffff',
        foreground: '#0b1020',
      });
    } catch (e) {
      /* QR failure must never break the page */
    }
  }
  drawQR('qr-main', data.subUrl);
  drawQR('qr-json', data.subJsonUrl);
  drawQR('qr-clash', data.subClashUrl);

  // ---------------------------------------------------------------- QR modal
  var qrModal = document.getElementById('qr-modal');
  var qrModalCanvas = document.getElementById('qr-modal-canvas');
  var qrModalTitle = document.getElementById('qr-modal-title');
  var qrModalClose = document.getElementById('qr-modal-close');
  function openQrModal(text, label) {
    if (!qrModal || !qrModalCanvas || !text) return;
    if (qrModalTitle) qrModalTitle.textContent = label || 'QR';
    try {
      if (typeof QRious !== 'undefined') {
        new QRious({
          element: qrModalCanvas,
          value: text,
          size: 640,
          level: 'M',
          background: '#ffffff',
          foreground: '#0b1020',
        });
      }
    } catch (e) { /* ignore */ }
    qrModal.classList.add('open');
    qrModal.setAttribute('aria-hidden', 'false');
    if (qrModalClose && qrModalClose.focus) qrModalClose.focus();
  }
  function closeQrModal() {
    if (!qrModal) return;
    qrModal.classList.remove('open');
    qrModal.setAttribute('aria-hidden', 'true');
  }
  if (qrModalClose) qrModalClose.addEventListener('click', closeQrModal);
  if (qrModal) {
    qrModal.addEventListener('click', function (ev) {
      if (ev.target === qrModal) closeQrModal();
    });
  }
  document.addEventListener('keydown', function (ev) {
    if (ev.key === 'Escape') closeQrModal();
  });

  // ---------------------------------------------------------------- link labels
  function linkName(link, idx) {
    try {
      if (link.indexOf('vmess://') === 0) {
        var json = JSON.parse(atob(link.replace('vmess://', '')));
        if (json.ps) return json.ps;
        if (json.add && json.id) return json.add;
      } else if (link.indexOf('vless://') === 0 || link.indexOf('trojan://') === 0) {
        var hashIdx = link.indexOf('#');
        if (hashIdx !== -1) return decodeURIComponent(link.substring(hashIdx + 1));
        var qIdx = link.indexOf('?');
        if (qIdx !== -1) {
          var qs = new URL('http://x/?' + link.substring(qIdx + 1, hashIdx !== -1 ? hashIdx : undefined)).searchParams;
          if (qs.get('remark')) return qs.get('remark');
          if (qs.get('email')) return qs.get('email');
        }
        var at = link.indexOf('@');
        var protSep = link.indexOf('://');
        if (at !== -1 && protSep !== -1) return link.substring(protSep + 3, at);
      } else if (link.indexOf('ss://') === 0) {
        var ssHash = link.indexOf('#');
        if (ssHash !== -1) return decodeURIComponent(link.substring(ssHash + 1));
      } else if (link.indexOf('tg://') === 0) {
        var tqs = new URL('http://x/?' + link.substring(link.indexOf('?') + 1)).searchParams;
        var host = tqs.get('server');
        return host ? 'MTProto (' + host + ')' : 'MTProto';
      } else if (link.indexOf('ssh://') === 0) {
        var sshHash = link.indexOf('#');
        if (sshHash !== -1) return decodeURIComponent(link.substring(sshHash + 1));
        var decoded = atob(link.substring('ssh://'.length));
        var sshAt = decoded.lastIndexOf('@');
        return 'SSH' + (sshAt !== -1 ? ' (' + decoded.substring(sshAt + 1) + ')' : '');
      } else if (link.indexOf('wireguard://') === 0) {
        var wgHash = link.indexOf('#');
        if (wgHash !== -1) return decodeURIComponent(link.substring(wgHash + 1));
        var wgAt = link.indexOf('@');
        var wgQ = link.indexOf('?');
        return wgAt !== -1
          ? 'WireGuard (' + link.substring(wgAt + 1, wgQ === -1 ? undefined : wgQ) + ')'
          : 'WireGuard';
      }
    } catch (e) { /* fall through */ }
    return 'Link ' + (idx + 1);
  }

  var linkCards = document.querySelectorAll('.link-card');
  var linksCount = document.getElementById('links-count');
  if (linksCount) linksCount.textContent = String(linkCards.length);
  Array.prototype.forEach.call(linkCards, function (card, idx) {
    var code = card.querySelector('.link-url');
    var link = code ? code.textContent.trim() : '';
    var nameEl = card.querySelector('[data-link-name]');
    var protoEl = card.querySelector('[data-link-proto]');
    if (nameEl) nameEl.textContent = linkName(link, idx);
    if (protoEl) {
      var sep = link.indexOf('://');
      protoEl.textContent = sep > 0 ? link.substring(0, sep) : 'LINK';
    }
  });

  // ---------------------------------------------------------------- click handling
  document.addEventListener('click', function (ev) {
    var btn = ev.target.closest ? ev.target.closest('[data-copy]') : null;
    if (btn) {
      ev.preventDefault();
      handleCopy(btn, btn.getAttribute('data-copy') || '');
      return;
    }
    var fromBtn = ev.target.closest ? ev.target.closest('[data-copy-from]') : null;
    if (fromBtn) {
      ev.preventDefault();
      var scope = fromBtn.closest('.link-card');
      var src = scope ? scope.querySelector(fromBtn.getAttribute('data-copy-from')) : null;
      handleCopy(fromBtn, src ? src.textContent.trim() : '');
      return;
    }
    var qrBtn = ev.target.closest ? ev.target.closest('[data-qr-from]') : null;
    if (qrBtn) {
      ev.preventDefault();
      var qrScope = qrBtn.closest('.link-card');
      var qrSrc = qrScope ? qrScope.querySelector(qrBtn.getAttribute('data-qr-from')) : null;
      var qrText = qrSrc ? qrSrc.textContent.trim() : '';
      var nameNode = qrScope ? qrScope.querySelector('[data-link-name]') : null;
      if (qrText) openQrModal(qrText, nameNode ? nameNode.textContent.trim() : 'QR');
      return;
    }
    var codeEl = ev.target.closest ? ev.target.closest('.link-url') : null;
    if (codeEl && codeEl.closest('.link-card')) {
      handleCopy(null, codeEl.textContent.trim());
    }
  });

  // ---------------------------------------------------------------- apps
  function openUrl(url) {
    if (!url) return;
    window.location.href = url;
  }
  function appUrl(app) {
    var sub = data.subUrl;
    var sid = data.sId || 'Subscription';
    switch (app) {
      case 'android-v2box':
      case 'ios-v2box':
        return 'v2box://install-sub?url=' + encodeURIComponent(sub) + '&name=' + encodeURIComponent(sid);
      case 'android-v2rayng':
        return 'v2rayng://install-config?url=' + encodeURIComponent(sub);
      case 'android-happ':
      case 'ios-happ':
        return 'happ://add/' + sub;
      case 'ios-shadowrocket': {
        var raw = sub + '?flag=shadowrocket';
        return 'shadowrocket://add/sub/' + btoa(raw) + '?remark=' + encodeURIComponent(sid);
      }
      case 'ios-streisand':
        return 'streisand://import/' + encodeURIComponent(sub);
      default:
        return '';
    }
  }

  Array.prototype.forEach.call(document.querySelectorAll('[data-app]'), function (btn) {
    if (btn.querySelector('.mg')) return;
    var name = (btn.textContent || '').trim();
    if (!name) return;
    var h = 0;
    for (var i = 0; i < name.length; i++) h += name.charCodeAt(i) * 7;
    h %= 360;
    var badge = document.createElement('i');
    badge.className = 'mg';
    badge.setAttribute('aria-hidden', 'true');
    badge.textContent = name.charAt(0).toUpperCase();
    badge.style.background = 'linear-gradient(135deg,hsl(' + h + ',70%,52%),hsl(' + ((h + 40) % 360) + ',70%,36%))';
    btn.insertBefore(badge, btn.firstChild);
  });

  document.addEventListener('click', function (ev) {
    var btn = ev.target.closest ? ev.target.closest('[data-app]') : null;
    if (!btn) return;
    ev.preventDefault();
    var app = btn.getAttribute('data-app');
    if (app === 'copy') {
      handleCopy(btn, data.subUrl);
      return;
    }
    var url = appUrl(app);
    if (url) openUrl(url);
  });

  // ---------------------------------------------------------------- matrix background
  (function matrix() {
    var canvas = document.getElementById('bg-matrix');
    if (!canvas) return;
    if (reduceMotion) {
      canvas.style.display = 'none';
      Array.prototype.forEach.call(document.querySelectorAll('animateTransform'), function (el) {
        if (el.remove) el.remove();
      });
      return;
    }
    var ctx = canvas.getContext && canvas.getContext('2d');
    if (!ctx) return;
    var glyphs = 'アイウエオカキクケコサシスセソタチツテトナニヌネノハヒフヘホマミムメモヤユヨラリルレロワン0123456789ABCDEF<>/{}[]=+*#$%&;:';
    var fontSize = 16;
    var cols = 0;
    var drops = [];
    var speeds = [];
    function resize() {
      canvas.width = Math.max(1, window.innerWidth);
      canvas.height = Math.max(1, window.innerHeight);
      cols = Math.ceil(canvas.width / fontSize);
      drops = new Array(cols);
      speeds = new Array(cols);
      for (var i = 0; i < cols; i++) {
        drops[i] = -Math.random() * (canvas.height / fontSize);
        speeds[i] = 0.5 + Math.random() * 0.9;
      }
    }
    resize();
    var resizeTimer = null;
    window.addEventListener('resize', function () {
      clearTimeout(resizeTimer);
      resizeTimer = setTimeout(resize, 250);
    });
    var last = 0;
    function frame(ts) {
      window.requestAnimationFrame(frame);
      if (document.hidden || ts - last < 55) return;
      last = ts;
      ctx.globalCompositeOperation = 'destination-out';
      ctx.fillStyle = 'rgba(0,0,0,0.1)';
      ctx.fillRect(0, 0, canvas.width, canvas.height);
      ctx.globalCompositeOperation = 'source-over';
      ctx.font = fontSize + 'px monospace';
      for (var i = 0; i < cols; i++) {
        var py = Math.floor(drops[i]) * fontSize;
        if (py > 0) {
          ctx.fillStyle = 'rgba(34,197,94,0.72)';
          ctx.fillText(glyphs.charAt((Math.random() * glyphs.length) | 0), i * fontSize, py - fontSize);
          ctx.fillStyle = 'rgba(220,252,231,0.86)';
          ctx.fillText(glyphs.charAt((Math.random() * glyphs.length) | 0), i * fontSize, py);
        }
        if (py > canvas.height && Math.random() > 0.97) {
          drops[i] = 0;
          speeds[i] = 0.5 + Math.random() * 0.9;
        }
        drops[i] += speeds[i];
      }
    }
    window.requestAnimationFrame(frame);
  })();
})();
