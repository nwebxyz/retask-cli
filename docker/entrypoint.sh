#!/usr/bin/env bash
#
# retask-entrypoint: starts a Retask Private VM sandbox inside the container.
#
# On every start:
#   1. (as root) match the retask user to the owner of the mounted home folder,
#      then re-run this script as retask
#   2. seed an empty home folder with shell dotfiles and a startup.sh to edit
#   3. source /etc/retask/startup.d/*.sh (image hooks) and ~/startup.sh (yours)
#   4. retask upgrade
#   5. retask auth login, then exec retask sandbox connect $RETASK_SANDBOX_ID
#
# Arguments replace step 5, so `docker run --rm -it <image> bash` gives a shell
# with everything set up.
#
# Environment:
#   RETASK_SANDBOX_ID     Private VM sandbox to connect (required for step 5)
#   NWEB_API_KEY          Personal access token (required for step 5, never stored)
#   NWEB_WORKSPACE_ID     Workspace of the sandbox. Optional: without it retask
#                         picks your only workspace, or asks on a terminal (-it)
#   RETASK_CONNECT_ARGS   Extra flags for `retask sandbox connect`
#   RETASK_SESSIONS_DIR   Where session folders go (default: ~/sessions)
#   PUID / PGID           User / group ID for retask (default: the mounted
#                         folder's owner, or 1000 if root owns it)

set -euo pipefail

readonly RETASK_HOME=/home/retask

log() { printf '[retask-vm] %s\n' "$*" >&2; }
die() { log "error: $*"; exit 1; }

# --- 1. Root: line up IDs, then drop privileges ----------------------------------
if [ "$(id -u)" = 0 ]; then
  target_uid="${PUID:-}"
  target_gid="${PGID:-}"
  if [ -z "$target_uid" ]; then
    owner_uid="$(stat -c %u "$RETASK_HOME")"
    # A root-owned folder is Docker Desktop's bind mount (any user can write to
    # it) or one Docker created itself; never turn retask into root.
    if [ "$owner_uid" != 0 ]; then
      target_uid="$owner_uid"
      target_gid="${target_gid:-$(stat -c %g "$RETASK_HOME")}"
    fi
  fi

  if [ -n "$target_gid" ] && [ "$target_gid" != "$(id -g retask)" ]; then
    groupmod --non-unique --gid "$target_gid" retask
  fi
  if [ -n "$target_uid" ] && [ "$target_uid" != "$(id -u retask)" ]; then
    # usermod re-owns every file in the user's home folder, which here is the
    # user's own data on the host: point it elsewhere for the change.
    usermod --home /nonexistent retask
    usermod --non-unique --uid "$target_uid" retask
    usermod --home "$RETASK_HOME" retask
  fi

  ids="$(id -u retask):$(id -g retask)"
  # /opt/nvm and /ms-playwright exist only in the full image.
  for dir in /opt/retask /opt/nvm /ms-playwright; do
    if [ -e "$dir" ] && [ "$(stat -c %u:%g "$dir")" != "$ids" ]; then
      log "giving $dir to retask ($ids), once per new container"
      chown -R "$ids" "$dir"
    fi
  done
  if ! setpriv --reuid=retask --regid=retask --init-groups test -w "$RETASK_HOME"; then
    chown "$ids" "$RETASK_HOME"
  fi

  export HOME="$RETASK_HOME" USER=retask LOGNAME=retask SHELL=/bin/bash
  exec setpriv --reuid=retask --regid=retask --init-groups "$0" "$@"
fi

cd "$HOME"

# --- 2. Seed a new home folder ---------------------------------------------------
for file in .bashrc .profile .bash_logout; do
  [ -e "$HOME/$file" ] || cp "/etc/skel/$file" "$HOME/$file"
done
mkdir -p "$HOME/.local/bin"
if [ ! -e "$HOME/startup.sh" ]; then
  cp /usr/local/share/retask/startup.sh "$HOME/startup.sh"
  log "created ~/startup.sh in your folder; edit it to add your own startup steps"
fi

# --- 3. Startup hooks --------------------------------------------------------------
# Sourced, not run, so a hook can export variables for connect and its sessions.
# A failing hook is reported but never stops the sandbox from starting.
run_hook() {
  local hook="$1" status=0
  log "running $hook"
  set +eu
  # shellcheck disable=SC1090
  . "$hook"
  status=$?
  set -eu
  if [ "$status" != 0 ]; then
    log "warning: $hook exited with status $status; continuing"
  fi
}
for hook in /etc/retask/startup.d/*.sh; do
  if [ -r "$hook" ]; then run_hook "$hook"; fi
done
if [ -r "$HOME/startup.sh" ]; then run_hook "$HOME/startup.sh"; fi

# --- 4. Upgrade the CLI --------------------------------------------------------------
log "checking for a newer retask release"
if ! retask upgrade; then
  log "warning: retask upgrade failed; continuing with $(retask --version)"
fi

if [ "$#" -gt 0 ]; then
  exec "$@"
fi

# --- 5. Sign in and connect ----------------------------------------------------------
if [ -z "${RETASK_SANDBOX_ID:-}" ]; then
  die "RETASK_SANDBOX_ID is not set. Pass -e RETASK_SANDBOX_ID=<sandbox-id>; the sandbox page in Retask shows it."
fi
if [ -z "${NWEB_API_KEY:-}" ] && [ -z "${NWEB_API_TOKEN:-}" ]; then
  die "NWEB_API_KEY is not set. Run 'export NWEB_API_KEY=nweb_pat_...' on the host, then pass it with -e NWEB_API_KEY."
fi

if ! retask auth login; then
  if [ -z "${NWEB_WORKSPACE_ID:-}" ]; then
    die "could not pick a workspace. Pass -e NWEB_WORKSPACE_ID=<workspace-id>, or start the container with -it and run 'docker attach <container>' to choose one."
  fi
  die "retask auth login failed; check NWEB_API_KEY and NWEB_WORKSPACE_ID."
fi

sessions_dir="${RETASK_SESSIONS_DIR:-$HOME/sessions}"
mkdir -p "$sessions_dir"
cd "$sessions_dir"

log "connecting sandbox $RETASK_SANDBOX_ID; sessions go to $sessions_dir"
# shellcheck disable=SC2086 # RETASK_CONNECT_ARGS is a list of flags
exec retask sandbox connect "$RETASK_SANDBOX_ID" --mode headless ${RETASK_CONNECT_ARGS:-}
