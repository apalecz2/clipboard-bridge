/*
 * Minimal QR encoder: byte mode, error correction level L, versions 1-10
 * (up to 271 bytes, which is far more than any URL this service is reached by).
 *
 * It exists so a new device can join by pointing a camera at the screen instead
 * of typing a hostname, without a build step or a CDN script that the page's
 * content security policy would refuse to load anyway.
 */
(function (global) {
  'use strict';

  /* --- GF(256) arithmetic, primitive polynomial 0x11d --------------------- */

  var EXP = new Uint8Array(512);
  var LOG = new Uint8Array(256);
  (function () {
    var x = 1;
    for (var i = 0; i < 255; i++) {
      EXP[i] = x;
      LOG[x] = i;
      x <<= 1;
      if (x & 0x100) x ^= 0x11d;
    }
    for (var j = 255; j < 512; j++) EXP[j] = EXP[j - 255];
  })();

  function mul(a, b) {
    return (a === 0 || b === 0) ? 0 : EXP[LOG[a] + LOG[b]];
  }

  // Generator polynomial for n error correction codewords, highest degree first.
  function genPoly(n) {
    var g = [1];
    for (var i = 0; i < n; i++) {
      var ng = new Array(g.length + 1);
      for (var k = 0; k < ng.length; k++) ng[k] = 0;
      for (var j = 0; j < g.length; j++) {
        ng[j] ^= g[j];
        ng[j + 1] ^= mul(g[j], EXP[i]);
      }
      g = ng;
    }
    return g;
  }

  function remainder(data, n) {
    var g = genPoly(n);
    var res = new Array(data.length + n);
    for (var i = 0; i < res.length; i++) res[i] = i < data.length ? data[i] : 0;
    for (var d = 0; d < data.length; d++) {
      var c = res[d];
      if (c === 0) continue;
      for (var j = 0; j < g.length; j++) res[d + j] ^= mul(g[j], c);
    }
    return res.slice(data.length);
  }

  /* --- version tables (level L) ------------------------------------------- */

  // version: [ec codewords per block, [[block count, data codewords], ...]]
  var BLOCKS = {
    1: [7, [[1, 19]]],
    2: [10, [[1, 34]]],
    3: [15, [[1, 55]]],
    4: [20, [[1, 80]]],
    5: [26, [[1, 108]]],
    6: [18, [[2, 68]]],
    7: [20, [[2, 78]]],
    8: [24, [[2, 97]]],
    9: [30, [[2, 116]]],
    10: [18, [[2, 68], [2, 69]]]
  };

  var ALIGN = {
    1: [], 2: [6, 18], 3: [6, 22], 4: [6, 26], 5: [6, 30],
    6: [6, 34], 7: [6, 22, 38], 8: [6, 24, 42], 9: [6, 26, 46], 10: [6, 28, 50]
  };

  function dataCodewords(version) {
    var total = 0;
    BLOCKS[version][1].forEach(function (g) { total += g[0] * g[1]; });
    return total;
  }

  function capacity(version) {
    var header = 4 + (version < 10 ? 8 : 16);
    return Math.floor((dataCodewords(version) * 8 - header) / 8);
  }

  function bit(x, i) { return (x >>> i) & 1; }

  /* --- bitstream ----------------------------------------------------------- */

  function encodeData(bytes, version) {
    var total = dataCodewords(version);
    var bits = [];
    function push(value, n) {
      for (var i = n - 1; i >= 0; i--) bits.push(bit(value, i));
    }

    push(0x4, 4);                                   // byte mode
    push(bytes.length, version < 10 ? 8 : 16);      // character count
    for (var i = 0; i < bytes.length; i++) push(bytes[i], 8);

    var cap = total * 8;
    for (var t = 0; t < 4 && bits.length < cap; t++) bits.push(0);
    while (bits.length % 8 !== 0) bits.push(0);

    var words = [];
    for (var b = 0; b < bits.length; b += 8) {
      var v = 0;
      for (var k = 0; k < 8; k++) v = (v << 1) | bits[b + k];
      words.push(v);
    }

    var pad = [0xec, 0x11];
    var p = 0;
    while (words.length < total) words.push(pad[p++ % 2]);
    return words;
  }

  function interleave(words, version) {
    var ecLen = BLOCKS[version][0];
    var blocks = [];
    var off = 0;
    BLOCKS[version][1].forEach(function (g) {
      for (var i = 0; i < g[0]; i++) {
        var d = words.slice(off, off + g[1]);
        off += g[1];
        blocks.push({ data: d, ec: remainder(d, ecLen) });
      }
    });

    var out = [];
    var longest = 0;
    blocks.forEach(function (b) { longest = Math.max(longest, b.data.length); });
    for (var i = 0; i < longest; i++) {
      for (var j = 0; j < blocks.length; j++) {
        if (i < blocks[j].data.length) out.push(blocks[j].data[i]);
      }
    }
    for (var e = 0; e < ecLen; e++) {
      for (var k = 0; k < blocks.length; k++) out.push(blocks[k].ec[e]);
    }
    return out;
  }

  /* --- matrix -------------------------------------------------------------- */

  function makeMatrix(version, codewords) {
    var size = version * 4 + 17;
    var m = [], fn = [];
    for (var i = 0; i < size; i++) {
      var row = new Array(size), fnRow = new Array(size);
      for (var j = 0; j < size; j++) { row[j] = 0; fnRow[j] = false; }
      m.push(row); fn.push(fnRow);
    }

    function setFn(r, c, v) {
      if (r < 0 || c < 0 || r >= size || c >= size) return;
      m[r][c] = v;
      fn[r][c] = true;
    }

    function finder(br, bc) {
      for (var r = -1; r <= 7; r++) {
        for (var c = -1; c <= 7; c++) {
          var inner = Math.max(Math.abs(r - 3), Math.abs(c - 3));
          var on = (inner !== 2 && inner <= 3) ? 1 : 0;
          setFn(br + r, bc + c, on);
        }
      }
    }
    finder(0, 0);
    finder(0, size - 7);
    finder(size - 7, 0);

    for (var t = 8; t < size - 8; t++) {
      setFn(6, t, t % 2 === 0 ? 1 : 0);
      setFn(t, 6, t % 2 === 0 ? 1 : 0);
    }

    var pos = ALIGN[version];
    for (var a = 0; a < pos.length; a++) {
      for (var b = 0; b < pos.length; b++) {
        var ar = pos[a], ac = pos[b];
        var nearFinder = (ar <= 8 && ac <= 8) ||
          (ar <= 8 && ac >= size - 9) ||
          (ar >= size - 9 && ac <= 8);
        if (nearFinder) continue;
        for (var dr = -2; dr <= 2; dr++) {
          for (var dc = -2; dc <= 2; dc++) {
            setFn(ar + dr, ac + dc, Math.max(Math.abs(dr), Math.abs(dc)) !== 1 ? 1 : 0);
          }
        }
      }
    }

    setFn(size - 8, 8, 1); // dark module

    // Reserve the format information areas.
    for (var f = 0; f <= 8; f++) {
      if (!fn[8][f]) setFn(8, f, 0);
      if (!fn[f][8]) setFn(f, 8, 0);
    }
    for (var g = size - 8; g < size; g++) {
      if (!fn[8][g]) setFn(8, g, 0);
      if (!fn[g][8]) setFn(g, 8, 0);
    }

    if (version >= 7) {
      var rem = version;
      for (var v = 0; v < 12; v++) rem = (rem << 1) ^ ((rem >>> 11) * 0x1f25);
      var vbits = (version << 12) | rem;
      for (var i2 = 0; i2 < 18; i2++) {
        var vb = bit(vbits, i2);
        var rr = size - 11 + (i2 % 3);
        var cc = Math.floor(i2 / 3);
        setFn(rr, cc, vb);
        setFn(cc, rr, vb);
      }
    }

    // Zigzag data placement, upward first, skipping the vertical timing column.
    var idx = 0, bitPos = 0, dir = -1, row2 = size - 1;
    for (var col = size - 1; col > 0; col -= 2) {
      if (col === 6) col--;
      for (;;) {
        for (var k = 0; k < 2; k++) {
          var c2 = col - k;
          if (!fn[row2][c2]) {
            var dark = 0;
            if (idx < codewords.length) dark = bit(codewords[idx], 7 - bitPos);
            m[row2][c2] = dark;
            bitPos++;
            if (bitPos === 8) { bitPos = 0; idx++; }
          }
        }
        row2 += dir;
        if (row2 < 0 || row2 >= size) { row2 -= dir; dir = -dir; break; }
      }
    }

    return { modules: m, fn: fn, size: size };
  }

  var MASKS = [
    function (r, c) { return (r + c) % 2 === 0; },
    function (r) { return r % 2 === 0; },
    function (r, c) { return c % 3 === 0; },
    function (r, c) { return (r + c) % 3 === 0; },
    function (r, c) { return (Math.floor(r / 2) + Math.floor(c / 3)) % 2 === 0; },
    function (r, c) { return (r * c) % 2 + (r * c) % 3 === 0; },
    function (r, c) { return ((r * c) % 2 + (r * c) % 3) % 2 === 0; },
    function (r, c) { return ((r + c) % 2 + (r * c) % 3) % 2 === 0; }
  ];

  function applyMask(grid, mask) {
    var fn = MASKS[mask];
    for (var r = 0; r < grid.size; r++) {
      for (var c = 0; c < grid.size; c++) {
        if (!grid.fn[r][c] && fn(r, c)) grid.modules[r][c] ^= 1;
      }
    }
  }

  function drawFormat(grid, mask) {
    var data = (1 << 3) | mask;               // level L is 0b01
    var rem = data;
    for (var i = 0; i < 10; i++) rem = (rem << 1) ^ ((rem >>> 9) * 0x537);
    var bits = ((data << 10) | rem) ^ 0x5412;
    var size = grid.size;

    function set(r, c, v) { grid.modules[r][c] = v; grid.fn[r][c] = true; }

    // First copy, wrapped around the top-left finder.
    for (var j = 0; j <= 5; j++) set(j, 8, bit(bits, j));
    set(7, 8, bit(bits, 6));
    set(8, 8, bit(bits, 7));
    set(8, 7, bit(bits, 8));
    for (var k = 9; k < 15; k++) set(8, 14 - k, bit(bits, k));

    // Second copy, split between the top-right and bottom-left corners.
    for (var a = 0; a < 8; a++) set(8, size - 1 - a, bit(bits, a));
    for (var b = 8; b < 15; b++) set(size - 15 + b, 8, bit(bits, b));
    set(size - 8, 8, 1); // always dark
  }

  function penalty(grid) {
    var size = grid.size, m = grid.modules, score = 0;
    var r, c, run, last;

    // Rule 1: runs of five or more.
    for (r = 0; r < size; r++) {
      run = 1; last = m[r][0];
      for (c = 1; c < size; c++) {
        if (m[r][c] === last) { run++; } else { if (run >= 5) score += 3 + (run - 5); run = 1; last = m[r][c]; }
      }
      if (run >= 5) score += 3 + (run - 5);
    }
    for (c = 0; c < size; c++) {
      run = 1; last = m[0][c];
      for (r = 1; r < size; r++) {
        if (m[r][c] === last) { run++; } else { if (run >= 5) score += 3 + (run - 5); run = 1; last = m[r][c]; }
      }
      if (run >= 5) score += 3 + (run - 5);
    }

    // Rule 2: 2x2 blocks of one colour.
    for (r = 0; r < size - 1; r++) {
      for (c = 0; c < size - 1; c++) {
        var v = m[r][c];
        if (v === m[r][c + 1] && v === m[r + 1][c] && v === m[r + 1][c + 1]) score += 3;
      }
    }

    // Rule 3: finder-like patterns.
    var p1 = [1, 0, 1, 1, 1, 0, 1, 0, 0, 0, 0];
    var p2 = [0, 0, 0, 0, 1, 0, 1, 1, 1, 0, 1];
    function matches(get, i, pat) {
      for (var n = 0; n < 11; n++) if (get(i + n) !== pat[n]) return false;
      return true;
    }
    for (r = 0; r < size; r++) {
      for (c = 0; c + 11 <= size; c++) {
        var rowGet = (function (rr) { return function (i) { return m[rr][i]; }; })(r);
        if (matches(rowGet, c, p1) || matches(rowGet, c, p2)) score += 40;
      }
    }
    for (c = 0; c < size; c++) {
      for (r = 0; r + 11 <= size; r++) {
        var colGet = (function (cc) { return function (i) { return m[i][cc]; }; })(c);
        if (matches(colGet, r, p1) || matches(colGet, r, p2)) score += 40;
      }
    }

    // Rule 4: deviation from an even split of dark and light.
    var dark = 0;
    for (r = 0; r < size; r++) for (c = 0; c < size; c++) dark += m[r][c];
    var pct = (dark * 100) / (size * size);
    score += Math.floor(Math.abs(pct - 50) / 5) * 10;

    return score;
  }

  function clone(grid) {
    var m = grid.modules.map(function (row) { return row.slice(); });
    var fn = grid.fn.map(function (row) { return row.slice(); });
    return { modules: m, fn: fn, size: grid.size };
  }

  /* --- public -------------------------------------------------------------- */

  // encode returns { size, modules } or null when the text does not fit.
  function encode(text) {
    var bytes = new TextEncoder().encode(text);
    var version = 0;
    for (var v = 1; v <= 10; v++) {
      if (bytes.length <= capacity(v)) { version = v; break; }
    }
    if (!version) return null;

    var codewords = interleave(encodeData(bytes, version), version);
    var base = makeMatrix(version, codewords);

    var best = null, bestScore = Infinity, bestMask = 0;
    for (var mask = 0; mask < 8; mask++) {
      var g = clone(base);
      applyMask(g, mask);
      drawFormat(g, mask);
      var s = penalty(g);
      if (s < bestScore) { bestScore = s; best = g; bestMask = mask; }
    }
    // fn (the function-module map) and mask are exposed so the encoder can be
    // checked against a reference implementation independently of which mask
    // that implementation happens to prefer.
    return { size: best.size, modules: best.modules, fn: best.fn, mask: bestMask, version: version };
  }

  // svg renders the code as a scalable element with the required quiet zone.
  function svg(text) {
    var code = encode(text);
    if (!code) return null;

    var quiet = 4;
    var dim = code.size + quiet * 2;
    var ns = 'http://www.w3.org/2000/svg';
    var el = document.createElementNS(ns, 'svg');
    el.setAttribute('viewBox', '0 0 ' + dim + ' ' + dim);
    el.setAttribute('shape-rendering', 'crispEdges');
    el.setAttribute('role', 'img');
    el.setAttribute('aria-label', 'QR code for ' + text);

    var bg = document.createElementNS(ns, 'rect');
    bg.setAttribute('width', String(dim));
    bg.setAttribute('height', String(dim));
    bg.setAttribute('fill', '#fff');
    el.appendChild(bg);

    var d = '';
    for (var r = 0; r < code.size; r++) {
      for (var c = 0; c < code.size; c++) {
        if (code.modules[r][c]) d += 'M' + (c + quiet) + ' ' + (r + quiet) + 'h1v1h-1z';
      }
    }
    var path = document.createElementNS(ns, 'path');
    path.setAttribute('d', d);
    path.setAttribute('fill', '#000');
    el.appendChild(path);

    return el;
  }

  global.QR = { encode: encode, svg: svg };
})(window);
