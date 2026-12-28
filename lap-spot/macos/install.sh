#!/bin/sh
# Install the Triage spot on a Mac as a launchd daemon.
#
# Joined to a core, with the values the core shows for a new host key:
#   sudo sh install.sh --core <core-host> --ca SHA256:<fp> --tenant <tenant-id> \
#     --name <name> --key tak_<id>_<secret>
#
# A laptop of a fleet reports over OTLP to a receiver instead (no connection
# held to the core). The core signs the laptop's certificate: the same command
# installs every laptop, with the core's address and the workspace's devices
# key (a key of kind "devices", with one use for each laptop). The core is
# reached at the same address unless --core names another. Add
# --ca SHA256:<fp>, the core's CA, to take no certificate another CA signed:
#   sudo sh install.sh --otlp <host:port> --token-file <file> [--name <name>]
# The key is read from the file, or from the first line of the standard
# input with --token-file - (for example: pass it in with a pipe from the
# place that keeps it). --token <key> still works but puts the key in the
# process list for as long as the command runs: do not use it.
# or with a certificate issued for this laptop (the core
# renews one it signed):
#   sudo sh install.sh --otlp <host:port> --cert <file> --cert-key <file> [--name <name>]
#
# --telemetry critical sends only what a prognosis is made from, and the Mac
# is then one computer in the core, not one application for each daemon.
#
# On its own, to try it, with a local page at http://127.0.0.1:8088 :
#   sudo sh install.sh
#
# --owner <address> names the person the computer belongs to, so that their own
# spot looks after it; --owner auto takes what the company's device management
# wrote on the computer (the key
# "owner" of the configuration profile dev.triageagent.spot).
# --update puts this kit's program in place of the installed one and changes
# nothing else: the computer keeps its settings and its certificate.
set -eu

OWNER="" UPDATE=""
CORE="" CA="" TENANT="" NAME="" KEY="" UI="" TELEMETRY="" OTLP="" CERT="" CERTKEY="" TOKEN="" TOKENFILE=""
HERE="$(cd "$(dirname "$0")" && pwd)"
BINARY="$HERE/triage-spot"

die() { echo "install.sh: $*" >&2; exit 1; }

# check_ca refuses a CA fingerprint that is not one, before anything changes.
check_ca() {
	case "$CA" in SHA256:*) ;; *) die "--ca must be SHA256:<64 hex digits>" ;; esac
	hex=${CA#SHA256:}
	case "$hex" in *[!0123456789abcdefABCDEF]*) die "--ca must be SHA256:<64 hex digits>" ;; esac
	[ "${#hex}" -eq 64 ] || die "--ca must be SHA256:<64 hex digits>"
}

# check_name refuses a name the core signs no certificate for: the one given,
# else the computer's, in lowercase as the service uses it.
check_name() {
	n=${NAME:-$(uname -n | cut -d. -f1)}
	n=$(printf '%s' "$n" | LC_ALL=C tr 'ABCDEFGHIJKLMNOPQRSTUVWXYZ' 'abcdefghijklmnopqrstuvwxyz')
	case "$n" in
	"" | [.-]* | *[.-] | *[!abcdefghijklmnopqrstuvwxyz0123456789.-]*)
		die "the name $n cannot be enrolled (letters, digits, dots and dashes, beginning and ending with a letter or a digit): pass --name" ;;
	esac
	[ "${#n}" -le 253 ] || die "the name is longer than 253 characters: pass --name"
}

# check_owner refuses an owner that is no name or address of one person.
check_owner() {
	case "$OWNER" in "" | [!abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789]* | *[!abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789@._:+-]*)
		die "--owner is one person's address or sign-in name" ;;
	esac
	[ "${#OWNER}" -le 200 ] || die "--owner is longer than 200 characters"
}

