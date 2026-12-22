// 403 card texts: Pubvera is free, so no refusal may mention an upgrade, a
// plan or a paid tier.
//
// Run: node tools/free_plan_text_test.js
//
// Runs the real errorHTML from index.html inside a node:vm context (no DOM).
// A function that cannot be found is a FAIL.
"use strict";
const fs = require("fs");
const path = require("path");
const vm = require("vm");
const src = fs.readFileSync(path.join(__dirname, "..", "index.html"), "utf8").replace(/\r\n/g, "\n");

let ran = 0, failed = 0;
function check(label, ok, extra) {
  ran++;
  if (!ok) failed++;
  console.log((ok ? "PASS" : "FAIL") + "  " + label + (ok || extra === undefined ? "" : "  " + JSON.stringify(extra)));
}

function extractFunction(name) {
  const start = src.indexOf("function " + name + "(");
  if (start < 0) return "";
  const open = src.indexOf("{", start);
  let depth = 0;
  for (let i = open; i < src.length; i++) {
    if (src[i] === "{") depth++;
    else if (src[i] === "}" && --depth === 0) return src.slice(start, i + 1);
  }
  return "";
}

const escSrc = (src.match(/^const esc=.*;$/m) || [""])[0] || extractFunction("esc");
const parts = [escSrc, extractFunction("resetsAtText"), extractFunction("errorHTML")];
["esc", "resetsAtText", "errorHTML"].forEach((n, i) => check("0 " + n + " found", parts[i] !== ""));
if (parts.some(p => !p)) process.exit(1);

const ctx = { window: {} };
vm.createContext(ctx);
vm.runInContext(parts.join("\n") + "\nthis.errorHTML = errorHTML; this.resets = resetsAtText;", ctx);
const unesc = s => s.replace(/&#0?39;/g, "'").replace(/&lt;/g, "<").replace(/&gt;/g, ">").replace(/&quot;/g, '"').replace(/&amp;/g, "&");
function card(status, data) {
  const html = ctx.errorHTML({ status, data });
  const m = html.match(/<h4>([^<]*)<\/h4><p>([^<]*)<\/p><\/div>$/) || ["", "", ""];
  return { title: unesc(m[1]), body: unesc(m[2]), html, resets: ctx.resets };
}

const RESET = "2026-12-23T00:00:00Z";
const DAILY = "You have used today's free analyses. The limit is shared by all Pubvera apps.";
const FALLBACK = "This request is not allowed for your account.";

const cases = {
  "daily_limit": { reason: "daily_limit", resets_at: RESET, message: "x" },
  "daily_limit without a reset time": { reason: "daily_limit" },
  "app_locked": { reason: "app_locked" },
  "lifetime_exhausted": { reason: "lifetime_exhausted", resets_at: RESET },
  "empty body": {},
  "body not JSON": null,
};
for (const [name, data] of Object.entries(cases)) {
  const c = card(403, data);
  const text = c.html || c.title + " " + c.body;
  check("a " + name + ": no upgrade, plan or paid", !/upgrad|\bplans?\b|\bpaid\b/i.test(text), text);
  const daily = name.startsWith("daily_limit");
  check("b " + name + ": heading", c.title === (daily ? "Daily limit reached" : "Not available"), c.title);
  const want = !daily ? FALLBACK : DAILY + (data.resets_at ? " Your quota resets on " + c.resets(RESET) + "." : "");
  check("c " + name + ": body", c.body === want, c.body);
}
check("d the server message is shown", card(403, { reason: "other", message: "Account suspended." }).body === "Account suspended.");
const EVIL = '<img src=x onerror="alert(1)">';
for (const data of [{ reason: "other", message: EVIL }, { reason: "daily_limit", resets_at: EVIL }]) {
  const html = card(403, data).html;
  check("e HTML from the server is escaped", !html.includes("<img") && html.includes("&lt;img"), html);
}

console.log("\n" + (ran - failed) + "/" + ran + " passed");
process.exit(failed ? 1 : 0);
