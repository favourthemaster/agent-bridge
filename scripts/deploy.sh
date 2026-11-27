#!/usr/bin/env bash
set -euo pipefail

SERVER_HOST="${AGENT_BRIDGE_HOST:-agent-bridge}"
SERVER_USER="${AGENT_BRIDGE_USER:-admin}"
REMOTE="${SERVER_USER}@${SERVER_HOST}"
REPO_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

LOCAL_MODE=false
BINARY_PATH=""
RESTART_DELAY=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --local)
      LOCAL_MODE=true
      shift
      ;;
    --binary)
      BINARY_PATH="${2:?--binary requires a path}"
      shift 2
      ;;
    --restart-delay)
      RESTART_DELAY="${2:?--restart-delay requires seconds}"
      shift 2
      ;;
    -h|--help)
      echo "Usage: $0 [--local] [--binary <path>] [--restart-delay <seconds>]"
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 1
      ;;
  esac
done

ensure_mobile_config() {
  local config_file="/home/admin/.config/agent-bridge/config.yaml"
  if [[ -f "$config_file" ]] && ! grep -q "mobile:" "$config_file"; then
    cat <<EOF >> "$config_file"

mobile:
  enabled: true
  listen_addr: ":8765"
  auth_token: ""
EOF
    echo "Added mobile configuration section to $config_file"
  else
    echo "Mobile configuration section already present in $config_file"
  fi
}

if [[ -z "$BINARY_PATH" ]]; then
  echo "==> 1. Running verification tests..."
  cd "$REPO_DIR"
  go vet ./...
  go test ./...

  echo "==> 2. Building static linux/amd64 binary..."
  mkdir -p "$REPO_DIR/bin"
  BINARY_PATH="$REPO_DIR/bin/agent-bridge"
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags="-s -w" -o "$BINARY_PATH" ./cmd/agent-bridge
else
  echo "==> Using pre-verified binary: $BINARY_PATH"
fi

if [[ "$LOCAL_MODE" == true ]]; then
  echo "==> 3. Installing binary locally to /usr/local/bin/agent-bridge..."
  sudo install -m 755 "$BINARY_PATH" /usr/local/bin/agent-bridge

  echo "==> 4. Ensuring mobile bridge configuration exists..."
  ensure_mobile_config

  echo "==> 5. Restarting agent-bridge service..."
  if [[ "$RESTART_DELAY" -gt 0 ]]; then
    UNIT_NAME="agent-bridge-restart-$(date +%s)"
    sudo systemd-run --on-active="${RESTART_DELAY}s" --unit="$UNIT_NAME" systemctl restart agent-bridge
    echo "Scheduled agent-bridge restart in ${RESTART_DELAY}s (unit: ${UNIT_NAME})"
  else
    sudo systemctl restart agent-bridge
    sudo systemctl status agent-bridge --no-pager
    ss -tulpn | grep 8765 || journalctl -u agent-bridge -n 20 --no-pager
  fi

  echo "==> Local deployment of agent-bridge completed successfully!"
  exit 0
fi

echo "==> 3. Uploading binary to EC2 (${REMOTE})..."
scp -o UserKnownHostsFile="/home/favour/.config/tailscale/ssh_known_hosts" \
    -o StrictHostKeyChecking=no \
    -o ProxyCommand="tailscale nc %h %p" \
    "$BINARY_PATH" "${REMOTE}:/tmp/agent-bridge"

echo "==> 4. Installing binary to /usr/local/bin/agent-bridge..."
tailscale ssh "${REMOTE}" "sudo mv /tmp/agent-bridge /usr/local/bin/agent-bridge && sudo chmod 755 /usr/local/bin/agent-bridge"

echo "==> 5. Ensuring mobile bridge configuration exists on EC2..."
tailscale ssh "${REMOTE}" "bash -c '
CONFIG_FILE=\"/home/admin/.config/agent-bridge/config.yaml\"
if ! grep -q \"mobile:\" \"\$CONFIG_FILE\"; then
  cat <<EOF >> \"\$CONFIG_FILE\"

mobile:
  enabled: true
  listen_addr: \":8765\"
  auth_token: \"\"
EOF
  echo \"Added mobile configuration section to \$CONFIG_FILE\"
else
  echo \"Mobile configuration section already present in \$CONFIG_FILE\"
fi
'"

echo "==> 6. Restarting agent-bridge service..."
tailscale ssh "${REMOTE}" "sudo systemctl restart agent-bridge && sudo systemctl status agent-bridge --no-pager"

echo "==> 7. Verifying mobile listener on port 8765..."
sleep 2
tailscale ssh "${REMOTE}" "ss -tulpn | grep 8765 || journalctl -u agent-bridge -n 20 --no-pager"

echo "==> Deployment of agent-bridge with mobile bridge completed successfully!"
