# ADR 0020: Diagnosing failures, signed releases, and gVisor deferred

- **Status:** accepted (closing M6 to M8)
- **Date:** 2026-12-23

## Context

Three items were left on the roadmap: a "repair agent" that reads a failed build and proposes a fix (M8), signed releases with a software bill of materials (M7), and running apps under gVisor (M6).

## Decision

**Diagnosis, not a built-in agent.** `haven why APP` (and the console's "What's wrong" panel, and the `diagnose` tool of `haven mcp`) reads the latest release's build log and the app's recent output and names known causes, each with the log line that shows it and the change that fixes it:

- a missing Python or Node dependency, with the package name to add (`cv2` is `opencv-python`);
- an app listening on a fixed port instead of `$PORT`;
- writes outside the writable folders, including the `--scratch` command for an image;
- blocked outgoing connections, with the `haven egress` command;
- a missing setting, with the `haven secrets set` command;
- running out of memory;
- a syntax error with its file and line;
- an image that expects root;
- no machine with room.

Haven does not edit code itself. A coding agent connected through `haven mcp` reads the diagnosis, changes the code with its own model and judgment, and deploys again. That keeps a language model, its cost and its mistakes out of the platform, and fits Haven's rule that people's code is theirs. When nothing known matches, the report says so and points at the logs rather than guessing.

**Signed releases with an SBOM.** The deploy workflow makes an SPDX SBOM of every release (anchore's syft) and two GitHub artifact attestations for the release archive: build provenance (which commit and workflow built these exact bytes) and the SBOM. Both are signed with Sigstore using the workflow's own OpenID Connect identity, so there is no signing key to keep or leak. Anyone can check a release with `gh attestation verify <sha>.tar.gz --repo Kanchi11/haven`; the SBOM is also kept next to the release in S3.

**gVisor deferred.** gVisor runs each app on a user-space kernel, which would stop an exploit of a Linux kernel bug from reaching the host. Haven does not build it now:

- The current sandbox already removes what most attacks need: its own user, namespaces, a read-only root, no_new_privs, cgroup limits, and a firewall (ADR 0014).
- gVisor needs its own runtime (runsc) on every machine, and on EC2 it runs in its slower ptrace or systrap mode, since the instances have no nested virtualization.
- It could not be tested from the development environment here, and an untested sandbox is worse than none, because it gives false confidence.

It becomes worth doing when Haven runs code from people outside one organization, or when a kernel bug of the kind it blocks is exploited in the wild. The way in would be a second runtime for image apps: the OCI bundle Haven already unpacks, run with `runsc`, chosen per app.

## Measured

`haven why` was tested on log lines from this project's own failures (stock nginx on a read-only root, nginx expecting root, blocked lookups from the egress test, apps refused by the allow list) and on common ones. A deploy that crashed for a missing `OPENAI_API_KEY` was explained end to end through the CLI: the cause, the line `KeyError: 'OPENAI_API_KEY'`, and `haven secrets set bot OPENAI_API_KEY=...`.

## Consequences

- Diagnosis covers known patterns only; new failure kinds need new rules.
- Attestations prove where a release came from, not that its code is safe. The server does not yet refuse an unattested release, because that would need the GitHub CLI or a Sigstore verifier on it; the checksum is still checked.
- Apps share the host's kernel until gVisor or virtual machines are added.
