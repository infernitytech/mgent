package server

import (
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Runners from before the rename (MultiClaude) update themselves from the old name.
var dlRe = regexp.MustCompile(`^(?:mgent|multiclaude)-runner-((?:linux|darwin)-(?:amd64|arm64))$`)

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	f := r.PathValue("file")
	if !dlRe.MatchString(f) || s.DownloadDir == "" {
		http.NotFound(w, r)
		return
	}
	p := filepath.Join(s.DownloadDir, "mgent-runner-"+dlRe.FindStringSubmatch(f)[1])
	if _, err := os.Stat(p); err != nil {
		http.Error(w, "runner binary not bundled with this server build", 404)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFile(w, r, p)
}

const installTmpl = `#!/bin/sh
# mgent runner installer. Usage:
#   curl -fsSL __SERVER__/install.sh | sh -s -- --token <join token>
#   curl -fsSL __SERVER__/install.sh | sh -s -- --token <join token> --name gpu-box --roles worker --concurrency 4
# The join token is shown in the web UI under Machines → Add a machine. It is
# only used once to enroll; the machine then gets its own token.
set -eu
SERVER="__SERVER__"
TOKEN=""
ARGS=""
while [ $# -gt 0 ]; do
  case "$1" in
    --token) TOKEN="$2"; shift 2 ;;
    --token=*) TOKEN="${1#--token=}"; shift ;;
    *) ARGS="$ARGS $1"; shift ;;
  esac
done

if [ "$(id -u)" = "0" ]; then
  echo "Please run as a normal user, the one the agents should run as (not root)." >&2
  exit 1
fi

os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in x86_64|amd64) arch=amd64 ;; aarch64|arm64) arch=arm64 ;; *) echo "unsupported arch $arch" >&2; exit 1 ;; esac

BIN_DIR="$HOME/.local/bin"
STATE="$HOME/.mgent"
# Machines enrolled before the rename (MultiClaude) keep their state where it is.
if [ ! -d "$STATE" ] && [ -d "$HOME/.multiclaude" ]; then STATE="$HOME/.multiclaude"; fi
OLD_UNIT="$HOME/.config/systemd/user/multiclaude-runner.service"
if [ -z "$ARGS" ] && [ -f "$OLD_UNIT" ]; then # its options (--name, --roles, …) carry over
  ARGS=$(sed -n 's/^ExecStart=.* run --server [^ ]*//p' "$OLD_UNIT" | head -1)
fi
mkdir -p "$BIN_DIR"
echo "Downloading runner for $os/$arch ..."
curl -fsSL "$SERVER/download/mgent-runner-$os-$arch" -o "$BIN_DIR/mgent-runner.tmp"
chmod +x "$BIN_DIR/mgent-runner.tmp"
mv "$BIN_DIR/mgent-runner.tmp" "$BIN_DIR/mgent-runner"
# "mgent chat post ...", "mgent artifact ..." for scripts on this machine
if [ ! -e "$BIN_DIR/mgent" ] || [ -L "$BIN_DIR/mgent" ]; then ln -sf mgent-runner "$BIN_DIR/mgent"; fi

command -v git >/dev/null || echo "WARNING: git is not installed" >&2
command -v git-lfs >/dev/null || echo "WARNING: git-lfs is not installed (needed for LFS files)" >&2

if [ -n "$TOKEN" ]; then
  "$BIN_DIR/mgent-runner" enroll --server "$SERVER" --token "$TOKEN" $ARGS
elif [ ! -f "$STATE/credentials.json" ]; then
  echo "ERROR: this machine is not enrolled. Re-run with --token <join token> (Machines → Add a machine)." >&2
  exit 1
fi
"$BIN_DIR/mgent-runner" doctor --server "$SERVER" $ARGS || true

# A runner installed under the old name (MultiClaude) is replaced, not run twice.
OLD="$BIN_DIR/multiclaude-runner"
if [ -f "$OLD_UNIT" ]; then
  systemctl --user disable --now multiclaude-runner.service 2>/dev/null || true
  rm -rf "$HOME/.config/systemd/user/multiclaude-runner.service" "$HOME/.config/systemd/user/multiclaude-runner.service.d"
  systemctl --user daemon-reload 2>/dev/null || true
  echo "Removed the old multiclaude-runner service."
fi
if [ -f "$HOME/Library/LaunchAgents/dev.multiclaude.runner.plist" ]; then
  launchctl unload "$HOME/Library/LaunchAgents/dev.multiclaude.runner.plist" 2>/dev/null || true
  rm -f "$HOME/Library/LaunchAgents/dev.multiclaude.runner.plist"
  echo "Removed the old multiclaude-runner LaunchAgent."
fi
if [ -f "$OLD" ]; then
  pkill -f "$OLD run" 2>/dev/null || true
  rm -f "$OLD"
fi

# systemctl being installed is not enough: containers (RunPod, Docker, …) ship
# it without a running systemd, and every --user call then fails.
if [ "$os" = "linux" ] && command -v systemctl >/dev/null && systemctl --user show-environment >/dev/null 2>&1; then
  UNIT_DIR="$HOME/.config/systemd/user"
  mkdir -p "$UNIT_DIR"
  cat > "$UNIT_DIR/mgent-runner.service" <<EOF
[Unit]
Description=mgent runner
After=network-online.target

[Service]
ExecStart=$BIN_DIR/mgent-runner run --server $SERVER $ARGS
Restart=always
RestartSec=5
OOMPolicy=continue
Environment=PATH=$PATH

[Install]
WantedBy=default.target
EOF
  systemctl --user daemon-reload
  systemctl --user enable --now mgent-runner.service
  echo
  echo "Runner installed as a systemd user service:"
  echo "  systemctl --user status mgent-runner"
  echo "  journalctl --user -u mgent-runner -f"
  echo "To keep it running while you are logged out:  sudo loginctl enable-linger $(id -un)"
elif [ "$os" = "darwin" ]; then
  PLIST="$HOME/Library/LaunchAgents/dev.mgent.runner.plist"
  mkdir -p "$HOME/Library/LaunchAgents"
  set -- $ARGS
  EXTRA=""
  for a in "$@"; do EXTRA="$EXTRA<string>$a</string>"; done
  cat > "$PLIST" <<EOF
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>Label</key><string>dev.mgent.runner</string>
<key>ProgramArguments</key><array><string>$BIN_DIR/mgent-runner</string><string>run</string><string>--server</string><string>$SERVER</string>$EXTRA</array>
<key>EnvironmentVariables</key><dict><key>PATH</key><string>$PATH</string></dict>
<key>RunAtLoad</key><true/><key>KeepAlive</key><true/>
<key>StandardOutPath</key><string>$HOME/Library/Logs/mgent-runner.log</string>
<key>StandardErrorPath</key><string>$HOME/Library/Logs/mgent-runner.log</string>
</dict></plist>
EOF
  launchctl unload "$PLIST" 2>/dev/null || true
  launchctl load "$PLIST"
  echo "Runner installed as a LaunchAgent (logs: ~/Library/Logs/mgent-runner.log)"
elif [ "$os" = "linux" ]; then
  # No service manager (typically a container): run it in the background under
  # a small restart loop. Self-updates re-exec in place, so they keep working.
  LOG="$STATE/runner.log"
  PIDF="$STATE/runner.pid"
  mkdir -p "$STATE"
  if [ -f "$PIDF" ] && kill -0 "$(cat "$PIDF")" 2>/dev/null; then
    kill "$(cat "$PIDF")" 2>/dev/null || true
    pkill -f "$BIN_DIR/mgent-runner run" 2>/dev/null || true
    sleep 1
  fi
  nohup sh -c "while :; do \"$BIN_DIR/mgent-runner\" run --server $SERVER $ARGS; sleep 5; done" >>"$LOG" 2>&1 </dev/null &
  echo $! > "$PIDF"
  echo
  echo "No systemd user session here (container?), so the runner was started in the background."
  echo "  logs:  tail -f $LOG"
  echo "  stop:  kill \$(cat $PIDF); pkill -f 'mgent-runner run'"
  echo "It does not survive a container restart: re-run this installer (without --token) or"
  echo "add the line below to the container's start command:"
  echo "  $BIN_DIR/mgent-runner run --server $SERVER $ARGS"
else
  echo "Start the runner with:  $BIN_DIR/mgent-runner run --server $SERVER $ARGS"
fi
echo
echo "Now open $SERVER/machines and assign this machine to projects."
echo "(To remove it later: delete it on the Machines page — that revokes its token.)"
`

func (s *Server) installScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/x-shellscript")
	w.Write([]byte(strings.ReplaceAll(installTmpl, "__SERVER__", baseURL(r))))
}
