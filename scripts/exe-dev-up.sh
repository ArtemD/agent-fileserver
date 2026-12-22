#!/bin/sh
# One-shot setup on a fresh exe.dev VM (exeuntu image), run from the repository root:
#   ssh exe.dev new --name files
#   ssh files.exe.xyz 'git clone https://github.com/ArtemD/agent-fileserver.git && agent-fileserver/scripts/exe-dev-up.sh'
# Idempotent: safe to re-run after checking out a release tag, to rebuild and
# recreate the containers (docs/INSTALL.md, Upgrades).
set -eu
cd "$(dirname "$0")/.."

# Containers restart after a reboot only if dockerd itself starts at boot.
sudo systemctl enable --now docker.service

if [ ! -f .env ]; then
    # exe.dev's documented reflection integration reports this VM's name.
    name=$(curl -fsS https://reflection.int.exe.xyz/ | python3 -c 'import json,sys; print(json.load(sys.stdin)["name"])') || name=""
    case "$name" in
        *[!a-z0-9-]* | "")
            echo "Could not determine this VM's name from https://reflection.int.exe.xyz/ (got '$name')." >&2
            echo "Copy .env.example to .env, set FSERVER_DOMAIN=VMNAME.exe.xyz and re-run." >&2
            exit 1 ;;
    esac
    sed -e "s/^FSERVER_DOMAIN=.*/FSERVER_DOMAIN=$name.exe.xyz/" \
        -e "s/^FSERVER_MODE=.*/FSERVER_MODE=proxy/" \
        -e "s/^FSERVER_LISTEN=.*/FSERVER_LISTEN=127.0.0.1:8000/" .env.example > .env
    echo "Created .env for https://$name.exe.xyz"
fi

# Stamp the build with the release tag or commit shown by server_info.
FSERVER_VERSION=$(git describe --tags --always --dirty 2>/dev/null || echo dev)
export FSERVER_VERSION
# --force-recreate: Caddy does not reload a changed mounted Caddyfile.
docker compose up -d --build --wait --force-recreate
docker compose ps

# Offer the first-key command only while no key exists: repeating it would
# empty the existing key file before the duplicate label is refused.
if [ "$(docker compose run --rm -T admin token list 2>/dev/null)" = "[]" ]; then
    key_step='On this VM, create an agent key into a private file:
       umask 077; mkdir -p ~/.config/agent-fileserver
       docker compose run --rm -T admin token create --label claude --account owner --days 0 > ~/.config/agent-fileserver/claude.key'
else
    key_step='Existing keys are unchanged. To add one, see README "Create an agent key".'
fi

name=$(sed -n 's/^FSERVER_DOMAIN=\(.*\)\.exe\.xyz$/\1/p' .env)
cat <<NEXT

Running. Next steps, after any upgrade notes (skip those already done):
  1. From your own computer, publish port 8000 and make it public:
       ssh exe.dev share port ${name:-VMNAME} 8000
       ssh exe.dev share set-public ${name:-VMNAME}
  2. $key_step
  3. Connect your MCP client (see README "Connect and authenticate").
NEXT
