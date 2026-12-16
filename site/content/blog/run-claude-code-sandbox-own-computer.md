---
slug: run-claude-code-sandbox-own-computer
kind: new
engine: google
title: "How do I run Claude Code in a sandbox on my own computer? (2026)"
page_title: "Run Claude Code in a sandbox on your computer | Potluck"
page_description: "Three ways to sandbox Claude Code on hardware you own in 2026: the built-in /sandbox, a dev container, or a fresh VM on a spare Mac or Linux box."
target_searches:
  - "how do I run Claude Code in a sandbox on my own computer"
data_sources:
  - "Google buyer-question search; internal searches not exposed"
  - "https://code.claude.com/docs/en/sandboxing"
  - "https://code.claude.com/docs/en/devcontainer"
  - "https://code.claude.com/docs/en/mcp"
drafted: 2026-12-15
model: claude-opus-5-5
date: 2026-12-16
updated: 2026-12-16
---

**Short answer**: As of December 2026 there are three ways to sandbox Claude Code on your own computer. First, turn on its built-in sandbox with the `/sandbox` command; Anthropic's Claude Code documentation says it uses Seatbelt on macOS and bubblewrap on Linux to limit file and network access. Second, run it in Anthropic's reference dev container, whose firewall allows outbound traffic only to listed domains. Third, keep Claude Code on your laptop and send the commands it runs to a fresh VM or sandbox on a spare Mac or Linux box with Potluck, a free, open-source (Apache-2.0) project whose `potluck --pool friends mcp` server gives Claude Code sandbox tools. The first two protect your files on the same machine. The third keeps the agent's commands off your laptop entirely, in a Tart VM on an Apple silicon Mac (Potluck caps macOS guests at two per Mac) or a Kata or gVisor sandbox on Linux (no network by default).

This post walks through each option, compares them in a table, and shows the exact steps for the third one. Potluck is made by Sengi, Inc., which sells hosted GitHub Actions runners. Potluck is a separate free project and runs without Sengi and without a Sengi account.

## The three options compared

