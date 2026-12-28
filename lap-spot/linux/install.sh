#!/bin/sh
# Install the Triage spot on a Linux computer as a systemd service, from the
# unpacked kit (the program and its unit are beside this script).
#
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
# --telemetry critical sends only what a prognosis is made from, and the
# computer is then one computer in the core, not one application for each
# service: a laptop. Without it every service is an application: a server.
#
# --owner <address> names the person the computer belongs to, so that their own
# spot looks after it; --owner auto takes what the company's device management
# wrote on the computer (the
# first line of /etc/triage-agent/owner).
# --update puts this kit's program in place of the installed one and changes
# nothing else: the computer keeps its settings and its certificate.
set -eu

OWNER="" UPDATE=""
CORE="" CA="" TENANT="" NAME="" KEY="" TELEMETRY="" OTLP="" CERT="" CERTKEY="" TOKEN="" TOKENFILE=""
HERE="$(cd "$(dirname "$0")" && pwd)"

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
	--telemetry) TELEMETRY="$2"; shift 2 ;;
	--otlp) OTLP="$2"; shift 2 ;;
	--cert) CERT="$2"; shift 2 ;;
	--cert-key) CERTKEY="$2"; shift 2 ;;
	--token) TOKEN="$2"; echo "install.sh: --token puts the token in the process list; use --token-file" >&2; shift 2 ;;
	--token-file) TOKENFILE="$2"; shift 2 ;;
	--owner) OWNER="$2"; shift 2 ;;
	--update) UPDATE=yes; shift ;;
	*) die "unknown argument $1" ;;
	esac
done

[ "$(id -u)" -eq 0 ] || die "run with sudo"
if [ -n "$UPDATE" ]; then
	[ -f "$HERE/triage-agent" ] && [ -f "$HERE/triage-agent.service" ] || die "the kit is not complete in $HERE"
	[ -f /etc/triage-agent/env ] || die "nothing to update: the spot is not installed"
	install -m 0755 "$HERE/triage-agent" /usr/bin/triage-agent.new
	mv -f /usr/bin/triage-agent.new /usr/bin/triage-agent
	install -m 0644 "$HERE/triage-agent.service" /etc/systemd/system/triage-agent.service
	systemctl daemon-reload
	systemctl restart triage-agent
	echo "triage-agent is updated and started. Follow it with: journalctl -u triage-agent -f"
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
if [ -n "$OTLP" ]; then
	[ -z "$KEY" ] && [ -z "$TENANT" ] || die "--otlp takes no --key or --tenant"
	if [ -n "$CA" ]; then
		check_ca
	fi
	[ -z "$TOKEN" ] || check_name
	[ -z "$OWNER" ] || [ -n "$TOKEN" ] || die "--owner goes with the key of --token-file"
	if [ "$OWNER" = auto ]; then
		OWNER=""
		if [ -f /etc/triage-agent/owner ]; then IFS= read -r OWNER </etc/triage-agent/owner || true; fi
		[ -n "$OWNER" ] || echo "install.sh: /etc/triage-agent/owner names no owner; installing without one" >&2
	fi
	[ -z "$OWNER" ] || check_owner
	if [ -z "$TOKEN" ]; then
		[ -f "$CERT" ] && [ -f "$CERTKEY" ] || die "--otlp needs --token-file, or --cert and --cert-key, the files of this computer's client certificate"
	fi
	case "$OTLP" in *:*) ;; *) die "--otlp is <host>:<port>" ;; esac
	# Over OTLP a computer reports its parts, which is what critical sends.
	[ -z "$TELEMETRY" ] || [ "$TELEMETRY" = critical ] || die "--otlp sends critical telemetry only"
	TELEMETRY=critical
else
	[ -n "$CORE" ] && [ -n "$CA" ] && [ -n "$TENANT" ] && [ -n "$NAME" ] || die "--core, --ca, --tenant and --name are required"
	check_ca
	case "$KEY" in "" | tak_*_*) ;; *) die "--key must be an agent key (tak_...)" ;; esac
