import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import worker from "../src/worker.js";
import { joinView, platformOf } from "../public/join.js";

const PUBLIC = new URL("../public/", import.meta.url);
const read = (name) => readFileSync(new URL(name, PUBLIC), "utf8");
const HTML = read("join.html");
const ORIGIN = "https://potluck.sh";
const FRAG = "v1.AbCdEfGhIjKlMnOpQrStUvWxYz0123456789_-";

test("a valid fragment on a computer gives the exact install command and the manual line", () => {
  for (const hash of [`#${FRAG}`, FRAG]) {
    const v = joinView(hash, ORIGIN, "mac");
    assert.equal(v.kind, "command");
    assert.equal(v.command, `curl -fsSL https://potluck.sh/install.sh | sh -s -- --join '${ORIGIN}/join#${FRAG}'`);
    assert.equal(v.github, `curl -fsSL https://potluck.sh/install.sh | sh -s -- --join '${ORIGIN}/join#${FRAG}' --github`);
    assert.equal(v.link, `${ORIGIN}/join#${FRAG}`);
    assert.equal(v.mac, true);
  }
  assert.equal(joinView(`#${FRAG}`, ORIGIN, "linux").mac, false);
});

test("anything that is not a plain invite fragment gives no command", () => {
  const bad = [
    "", "#", "#v1.", "#v1.short", `#${FRAG}'`, `#${FRAG}' ; rm -rf ~ ; '`, `#${FRAG} x`, "#v1.abcdefghijklmnop$(id)",
    `#${FRAG}#more`, `##${FRAG}`, `#v2.${FRAG.slice(3)}`, `#${FRAG.slice(3)}`, `#${FRAG}\n`, `#v1.${"a".repeat(601)}`,
    '#v1.abcdefghijklmnop"', "#v1.abcdefghijklmnop`id`", "#v1.abcdefghijklmnop;id", "#v1.abcdefghijklmnop%27",
  ];
  for (const hash of bad) {
    for (const platform of ["mac", "linux", "other"]) {
      assert.deepEqual(joinView(hash, ORIGIN, platform), { kind: "incomplete" }, JSON.stringify(hash));
    }
  }
  assert.equal(joinView(`#v1.${"a".repeat(600)}`, ORIGIN, "mac").kind, "command");
  assert.equal(joinView(`#v1.${"a".repeat(16)}`, ORIGIN, "mac").kind, "command");
  for (const origin of ["", "https://potluck.sh/x", "https://a.b'c", "javascript:alert(1)", "https://a b"]) {
    assert.equal(joinView(`#${FRAG}`, origin, "mac").kind, "incomplete", origin);
  }
});

test("a phone or Windows machine is told to open the link on the computer to join with", () => {
  assert.deepEqual(joinView(`#${FRAG}`, ORIGIN, "other"), { kind: "link", link: `${ORIGIN}/join#${FRAG}` });
  for (const p of ["iPhone", "Android", "Windows", "Win32", "Mozilla/5.0 (Linux; Android 14)"]) assert.equal(platformOf(p), "other", p);
  assert.equal(platformOf("macOS"), "mac");
  assert.equal(platformOf("MacIntel"), "mac");
  assert.equal(platformOf("Linux x86_64"), "linux");
});