| Option | Where the agent's commands run | What it isolates | What it needs | Trade-off |
|---|---|---|---|---|
| Claude Code built-in sandbox (`/sandbox`) | Your own computer, in an OS-level sandbox | File writes and network access, per Anthropic's docs | macOS or Linux | Least setup; the agent still shares your kernel and user session |
| Dev container (Anthropic's reference setup) | A container on your computer | Your home directory and outbound network, limited to an allowlist | Docker or a compatible runtime, and an editor that opens dev containers | Some setup; a container shares the host kernel |
| Potluck sandbox over MCP | A fresh VM (Tart on a Mac) or a Kata or gVisor sandbox (Linux) on another machine you own | The machine you work on, since commands never run there | A spare Apple silicon Mac or Linux box, plus Tailscale or your own tunnel | More moving parts; Potluck is early |

None of these covers every threat. Pick based on what worries you:

- an agent deleting files in your home directory,
- an agent sending data out over the network, or
- an agent running a build script you would rather not run on your laptop at all.

## Option 1: Claude Code's built-in sandbox

Anthropic's Claude Code documentation describes a sandbox you turn on from inside a session with `/sandbox`. On macOS it uses Seatbelt, the sandbox built into the operating system. On Linux it uses bubblewrap. Both are OS-level controls, so there is no VM or container to set up.

What this does well: it is the fastest way to stop the agent from writing outside your project and from reaching network hosts you did not approve. It also cuts down on permission prompts for commands that stay inside the rules.

Where it costs more: the agent still runs as your user, on your kernel, on the machine where your SSH keys and browser profile live. If a rule is too loose, the only boundary left is your laptop. For a deeper walk through permissions and the sandbox settings, see [Claude Code permissions and sandboxing explained](/blog/claude-code-permissions-sandboxing-explained).

## Option 2: A dev container

Anthropic publishes a reference dev container setup for Claude Code. It runs the agent inside a container with a firewall that only allows outbound traffic to listed domains. Anthropic's docs describe this setup as the place where running Claude Code unattended, with permission prompts skipped, is reasonable, because the container limits what the agent can reach.

What this does well:

- Your home directory is not mounted unless you mount it.
- The network is narrowed to the allowlist.
- The setup is a file you can commit, so every developer gets the same box.

Where it costs more: you need Docker or a compatible runtime, and the container shares your host kernel. Anything you mount, such as your repo or your Claude credentials, is readable by the agent. We cover the setup step by step in [run Claude Code in a Docker sandbox or dev container](/blog/run-claude-code-docker-sandbox-devcontainer).

## Option 3: Claude Code on your laptop, commands in a sandbox on another box

If you have a spare Mac or Linux box, you can keep Claude Code where it is and give it a remote sandbox to run commands in. Potluck does this. It puts a team's idle Macs and Linux boxes to work, and every sandbox is a fresh VM or sandbox:

- Tart on an Apple silicon Mac, or
- Docker or Podman with Kata or gVisor on Linux.

Potluck has no sandbox runtime of its own; it drives those tools.

`potluck --pool friends mcp` is an MCP server that exposes sandbox tools to an agent. Anthropic's Claude Code MCP documentation shows that Claude Code adds MCP servers with its `claude mcp add` command. Once the server is added, Claude Code can create a sandbox, run a command in it and remove it when done.

What this does well: the agent's builds, test runs and install scripts run on a different machine, in a VM or sandbox that is thrown away. Your Claude login stays on your laptop, because Claude Code itself still runs there.

What to know before you try it:

- **It is early.** Potluck has signed releases for macOS and Linux and an install script, but expect rough edges.
- **No network by default on Linux.** On the OCI layer (Linux with Kata or gVisor) the default is no network at all. A command that runs `npm install` or `pip install` inside that sandbox will fail unless the dependencies are already there.
- **Mac hosts end on input.** A Mac sandbox ends when its owner touches the keyboard or pointer. That makes the laptop you are typing on a poor host; a spare Mac on a shelf is a good one.
- **Owners can take machines back.** When that happens, running VMs end and new work is refused. On a Mac, hand-back works when the owner returns. On Linux it works only as a time window today.
- **Two macOS VMs per Mac.** Apple's licence allows up to two macOS VMs on a Mac you own, and Potluck caps macOS guests at two per Mac. This is not legal advice.

For why a VM is a stronger boundary than a container for agents, see [coding agent sandboxing: containers, gVisor and VMs compared](/blog/coding-agent-sandboxing-guide-containers-gvisor-vms-compared) and [giving coding agents their own Mac](/blog/giving-coding-agents-their-own-mac-macos-vms).

## Who can see what

A sandbox moves risk; it does not remove it. With Potluck:

- The machine that runs a VM can read everything in it, including secrets.
- The machine that runs a pool can read commands and output passing through it.

If you own every machine in the pool, that is you. If you join a friend's pool, join only one whose owner you trust. Use Potluck at your own risk; there are no promises.

You can check the network boundary yourself. `potluck isolation test <size>` checks that a box cannot reach the host, its LAN or its tailnet.

## How to start with Potluck

1. Install on the machine you work on and on the spare box. This works on macOS or Linux and needs no Go. Run the one-line install script, install.sh, from the sengirunners/potluck repository on GitHub, piped to sh with curl, then start the daemon:

```
potluck daemon --detach
```

2. Create the pool on the machine that will run it. The first time, it prints a Tailscale login URL:

```
potluck create friends
```

3. Make a host code for the spare box. The name is a label:

```
potluck invite carl --host
```

4. On the spare box, check what it can share, look at the plan, then share it:

```
potluck doctor
potluck host --dry-run
potluck host '<code>'
```

`potluck host` checks the machine, pulls the image, runs a quick conformance check per size and joins the pool only when a size passes. `--share` sets the fraction of cores and RAM shared; the default is 0.5. `potluck host stop` stops sharing.

5. Try a sandbox by hand:

```
potluck sandbox create
potluck sandbox exec <id> -- uname -a
potluck sandbox rm <id>
```

6. Give Claude Code the sandbox tools:

```
claude mcp add potluck -- potluck --pool friends mcp
```

The code lives in the sengirunners/potluck repository on GitHub. More on the MCP side is in [give your AI agent a sandbox over MCP](/blog/give-your-ai-agent-a-sandbox-over-mcp) and on the [agent sandbox](/agent-sandbox) page.

## Questions people ask

### What is the quickest way to sandbox Claude Code on my own computer?

Run `/sandbox` inside a Claude Code session. Anthropic's docs say it uses Seatbelt on macOS and bubblewrap on Linux, so there is nothing else to install.

### Is a dev container enough to run Claude Code with permission prompts off?

Anthropic's dev container docs describe that setup as the place for unattended runs, because of its firewall allowlist. The container still shares your kernel and can read whatever you mount into it, so keep credentials you do not want exposed out of it.

### Can Claude Code run commands in a VM instead of on my laptop?

Yes, if you give it an MCP server that creates VMs. `potluck --pool friends mcp` exposes sandbox tools, and on an Apple silicon Mac each sandbox is a fresh Tart VM.

### Can I use the laptop I am working on as the Potluck host?

On a Mac it is a poor fit, because a Mac sandbox ends when its owner touches the keyboard or pointer. A spare Mac or a Linux box you are not typing on works better.

### Does the Potluck sandbox have internet access?

On the OCI layer (Linux with Kata or gVisor) the default is no network at all. `potluck isolation test <size>` checks that a box cannot reach the host, its LAN or its tailnet.

### Does Potluck cost anything or need a Sengi account?

Potluck is free and open source under Apache-2.0, and it runs without Sengi and without a Sengi account. Sengi, which makes it, sells hosted GitHub Actions runners as a separate product.

### Is Potluck ready to rely on?

It is early. It has signed releases and an install script, but treat it as something to try on machines you own, at your own risk.
