// Unofficial T3 Code workflow. See README.md before enabling it.
import { settings, pin, check, availableProviders, scheduledProvider } from "./lib/check.mjs";
import { selectedSize, sizeLabel } from "./lib/sizes.mjs";
import { choices, labels } from "./lib/usage.mjs";
import { stagePreview } from "./lib/stage.mjs";

const { workflow, daily, step, title, ask, stop, runs } = T3;
const workflowName = "potluck-check";
const report = Schema.Struct({
  status: Schema.String,
  provider: Schema.String,
  size: Schema.String,
  sizeLabel: Schema.String,
  elapsed: Schema.String,
  cost: Schema.String,
  budget: Schema.String,
  cleanup: Schema.String,
  commit: Schema.String,
  exit: Schema.Number,
  output: Schema.String,
  delivery: Schema.optional(Schema.String),
});
const { at } = settings();

workflow(
  workflowName,
  {
    version: 3,
    payload: Schema.Struct({
      provider: Schema.optional(Schema.Literals(["potluck", "sengi", "docker", "boat"])),
      size: Schema.optional(Schema.String),
      commit: Schema.optional(Schema.String),
      scheduledAt: Schema.optional(Schema.String),
    }),
    triggers: at ? [daily(at)] : [],
    returns: report,
    concurrency: 1,
    resumeAfter: [],
  },
  Effect.fn(function* (input, run) {
    const config = settings();
    const commit = yield* step(
      "Pin checkout",
      { returns: Schema.String },
      Effect.tryPromise(() => pin(config.repo, input.commit)),
    );
    const ref = commit.slice(0, 8);
    const task = config.batch ? "Dispatch CI · 10,000 routes" : "Run tests";
    let provider = input.provider ?? (input.scheduledAt ? scheduledProvider(config) : undefined);
    let size = input.size;
    if (size !== undefined && !input.provider) return yield* stop("A size requires a provider");
    const interactive = !provider;
    if (!provider) {
      const options = yield* step(
        "Check capacity and recent timings",
        {
          returns: Schema.Array(
            Schema.Struct({
              value: Schema.String,
              description: Schema.String,
              provider: Schema.Literals(["potluck", "sengi", "docker", "boat"]),
              size: Schema.String,
            }),
          ),
        },
        Effect.tryPromise(() => choices(config, availableProviders(config), commit)),
      );
      yield* title(task + " · " + ref);
      // Stock T3 has one-digit shortcuts. Keep Cancel within the first nine
      // entries, grouping by provider only for larger menus.
      let offered = options;
      if (options.length > 8) {
        const groups = [...new Set(options.map((o) => labels[o.provider]))];
        const group = yield* ask("provider", {
          title: "Choose a provider to compare machine sizes",
          choices: [...groups, "Cancel"],
          timeout: "10 minutes",
        });
        if (Option.isNone(group) || group.value.choice === "Cancel")
          return yield* stop("Cancelled before launch");
        const name = group.value.choice;
        offered = options.filter((o) => labels[o.provider] === name);
        if (!offered.length || offered.length > 8) return yield* stop("Unknown compute group");
      }
      const answer = yield* ask(options.length > 8 ? "size" : "provider", {
        title: "Choose compute · 120s limit" + (config.ownedOnly ? " · $0.00 external budget" : ""),
        choices: [...offered.map(({ value, description }) => ({ value, description })), "Cancel"],
        timeout: "10 minutes",
      });
      if (Option.isNone(answer) || answer.value.choice === "Cancel")
        return yield* stop("Cancelled before launch");
      const choice = answer.value.choice;
      const option = offered.find((o) => o.value === choice);
      if (!option) return yield* stop("Unknown compute option");
      provider = option.provider;
      size = option.size;
    }
    size = selectedSize(config, provider, size);
    const label =
      provider === "potluck"
        ? labels[provider]
        : labels[provider] + " · " + sizeLabel(provider, size);
    yield* title(label + " · " + task + " · " + ref);
    const result = yield* step(
      (config.batch ? "Test and optimize on " : "Test on ") + label,
      { returns: report },
      Effect.gen(function* () {
        // Stock T3 lets an in-flight code step finish after the run is cancelled.
        // Read the active runs in this step's context, including after an ask.
        const query = Effect.runPromiseWith(yield* Effect.context());
        const active = runs({ workflow: workflowName, status: "running" }).pipe(
          Effect.timeout("5 seconds"),
        );
        const isRunning = async () => (await query(active)).some((row) => row.id === run.id);
        return yield* Effect.tryPromise((signal) =>
          check({ ...config, provider, size, commit, runId: run.id, signal, isRunning }),
        );
      }),
    );
    const summary = [result.status, label, result.elapsed, result.cost].join(" · ");
    yield* title(summary);
    if (!config.batch || !interactive || result.exit !== 0) return result;

    const approval = yield* ask("preview", {
      title: "Stage " + ref + " locally?",
      choices: [
        {
          value: "Stage preview",
          description: "Promote the tested dispatch code to the local preview.",
        },
        { value: "Skip", description: "Keep the current preview." },
      ],
      timeout: "10 minutes",
    });
    if (Option.isNone(approval) || approval.value.choice !== "Stage preview")
      return { ...result, delivery: "Preview unchanged" };
    const delivery = yield* step(
      "Stage local preview",
      { returns: Schema.String },
      Effect.tryPromise(() =>
        stagePreview({ repo: config.repo, commit, state: config.state, output: result.output }),
      ),
    );
    yield* title("Staged · " + label + " · " + result.elapsed + " · " + result.cost);
    return { ...result, delivery };
  }),
);