test("the page has no form, no inline script, no third party, and loads only its own files", () => {
  assert.doesNotMatch(HTML, /<form/i);
  assert.doesNotMatch(HTML, /<style|<script>|\son[a-z]+=|javascript:/i);
  // The one link away is the Mac app's download, the exact release address (worker.test.js checks it with the page's).
  assert.doesNotMatch(HTML, /https?:\/\/(?!potluck\.sh\/install\.sh|sengi\.run|mezze\.sh|github\.com\/sengirunners\/potluck\/releases\/latest\/download\/Potluck-unsigned\.zip")/);
  assert.match(HTML, /<script type="module" src="\/join\.js"><\/script>/);
  assert.match(HTML, /<link rel="stylesheet" href="\/site\.css">/);
  assert.match(HTML, /<meta name="robots" content="noindex">/);
  // A chat app's preview fetches this HTML (never the fragment): one title for both kinds, and nothing more to show.
  assert.doesNotMatch(HTML, /<meta (property|name)="(og:|twitter:|description)/);
  assert.equal(HTML.match(/<title>([^<]*)<\/title>/)?.[1], "Potluck: your invite");
  assert.doesNotMatch(HTML, /canonical/);
  assert.doesNotMatch(read("join.js"), /fetch\(|XMLHttpRequest|sendBeacon|innerHTML|outerHTML|insertAdjacentHTML|document\.write|eval\(|new Function/);
});

test("with scripts off the page holds the manual line, and script-only blocks start hidden", () => {
  const noscript = HTML.match(/<noscript>([\s\S]*?)<\/noscript>/)?.[1] ?? "";
  assert.match(noscript, /On the Mac or Linux machine you want to use, paste this in a terminal\./);
  assert.ok(noscript.includes("curl -fsSL https://potluck.sh/install.sh | sh -s -- --join '&lt;paste this page's full address here&gt;'"));
  for (const id of ["ok", "phone", "bad", "mac-hint", "host-mac", "host-linux", "host-phone"]) assert.match(HTML, new RegExp(`id="${id}"[^>]*\\shidden`), id);
  assert.doesNotMatch(HTML.replace(/<noscript>[\s\S]*?<\/noscript>/, ""), /<code>curl/, "the command is built by the script");
});

test("the page says what it should", () => {
  for (const s of [
    "You have an invite to a Potluck pool.", "On the Mac or Linux machine you want to use, paste this in a terminal.",
    "Terminal is in Applications, then Utilities.", "Already have Potluck?", "Optional: to also sign in with GitHub", "Open this link on the Mac or Linux machine you want to join with.",
    "This link is incomplete.", "Ask for it again.",
    "The invite works once and expires. If it is refused, ask whoever sent it for a new one. Only use a link from someone you know.",
  ]) assert.ok(HTML.includes(s), s);
  assert.doesNotMatch(HTML, /—/);
});

test("/join gets the headers that keep the invite private", () => {
  // Workers static assets apply public/_headers by path; the Worker never sees /join.
  const rules = new Map();
  let path;
  for (const line of read("_headers").split("\n")) {
    if (!line.trim() || line.startsWith("#")) continue;
    if (!/^\s/.test(line)) {
      path = line.trim();
      rules.set(path, new Map());
      continue;
    }
    const i = line.indexOf(":");
    rules.get(path).set(line.slice(0, i).trim().toLowerCase(), line.slice(i + 1).trim());
  }
  const h = rules.get("/join");
  assert.ok(h, "a rule for /join");
  assert.equal(h.get("referrer-policy"), "no-referrer");
  assert.equal(h.get("cache-control"), "no-store");
  assert.equal(h.get("content-security-policy"), "default-src 'self'; img-src 'self' data:; base-uri 'none'; form-action 'none'");
  assert.equal(h.get("x-robots-tag"), "noindex");
  assert.deepEqual([...rules.keys()], ["/join"], "no other path is touched");
});

test("GET /join goes to the static assets", async () => {
  let seen;
  const env = { ASSETS: { fetch: async (req) => { seen = req; return new Response("page"); } } };
  const res = await worker.fetch(new Request("https://potluck.sh/join"), env);
  assert.equal(await res.text(), "page");
  assert.equal(new URL(seen.url).pathname, "/join");
});

test("/join is in no sitemap, llms or robots file", () => {
  for (const f of ["sitemap.xml", "llms.txt", "llms-full.txt", "robots.txt"]) assert.doesNotMatch(read(f), /\/join/, f);
});

const HOST = "h1.AbCdEfGhIjKlMnOpQrStUvWxYz0123456789_-";

test("a host link gets a Mac to the app, Linux to the host line, and anything else to open it there", () => {
  const link = `${ORIGIN}/join#${HOST}`;
  const lines = { install: "curl -fsSL https://potluck.sh/install.sh | sh", command: `potluck host '${link}'`, link };
  assert.deepEqual(joinView(`#${HOST}`, ORIGIN, "mac"), { kind: "host-mac", open: `potluck://open?invite=${encodeURIComponent(link)}`, ...lines });
  assert.equal(joinView(`#${HOST}`, ORIGIN, "mac").open, "potluck://open?invite=https%3A%2F%2Fpotluck.sh%2Fjoin%23h1.AbCdEfGhIjKlMnOpQrStUvWxYz0123456789_-");
  assert.deepEqual(joinView(`#${HOST}`, ORIGIN, "linux"), { kind: "host-linux", ...lines });
  assert.deepEqual(joinView(`#${HOST}`, ORIGIN, "other"), { kind: "host-link", link });
  // The app takes only potluck.sh's page: served from elsewhere, the app's link still names it, the lines this origin.
  const v = joinView(`#${HOST}`, "http://localhost:8787", "mac");
  assert.equal(v.open, `potluck://open?invite=${encodeURIComponent(`https://potluck.sh/join#${HOST}`)}`);
  assert.equal(v.command, `potluck host 'http://localhost:8787/join#${HOST}'`);
  for (const bad of [`#h1.short`, `#h1.${HOST.slice(3)}'`, `#h2.${HOST.slice(3)}`, `#H1.${HOST.slice(3)}`, `#h1.${HOST.slice(3)} x`]) {
    assert.deepEqual(joinView(bad, ORIGIN, "mac"), { kind: "incomplete" }, bad);
  }
});

test("every invite link in kit/project's fixture is taken as its kind or refused, as potluck and the app do", () => {
  const { links } = JSON.parse(readFileSync(new URL("../../kit/project/testdata/invite-links.json", import.meta.url), "utf8"));
  const kinds = new Set();
  for (const row of links) {
    const u = new URL(row.link);
    const v = joinView(u.hash, u.origin, "mac");
    if (row.refused) {
      assert.equal(v.kind, "incomplete", row.link);
      continue;
    }
    kinds.add(row.kind);
    assert.equal(v.kind, row.kind === "h1" ? "host-mac" : "command", row.link);
    assert.equal(v.link, row.link);
  }
  assert.deepEqual([...kinds].sort(), ["h1", "v1"]);
});

test("the host blocks say what they should", () => {
  for (const s of [
    "You're invited to lend this Mac to a Potluck pool.", "Download the Mac app", "Open Anyway", "Privacy &amp; Security",
    ">Open in Potluck</a> then press <b>Set up this Mac</b>.",
    "Nothing happened? The app isn't on this Mac yet or is an older one: download it again, open it, then press Open in Potluck again. Or copy this link and paste it in the app.",
    "If setup asks you to sign in to Tailscale, do it: some pools connect that way.", "Prefer Terminal?", "Then, in a new Terminal window:",
    "If potluck says the invite is damaged, update it first: <code>potluck upgrade</code>",
    "You're invited to lend this machine to a Potluck pool.", "Then, in a new terminal, paste this to lend this machine.",
    "This invite is for a Mac or Linux machine. Open this link there.",
  ]) assert.ok(HTML.includes(s), s);
  assert.match(HTML, /<a class="btn solid" id="open-app" href="#">/, "the app's link is set by the script");
});
