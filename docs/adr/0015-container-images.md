# ADR 0015: Running container images

- **Status:** accepted (M6, second part)
- **Date:** 2026-12-23

## Context

Most software ships as container images. Haven could only build apps from source (static sites, Python, Node), so anything already packaged as an image could not run on it, and "how does Docker actually work?" had no answer in the code.

## Decision

`haven deploy --image REF --name APP` deploys an image, as an ordinary release: canaries, scaling, sleep, metrics and sharing apply unchanged. The image support is written from the OCI specifications in `internal/oci`, not taken from a library:

- **Pinned on deploy:** the control plane resolves the tag to the digest it points at now (a multi-platform index's), and the release stores that digest. Every machine runs the same bytes, and the release means the same image forever after, even if the tag moves.
- **Pulled and verified by each machine:** the agent fetches the index, picks its own platform (linux/arm64 on the AWS machine), and downloads the config and layers, checking every byte against its SHA-256 and size before using it. Registries ask for an anonymous bearer token, which the client fetches on the challenge. Size limits stop a hostile registry from filling the disk.
- **Unpacked safely:** layers are applied in order, with whiteouts (`.wh.name`) and opaque folders (`.wh..wh..opq`) handled as the spec says. Every path is resolved inside the image as if the image were `/`, following symbolic links only within it (as `filepath-securejoin` does), so a layer holding a link to `/etc` and then a file "inside" it writes into the image's `/etc`, never the host's. Setuid bits are dropped, device nodes are not created, and file counts and sizes are limited. An unpack is renamed into place only when complete.
- **Run isolated, with the image as the whole filesystem:** the M6 sandbox (ADR 0014) mounts the image read-only as root, with a private `/tmp`, `/dev` and `/proc` and the app's data folder at `/data`. It runs the image's entrypoint and command with the image's environment, as the app's own user, under cgroup limits and with no outgoing connections. Images run only on isolated agents.
- **A network of its own per copy:** each image copy gets a network namespace joined to the host by a point-to-point veth pair (a /30 in 10.89.0.0/16). Inside, it may bind any port, 80 included, as an ordinary user (unprivileged ports start at 0 in that namespace only). The agent forwards a host port to the image's declared port (or 8080, given in `$PORT`), as docker-proxy does, so routers reach it as before, from any machine. The firewall drops every connection a copy starts: to the host, to 169.254.169.254, to anywhere. The app starts only once its network is wired.

## Measured

A static Go web server, packaged as a multi-platform OCI image and served by a registry on the same machine, deployed through the whole platform: pinned to the index digest, the linux/amd64 manifest picked, pulled, verified and unpacked in 72 ms, then served through the router. From inside, it ran as user 200000, saw only the image's own files (`app data dev etc proc tmp`), could not read the host's hidden folder or reach 169.254.169.254, could not change its image, and could write `/data`. The same image changed to ignore `$PORT` and listen on port 80, as stock nginx does, served through the router from its own network and could reach neither the host (10.89.0.1) nor 169.254.169.254; deleting the app removed its network.

On the live AWS machine (23 December 2026), `haven deploy --image nginxinc/nginx-unprivileged:alpine` pinned the tag to its index digest, pulled the linux/arm64 image from Docker Hub in 1.3 s (269 ms the second time, the layers already on disk and checked) and served it over HTTPS. The first attempt found a gap: nginx logs to `/dev/stderr`, and reopening that pipe by name needs to own it, so the sandbox now hands an app its own output pipes before starting it, as runc does. The stock `nginx:alpine` image, which expects root and a writable filesystem, failed as intended (`mkdir() "/var/cache/nginx/client_temp" failed (30: Read-only file system)`), then ran unchanged with `--scratch /var/cache/nginx,/var/run`, still unprivileged and otherwise read-only.

The tests in `internal/oci` serve images from a registry inside the test that asks for bearer tokens, and check that a tampered layer, a manifest served under the wrong digest, a missing platform and a missing tag are refused, that whiteouts and opaque folders work, that a symbolic link cannot carry a write outside the image, and that an unchanged image is not downloaded again.

## Consequences

- Apps that look something up on the network while starting (a DNS lookup) wait for it to time out, since nothing outside is reachable; Python's `http.server` does this before it listens.
- Images expecting to run as root fail: they run as an unprivileged user, on purpose. Images that write outside `/tmp` and `/data` (stock nginx creates `/var/cache/nginx/client_temp`) can name those folders with `--scratch`: each gets an empty, private, memory-backed folder owned by the app on every start (64 MiB, counted in its memory limit), while the rest of the image stays read-only. Scratch paths are resolved inside the image, so an image's link such as `/var/run -> /run` cannot aim a mount at the host; a sandbox test checks exactly that with an Alpine-style link.
- Only public images; zstd-compressed layers are refused for now.
- Pulls from the internet are tested on the AWS machine, since this project's development sandbox cannot reach registries.
