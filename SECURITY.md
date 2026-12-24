# Security

Haven runs code its users did not write, so its security model is the core of the project, not an add-on. The decisions and their limits are recorded in the ADRs:

| Area | Record |
| --- | --- |
| Sign-in at the edge, sharing as relation tuples | [ADR 0004](docs/adr/0004-login-at-the-edge-and-zanzibar-permissions.md) |
| Each app as its own user, in namespaces, a private root, cgroup limits, no outgoing connections | [ADR 0014](docs/adr/0014-app-isolation.md) |
| Container images: digests, verified pulls, safe unpacking | [ADR 0015](docs/adr/0015-container-images.md) |
| MCP gateway against tool poisoning | [ADR 0017](docs/adr/0017-mcp-gateway.md) |
| Egress allow lists, pre-deploy scans, fuzzing | [ADR 0019](docs/adr/0019-egress-allow-lists-and-scans.md) |
| Signed releases; why gVisor is not used yet | [ADR 0020](docs/adr/0020-diagnosis-provenance-and-gvisor.md) |

## Reporting a vulnerability

Please report it privately, through GitHub: **Security → Report a vulnerability** on this repository. Do not open a public issue. You will get an answer within a week. Include what you found, how to reproduce it, and what an attacker could do with it.

In scope: escaping an app's sandbox; reading another app's data, secrets or logs; reaching the control plane, the cloud metadata service or private addresses from an app; signing in as someone else or opening an app not shared with you; bypassing the MCP gateway's pinning or call rules; tampering with releases or images.

Out of scope: dev sign-in (`--dev-login`), which is documented as unsafe outside your own machine, and denial of service by an app's owner against their own app.

## Known limits

- Apps share the host's Linux kernel; a kernel exploit could escape the sandbox (ADR 0020).
- The MCP gateway's description and result screening is pattern matching and can be evaded; its pinning and call rules are the dependable parts (ADR 0017).
- Pre-deploy scans warn; they do not block.
