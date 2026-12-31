// Private companion to the running T3 server. Only the demo supplies a checkout writer.
import { execFile } from "node:child_process";
import { randomBytes, randomUUID } from "node:crypto";
import { once } from "node:events";
import { readFile } from "node:fs/promises";
import { createServer } from "node:http";
import { basename, isAbsolute } from "node:path";
import { pathToFileURL } from "node:url";
import { promisify } from "node:util";
import { availableProviders, pin, settings } from "./lib/check.mjs";
import { hasActiveAdapter } from "./lib/active.mjs";

import { selectedSize } from "./lib/sizes.mjs";
import { choices } from "./lib/usage.mjs";

const exec = promisify(execFile);
const assets = new Map([
  ["/", ["app/index.html", "text/html; charset=utf-8"]],
  ["/index.html", ["app/index.html", "text/html; charset=utf-8"]],
  ["/app.css", ["app/app.css", "text/css; charset=utf-8"]],
  ["/app.js", ["app/app.js", "text/javascript; charset=utf-8"]],
  ["/sengi.png", ["app/sengi.png", "image/png"]],
  ["/docker.svg", ["app/docker.svg", "image/svg+xml"]],
  ["/boat.svg", ["app/boat.svg", "image/svg+xml"]],
  ["/art.svg", ["app/art.svg", "image/svg+xml"]],
  ["/mark.svg", ["../../site/build/marks/tiffin.svg", "image/svg+xml"]],
  ["/fonts/geist.woff2", ["../../site/public/fonts/geist.woff2", "font/woff2"]],
  ["/fonts/geist-mono.woff2", ["../../site/public/fonts/geist-mono.woff2", "font/woff2"]],
]);

// T3 v0.1.18's workflow commands connect to a running server and never start one.
function workflowClient(bin, home) {
  const reports = new Map();
  async function call(...args) {
    const { stdout, stderr } = await exec(
      bin,
      ["workflow", ...args, "--base-dir", home, "--json"],
      {
        timeout: 15000,
        maxBuffer: 2 * 1024 * 1024,
      },
    );
    return { data: JSON.parse(stdout), stderr };
  }
  async function list() {
    const runs = [];
    let before;
    do {
      const { data, stderr } = await call(
        "list",
        "--limit",
        "100",
        ...(before ? ["--before", before] : []),
      );
      runs.push(...data.filter((r) => r.workflow === "potluck-check"));
      before = stderr.match(/More runs follow: pass --before (\S+) for the next page\./)?.[1];
    } while (before && runs.length < 12);
    return runs.slice(0, 12);
  }
  async function history() {
    const runs = await list();
    // List results over 2 KB are previews. Fetch the full result once for each completed run.
    for (const id of reports.keys()) if (!runs.some((r) => r.runId === id)) reports.delete(id);
    for (const r of runs) {
      if (r.status !== "completed" || typeof r.result?.output === "string") continue;
      if (!reports.has(r.runId)) {
        const {
          data: { run },
        } = await call("show", r.runId);
        if (run.workflow !== "potluck-check" || run.runId !== r.runId)
          throw new Error("Unexpected run");
        reports.set(r.runId, run.result);
      }
      r.result = reports.get(r.runId);
    }
    return runs;
  }
  async function launch(provider, commit, size) {
    const input = JSON.stringify({ provider, commit, size });
    const {
      data: { run },
    } = await call("start", "potluck-check", "--key", randomUUID(), "--input", input);
    if (!run.runId) throw new Error("Missing run id");
    return run.runId;
  }
  return { list, history, launch };
}

async function body(req) {
  if (req.headers["content-type"]?.split(";")[0] !== "application/json") return null;
  let raw = "";
  for await (const chunk of req) {
    if (raw.length + chunk.length > 1024) return null;
    raw += chunk;
  }
  try {
    const value = JSON.parse(raw);
    return value && typeof value === "object" && !Array.isArray(value) ? value : null;
  } catch {
    return null;
  }
}

