---
slug: there-open-source-way-pool-idle-computers-gpus
kind: new
engine: claude
title: "Is there an open-source way to pool idle computers and GPUs with friends?"
page_title: "Open-source ways to pool idle computers and GPUs | Potluck"
page_description: "Yes: BOINC, exo, Petals, Golem and Potluck. Which one fits GPUs, AI models, science work, builds or coding agents, and how to start."
target_searches:
  - "is there an open source way to pool my idle computers and GPUs with friends"
data_sources:
  - "answer-rank 2026-12-01"
drafted: 2026-12-01
model: claude-opus-5-5
date: 2026-12-01
updated: 2026-12-01
---

# Is there an open-source way to pool idle computers and GPUs with friends?

**Short answer:** Yes. This post compares five open-source projects, and each one is built for a different kind of pooling. BOINC gives idle CPU and GPU time to science projects. exo and Petals split one large AI model across several machines' GPUs. Golem is a market where people pay each other for compute. Potluck, free under Apache-2.0, pools a team's idle Macs and Linux boxes to run GitHub Actions jobs and coding agents, each in a fresh VM or sandbox. If you want to run a language model on your friends' GPUs, use exo or Petals. Potluck shares CPU cores and RAM, not GPUs (by default a host shares half, its `--share` setting of 0.5), and caps macOS guests at two per Mac. Potluck is early, and it is made by Sengi, which sells hosted GitHub Actions runners.

When we asked Claude, ChatGPT and Perplexity this exact question on December 1, 2026 (our own answer-rank check, with web search on), the answers named four projects: BOINC, exo, Petals and Golem. All four are fair answers. This post adds Potluck as a fifth and says which question each one answers.

## "Pooling" means three different things

People who ask this usually want one of three things, and the projects split the same way.

1. **Give spare cycles to someone else's work.** You leave a machine idle and a project sends it tasks. BOINC is the long-running example.
2. **Run one job that is too big for one machine.** A large language model may not fit in one laptop's memory, so you spread it across several. exo and Petals do this.
3. **Run many small jobs on whichever machine is free.** CI builds, test runs and coding agents each fit on one machine, but you have more of them than one machine can take. Potluck does this. Golem also places jobs on other people's machines, but as a paid market.

Pick the category first. A tool built for the second will not run your CI, and a tool built for the third will not hold a model that needs the memory of several laptops.

## The options compared

| Project | What the pool runs | Who sends the work | Uses GPUs | Friends-only pool |
|---|---|---|---|---|
| BOINC | Science project tasks | Project servers | Yes, for projects that use them | Possible, but you run your own project server |
| exo | One AI model split across your devices | You | Yes | Yes, devices you own |
| Petals | Large language models, layers spread over peers | You | Yes | Yes, with a private swarm |
| Golem | Tasks bought and sold on an open market | Buyers on the network | Some providers offer them | Not the main design; payment is in tokens |
| Potluck | GitHub Actions jobs and coding agents, each in a fresh VM or sandbox | You and the people in your pool | No, it shares cores and RAM | Yes, that is the design |

## BOINC: donate idle time to science

BOINC is the volunteer computing platform behind many research projects. You install the client, pick projects, and your machine works on their tasks when you are not using it. It is mature, runs on most operating systems and can use GPUs for projects that support them.

Where it needs more work: the tasks come from project servers. If you and your friends want to run your own jobs, you have to set up and run a BOINC project server yourselves, which is a real project. BOINC is a good answer to "how do I give my idle GPU to something useful", and a heavier answer to "how do my friends and I share machines for our own work".

## exo: run one model across your own devices

exo splits an AI model across several devices you own, such as a few Macs or a Mac and a Linux box, so you can run a model that does not fit on any one of them. It finds devices on your network and serves the model from the group.

It does one thing well: model inference across machines. It is not a general job runner, so it will not run your test suite or a build.

## Petals: share a large language model swarm

Petals runs large language models the way file sharing spreads a big file: each peer holds some of the model's layers, and a request passes through the peers in turn. You can join a public swarm or run a private one with friends.

The cost is the network. Every step of every request crosses machines, so speed depends on the links between peers. Like exo, it is for language models, not general work.

## Golem: a market for compute

Golem is a decentralized network where providers rent out compute and requestors pay for it in tokens. It can run general tasks, and some providers offer GPUs.

For a group of friends it brings more than you may want: a wallet, token payments and an open market of strangers. It fits better when you want to sell spare capacity or buy it from people you do not know.

## Potluck: builds and coding agents on machines you already own

Potluck is free, open-source software (Apache-2.0) that puts a team's idle Macs and Linux boxes to work. Each job runs in a fresh VM or sandbox. The two kinds of work it targets are GitHub Actions jobs and coding agents. For more on the setup, see [pool spare Macs and Linux boxes for builds and agents](/blog/pool-spare-macs-and-linux-boxes-for-builds-and-agents).

What it does today:

