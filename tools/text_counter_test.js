// Free-text length counter test.
//
// Run: node tools/text_counter_test.js [path/to/index.html]
//
// Every free-text box (the hero search and the modal's f_* fields) carries
// maxlength="500" and a live "N / 500" counter that turns amber from 450 and
// red above 500. The server refuses any field over 500 characters
// (textlimit.go maxTextRunes), so the page and the server must name the same
// number. Checks:
//   T1 the hero input has maxlength="500" and its own .text-counter;
//   T2 the renderFields template gives every f_* input maxlength="500" and a
//      .text-counter pointing at it, and renderFields refreshes the counters;
//   T3 TEXT_MAX in the page equals maxTextRunes in textlimit.go, TEXT_WARN is 450;
//   T4 the stylesheet has .text-counter, .is-warn and .is-over rules;
//   T5 one delegated input listener (on document.body, so the phase-filter slice stays intact) updates counters for heroQuery and f_*;
//   T6 updateTextCounters, run against a stub DOM: text and classes at
//      0 / 449 / 450 / 500 / 501 characters, accented text counts characters,
//      an emoji counts as one, a counter whose box is missing is skipped.
// A piece that cannot be found is a FAIL, never a silent pass.
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");

const htmlPath = process.argv[2] || path.join(__dirname, "..", "index.html");
const html = fs.readFileSync(htmlPath, "utf8").replace(/\r\n/g, "\n");
const goSrc = fs.readFileSync(path.join(__dirname, "..", "textlimit.go"), "utf8");

let ran = 0, failed = 0;
function check(label, ok) { ran++; if (!ok) failed++; console.log((ok ? "PASS" : "FAIL") + "  " + label); }

// T1
const hero = /<input id="heroQuery"[^>]*>/.exec(html);
check("T1 hero input found", !!hero);
check("T1 hero input has maxlength=\"500\"", !!hero && /\smaxlength="500"/.test(hero[0]));
check("T1 hero counter present, data-for=heroQuery", /<div class="text-counter" data-for="heroQuery"[^>]*><\/div>/.test(html));

// T2
const rf = /function renderFields\(g,cmd\)\{[\s\S]*?\n\}\n/.exec(html);
check("T2 renderFields found", !!rf);
const body = rf ? rf[0] : "";
const fin = /<input type="text" id="f_\$\{f\.k\}"[^>]*>/.exec(body);
check("T2 f_ input template found", !!fin);
check("T2 f_ input has maxlength=\"500\"", !!fin && /\smaxlength="500"/.test(fin[0]));
check("T2 f_ counter template points at the input", /<div class="text-counter" data-for="f_\$\{f\.k\}"/.test(body));
check("T2 renderFields calls updateTextCounters()", /updateTextCounters\(\);\s*\}\s*$/.test(body));

// T3
const goMax = /const maxTextRunes = (\d+)/.exec(goSrc);
const jsMax = /const TEXT_MAX=(\d+), TEXT_WARN=(\d+);/.exec(html);
check("T3 maxTextRunes found in textlimit.go", !!goMax);
check("T3 TEXT_MAX/TEXT_WARN found in index.html", !!jsMax);
check("T3 TEXT_MAX == maxTextRunes == 500", !!goMax && !!jsMax && goMax[1] === "500" && jsMax[1] === goMax[1]);
check("T3 TEXT_WARN == 450", !!jsMax && jsMax[2] === "450");

// T4
check("T4 .text-counter rule", /\.text-counter(\.text-counter)?\{[^}]*font-size/.test(html));
check("T4 .is-warn rule (amber)", /\.text-counter\.is-warn\{color:#fbbf24\}/.test(html));
check("T4 .is-over rule", /\.text-counter\.is-over\{color:#[0-9a-f]{3,6}\}/.test(html));

// T5
check("T5 delegated input listener covers heroQuery and f_*",
  /document\.body\.addEventListener\("input",e=>\{[^}]*heroQuery[^}]*indexOf\("f_"\)===0[^}]*updateTextCounters\(\)/.test(html));

// T6
const fn = /function updateTextCounters\(\)\{[\s\S]*?\n\}\n/.exec(html);
check("T6 updateTextCounters found", !!fn);
if (fn && jsMax) {
  const mk = (value) => ({ value });
  const boxes = {};
  const counters = [];
  const counter = (id) => {
    const cls = new Set();
    const c = { dataset: { for: id }, textContent: "", classList: {
      toggle: (n, on) => { if (on) cls.add(n); else cls.delete(n); },
      contains: n => cls.has(n) } };
    counters.push(c); return c;
  };
  const sandbox = { document: {
    querySelectorAll: sel => sel === ".text-counter" ? counters : [],
    getElementById: id => boxes[id] || null } };
  vm.createContext(sandbox);
  vm.runInContext("const TEXT_MAX=" + jsMax[1] + ", TEXT_WARN=" + jsMax[2] + ";\n" + fn[0] + "\nthis.run=updateTextCounters;", sandbox);
  const c = counter("heroQuery");
  const probe = (value) => { boxes.heroQuery = mk(value); sandbox.run(); return { text: c.textContent, warn: c.classList.contains("is-warn"), over: c.classList.contains("is-over") }; };
  let r = probe("");
  check("T6 0 chars: '0 / 500', no colour", r.text === "0 / 500" && !r.warn && !r.over);
  r = probe("a".repeat(449));
  check("T6 449 chars: grey", r.text === "449 / 500" && !r.warn && !r.over);
  r = probe("a".repeat(450));
  check("T6 450 chars: amber", r.text === "450 / 500" && r.warn && !r.over);
  r = probe("a".repeat(500));
  check("T6 500 chars: amber, not red", r.text === "500 / 500" && r.warn && !r.over);
  r = probe("a".repeat(501));
  check("T6 501 chars: red", r.text === "501 / 500" && r.warn && r.over);
  r = probe("á".repeat(450));
  check("T6 450 accented chars count as 450", r.text === "450 / 500" && r.warn);
  r = probe("😀".repeat(3));
  check("T6 an emoji counts as one character", r.text === "3 / 500");
  delete boxes.heroQuery; c.textContent = "kept";
  let threw = false; try { sandbox.run(); } catch (e) { threw = true; }
  check("T6 a counter without its box is skipped, no throw", !threw && c.textContent === "kept");
}

console.log("\n" + (ran - failed) + "/" + ran + " passed");
process.exit(failed ? 1 : 0);