while [ $# -gt 0 ]; do
	case "$1" in
	--core) CORE="$2"; shift 2 ;;
	--ca) CA="$2"; shift 2 ;;
	--tenant) TENANT="$2"; shift 2 ;;
	--name) NAME="$2"; shift 2 ;;
	--key) KEY="$2"; shift 2 ;;
	--ui) UI="$2"; shift 2 ;;
	--telemetry) TELEMETRY="$2"; shift 2 ;;
	--otlp) OTLP="$2"; shift 2 ;;
	--cert) CERT="$2"; shift 2 ;;
	--cert-key) CERTKEY="$2"; shift 2 ;;
	--token) TOKEN="$2"; echo "install.sh: --token puts the token in the process list; use --token-file" >&2; shift 2 ;;
	--token-file) TOKENFILE="$2"; shift 2 ;;
	--owner) OWNER="$2"; shift 2 ;;
	--update) UPDATE=yes; shift ;;
	--binary) BINARY="$2"; shift 2 ;;
	*) die "unknown argument $1" ;;
	esac
done

[ "$(id -u)" -eq 0 ] || die "run with sudo"
if [ -n "$UPDATE" ]; then
	[ -x "$BINARY" ] || die "no agent binary at $BINARY"
	[ -f /Library/LaunchDaemons/dev.triageagent.spot.plist ] || die "nothing to update: the spot is not installed"
	# The new file takes the old one's place whole: a program that runs is
	# never written over.
	for f in triage-spot triage-spot-enclave; do
		src="$(dirname "$BINARY")/$f"
		[ "$f" != triage-spot ] || src="$BINARY"
		[ -x "$src" ] || continue
		install -m 0755 "$src" "/usr/local/bin/$f.new"
		mv -f "/usr/local/bin/$f.new" "/usr/local/bin/$f"
	done
	launchctl kickstart -k system/dev.triageagent.spot
	echo "triage-spot is updated and started. Log: /var/log/triage-spot.log"
	exit 0
fi
if [ -n "$TOKENFILE" ]; then
	[ -z "$TOKEN" ] || die "--token and --token-file are exclusive"
	if [ "$TOKENFILE" = - ]; then
		IFS= read -r TOKEN || [ -n "$TOKEN" ] || die "no token on the standard input"
	else
		[ -f "$TOKENFILE" ] || die "no token file $TOKENFILE"
		IFS= read -r TOKEN <"$TOKENFILE" || [ -n "$TOKEN" ] || die "the token file is empty"
	fi
fi
# A line ending of another system, or a space after the token, is not part of it.
TOKEN=${TOKEN%"${TOKEN##*[![:space:]]}"}
case "$TOKEN" in *[[:space:]]*) die "the token holds a space" ;; esac
[ -z "$TOKENFILE" ] || [ -n "$TOKEN" ] || die "the token is empty"
[ -x "$BINARY" ] || die "no agent binary at $BINARY"
if [ -n "$OTLP" ]; then
	[ -z "$KEY" ] && [ -z "$TENANT" ] || die "--otlp takes no --key or --tenant"
	if [ -n "$CA" ]; then
		check_ca
	fi
	[ -z "$TOKEN" ] || check_name
	[ -z "$OWNER" ] || [ -n "$TOKEN" ] || die "--owner goes with the key of --token-file"
	if [ "$OWNER" = auto ]; then
		OWNER=$(defaults read "/Library/Managed Preferences/dev.triageagent.spot" owner 2>/dev/null) || OWNER=""
		[ -n "$OWNER" ] || echo "install.sh: the device management names no owner; installing without one" >&2
	fi
	[ -z "$OWNER" ] || check_owner
	if [ -z "$TOKEN" ]; then
		[ -f "$CERT" ] && [ -f "$CERTKEY" ] || die "--otlp needs --token-file, or --cert and --cert-key, the files of this computer's client certificate"
	fi
	case "$OTLP" in *:*) ;; *) die "--otlp is <host>:<port>" ;; esac
	# Over OTLP a computer reports its parts, which is what critical sends.
	[ -z "$TELEMETRY" ] || [ "$TELEMETRY" = critical ] || die "--otlp sends critical telemetry only"
	TELEMETRY=critical
fi
[ -n "$TELEMETRY" ] || TELEMETRY=full
case "$TELEMETRY" in full | critical) ;; *) die "--telemetry is full or critical" ;; esac
if [ -n "$OTLP" ]; then
	:
elif [ -n "$CORE" ]; then
	[ -n "$CA" ] && [ -n "$TENANT" ] && [ -n "$NAME" ] || die "--core needs --ca, --tenant and --name"
	check_ca
	case "$KEY" in "" | tak_*_*) ;; *) die "--key must be an agent key (tak_...)" ;; esac
