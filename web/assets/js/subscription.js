(function () {
  'use strict';

  var root = document.getElementById('sub-root');
  if (!root) return;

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

  var expiryDate = document.getElementById('expiry-date');
  var expirySub = document.getElementById('expiry-sub');
  var expiryStat = document.getElementById('stat-expiry');
  if (data.expireMs > 0) {
    if (expiryDate) expiryDate.textContent = formatDate(data.expireMs);
    var leftMs = data.expireMs - Date.now();
    if (expirySub && leftMs > 0) {
      expirySub.textContent = Math.ceil(leftMs / 86400000) + ' d';
    }
    if (expiryStat && leftMs <= 0) expiryStat.classList.add('is-danger');
  }
  var lastOnlineEl = document.getElementById('last-online');
  if (lastOnlineEl) {
    lastOnlineEl.textContent = data.lastOnlineMs > 0 ? formatDate(data.lastOnlineMs) : '-';
  }

  // ---------------------------------------------------------------- charts
  var used = data.downloadByte + data.uploadByte;
  var pct = 0;
  if (data.totalByte > 0) {
    pct = Math.max(0, Math.min(100, (used / data.totalByte) * 100));
  } else {
    pct = 100; // unlimited: full illuminated ring
  }
  var ring = document.getElementById('usage-ring');
  var pctEl = document.getElementById('usage-pct');
  function paintCharts() {
    if (ring) {
      ring.style.strokeDasharray = (data.totalByte > 0 ? pct : 100).toFixed(2) + ' 100';
      if (data.totalByte <= 0) ring.style.opacity = '0.95';
    }
    if (pctEl) pctEl.textContent = data.totalByte > 0 ? Math.round(pct) + '%' : '∞';

    var base = data.totalByte > 0 ? data.totalByte : Math.max(data.downloadByte, data.uploadByte, 1);
    var dlBar = document.getElementById('bar-dl');
    var ulBar = document.getElementById('bar-ul');
    if (dlBar) dlBar.style.width = Math.max(0, Math.min(100, (data.downloadByte / base) * 100)).toFixed(2) + '%';
    if (ulBar) ulBar.style.width = Math.max(0, Math.min(100, (data.uploadByte / base) * 100)).toFixed(2) + '%';
  }
  if (window.requestAnimationFrame) {
    requestAnimationFrame(function () { requestAnimationFrame(paintCharts); });
  } else {
    paintCharts();
  }

  var remainedStat = document.getElementById('stat-remained');
  if (remainedStat && data.totalByte > 0) {
    var leftRatio = (data.totalByte - used) / data.totalByte;
    if (leftRatio <= 0) remainedStat.classList.add('is-danger');
    else if (leftRatio <= 0.15) remainedStat.classList.add('is-warn');
  }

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
    var codeEl = ev.target.closest ? ev.target.closest('.link-url') : null;
    if (codeEl && codeEl.closest('.link-card')) {
      handleCopy(null, codeEl.textContent.trim());
    }
  });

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
        background: '#071318',
        foreground: '#d9ffef',
      });
    } catch (e) {
      /* QR failure must never break the page */
    }
  }
  drawQR('qr-main', data.subUrl);
  drawQR('qr-json', data.subJsonUrl);
  drawQR('qr-clash', data.subClashUrl);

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
    var ctx = canvas.getContext('2d');
    if (!ctx) return;
    var reduceMotion = window.matchMedia && window.matchMedia('(prefers-reduced-motion: reduce)').matches;
    var glyphs = '01アイウエオカキクケコサシスセソタチツテトナニヌネノハヒフヘホマミムメモヤユヨラリルレロワン';
    var fontSize = 14;
    var cols = 0;
    var drops = [];
    function resize() {
      canvas.width = Math.max(1, window.innerWidth);
      canvas.height = Math.max(1, window.innerHeight);
      cols = Math.ceil(canvas.width / fontSize);
      drops = new Array(cols);
      for (var i = 0; i < cols; i++) {
        drops[i] = Math.floor(Math.random() * (canvas.height / fontSize));
      }
      ctx.fillStyle = 'rgba(4, 7, 10, 0.9)';
      ctx.fillRect(0, 0, canvas.width, canvas.height);
    }
    function draw() {
      ctx.fillStyle = 'rgba(4, 7, 10, 0.12)';
      ctx.fillRect(0, 0, canvas.width, canvas.height);
      ctx.font = fontSize + 'px monospace';
      for (var i = 0; i < cols; i++) {
        var ch = glyphs.charAt(Math.floor(Math.random() * glyphs.length));
        ctx.fillStyle = Math.random() > 0.86 ? 'rgba(170, 240, 255, 0.75)' : 'rgba(53, 245, 168, 0.42)';
        ctx.fillText(ch, i * fontSize, drops[i] * fontSize);
        if (drops[i] * fontSize > canvas.height && Math.random() > 0.975) {
          drops[i] = 0;
        }
        drops[i]++;
      }
    }
    resize();
    if (reduceMotion) {
      for (var k = 0; k < 900; k++) draw();
      window.addEventListener('resize', function () {
        resize();
        for (var j = 0; j < 900; j++) draw();
      });
      return;
    }
    var last = 0;
    var frame = function (ts) {
      if (!document.hidden && ts - last > 45) {
        draw();
        last = ts;
      }
      window.requestAnimationFrame(frame);
    };
    window.requestAnimationFrame(frame);
    window.addEventListener('resize', resize);
  })();
})();
