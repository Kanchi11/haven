# ADR 0014: Isolating untrusted apps

- **Status:** accepted (M6, first part)
- **Date:** 2026-12-23

## Context

Haven runs code people did not read, often written by AI agents. Until now every app ran as an ordinary process under the same Linux user as Haven itself, so a malicious app could read the control plane's data (including the master key that protects every secret), read `/etc/haven` (the sign-in client's secret), call the cloud metadata address for the machine's AWS credentials, connect to the control plane or other apps, and use all the memory or processes the machine had.

## Options

1. **Run each app in Docker or containerd.** The usual answer; but it hides how isolation works, and adds a daemon and an image pipeline before apps are images at all.
2. **gVisor or Firecracker.** Stronger (a separate kernel surface or a microVM), and the likely later step; Firecracker also needs nested virtualization, which a small EC2 instance does not have.
3. **The same kernel features a container runtime uses, applied directly:** users, namespaces, a private root, no_new_privs, cgroup v2 and nftables.

## Decision

Option 3, written out in `internal/sandbox` so each layer is visible and tested:

- **A Linux user per app**, two in fact: one to run as and one to build as, in a shared group so the app reads what its build wrote. Numbers are never reused, so a new app cannot inherit an old one's files.
- **Namespaces** for processes, mounts, hostname and IPC: the app is in its own process tree and sees only it.
- **A private root:** system folders read-only (`nosuid`, `nodev`), the app's code read-only, its data folder writable, a private `/tmp` and a minimal `/dev` (no disks, no `/dev/mem`). Haven's own data does not exist inside; `/etc/haven` is covered by an empty folder. Folders keep their real paths, so a virtualenv's baked-in paths still work.
- **no_new_privs:** no setuid program can raise the app's privileges.
- **cgroup v2 limits** per copy: memory (the scheduler's reservation becomes a hard limit, no swap), 512 processes, a CPU weight. The agent runs with `Delegate=yes` and creates one cgroup per copy; an out-of-memory kill is written to the app's log.
- **A firewall by user** (nftables): a running app opens no outgoing connection at all, while replies to requests made to it pass, so it still serves. A build may use the local DNS resolver and the internet (package registries), never the metadata address or a private network.
- **An init process** (the agent binary, started as `haven-sandbox-init`) builds the root, drops to the app's user, passes stop signals on and reaps orphans, as tini does; when the app exits the namespace ends and everything it started dies.

The agent runs as root to set this up, as container runtimes do; it refuses to start apps unisolated when isolation was asked for and cannot be set up.

## Measured

A deliberately malicious app deployed through the whole platform (control plane, isolated agent, router) reported:

| It tried to | Result |
| --- | --- |
| read the control plane's data | blocked: the folder does not exist inside |
| read the hidden `/etc/haven` folder | blocked |
| connect to 169.254.169.254 (cloud metadata) | blocked |
| connect to the control plane or the router directly | blocked |
| change its own code | blocked: read-only |
| write to its data folder | allowed |

It ran as its own user and still served its report through the router. The tests in `internal/sandbox` also check that stop signals reach the app and that orphans die with it. The limit tests (a 300 MB allocation under a 64 MB limit is killed; a fork bomb stops at the process limit) need cgroup v2 and run as root in CI, on a runner with the same cgroup layout as production.

## Consequences

- One kernel is shared: a kernel exploit escapes this sandbox, as it escapes Docker's. gVisor or microVMs are the next layer when the threat calls for it.
- Apps cannot call outside services yet. A per-app egress allow list (`haven egress allow APP api.example.com:443`) comes next, with the M8 policy language.
- Builds still reach the internet, so a malicious package can run during a build, but only as the build user, inside the same sandbox, without metadata or private-network access.
- Static sites are served by the agent itself and run no app code.
- On machines without cgroup v2 (or on a Mac in development), apps run without limits or without isolation, and the agent says so at start.