elif [ -z "$UI" ]; then
	UI="127.0.0.1:8088"
fi
# Each value becomes one XML element of the daemon's property list.
for v in "$CORE" "$CA" "$TENANT" "$NAME" "$UI" "$OTLP"; do
	case "$v" in *[\<\>\&\ ]*) die "a value holds a space or one of < > &" ;; esac
done

LABEL=dev.triageagent.spot
PLIST="/Library/LaunchDaemons/$LABEL.plist"
STATE="/Library/Application Support/triage-spot"
BIN=/usr/local/bin/triage-spot
LOG=/var/log/triage-spot.log

launchctl bootout "system/$LABEL" 2>/dev/null || true
install -d -m 0755 /usr/local/bin
install -m 0755 "$BINARY" "$BIN"
# The program that reaches the Secure Enclave, where the computer's key is kept.
if [ -x "$(dirname "$BINARY")/triage-spot-enclave" ]; then
	install -m 0755 "$(dirname "$BINARY")/triage-spot-enclave" /usr/local/bin/triage-spot-enclave
fi
install -d -m 0700 "$STATE" "$STATE/join"
if [ -n "$OTLP" ]; then
	install -d -m 0700 "$STATE/otlp"
	# A pair left half written by the service would replace the one that comes.
	rm -f "$STATE/otlp/tls.crt.next" "$STATE/otlp/tls.key.next" "$STATE/otlp/tls.key.pending"
	if [ -n "$TOKEN" ]; then
		rm -f "$STATE/otlp/tls.crt" "$STATE/otlp/tls.key"
		(umask 077 && printf '%s\n' "$TOKEN" >"$STATE/otlp/fleet.token")
	else
		install -m 0600 "$CERT" "$STATE/otlp/tls.crt"
		install -m 0600 "$CERTKEY" "$STATE/otlp/tls.key"
	fi
	rm -f "$STATE/join/enroll.key"
fi
if [ -n "$KEY" ]; then
	(umask 077 && printf '%s\n' "$KEY" >"$STATE/join/enroll.key")
fi

{
	cat <<XML
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>$LABEL</string>
  <key>ProgramArguments</key>
  <array>
    <string>$BIN</string>
    <string>--mode=host</string>
    <string>--log-file=$LOG</string>
    <string>--use-metrics-enabled</string>
    <string>--host-telemetry=$TELEMETRY</string>
XML
	if [ -n "$CORE" ] && [ -z "$OTLP" ]; then
		for a in "--triage-endpoint=wss://$CORE/events/ws" "--target-tenant=$TENANT" \
			"--join-ca-fingerprint=$CA" "--cluster-name=$NAME"; do
			echo "    <string>$a</string>"
		done
	fi
	if [ -n "$OTLP" ]; then
		echo "    <string>--export-otlp-endpoint=$OTLP</string>"
		echo "    <string>--export-otlp-cert-file=$STATE/otlp/tls.crt</string>"
		echo "    <string>--export-otlp-key-file=$STATE/otlp/tls.key</string>"
		[ -z "$CORE" ] || echo "    <string>--export-otlp-core=$CORE</string>"
		[ -z "$CA" ] || echo "    <string>--export-otlp-core-ca-fingerprint=$CA</string>"
		[ -z "$TOKEN" ] || echo "    <string>--export-otlp-token-file=$STATE/otlp/fleet.token</string>"
		echo "    <string>--join-state-dir=$STATE/join</string>"
		[ -z "$NAME" ] || echo "    <string>--cluster-name=$NAME</string>"
		[ -z "$OWNER" ] || echo "    <string>--export-otlp-owner=$OWNER</string>"
	fi
	[ -z "$UI" ] || echo "    <string>--ui-listen=$UI</string>"
	cat <<XML
  </array>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <!-- Background: macOS keeps its CPU and disk use behind the person's. -->
  <key>ProcessType</key><string>Background</string>
</dict>
</plist>
XML
} >"$PLIST"
chmod 0644 "$PLIST"
launchctl bootstrap system "$PLIST"

echo "triage-spot is installed and started. Log: $LOG"
[ -z "$UI" ] || echo "Local page: http://$UI"
