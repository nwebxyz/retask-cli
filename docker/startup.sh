# ~/startup.sh: your own startup steps for this Retask Private VM container.
#
# Runs on every container start, before `retask upgrade` and
# `retask sandbox connect`. bash sources it as the `retask` user, who has
# passwordless sudo, so anything you `export` here reaches every session.
#
# - Use `return`, not `exit`, to stop early.
# - A failing step is logged and the sandbox still starts.
# - This file lives in the folder you mounted, so your edits survive restarts
#   and image upgrades. Delete it to get a fresh copy of this template.
#
# Uncomment and adapt what you need.

# Extra system packages. They live in the container, so a new container
# installs them again:
# sudo apt-get update -qq && sudo apt-get install -y -qq golang-go postgresql-client

# Git identity for commits sessions make:
# git config --global user.name  "Retask Agent"
# git config --global user.email "agent@example.com"

# Use the gh login for git over HTTPS:
# gh auth setup-git

# Full image: keep the agents current between image releases:
# npm install -g @anthropic-ai/claude-code@latest @openai/codex@latest

# Slim image: install the agents you use. Claude Code's native installer puts
# it in ~/.local, inside this folder, so it installs once and updates itself:
# command -v claude >/dev/null || curl -fsSL https://claude.ai/install.sh | bash

# Environment for every session:
# export GOPATH="$HOME/go"
