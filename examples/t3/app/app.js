"use strict";
const byId = (id) => document.getElementById(id);
const providers = { potluck: "Potluck", sengi: "Sengi", docker: "Docker", boat: "Boat" };
const picker = [...document.querySelectorAll("[data-provider]")];
const chosenSizes = new Map();
const dialog = document.querySelector("dialog");
const token = location.hash.slice(1) || sessionStorage.getItem("console");
if (location.hash) {
  history.replaceState(null, "", location.pathname);
  sessionStorage.setItem("console", token);
}
let model,
  selection,
  pending = false,
  timer,
  revision = 0,
  lastId,
  connected = false;
const short = (sha) => sha.slice(0, 8);
function node(tag, text, style) {
  const el = document.createElement(tag);
  el.textContent = text;
  if (style) el.className = style;
  return el;
}
function action(text, handler, style = "text") {
  const b = node("button", text, style);
  b.onclick = handler;
  return b;
}
async function api(path, input) {
  const headers = { Authorization: "Bearer " + token };
  const opts = { headers };
  if (input) {
    headers["Content-Type"] = "application/json";
    opts.method = "POST";
    opts.body = JSON.stringify(input);
  }
  const r = await fetch("/api/" + path, opts);
  const data = await r.json();
  if (!r.ok) throw new Error(data.error);
  return data;
}
function report(msg) {
  byId("error").hidden = !msg;
  byId("error").textContent = msg;
}
function modal(title, children, confirm, handler) {
  byId("topic").textContent = title;
  byId("detail").replaceChildren(...children);
  byId("confirm").hidden = !handler;
  byId("confirm").textContent = confirm || "";
  byId("confirm").onclick = () => {
    dialog.close();
    handler();
  };
  dialog.showModal();
}
byId("close").onclick = () => dialog.close();
byId("help").onclick = () =>
  modal("Potluck and T3", [
    node(
      "p",
      "This local console starts the potluck-check workflow in T3 Code. Pick a provider and machine size to run the committed test script. Uncommitted files stay on your machine.",
    ),
    node(
      "p",
      "Times come from successful runs of this job on the same provider and machine size. Three or more runs give an estimated range. A new size starts with no history.",
    ),
    node(
      "p",
      "Each run gets a new key. The last twelve runs appear below. Open Workflows in T3 for earlier runs, pending choices, cancellation or recovery.",
    ),
    node(
      "p",
      model?.demo
        ? "Only this demo can change its temporary dispatch checkout. Your projects are untouched."
        : "You’re using a real checkout. Verify the commit, script and provider before running.",
    ),
  ]);
