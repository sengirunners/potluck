---
slug: actions-runner-controller-self-hosted-runners-kubernetes
kind: new
engine: claude
title: "Actions Runner Controller: Self-Hosted Runners on Kubernetes in 2026"
page_title: "Actions Runner Controller on Kubernetes (2026) | Potluck"
page_description: "How Actions Runner Controller runs self-hosted GitHub Actions runners on Kubernetes in 2026: how it works, what it installs, its limits, and other options."
target_searches:
  - "actions-runner-controller self-hosted runners Kubernetes"
  - "actions-runner-controller Kubernetes self-hosted runners overview"
  - "Actions Runner Controller Kubernetes self-hosted runners"
  - "actions-runner-controller Kubernetes self-hosted runners"
  - "Actions Runner Controller self-hosted Kubernetes runners"
  - "Actions Runner Controller self-hosted Kubernetes GitHub Actions"
data_sources:
  - "AI search x6"
  - "AI search x2"
  - "AI search x1"
  - "https://docs.github.com/en/actions/concepts/runners/actions-runner-controller"
  - "https://docs.github.com/en/actions/reference/runners/self-hosted-runners"
drafted: 2026-12-08
model: claude-opus-5-5
date: 2026-12-19
updated: 2026-12-19
---

# Actions Runner Controller: Self-Hosted Runners on Kubernetes in 2026

**Short answer**: Actions Runner Controller (ARC) is GitHub's Kubernetes operator for self-hosted GitHub Actions runners. It creates runner scale sets that start a fresh runner pod for each job and remove it afterwards, scaling with the number of workflows running in a repository, organization or enterprise. You install it from two Helm charts, which GitHub Docs says are published only as OCI packages, and you target a scale set by its installation name in `runs-on`. The code is Apache-2.0 licensed, so your real costs are the cluster and the people who run it. GitHub Docs recommends ARC for organizations that have Kubernetes infrastructure and teams with Kubernetes expertise. Without a cluster, the options are GitHub's Runner Scale Set Client, your own webhook-based autoscaler, single ephemeral runners, GitHub-hosted runners, or a pool of machines you already own.

This post covers how ARC works, what it installs, the limits you will hit, and where other options fit. All ARC facts come from two GitHub Docs pages: the Actions Runner Controller concepts page and the Self-hosted runners reference.

## ARC compared with the other ways to run self-hosted runners

A note on bias first: Potluck is made by Sengi, which sells hosted GitHub Actions runners. Potluck itself is a separate, free, open-source project.

| Option | Where runners live | Scaling | Good fit | What it costs you |
|---|---|---|---|---|
| Actions Runner Controller | Pods in your Kubernetes cluster | Runner scale sets, one ephemeral runner per job | Teams with a cluster and people who run it | Cluster capacity, Helm upgrades, runner images, log forwarding |
| Runner Scale Set Client | VMs, containers, on-premise or cloud, outside Kubernetes | Same scale set APIs, you write the provisioning | Platform teams building their own autoscaler, including Windows and macOS | Engineering time to write and run the provisioning code |
| Your own autoscaler on the workflow_job webhook | Anywhere you can start a runner | Reacts to queued, in_progress and completed events | Small custom setups | Depends on webhook delivery timing; GitHub Docs points to ARC or the Scale Set Client for larger volume |
| A single runner registered with `--ephemeral` | One machine | None by itself; it takes one job, then de-registers | Trying self-hosting on one box | You script the wipe and re-registration |
| GitHub-hosted runners | GitHub's machines | Built in | Teams that want low maintenance | Usage billed by GitHub, and less control over the hardware |
| Potluck (early) | Fresh VMs or sandboxes on Macs and Linux boxes your team owns | A pool of shared machines | Teams with spare hardware and no cluster | Your hardware; it is early and not yet used daily in our own CI |

## How ARC works on a Kubernetes cluster

GitHub Docs describes ARC's autoscaling runner scale set mode as a chain of controllers. In order:

