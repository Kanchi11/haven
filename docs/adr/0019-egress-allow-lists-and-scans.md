# ADR 0019: Egress allow lists, pre-deploy scans and fuzzing

- **Status:** accepted (M6, third part)
- **Date:** 2026-12-23

## Context

Isolated apps can open no connection at all (ADR 0014). That is the right default and the wrong only choice: a tool that calls an AI provider's API, a payment processor or a company service could not run on Haven. And code was built and run without any look at what it carried.

## Options for outgoing connections

1. **Open the firewall to the addresses a host name resolves to.** Addresses change and are shared (one CDN address serves thousands of sites), so an IP allow list either goes stale or lets far more through than was named.
2. **A DNS-filtering resolver.** The app could still connect to any address it learned elsewhere.
3. **An HTTPS proxy per copy, with the firewall letting the copy reach only that proxy.** Chosen. The proxy decides by host name, which is what a person means when they name a service.

## Decision

- `haven egress APP --allow api.openai.com,*.stripe.com` (or `--off`, the default). Entries are host names, `*.domain` for subdomains, and `host:port` (default 443); IP addresses are refused. Changing the list is audited and rolls the app's copies over, as changing secrets does.
- Each copy of an app with a list gets its own proxy in the agent, given to it in `HTTPS_PROXY` (and `HTTP_PROXY`, `NODE_USE_ENV_PROXY=1` for Node). The firewall gains two nftables sets the agent fills as copies start and stop: `egress_uid` (user . port, for copies in the host's network, on 127.0.0.1) and `egress_copy` (address . port, for copies with their own network, on the host side of their link). A copy may reach its own proxy port and nothing else; another app may not use it.
- The proxy forwards only HTTPS (`CONNECT`), so TLS goes end to end and it sees names, never content. It refuses names not on the list, and refuses any name that resolves only to a private, loopback, link-local (169.254.169.254, the cloud metadata service), shared or other internal address. It dials the exact address it checked, so a DNS answer cannot change between the check and the connection (DNS rebinding). Plain HTTP is refused with a message saying why. Every decision goes in the app's own log.

**Pre-deploy scans.** Before each build of a folder, the control plane looks for credentials in the code (private keys, AWS, GitHub, GitLab, Anthropic, OpenAI, Stripe, Slack and Google keys) and looks up pinned dependencies (`requirements.txt`, `package-lock.json`) in OSV, the open vulnerability database. Findings go in the deploy log, with credentials shown only by their first characters, and a note to move them to secrets and rotate them. They warn and do not block, as on most hosting platforms; the person deploying decides.

**Fuzzing.** Go fuzz tests for every parser of untrusted input: uploads (nothing written outside the destination, no links), image layers (nothing outside the image, no setuid bits), image path resolution (stays inside the root), the MCP gateway's policy language and tool screening, and the egress allow list. Their seeds run in every CI run.

## Measured

On an isolated agent, a real app with `--allow pypi.org`: `https://pypi.org/simple/` answered 200 through its proxy, `https://example.com/` was refused (403, "not on the allow list"), `http://pypi.org/` was refused (405), and before the list was set nothing could be reached, not even DNS. As root, a test checks that an app reaches its own proxy port and no other, that another app cannot use it, and that removing the exception blocks it again. The proxy's tests check the metadata address, a listed name pointing at 169.254.169.254 or at loopback, a name with private and public answers (the public one is used), unlisted names and ports, plain HTTP, and strangers.

Fuzzing found nothing: 110,000 uploads, 217,000 image layers, 81,000 path resolutions, 257,000 policies, 304,000 tool definitions and 348,000 allow-list checks. (Go's coverage-guided mode stalled on the layer unpacker after a dozen inputs; the same fuzz test, built without coverage, ran normally. The stall is in the fuzzing tool, not the unpacker, whose own timeout never fired.)

## Consequences

- HTTP clients that ignore `HTTPS_PROXY` cannot reach the listed hosts (Node before version 24 among them); they get a refused connection, as before.
- The dependency check covers exact pins only, and needs the control plane to reach api.osv.dev; when it cannot, the deploy log says the check was skipped.
- Credential scanning finds well-known key formats, not every secret.
