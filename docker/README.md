# retask-vm: a Private VM in a Docker container

`ghcr.io/nwebxyz/retask-vm` runs a Retask [Private VM sandbox](https://docs.retask.work/guides/private-vm/)
inside a container. Each container is its own isolated machine, so one computer
can serve several workspaces without one workspace's sessions seeing another's
code or the host.

Full guide: <https://docs.retask.work/guides/private-vm-docker/>

## Full or slim

Every release ships two images, built together from the same [`Dockerfile`](Dockerfile):

| | `retask-vm:latest` (full, the default) | `retask-vm:slim` |
|---|---|---|
| Contents | slim, plus Claude Code, Codex, Antigravity CLI, Node.js, Playwright with Chromium, Python and common dev tools | Ubuntu, the retask CLI, git, git-lfs, gh, glab, curl, wget, jq |
| Download | ~1.4 GB | ~0.1 GB |
| Agents | Ready to sign in | You install the ones you use (see [Customizing](#customizing)) |

Use full unless download size matters more than having everything ready.
The rest of this page applies to both; swap `:latest` for `:slim` to use slim.

## Quick start

```bash
# 1. Your personal access token (https://app.retask.work/access-tokens).
#    Export it once; every container you start reuses it.
export NWEB_API_KEY="nweb_pat_..."

# 2. One folder per workspace: it becomes the container's home folder.
mkdir -p ~/retask/acme && cd ~/retask/acme

# 3. Start the sandbox.
docker run -dit --name retask-acme --restart unless-stopped \
  -e NWEB_API_KEY \
  -e NWEB_WORKSPACE_ID=<workspace-id> \
  -e RETASK_SANDBOX_ID=<sandbox-id> \
  -v "$PWD":/home/retask \
  ghcr.io/nwebxyz/retask-vm:latest

# 4. Sign in to the agents your sessions use, once per folder.
docker exec -it retask-acme claude
docker exec -it retask-acme codex login --device-auth
docker exec -it retask-acme agy login --no-browser
```

`-e NWEB_API_KEY` with no value copies the variable from your shell, so the
token never appears in the command or in your shell history.

`docker logs -f retask-acme` shows the connection log. `docker stop retask-acme`
takes the sandbox offline. It comes back on `docker start` or when Docker restarts.

## What happens on start

[`entrypoint.sh`](entrypoint.sh) runs on every start:

1. Matches the container's `retask` user to the owner of the mounted folder, so
   files it writes on a Linux host stay yours.
2. On first start, adds `.bashrc`, `.profile` and a [`startup.sh`](startup.sh)
   template to the folder.
3. Sources `/etc/retask/startup.d/*.sh` (for images built on top of this one),
   then your `~/startup.sh`.
4. Runs `retask upgrade`.
5. Runs `retask auth login`, then `exec retask sandbox connect $RETASK_SANDBOX_ID --mode headless`
   from `~/sessions`.

`--restart unless-stopped` restarts the container if connect ever exits, and
each restart runs `retask upgrade` again before reconnecting. While running,
connect also checks for a new release every hour (`--auto-upgrade`).

Pass a command to replace step 5: `docker run --rm -it -v "$PWD":/home/retask ghcr.io/nwebxyz/retask-vm bash`.

## Environment

| Variable | Required | Description |
|---|---|---|
| `RETASK_SANDBOX_ID` | Yes | Private VM sandbox to connect. Shown on the sandbox page. |
| `NWEB_API_KEY` | Yes | Personal access token. Pass it with `-e NWEB_API_KEY`. Never written to disk. |
| `NWEB_WORKSPACE_ID` | No | The sandbox's workspace. Without it, retask uses your only workspace. If you have several, start with `-it` and run `docker attach <container>` to pick one. The choice is saved in the folder. |
| `RETASK_CONNECT_ARGS` | No | Extra `retask sandbox connect` flags, e.g. `--max-sessions 5 --retention 7d`. |
| `RETASK_SESSIONS_DIR` | No | Where session folders go. Default `~/sessions`. |
| `PUID` / `PGID` | No | User and group ID for `retask`. Default: the mounted folder's owner. |

## The mounted folder

The folder mounted at `/home/retask` is the container's home folder. Everything
that should outlive the container lives there:

- agent sign-ins: `~/.claude`, `~/.codex`, Antigravity's config
- `gh` and `glab` sign-ins, `~/.gitconfig`
- `~/startup.sh`, your startup steps
- `~/sessions`, session folders and `retask.log`

All tools are installed outside it, so upgrading the image never touches it, and
removing the container loses nothing. Use a separate folder for every container:
two containers sharing one folder would share sign-ins and session folders.

## What's inside

| Group | Tools | Image |
|---|---|---|
| Retask | `retask` CLI (upgraded on every start) | both |
| Git hosting | git, git-lfs, GitHub CLI (`gh`), GitLab CLI (`glab`) | both |
| Basics | curl, wget, jq, nano, less, unzip, sudo | both |
| AI agents | Claude Code (`claude`), Codex (`codex`), Antigravity CLI (`agy`) | full |
| JavaScript | nvm, Node.js LTS, npm, pnpm, yarn, bun, TypeScript (`tsc`), tsx | full |
| Browser | Playwright with Chromium, `playwright-cli` | full |
| Python | python3, pip, venv, pipx, uv | full |
| Shell | yq, ripgrep (`rg`), fd, fzf, tmux, vim, tree, htop, rsync, sqlite3, build-essential | full |

The container runs as `retask`, a non-root user with passwordless `sudo`.
Claude Code's `--dangerously-skip-permissions` refuses to run as root, so the
user can't be root. The agents, `retask` and Node.js packages are owned by
`retask` and update themselves. `$RETASK_VM_VARIANT` says which image a
container runs (`full` or `slim`).

Neither image has an SSH client; git works over HTTPS. Sessions clone their
repositories over HTTPS even when the sandbox lists a `git@` URL, and
`gh auth setup-git` in `~/startup.sh` lets your own git commands use the `gh`
sign-in.

In the full image, headless browser automation works for any user and from any
folder. That covers `playwright-cli`, `playwright screenshot`, and scripts that
`require('playwright')`, because `NODE_PATH` points at the global packages.
Chromium and its system libraries are preinstalled in `/ms-playwright`.
Inside the container, `localhost` is the container. Use `host.docker.internal`
to reach the host; on Linux, also add `--add-host=host.docker.internal:host-gateway`.

## Customizing

- **Per folder:** edit `~/startup.sh`. It is sourced on every start before
  `retask upgrade`, so `export`ed variables reach every session.
- **Your own image:** build on this one and drop scripts into `/etc/retask/startup.d/`:

  ```dockerfile
  FROM ghcr.io/nwebxyz/retask-vm:1-ubuntu26.04
  RUN apt-get update && apt-get install -y golang-go && rm -rf /var/lib/apt/lists/*
  COPY 10-team.sh /etc/retask/startup.d/
  ```

## Tags

Tags are `<toolset>-ubuntu<release>`, with `-slim` added for the slim image.
The toolset version in [`VERSION`](VERSION) follows semver and covers both
images; it goes up whenever either tool set changes. The retask CLI version is
not in the tag because the container upgrades the CLI on every start.

| Full | Slim | Moves when |
|---|---|---|
| `1.0.0-ubuntu26.04` | `1.0.0-ubuntu26.04-slim` | never; pin this for reproducible setups |
| `1-ubuntu26.04` | `1-ubuntu26.04-slim` | any compatible toolset release |
| `ubuntu26.04` | `ubuntu26.04-slim` | any toolset release on that Ubuntu |
| `latest` | `slim` | every release |

## Building and publishing

Both images build together with [`docker-bake.hcl`](docker-bake.hcl), from the
repository root. They share the Dockerfile's `base` stage, so it's built once:

```bash
TOOLSET_VERSION=$(cat docker/VERSION) docker buildx bake -f docker/docker-bake.hcl --load
# → retask-vm:latest (full) and retask-vm:slim
```

Name a target to build only one image (`... --load slim`), or use plain Docker:
`docker build --target slim docker/`. The images build from `ubuntu:latest`. To
change that or pin the CLI baked in, set `BASE_IMAGE=ubuntu:24.04` in the
environment for bake, or pass `--build-arg RETASK_VERSION=1.3.0`.

The [Docker images](../.github/workflows/docker-image.yml) workflow is optional and
runs only when started by hand (**Actions → Docker images → Run workflow**).
Every run builds full and slim for amd64 and arm64 on native runners,
smoke-tests all four, and pushes the tags above to `ghcr.io/nwebxyz/retask-vm`.
After the first push, set the package's visibility to **Public** under the
organization's **Packages → retask-vm → Package settings**. Docker Hub is
published by hand.

To release a new tool set: change the Dockerfile, bump `docker/VERSION`, merge,
then run the workflow.