1. You install ARC from its Helm charts. A controller manager pod runs in the namespace you choose.
2. You deploy an `AutoscalingRunnerSet` resource, from the second Helm chart or your own manifest.
3. The AutoscalingRunnerSet controller calls the GitHub API to look up the runner group, then fetches or creates the runner scale set in the GitHub Actions service.
4. A listener pod starts, authenticates to the GitHub Actions service and holds an HTTPS long poll open, idle until a "Job Available" message arrives.
5. When a workflow's `runs-on` matches the scale set name or its labels, the service sends that message. The listener checks whether it can scale to the desired count, acknowledges, and patches the EphemeralRunnerSet replica count through the Kubernetes API, using a service account and a role bound to it.
6. The EphemeralRunner controller requests a just-in-time (JIT) configuration token and creates runner pods. If a pod's status is failed, it retries up to 5 times.
7. The runner in the pod registers with the JIT token, opens its own long poll, receives the job and streams logs and status back to GitHub.
8. When the job finishes, the controller checks with GitHub that the runner can be deleted, and the runner is removed.

The result is one clean runner per job. GitHub Docs recommends ephemeral runners for any autoscaling setup, because GitHub assigns only one job to an ephemeral runner, which limits the exposure of sensitive resources from earlier jobs.

## What you install: Helm charts, custom resources and the runner image

GitHub Docs lists ARC as two Helm charts and one container image:

- `gha-runner-scale-set-controller`, the chart for the controller
- `gha-runner-scale-set`, the chart for each runner scale set
- the `gha-runner-scale-set-controller` container image

The charts are published only as OCI packages on GitHub Packages. There are no tarballs and no Helm repository on GitHub Pages. ARC also needs its custom resource definitions installed, since they are not part of a default Kubernetes installation. The docs list two API groups: `actions.github.com/v1alpha1` and `actions.summerwind.net/v1alpha1`.

The runner image GitHub maintains is deliberately small. It contains the runner binaries, the runner container hooks and Docker, which is needed for Docker-in-Docker mode. A new image ships with each runner release, tagged with the runner version and `latest`. For anything else you either use setup actions such as `actions/setup-node` and `actions/setup-java` in the workflow, or build your own image. A custom image must keep the runner under `/home/runner/` and start it with `/home/runner/run.sh`. If you use Kubernetes mode, the hooks go in `/home/runner/k8s`.

## Limits and numbers worth knowing

These come from GitHub Docs, not from our own testing:

- **45 characters**: the maximum length of an `AutoscalingRunnerSet` name. Every other resource name is the installation name plus a fixed suffix, such as `-gha-rs-controller` (18 characters reserved), and a name over your Kubernetes version's limit gives an error. Keep installation names short.
- **5 retries**: how many times the controller retries a failed runner pod.
- **60 seconds**: if an assigned runner does not pick up a job in that time, the job is re-queued.
- **24 hours**: a job with no matching runner stays queued, then fails.
- **63 days**: if you turn off automatic runner updates, you must update within 63 days of a new version, or GitHub stops assigning jobs to that runner.
- **Port 443 and 70 kilobits per second**: runners need outbound HTTPS on port 443 and at least 70 kbps up and down, plus access to the GitHub domains the reference lists.

The 63-day rule matters more on ARC than on long-lived machines. GitHub Docs notes that ephemeral runners in containers can update repeatedly when a new version ships, and that turning off automatic updates lets you update the version in the image on your own schedule.

## Running workflows on ARC

In a workflow, set `runs-on` to the scale set's installation name, or to the `runnerScaleSetName` value in your `values.yaml`. To route jobs by more than one name, set `scaleSetLabels` in `values.yaml`. A minimal job looks like this, where `my-scale-set` stands for your installation name:

```yaml
jobs:
  build:
    runs-on: my-scale-set
    steps:
      - uses: actions/checkout@v4
      - run: make test
```

If your workflows use Docker container actions or service containers, the self-hosted runners reference says the runner must be Linux with Docker installed. On ARC that means Docker-in-Docker mode, or Kubernetes mode with the runner container hooks.

## Where ARC costs more work

ARC does its job well when a team already runs Kubernetes: scale sets, ephemeral pods and a controller GitHub maintains. The work sits around it:

- **Logs**: GitHub Docs warns that runner logs on ephemeral runners must go to external storage for troubleshooting, and recommends setting that up before production use.
- **Images**: the stock image is minimal, so build tools come from setup actions or an image you build and keep current.
- **Resource names**: installation names plus fixed suffixes must fit your Kubernetes version's name limits, so naming needs planning.
- **macOS**: ARC runs runners as pods built from a Linux image. For macOS jobs, GitHub Docs points to the Runner Scale Set Client, which supports Windows, Linux and macOS outside Kubernetes, and you provide the Macs. See [self-hosted macOS runners with a fresh VM every job](/blog/self-hosted-macos-runners-fresh-vm-every-job).