const setupGuide = {
  sengi: {
    description:
      "Send a committed archive directly to Sengi Jobs without GitHub Actions. Use an enabled internal project and a job-only token in a private file outside the repository. The uncompressed Git archive is limited to 3 MiB. The compressed, encoded input must fit in a 32 KiB JSON environment.",
    variables:
      "POTLUCK_T3_SENGI_PROJECT=project-id\nPOTLUCK_T3_SENGI_TOKEN_FILE=/absolute/path/to/token",
    demo: "Set both variables and restart the demo with --sengi.",
    destination:
      "internal Sengi Jobs. The test runs on a fresh VM without GitHub Actions. The job environment is limited to 32 KiB of JSON.",
  },
  docker: {
    description: "Use a local Docker daemon and a cached Linux image with the required test tools.",
    variables: "POTLUCK_T3_DOCKER_IMAGE=node:22",
    demo: "Restart the demo with --docker.",
  },
  boat: {
    description:
      "Boat receives the committed archive and may bill your account. Use a dedicated key file outside your repository. Grant only sandbox creation, reading, deletion of your own sandbox, command execution and network policy access.",
    variables: "POTLUCK_T3_BOAT_KEY_FILE=/absolute/path/to/key",
    demo: "Set the key file variable and restart the demo with --boat.",
    destination: "Boat. You may incur charges. Review your Boat limits first.",
  },
};
function setup(id) {
  const guide = setupGuide[id];
  modal("Set up " + providers[id], [
    node("p", guide.description),
    node("pre", guide.variables),
    node(
      "p",
      model.demo
        ? guide.demo
        : "Configure both the T3 server and this console. Restart both. See the setup guide for requirements.",
    ),
  ]);
}
function machine(x) {
  return [providers[x.provider], x.sizeLabel || x.size].filter(Boolean).join(" · ");
}
function inspect(r) {
  const x = r.result;
  modal(x ? x.status : "T3 workflow", [
    node(
      "p",
      x
        ? machine(x) + " · " + short(x.commit) + " · Exit " + x.exit + " · " + x.cleanup
        : r.title || r.status,
    ),
    node(
      "pre",
      x ? x.output || "No output." : "Status: " + r.status + ". Check this run in T3 Workflows.",
    ),
    ...(x?.elapsed
      ? [node("p", [x.elapsed, x.cost, x.budget, x.delivery].filter(Boolean).join(" · "))]
      : []),
    node("p", "Run " + r.runId),
  ]);
}
function review() {
  const pre = node(
    "pre",
    "    for job in jobs:\n        if job.truck != truck:\n            continue\n",
  );
  pre.append(
    node("span", "−       if start == job.start:", "diff bad"),
    node("span", "+       if start < job.end and job.start < end:", "diff good"),
    "            return True\n    return False",
  );
  modal(
    "Reject overlapping jobs",
    [
      node(
        "p",
        "Check both ends of the booking. A pickup can start as soon as the previous delivery ends.",
      ),
      node("pre", "dispatch.py"),
      pre,
      node("p", "This commits one line in the temporary demo checkout."),
    ],
    "Commit fix",
    () => submit("fix", {}),
  );
}
// A refreshed quote may reorder the offers. Keep the exact machine the user chose.
function choose(offer) {
  selection = offer.provider;
  chosenSizes.set(selection, offer.size);
}
function selectedOffer(provider = selection) {
  return model.options.find((o) => o.provider === provider && o.size === chosenSizes.get(provider));
}
function showSizes(selected) {
  const sizes = byId("sizes");
  const offers = model.options.filter((o) => o.provider === selected?.provider);
  sizes.hidden = offers.length < 2;
  sizes.disabled = pending || model.busy;
  if (sizes.hidden) return;
  const choices = byId("machines");
  const focused = choices.querySelector("input:focus")?.value;
  choices.replaceChildren();
  for (const offer of offers) {
    const row = node("label", "");
    const radio = document.createElement("input");
    radio.type = "radio";
    radio.name = "size";
    radio.value = offer.size;
    radio.checked = offer === selected;
    radio.onchange = () => {
      choose(offer);
      selectProvider();
    };
    row.append(radio, node("span", offer.sizeLabel), node("small", offer.timing));
    choices.append(row);
    if (radio.value === focused) radio.focus({ preventScroll: true });
  }
}
function selectProvider() {
  const selected = selectedOffer();
  for (const b of picker) {
    const id = b.dataset.provider;
    const enabled = model.providers.includes(id);
    const current = selected?.provider === id;
    const offer = selectedOffer(id) || model.options.find((o) => o.provider === id);
    const timing = b.querySelector(".timing");
    timing.hidden = !offer;
    timing.textContent = offer?.timing || "";
    const subtitle = b.querySelector("small");
    subtitle.dataset.detail ??= subtitle.textContent;
    subtitle.textContent = offer?.sizeLabel || subtitle.dataset.detail;
    b.querySelector(".choice").textContent = enabled ? "" : model.ownedOnly ? "Off" : "Set up";
    b.hidden = model.ownedOnly && !enabled;
    if (enabled) b.setAttribute("aria-pressed", String(current));
    else b.removeAttribute("aria-pressed");
    b.onclick = () => {
      if (!enabled) return setup(id);
      if (!offer) return;
      choose(offer);
      selectProvider();
    };
    b.disabled = pending || model.busy;
  }
  showSizes(selected);
  byId("quote").textContent = selected
    ? (selected.terms || selected.description) +
      " · 120s limit" +
      (model.ownedOnly ? " · $0.00 external budget" : "")
    : model.options.length
      ? "Choose an available machine to continue."
      : "No providers available within budget";
  const run = byId("run");
  run.disabled = !selected || pending || model.busy || !connected;
  run.textContent =
    pending || model.busy
      ? "Working…"
      : selected
        ? "Run on " + providers[selected.provider] + "  →"
        : "Run tests";
}
byId("run").onclick = () => {
  const offer = selectedOffer();
  if (!offer) return;
  const { provider, size } = offer;
  const payload = { provider, size, commit: model.commit };
  const start = () => {
    const current = selectedOffer();
    if (model.commit !== payload.commit || current?.provider !== provider || current.size !== size)
      return report("The checkout or machine changed. Review your selection before running.");
    return submit("run", payload);
  };
  const destination = setupGuide[provider]?.destination;
  if (!destination) return start();
  const name = providers[provider];
  modal(
    "Run on " + name + "?",
    [
      node(
        "p",
        "Send the committed archive of " +
          model.repo +
          " at " +
          short(payload.commit) +
          " to " +
          destination,
      ),
      node("p", [offer.sizeLabel, offer.terms, offer.timing].join(" · ")),
      node(
        "p",
        "Committed secrets travel with the archive. Check the files and test script before you continue.",
      ),
    ],
    "Confirm " + name + " run",
    start,
  );
};
const cases = [
  ["overlapping_pickup", "Block Truck 12 at 9:30"],
  ["back_to_back", "Allow Truck 12 at 10:00"],
  ["other_truck", "Allow Truck 8 at 9:30"],
];
function outcomes(x) {
  const list = node("ul", "");
  for (const [test, label] of cases) {
    const line = x.output.split("\n").find((s) => s.startsWith("test_" + test + " "));
    if (!line || !/\.\.\. (ok|FAIL|ERROR)$/.test(line)) return null;
    const ok = line.endsWith(" ok");
    const row = node("li", label);
    row.append(node("strong", ok ? "Pass" : "Fail", ok ? "good" : "bad"));
    list.append(row);
  }
  return list;
}
function renderResult() {
  const result = byId("result");
  const latest = model.runs[0],
    x = latest?.result;
  result.replaceChildren();
  if (model.busy && !pending && latest?.status === "cancelled") {
    result.append(
      node("h3", "Waiting for provider cleanup…", "spinner"),
      node("p", "Keep T3 running until cleanup finishes. Verify release before retrying."),
    );
  } else if (model.busy || pending) {
    result.append(
      node(
        "h3",
        latest?.status === "waiting" ? "Waiting for a choice in T3" : "Running tests…",
        "spinner",
      ),
      node(
        "p",
        latest?.status === "waiting"
          ? "Open Workflows in T3 to continue."
          : latest?.title || "Starting potluck-check in T3.",
      ),
    );
  } else if (latest && !x) {
    result.append(
      node("h3", "Check this run in T3"),
      node("p", "Workflow status: " + latest.status + ". Verify cleanup before retrying."),
      action("Run details", () => inspect(latest)),
    );
  } else if (!x || x.commit !== model.commit) {
    const fixed = model.demo && model.fixed;
    result.append(
      node(
        "h3",
        fixed ? "Fix committed" : model.demo ? "Can Truck 12 take both jobs?" : "Ready to run",
      ),
      node(
        "p",
        fixed
          ? "Run the tests again to check the new commit."
          : model.demo
            ? "The delivery ends at 10:00. The pickup starts at 9:30. Dispatch should reject the second booking."
            : "Run the committed script on your chosen provider. T3 keeps the test log and cleanup result.",
      ),
    );
    if (!model.demo) result.append(node("pre", "$ sh ./" + model.script, "tail"));
  } else {
    const rows = model.demo && outcomes(x),
      pass = x.exit === 0;
    const title = rows ? (pass ? "All 3 tests passed" : "Truck 12 was double-booked") : x.status;
    const line = node("div", "", "outcome");
    line.append(
      node("h3", title, pass ? "good" : "bad"),
      action("View log", () => inspect(latest)),
    );
    result.append(line);
    if (rows) result.append(rows);
    if (x.elapsed)
      result.append(
        node("p", [x.elapsed + " total", x.cost, x.budget, x.delivery].filter(Boolean).join(" · ")),
      );
    if (!model.demo) {
      const tail = x.output.trim().split("\n").slice(-10).join("\n");
      result.append(
        node("span", short(x.commit) + " · Exit " + x.exit, "label"),
        node("pre", tail || "No output.", "tail"),
      );
    }
    const foot = node("div", "", "outcome");
    foot.append(node("p", machine(x) + " · " + x.cleanup));
    if (rows && !model.fixed && !pass) foot.append(action("Review fix →", review, "next"));
    result.append(foot);
  }
}
function render() {
  byId("screen").hidden = false;
  byId("scope").textContent = model.batch
    ? "Dispatch CI · 10,000 routes"
    : model.demo
      ? "Roll-off dispatch demo"
      : "Repository";
  byId("repo").textContent = model.demo ? "Dumpster dispatch" : model.repo;
  byId("branch").textContent = model.branch;
  byId("sha").textContent = short(model.commit);
  byId("sha").title = model.commit;
  byId("script").textContent = model.script;
  byId("schedule").hidden = byId("truck").hidden = !model.demo;
  if (!selection && model.options.length) choose(model.options[0]);
  selectProvider();
  renderResult();
  const list = byId("runs");
  list.replaceChildren();
  if (!model.runs.length) list.append(node("p", "Results will appear here and in T3 Workflows."));
  for (const r of model.runs) {
    const b = action("", () => inspect(r), "entry"),
      x = r.result;
    if (x)
      b.append(
        node("span", x.status, x.exit === 0 ? "good" : "bad"),
        node("span", machine(x)),
        node("code", short(x.commit)),
        node("small", x.cleanup),
        node("span", "View log ↗", "text"),
      );
    else b.append(node("span", r.status), node("small", r.title || "potluck-check"));
    list.append(b);
  }
}
async function refresh() {
  clearTimeout(timer);
  const request = ++revision;
  try {
    const state = await api("state");
    if (request !== revision) return;
    if (!connected) report("");
    connected = true;
    model = state;
    if (lastId && state.runs.some((r) => r.runId === lastId)) lastId = null;
    if (lastId) model.busy = true;
    byId("connection").className = "ready";
    byId("connection").textContent = "T3 connected";
    render();
    timer = setTimeout(refresh, model.busy ? 850 : 12000);
  } catch (e) {
    if (request !== revision) return;
    connected = false;
    byId("connection").className = "";
    byId("connection").textContent = "Disconnected";
    report(e.message);
    byId("run").disabled = true;
    if (token) timer = setTimeout(refresh, 10000);
  }
}
async function submit(route, input) {
  if (pending || model.busy || !connected) return;
  pending = true;
  clearTimeout(timer);
  revision++;
  selectProvider();
  report("");
  try {
    const data = await api(route, input);
    lastId = data.runId;
  } catch (e) {
    report(e.message);
  } finally {
    pending = false;
    await refresh();
  }
}
byId("refresh").onclick = () => {
  report("");
  refresh();
};
refresh();