export async function startApp({ demoFix } = {}) {
  const config = settings();
  const { repo, script } = config;
  const { T3_BIN, T3CODE_HOME } = process.env;
  if (!isAbsolute(repo || "") || !isAbsolute(T3CODE_HOME || ""))
    throw new Error("Set POTLUCK_T3_REPO and T3CODE_HOME to absolute paths.");
  const client = workflowClient(T3_BIN || "t3", T3CODE_HOME);
  const providers = availableProviders(config);
  const token = randomBytes(32).toString("hex");
  let offer,
    offerKey,
    offerTime = 0;
  async function quote(commit, runs) {
    const key = [commit, runs[0]?.runId, runs[0]?.status].join("/");
    if (!offer || offerKey !== key || Date.now() - offerTime > 5000) {
      offerTime = Date.now();
      offerKey = key;
      offer = choices(config, providers, commit);
    }
    return offer;
  }
  let fixed = false;
  let writing = false;
  const active = async (runs) =>
    runs.some((r) => r.status === "running" || r.status === "waiting") ||
    (await hasActiveAdapter(config.state));
  let origin;
  const server = createServer({ requestTimeout: 10000 }, async (req, res) => {
    res.setHeader("Cache-Control", "no-store");
    res.setHeader("Referrer-Policy", "no-referrer");
    res.setHeader("X-Content-Type-Options", "nosniff");
    res.setHeader(
      "Content-Security-Policy",
      "default-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'",
    );
    const send = (status, value) => {
      res.writeHead(status, { "Content-Type": "application/json" });
      res.end(JSON.stringify(typeof value === "string" ? { error: value } : value));
    };
    try {
      if ("http://" + req.headers.host !== origin) return send(403, "Invalid host.");
      const route = req.url;
      if (req.method === "GET" && assets.has(route)) {
        const [file, type] = assets.get(route);
        const content = await readFile(new URL(file, import.meta.url));
        res.writeHead(200, { "Content-Type": type });
        return res.end(content);
      }
      if (req.headers.authorization !== "Bearer " + token)
        return send(401, "Open the private console link.");
      if (req.method === "GET" && route === "/api/state") {
        const [commit, branch, runs] = await Promise.all([
          pin(repo),
          exec("git", ["rev-parse", "--abbrev-ref", "HEAD"], { cwd: repo }),
          client.history(),
        ]);
        return send(200, {
          repo: basename(repo),
          branch: branch.stdout.trim(),
          commit,
          script,
          providers,
          options: await quote(commit, runs),
          batch: config.batch,
          ownedOnly: config.ownedOnly,
          demo: Boolean(demoFix),
          fixed,
          runs,
          busy: writing || (await active(runs)),
        });
      }
      const fix = route === "/api/fix" && demoFix;
      if (req.method !== "POST" || (!fix && route !== "/api/run")) return send(404, "Not found.");
      if (req.headers.origin !== origin) return send(403, "Invalid origin.");
      const input = await body(req);
      if (!input || Object.keys(input).length !== (fix ? 0 : Object.hasOwn(input, "size") ? 3 : 2))
        return send(400, "Invalid request.");
      if (!fix && (!providers.includes(input.provider) || typeof input.commit !== "string"))
        return send(400, "Choose an enabled provider and a commit.");
      if (!fix) {
        try {
          selectedSize(config, input.provider, input.size);
        } catch {
          return send(400, "Choose an enabled size for this provider.");
        }
      }
      if (writing || (fix && fixed)) return send(409, "Refresh before continuing.");
      writing = true;
      try {
        if (await active(await client.list()))
          return send(409, "Wait for the run and cleanup in T3.");
        if (fix) {
          await demoFix();
          fixed = true;
          return send(200, { commit: await pin(repo) });
        }
        const commit = await pin(repo);
        if (commit !== input.commit)
          return send(409, "The checkout changed. Refresh and confirm the new commit.");
        return send(200, { runId: await client.launch(input.provider, commit, input.size) });
      } finally {
        writing = false;
      }
    } catch {
      // Git and T3 error text can contain private paths or output. Never echo it to the page.
      send(502, "Check the checkout and running T3 server. Inspect Workflows before retrying.");
    }
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  origin = "http://127.0.0.1:" + server.address().port;
  return {
    url: origin + "/#" + token,
    // Reserve the same write slot as /run before checking T3. Keep it until
    // shutdown on success so no request can launch after the idle check.
    async prepareToQuit() {
      if (writing) return false;
      writing = true;
      let idle = false;
      try {
        idle = !(await active(await client.list()));
        return idle;
      } finally {
        if (!idle) writing = false;
      }
    },
    close: () => new Promise((resolve) => server.close(resolve)),
  };
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const app = await startApp();
  console.log("Private Potluck console " + app.url);
}