For a closer look at ARC, see [Actions Runner Controller (ARC) explained](/blog/actions-runner-controller-github-actions-runner-controller-arc), and for a wider survey, [the best self-hosted CI runners](/blog/best-self-hosted-ci-runners).

## When you have machines but no cluster: Potluck

Potluck is free, open-source (Apache-2.0) software that puts a team's idle Macs and Linux boxes to work. It runs GitHub Actions jobs and coding agents in a fresh VM or sandbox on machines you own. It is not a hosted cloud, not a sandbox runtime of its own (it drives Tart, Kata, gVisor and Incus) and not a cluster scheduler, so it does not replace ARC on a cluster you already run.

The status is early. A real Actions job has been run through Potluck's runner broker, by hand, on a Mac with Tart and on a Linux box on another machine with OCI and gVisor. It is not yet running daily in our own CI.

What to know before you share a machine:

- Sharing needs Tart on an Apple silicon Mac, or Docker or Podman with Kata or gVisor on Linux.
- Apple's licence allows up to two macOS VMs on a Mac you own, so Potluck caps macOS guests at two per Mac. Lending them to your team or invited friends is fine; selling Mac time to the public is not. This is not legal advice.
- A Mac sandbox ends when its owner touches the keyboard or pointer. On Linux, hand-back works only as a time window today.
- The machine running a VM can read everything in it, including secrets, and the machine running a pool can read commands and output passing through it. Join only a pool whose owner you trust.

More on the runner side is on the [GitHub Actions runner page](/github-actions-runner) and in [pool spare Macs and Linux boxes for builds and agents](/blog/pool-spare-macs-and-linux-boxes-for-builds-and-agents).

## How to start with Potluck

On macOS or Linux (no Go needed), run the one-line install script, install.sh from the main branch of the sengirunners/potluck repository on GitHub, piped to sh. Then start the daemon:

```sh
potluck daemon --detach
```

On the machine that runs the pool, create it and invite people. The first `create` prints a Tailscale login URL.

```sh
potluck create friends
potluck invite ana
potluck invite carl --host
```

Ana runs `potluck join '<code>'`. Carl shares a machine with `potluck host '<code>'`, which checks the machine, pulls the image, runs a conformance check per size and joins only when a size passes. Before that, `potluck doctor` shows what the machine can share and `potluck host --dry-run` prints the plan. `--share` (default 0.5) sets the fraction of cores and RAM shared, and `potluck host stop` ends sharing. Run `potluck isolation test <size>` to check that a box cannot reach the host, its LAN or its tailnet. The source code is in the sengirunners/potluck repository on GitHub.

## Questions people ask

### What is Actions Runner Controller?

ARC is a Kubernetes operator that runs and scales self-hosted GitHub Actions runners. GitHub Docs calls it the reference implementation of GitHub's scale set APIs and the recommended Kubernetes option for autoscaling runners.

### Does Actions Runner Controller cost anything?

The code is Apache-2.0 licensed, as the legal notice in GitHub Docs shows. You pay for the cluster that runs the pods and the time to maintain charts, images and log forwarding.

### How do I install ARC?

Install the `gha-runner-scale-set-controller` Helm chart, then one `gha-runner-scale-set` chart per scale set. Both are published only as OCI packages on GitHub Packages.

### Can ARC run macOS jobs?

ARC runs runners as pods built from a Linux runner image. For macOS, GitHub Docs points to the Runner Scale Set Client, which works outside Kubernetes and supports macOS on machines you provide.

### How long does a job wait if no ARC runner picks it up?

GitHub Docs says a job with no matching runner stays queued for up to 24 hours and then fails. An assigned runner that does not take the job within 60 seconds causes a re-queue.

### Do I need Kubernetes to autoscale self-hosted runners?

No. GitHub Docs lists the Runner Scale Set Client and webhook-based autoscaling as options outside Kubernetes. Potluck is another route for teams with spare Macs and Linux boxes, though it is early.

### Is Potluck a replacement for ARC?

Not for teams already running a cluster. Potluck pools machines you own and runs each job in a fresh VM or sandbox; it is not a cluster scheduler.