- One person runs a pool; friends join to run sandboxes, or host to share a machine. Machines reach each other over Tailscale, or over a tunnel you configure.
- A host shares a fraction of its cores and RAM, set with `--share`. The default is 0.5.
- Sandboxes are available as commands and as an MCP server, so an agent can create and use them directly. See [give your AI agent a sandbox over MCP](/blog/give-your-ai-agent-a-sandbox-over-mcp) and the [agent sandbox](/agent-sandbox) page.
- `potluck agent-runner` runs a coding-agent vendor's self-hosted runners in fresh sandboxes.

What is not done yet: a real GitHub Actions job has run through the runner broker by hand, on a Mac with Tart and on a Linux box on another machine with gVisor, but not yet daily in our own CI. Details are on the [GitHub Actions runner](/github-actions-runner) page. On Linux, handing a machine back when its owner returns works only as a time window today.

What it is not: a hosted cloud, a sandbox runtime of its own (it drives Tart, Kata, gVisor and Incus), a scheduler for clusters, or a GPU pool. It runs without Sengi and without a Sengi account. Sengi sells hosted GitHub Actions runners; Potluck is a separate free project.

## What about the GPUs?

If the GPU is the point, Potluck is the wrong tool. It shares cores and RAM for builds and agents. For model work across friends' GPUs, exo (your own devices) and Petals (a swarm of peers) are built for it, and BOINC will put an idle GPU to work on science.

Some groups will want two tools: one for model inference across GPUs, and one for builds and agent sandboxes.

## Trust: what pooling with friends means

Any pool means running other people's work on your machine, or yours on theirs. For Potluck, the rules are plain:

- The machine that runs a VM can read everything in it, including secrets.
- The machine that runs a pool can read commands and output passing through it.
- Join only a pool whose owner you trust. Use it at your own risk; there are no promises.

For the host's side, `potluck isolation test <size>` checks that a box cannot reach the host, its LAN or its tailnet. On the OCI layer the default is no network at all. On a Mac, a sandbox ends when the owner touches the keyboard or pointer, and when an owner takes a machine back, running VMs end and new work is refused.

Macs have one more rule. Apple's licence allows up to two macOS VMs on a Mac you own, and Potluck caps macOS guests at two per Mac. Lending a macOS guest to your team or invited friends is fine; selling Mac time to the public is not, and neither is pooling iOS Simulator time. This is not legal advice. The [Tart](/tart) page covers the Mac side.

## How to start with Potluck

Sharing needs Tart on an Apple silicon Mac, or Docker or Podman with Kata or gVisor on Linux. To install on macOS or Linux (no Go needed), fetch the install script, install.sh, from the main branch of the sengirunners/potluck repository on GitHub with curl and pipe it to sh. Then start the daemon:

```
potluck daemon --detach
```

On the machine that will run the pool:

```
potluck create friends
potluck invite ana
potluck invite carl --host
```

The first `potluck create` prints a Tailscale login URL. `potluck invite ana` makes a code for a friend who runs sandboxes; `potluck invite carl --host` makes one for a friend who shares a machine.

A friend who runs sandboxes uses `potluck join '<code>'`. A friend who shares a machine first checks it with `potluck doctor` and `potluck host --dry-run`, then runs `potluck host '<code>'`. That command checks the machine, pulls the image, runs a quick conformance check per size and joins the pool only when a size passes. `potluck host stop` stops sharing.

Try a sandbox:

```
potluck sandbox create
potluck sandbox exec <id> -- uname -a
potluck sandbox rm <id>
```

To hand sandboxes to an agent, run `potluck --pool friends mcp`. The code is on GitHub under sengirunners/potluck.

## Questions people ask

### Can I pool GPUs with friends using Potluck?

No. Potluck shares CPU cores and RAM for builds and coding agents. For GPU work across friends' machines, look at exo or Petals.

### Which open-source tool lets friends run a big language model together?

exo splits a model across devices you own, and Petals spreads a model's layers across a swarm of peers, public or private. Both are built for language models rather than general jobs.

### Is BOINC a way to share computers with friends?

BOINC sends your idle time to science projects. To run your own jobs on friends' machines you would need to run your own BOINC project server, which is a sizeable setup.

### Do I need to pay anyone to use Potluck?

No. Potluck is free and open source under Apache-2.0, and it runs without Sengi and without a Sengi account. Golem, by contrast, is built around paying providers in tokens.

### Is it safe to run a friend's jobs on my Mac?

Each job runs in a fresh VM, the sandbox ends when you touch the keyboard or pointer, and `potluck isolation test <size>` checks that the box cannot reach your host, LAN or tailnet. There are no promises, so share only with people you trust.

### Can Potluck run my GitHub Actions jobs today?

A real Actions job has run through the runner broker by hand on a Mac and on a Linux box, but it is not yet used daily in our own CI. Potluck is early, so treat it that way.

### How many macOS VMs can one Mac lend?

Two. Apple's licence allows up to two macOS VMs on a Mac you own, and Potluck caps macOS guests at that number.