fi
[ -n "$TELEMETRY" ] || TELEMETRY=full
case "$TELEMETRY" in full | critical) ;; *) die "--telemetry is full or critical" ;; esac
# Each value is one word of the service's command line.
for v in "$CORE" "$CA" "$TENANT" "$NAME" "$OTLP"; do
	case "$v" in *[[:space:]]*) die "a value holds a space" ;; esac
done
command -v systemctl >/dev/null 2>&1 || die "systemd is required"
[ -f "$HERE/triage-agent" ] && [ -f "$HERE/triage-agent.service" ] || die "the kit is not complete in $HERE"

systemctl stop triage-agent 2>/dev/null || true
install -m 0755 "$HERE/triage-agent" /usr/bin/triage-agent
install -m 0644 "$HERE/triage-agent.service" /etc/systemd/system/triage-agent.service

umask 077
mkdir -p /etc/triage-agent /var/lib/triage-agent/join
chmod 0700 /var/lib/triage-agent/join
ENV=/etc/triage-agent/env
[ -f "$ENV" ] && cp -p "$ENV" "$ENV.bak"
if [ -n "$OTLP" ]; then
	# Beside the join state: the one place the service may write, and the
	# certificate an enrolment brings is written by the service.
	O=/var/lib/triage-agent/join/otlp
	mkdir -p "$O"
	TOKENARG=""
	COREARG=""
	[ -z "$CORE" ] || COREARG=" --export-otlp-core=$CORE"
	[ -z "$CA" ] || COREARG="$COREARG --export-otlp-core-ca-fingerprint=$CA"
	# A pair left half written by the service would replace the one that comes.
	rm -f "$O/tls.crt.next" "$O/tls.key.next" "$O/tls.key.pending"
	if [ -n "$TOKEN" ]; then
		rm -f "$O/tls.crt" "$O/tls.key"
		printf '%s\n' "$TOKEN" >"$O/fleet.token"
		TOKENARG=" --export-otlp-token-file=$O/fleet.token${OWNER:+ --export-otlp-owner=$OWNER}"
	else
		install -m 0600 "$CERT" "$O/tls.crt"
		install -m 0600 "$CERTKEY" "$O/tls.key"
	fi
	cat >"$ENV" <<EOF
# Written by install.sh; after an edit run: systemctl restart triage-agent
TA_ENDPOINT=--export-otlp-endpoint=${OTLP}
TA_JOIN_STATE_DIR=--join-state-dir=/var/lib/triage-agent/join
TA_CLUSTER_NAME=${NAME:+--cluster-name=${NAME}}
TA_COLLECTORS=--log-metrics-enabled --use-metrics-enabled
TA_EXTRA=--host-telemetry=critical --export-otlp-cert-file=$O/tls.crt --export-otlp-key-file=$O/tls.key$COREARG$TOKENARG
EOF
	rm -f /var/lib/triage-agent/join/enroll.key
else
	cat >"$ENV" <<EOF
# Written by install.sh; after an edit run: systemctl restart triage-agent
TA_ENDPOINT=--triage-endpoint=wss://${CORE}/events/ws
TA_TENANT=--target-tenant=${TENANT}
TA_JOIN_CA_FINGERPRINT=--join-ca-fingerprint=${CA}
TA_JOIN_STATE_DIR=--join-state-dir=/var/lib/triage-agent/join
TA_CLUSTER_NAME=--cluster-name=${NAME}
TA_COLLECTORS=--log-metrics-enabled --use-metrics-enabled
TA_EXTRA=--host-telemetry=${TELEMETRY}
EOF
	if [ -n "$KEY" ]; then
		printf '%s\n' "$KEY" >/var/lib/triage-agent/join/enroll.key
	fi
fi

systemctl daemon-reload
systemctl enable triage-agent >/dev/null 2>&1
systemctl restart triage-agent
echo "triage-agent is installed and started as ${NAME:-$(hostname)}. Follow it with: journalctl -u triage-agent -f"
