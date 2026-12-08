#!/bin/sh
# Builds ygg, writes each part's settings that are missing (with fresh tokens,
# keeping every token already there), and installs and starts the host parts
# as systemd user units. Safe to run again: nothing you set is overwritten.
#
#   scripts/install.sh                  # every part (the full profile)
#   scripts/install.sh --profile dev    # the coding parts only, for a VPS
#   docker compose up -d --build        # then the container parts
#
# Profiles (docs/vps.md):
#   full  every part: Norn, the inbox, calendars, local models. Your desktop.
#   dev   Sindri, Ratatoskr, Gjallar, Dellingr and Heimdall: an always-on
#         machine for coding agents, with no inbox, calendar or model.
# The profile is remembered in ~/.config/yggdrasil/profile, so running it
# again keeps the one you picked. YGG_PROFILE works as well as --profile.
#
# From a release bundle (docs/releases.md: a VERSION file and a built
# bin/ygg beside this script, no source) nothing is built: the bundled ygg is
# installed, the container parts run the release's image from ghcr.io, and
# they are pulled and started here. The version is kept in
# ~/.config/yggdrasil/version.
#
# Settings live in ~/.config/yggdrasil/<part>.env, readable by you only.
set -eu
cd "$(dirname "$0")/.."
config="$HOME/.config/yggdrasil"
origins="http://localhost:17420,http://127.0.0.1:17420"

profile="${YGG_PROFILE:-}"
# --work: this machine holds work data (YGG_WORK=on, docs/tailscale.md); kept once set.
# --tailscale: publish its parts on the tailnet (scripts/tailscale-serve.sh).
# --origin URL: another place the dashboard is opened from, such as a reverse
# proxy (https://ygg.example.com); its browser may call every part. Kept in
# ~/.config/yggdrasil/origins, one per line, and added to each part's
# YGG_CORS_ORIGINS on every run. YGG_ORIGINS (comma-separated) works as well.
work="" tailscale="" extra_origins="${YGG_ORIGINS:-}"
while [ $# -gt 0 ]; do
	case "$1" in
	--profile) profile="${2:-}"; shift 2 ;;
	--profile=*) profile="${1#--profile=}"; shift ;;
	--work) work=1; shift ;;
	--tailscale) tailscale=1; shift ;;
	--origin) extra_origins="$extra_origins,${2:-}"; shift 2 ;;
	--origin=*) extra_origins="$extra_origins,${1#--origin=}"; shift ;;
	*) echo "install.sh: unknown argument $1 (try --profile full|dev [--work] [--tailscale] [--origin URL])" >&2; exit 2 ;;
	esac
done
for origin in $(echo "$extra_origins" | tr ',' ' '); do
	echo "$origin" | grep -Eq '^https?://[A-Za-z0-9.-]+(:[0-9]+)?$' || {
		echo "install.sh: an origin is a scheme and host, like https://ygg.example.com (no path, no trailing /), not $origin" >&2
		exit 2
	}
done
grep -q '^YGG_WORK=on' "$config/parts.env" 2>/dev/null && work=1
if [ -n "$work" ] && [ -n "$tailscale" ]; then
	echo "install.sh: a work machine is never published on the tailnet; leave out --tailscale" >&2
	exit 2
fi
[ -n "$profile" ] || profile=$(cat "$config/profile" 2>/dev/null || echo full)
case "$profile" in
full | dev) ;;
*) echo "install.sh: the profile is full or dev, not $profile" >&2; exit 2 ;;
esac
# full: whether this machine runs every part.
full() {
	[ "$profile" = full ]
}
echo "Profile: $profile"

# A release bundle: built already, and no source to build from.
release=""
if [ -s VERSION ] && [ -x bin/ygg ] && [ ! -e go.mod ]; then
	release=$(cat VERSION)
fi
image="ghcr.io/sebbejohansson/yggdrasil"

if [ -n "$release" ]; then
	echo "Release $release: installing the bundled ygg..."
else
	echo "Building ygg..."
	scripts/go build -trimpath -ldflags "-s -w -X yggdrasil/internal/part.Version=$(git describe --always --dirty 2>/dev/null || echo dev)" -o bin/ygg ./cmd/ygg
fi
mkdir -p "$HOME/.local/bin"
# Beside the running one, then renamed over it: a running ygg (ygg upgrade) keeps its file.
install -m 0755 bin/ygg "$HOME/.local/bin/ygg.new"
mv "$HOME/.local/bin/ygg.new" "$HOME/.local/bin/ygg"

token() {
	head -c 48 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 48
}

mkdir -p "$config"
chmod 700 "$config"
umask 077

echo "$profile" >"$config/profile"
# The dashboard's origins: this machine's own, plus every one remembered or given now.
for origin in $(echo "$extra_origins" | tr ',' ' '); do
	grep -qxF "$origin" "$config/origins" 2>/dev/null || echo "$origin" >>"$config/origins"
done
if [ -s "$config/origins" ]; then
	origins="$origins,$(grep -v '^[[:space:]]*$' "$config/origins" | paste -sd, -)"
fi
if [ -n "$release" ]; then
	echo "$release" >"$config/version"
else
	rm -f "$config/version"
fi
[ -s "$config/owner.token" ] || token >"$config/owner.token"
owner=$(cat "$config/owner.token")

if [ ! -e "$config/gjallar.env" ]; then
	cat >"$config/gjallar.env" <<EOF
GJALLAR_TOKENS=owner=$owner
# Senders that must beat, and how long a silence may last.
GJALLAR_HEARTBEATS=ratatoskr=3m
# A phone push for critical alerts when Hermóðr can't take them: the same topic as hermodr.env's. Empty is off.
NTFY_URL=
NTFY_TOKEN=
DASHBOARD_URL=http://localhost:17420
YGG_CORS_ORIGINS=$origins
EOF
fi

# part_token <part> <caller>: the caller's token at the part, read from
# <PART>_TOKENS in <part>.env and added when missing.
part_token() {
	file="$config/$1.env"
	variable="$(echo "$1" | tr a-z A-Z)_TOKENS"
	found=$(grep "^$variable=" "$file" | cut -d= -f2- | tr ',' '\n' | grep "^$2=" | cut -d= -f2- || true)
	if [ -z "$found" ]; then
		found=$(token)
		sed -i "s|^$variable=.*|&,$2=$found|" "$file"
		echo "  gave $2 a token at $1" >&2
	fi
	echo "$found"
}
# A part's token at Gjallar.
gjallar_token() {
	part_token gjallar "$1"
}
if full; then
	senders="munin vedrfolnir ratatoskr norn sindri huginn dellingr hermodr loki heimdall hlidskjalf"
	# The phone's alerts come in through Sága, which a work machine never runs.
	[ -n "$work" ] || senders="$senders phone"
else
	senders="ratatoskr sindri dellingr heimdall hlidskjalf"
fi
for part in $senders; do
	gjallar_token "$part" >/dev/null
done

# write <file>: the text on stdin, only when the file is not there yet.
write() {
	if [ -e "$config/$1" ]; then
		cat >/dev/null
		return 0
	fi
	cat >"$config/$1"
	echo "  wrote $1"
}

# ensure <file> <name> <value>: adds name=value to a settings file that
# lacks it, keeping everything else.
ensure() {
	[ -e "$config/$1" ] || return 0
	grep -q "^$2=" "$config/$1" && return 0
	printf '%s=%s\n' "$2" "$3" >>"$config/$1"
	echo "  added $2 to $1"
}

if full; then
	write munin.env <<EOF
MUNIN_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token munin)
YGG_CORS_ORIGINS=$origins
# Sources this machine runs, e.g. tcgpriser (README, Munin). None by default.
MUNIN_SOURCES=
# MUNIN_TCGPRISER_TOKEN=
EOF
	write vedrfolnir.env <<EOF
VEDRFOLNIR_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token vedrfolnir)
YGG_CORS_ORIGINS=$origins
EOF
fi
write ratatoskr.env <<EOF
RATATOSKR_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token ratatoskr)
# Used only when Gjallar is down and Hermóðr can't take it. The same topic as hermodr.env's.
NTFY_URL=
NTFY_TOKEN=
YGG_CORS_ORIGINS=$origins
EOF

# The dev profile has no calendar to watch you by (Ratatoskr's rhythm).
full || ensure ratatoskr.env RATATOSKR_YOU off

# The dev profile runs Sindri alone: no Norn to post to or ask, so no
# NORN_TOKEN, which turns those calls off (sindri/main.go).
if ! full; then
	write sindri.env <<EOF
SINDRI_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token sindri)
YGG_CORS_ORIGINS=$origins
EOF
fi

# Norn and Sindri call each other, so they are written together.
if full && { [ ! -e "$config/norn.env" ] || [ ! -e "$config/sindri.env" ]; }; then
	norn_at_sindri=$(token)
	sindri_at_norn=$(token)
	rm -f "$config/norn.env" "$config/sindri.env"
	write norn.env <<EOF
NORN_TOKENS=owner=$owner,sindri=$sindri_at_norn
GJALLAR_TOKEN=$(gjallar_token norn)
# Norn's token at Sindri, to hand work to coding agents.
SINDRI_TOKEN=$norn_at_sindri
TIME_ZONE=Europe/Stockholm
# Laya (judge, tone) and your own Google "Desktop app" OAuth client; empty is off.
LAYA_KEY=
GOOGLE_CLIENT_ID=
GOOGLE_CLIENT_SECRET=
YGG_CORS_ORIGINS=$origins
EOF
	write sindri.env <<EOF
SINDRI_TOKENS=owner=$owner,norn=$norn_at_sindri
GJALLAR_TOKEN=$(gjallar_token sindri)
# Sindri's token at Norn, to post what agents say into your conversations.
NORN_TOKEN=$sindri_at_norn
YGG_CORS_ORIGINS=$origins
EOF
	# Settings my-agent already has, carried over once: the Google client,
	# Laya, Linear and the models. Values are copied, never printed.
	legacy="${MY_AGENT_ENV:-$(dirname "$PWD")/my-agent/.env}"
	carry() {
		# Without an inline "# comment", spaces or quotes: dotenv drops them, the parts don't.
		value=$(grep -E "^$1=" "$legacy" 2>/dev/null | tail -1 | cut -d= -f2- | sed -E 's/[[:space:]]+#.*$//; s/^[[:space:]]+//; s/[[:space:]]+$//; s/^"(.*)"$/\1/; s/^'"'"'(.*)'"'"'$/\1/')
		[ -n "$value" ] || return 0
		grep -vE "^$1=" "$2" >"$2.tmp" || true
		printf '%s=%s\n' "$1" "$value" >>"$2.tmp"
		mv "$2.tmp" "$2"
		echo "  carried $1 over from my-agent into $(basename "$2")"
	}
	for key in GOOGLE_CLIENT_ID GOOGLE_CLIENT_SECRET LAYA_KEY TYPESAFE_KEY TIME_ZONE INBOX_JUDGE INBOX_JUDGE_MODEL SUMMARY_MODEL ASK_MODEL DISPATCH_MODEL EMBED_MODEL CHAT_URL OLLAMA_URL LAYA_URL LANGUAGETOOL_URL WRITE_MODEL REWRITE_MODEL LINEAR_KEY LAYA_SHADOW_URL LAYA_SHADOW_KEY; do
		carry "$key" "$config/norn.env"
	done
	for key in LINEAR_KEY DELEGATE_MODEL AUTO_ALLOW; do
		carry "$key" "$config/sindri.env"
	done
fi

# Hermóðr carries every message for you: into the widget, and to your phone
# when NTFY_URL is set. It reads your calendars from Norn, to hold messages
# through a meeting. Hermóðr, Huginn, Loki and Sága are the full profile's.
if full; then
	write hermodr.env <<EOF
HERMODR_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token hermodr)
NORN_TOKEN=$(part_token norn hermodr)
TIME_ZONE=Europe/Stockholm
# Your phone: an ntfy topic, e.g. https://ntfy.sh/<a long secret topic>. Empty is off.
NTFY_URL=
NTFY_TOKEN=
# The lowest priority it sends: low, normal, high or urgent.
NTFY_MIN=normal
# Only urgent messages go out between these, e.g. 22:00-07:00. Empty is none.
QUIET_HOURS=
YGG_CORS_ORIGINS=$origins
EOF

	for part in gjallar ratatoskr huginn dellingr sindri; do
		ensure "$part.env" HERMODR_TOKEN "$(part_token hermodr "$part")"
	done
	# Ratatoskr also watches your own rhythm: your work calendar from Norn, your
	# sessions and agents from Sindri (README, Ratatoskr). RATATOSKR_YOU=off stops it.
	ensure ratatoskr.env NORN_TOKEN "$(part_token norn ratatoskr)"
fi
ensure ratatoskr.env SINDRI_TOKEN "$(part_token sindri ratatoskr)"
ensure ratatoskr.env TIME_ZONE Europe/Stockholm

# Huginn and Dellingr call Norn and Sindri with tokens of their own. After a
# token is added there, restart Norn and Sindri (docker compose up -d, and
# systemctl --user restart ygg-sindri).
if full; then
	write huginn.env <<EOF
HUGINN_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token huginn)
NORN_TOKEN=$(part_token norn huginn)
SINDRI_TOKEN=$(part_token sindri huginn)
HERMODR_TOKEN=$(part_token hermodr huginn)
TIME_ZONE=Europe/Stockholm
YGG_CORS_ORIGINS=$origins
EOF
	write dellingr.env <<EOF
DELLINGR_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token dellingr)
NORN_TOKEN=$(part_token norn dellingr)
SINDRI_TOKEN=$(part_token sindri dellingr)
HERMODR_TOKEN=$(part_token hermodr dellingr)
TIME_ZONE=Europe/Stockholm
YGG_CORS_ORIGINS=$origins
EOF
else
	# Dev: jobs that run agents through Sindri; no Norn to ask, no Hermóðr to tell.
	write dellingr.env <<EOF
DELLINGR_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token dellingr)
SINDRI_TOKEN=$(part_token sindri dellingr)
TIME_ZONE=Europe/Stockholm
YGG_CORS_ORIGINS=$origins
EOF
fi

# Heimdall, the security watchman, runs on the host: it reads the host's
# listening sockets, your repos and this folder. It asks Norn which sign-ins
# it holds, and Sindri which projects it knows.
write heimdall.env <<EOF
HEIMDALL_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token heimdall)
$(full && echo "NORN_TOKEN=$(part_token norn heimdall)" || echo "# No Norn on the dev profile: the sign-ins check is skipped.")
SINDRI_TOKEN=$(part_token sindri heimdall)
TIME_ZONE=Europe/Stockholm
# The repos to check, comma separated; Sindri's projects are added. Empty: ~/projects/yggdrasil/yggdrasil-desktop, ~/projects/yggdrasil/mimir and ~/projects/my-widget.
HEIMDALL_REPOS=
YGG_CORS_ORIGINS=$origins
EOF

# Hliðskjálf sees all of your Claude Code use: it reads every transcript
# under ~/.claude/projects (so it runs on the host) and keeps the plan's
# limits that `ygg statusline` hands it. It raises claude-usage at Gjallar
# when a window of the plan passes HLIDSKJALF_ALERT_AT percent. Sindri tells
# it which sessions are its agents'. Restart Sindri after its token is added.
write hlidskjalf.env <<EOF
HLIDSKJALF_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token hlidskjalf)
TIME_ZONE=Europe/Stockholm
# The share of a plan window, in percent, that raises claude-usage (0 is off).
HLIDSKJALF_ALERT_AT=80
YGG_CORS_ORIGINS=$origins
EOF
ensure sindri.env HLIDSKJALF_TOKEN "$(part_token hlidskjalf sindri)"
# Hliðskjálf asks Sindri's /v1/complete (Haiku) for what each quiet session
# taught; HLIDSKJALF_LEARN=off in hlidskjalf.env stops it.
ensure hlidskjalf.env SINDRI_TOKEN "$(part_token sindri hlidskjalf)"

# Loki tests the watchers by tricking a part for a few minutes, through each
# part's trick switch, which answers only with LOKI=on (parts.env, dev mode).
# It reads Ratatoskr's status, Gjallar's alerts and Hermóðr's channels, and
# tricks every part, each with a token of its own there. After a token is
# added at a part, restart that part.
if full; then
loki_env="LOKI_TOKENS=owner=$owner
GJALLAR_TOKEN=$(gjallar_token loki)"
for part in norn sindri vedrfolnir ratatoskr munin huginn dellingr hermodr heimdall hlidskjalf; do
	loki_env="$loki_env
$(echo "$part" | tr a-z A-Z)_TOKEN=$(part_token "$part" loki)"
done
write loki.env <<EOF
$loki_env
TIME_ZONE=Europe/Stockholm
YGG_CORS_ORIGINS=$origins
EOF
ensure loki.env HEIMDALL_TOKEN "$(part_token heimdall loki)"
ensure loki.env HLIDSKJALF_TOKEN "$(part_token hlidskjalf loki)"

# Ratatoskr's gossip in Huginn reads Loki's strikes and Dellingr's runs, with
# tokens of its own there (README, Huginn). Restart Loki and Dellingr after.
ensure huginn.env LOKI_TOKEN "$(part_token loki huginn)"
ensure huginn.env DELLINGR_TOKEN "$(part_token dellingr huginn)"

# Sága syncs alerts with your phone through Mímir, the event log on your VPS
# (github.com/SebbeJohansson/mimir), at its public HTTPS URL. It runs on the
# host. It reads and acts on alerts as you, and raises the
# phone's alerts as `phone`, a sender Gjallar never pushes (GJALLAR_QUIET).
# Restart Gjallar after the phone's token is added there. A work machine
# never runs Sága, so it gets none of its settings or tokens.
if [ -z "$work" ]; then
write saga.env <<EOF
SAGA_TOKENS=owner=$owner
GJALLAR_OWNER_TOKEN=$owner
SAGA_GJALLAR_TOKENS=phone=$(gjallar_token phone)
SAGA_DEVICE=desktop
# Mímir on your VPS, and this machine's token there (Mímir's deploy/install.sh prints both). Empty is off.
MIMIR_URL=
MIMIR_TOKEN=
YGG_CORS_ORIGINS=$origins
EOF
# Sága also shares this machine's coding sessions (Sindri's) with your other
# devices, and carries out what the devices in SAGA_DRIVE_FROM ask of them:
# type a prompt, answer a dialog, start or follow up a cloud session. Empty
# SAGA_DRIVE_FROM is look only. Restart Sindri after its token is added.
ensure saga.env SINDRI_TOKEN "$(part_token sindri saga)"
ensure saga.env SAGA_DRIVE_FROM "phone"
fi
fi

# The parts Ratatoskr watches: the ones this profile runs.
if full; then
	watch=norn,sindri,vedrfolnir,gjallar,munin,huginn,dellingr,hermodr,loki,heimdall,hlidskjalf
	# Without Loki (YGG_LOKI=off in .env, below), nothing to watch there.
	if grep -q '^YGG_LOKI=off$' .env 2>/dev/null; then
		watch=norn,sindri,vedrfolnir,gjallar,munin,huginn,dellingr,hermodr,heimdall,hlidskjalf
	fi
else
	watch=sindri,gjallar,dellingr,heimdall,hlidskjalf
fi

write parts.env <<EOF
# Where every part lives, read by every part. Leave a line commented to use
# the built-in part on its default port. To replace a part with your own
# program, set its URL here, stop the built-in one, and run
# \`ygg check <part>\` (docs/replacing-a-part.md).
#YGG_NORN_URL=http://127.0.0.1:8771
#YGG_SINDRI_URL=http://127.0.0.1:8772
#YGG_VEDRFOLNIR_URL=http://127.0.0.1:8773
#YGG_GJALLAR_URL=http://127.0.0.1:8774
#YGG_RATATOSKR_URL=http://127.0.0.1:8775
#YGG_MUNIN_URL=http://127.0.0.1:8776
#YGG_HUGINN_URL=http://127.0.0.1:8777
#YGG_DELLINGR_URL=http://127.0.0.1:8778
#YGG_HERMODR_URL=http://127.0.0.1:8779
#YGG_LOKI_URL=http://127.0.0.1:8780
#YGG_HEIMDALL_URL=http://127.0.0.1:8781
#YGG_SAGA_URL=http://127.0.0.1:8782
#YGG_HLIDSKJALF_URL=http://127.0.0.1:8784

# Your working day, Monday to Friday: Ratatoskr's rhythm and Norn's gap read it.
#WORK_HOURS=09:00-17:00

# On the machine that holds work data (the work laptop): every part says so on
# /health, and a widget on another machine refuses to add this one as a node.
#YGG_WORK=on

# The parts Ratatoskr watches. Leave out the ones this machine doesn't run.
RATATOSKR_WATCH=$watch

# Lets Loki trick the parts for a few minutes, to test the watchers. Dev mode
# only, never on a machine you rely on. Unset, the trick switch is not there.
#LOKI=on
EOF
# Ratatoskr watches every part this profile runs. Each part is added once:
# ratatoskr-watched lists every part already added (or there when it was
# first written), so a part you take out of RATATOSKR_WATCH stays out.
watched="$config/ratatoskr-watched"
line=$(grep '^RATATOSKR_WATCH=' "$config/parts.env" | tail -n 1 | cut -d= -f2-)
if [ ! -e "$watched" ]; then
	printf '%s\n' "$line" | tr ',' '\n' | grep -v '^$' >"$watched" || true
fi
added=""
for part in $(echo "$watch" | tr ',' ' '); do
	grep -qx "$part" "$watched" && continue
	echo "$part" >>"$watched"
	case ",$line," in *",$part,"*) continue ;; esac
	line="${line:+$line,}$part"
	added="${added:+$added,}$part"
done
if [ -n "$added" ]; then
	if grep -q '^RATATOSKR_WATCH=' "$config/parts.env"; then
		sed -i "s|^RATATOSKR_WATCH=.*|RATATOSKR_WATCH=$line|" "$config/parts.env"
	else
		echo "RATATOSKR_WATCH=$line" >>"$config/parts.env"
	fi
	echo "  added $added to RATATOSKR_WATCH in parts.env (take one out and it stays out)"
fi
if full && [ -z "$work" ] && ! grep -q '^RATATOSKR_WATCH=.*saga' "$config/parts.env"; then
	echo "  Note: once Sága is set up (MIMIR_URL in saga.env), add saga to RATATOSKR_WATCH in $config/parts.env"
fi

# A work machine says so on /health, refuses the tailnet and never runs Sága.
if [ -n "$work" ]; then
	ensure parts.env YGG_WORK on
fi

umask 022
mkdir -p profile data
# Sindri's project root (SINDRI_ROOTS): it does not start without it.
mkdir -p "$HOME/projects"
if full && [ ! -e profile/profile.md ] && [ -e ../my-agent/profile/profile.md ]; then
	cp ../my-agent/profile/profile.md profile/profile.md
	echo "  copied your profile from my-agent"
fi

# Settings written before an origin was added lack it: add each one missing
# from a part's YGG_CORS_ORIGINS, keeping the rest of the list. The restart
# below (and docker compose up -d) makes the parts read it.
for file in "$config"/*.env; do
	[ -e "$file" ] && grep -q '^YGG_CORS_ORIGINS=' "$file" || continue
	for origin in $(echo "$origins" | tr ',' ' '); do
		grep '^YGG_CORS_ORIGINS=' "$file" | cut -d= -f2- | tr ',' '\n' | grep -qxF "$origin" && continue
		sed -i "s|^YGG_CORS_ORIGINS=.*|&,$origin|" "$file"
		echo "  allowed $origin at $(basename "$file" .env)"
	done
done

# The dashboard's Caddy serves each part at /ygg/<part>/*. Its site block
# imports /etc/caddy/ygg-parts.caddy; once that file is yours (my-widget's
# `yarn domains` sets it up, with sudo, once), every install writes it from
# Yggdrasil's parts and reloads Caddy through its admin API, so a new part is
# served without sudo. Without the file nothing happens.
caddy_parts=${YGG_CADDY_PARTS:-/etc/caddy/ygg-parts.caddy}
if [ -w "$caddy_parts" ]; then
	# shellcheck disable=SC2046 # one YGG_<PART>_URL=… per word
	routes=$(env $(grep -h '^YGG_[A-Z]*_URL=' "$config/parts.env") "$HOME/.local/bin/ygg" caddy-routes)
	if [ "$routes" != "$(cat "$caddy_parts")" ]; then
		printf '%s\n' "$routes" >"$caddy_parts"
		if command -v caddy >/dev/null && caddy reload --config "${YGG_CADDYFILE:-/etc/caddy/Caddyfile}" >/dev/null 2>&1; then
			echo "  wrote $caddy_parts and reloaded Caddy"
		else
			echo "  wrote $caddy_parts; reload Caddy yourself: sudo systemctl reload caddy"
		fi
	fi
fi

echo "Installing the systemd user units..."
mkdir -p "$HOME/.config/systemd/user"
for unit in deploy/systemd/*.service; do
	install -m 0644 "$unit" "$HOME/.config/systemd/user/"
done
if full; then
	units="ygg-vedrfolnir.service ygg-ratatoskr.service ygg-sindri.service ygg-heimdall.service ygg-hlidskjalf.service ygg-saga.service"
	# Sága shares this machine's sessions with Mímir: never from a work machine.
	if [ -n "$work" ]; then
		units="ygg-vedrfolnir.service ygg-ratatoskr.service ygg-sindri.service ygg-heimdall.service ygg-hlidskjalf.service"
		systemctl --user disable --now ygg-saga.service 2>/dev/null || true
	fi
	containers=norn,gjallar,munin,huginn,dellingr,hermodr,loki,languagetool,embeddings
	# LanguageTool is built from a sibling checkout, which a release does not
	# have: a release starts it only when its image was built here already.
	if [ -n "$release" ] && ! docker image inspect pennvass-languagetool >/dev/null 2>&1; then
		containers=norn,gjallar,munin,huginn,dellingr,hermodr,loki,embeddings
	fi
else
	units="ygg-ratatoskr.service ygg-sindri.service ygg-heimdall.service ygg-hlidskjalf.service"
	containers=gjallar,dellingr
fi
systemctl --user daemon-reload
# shellcheck disable=SC2086 # a list of units
systemctl --user enable $units
# shellcheck disable=SC2086
systemctl --user restart $units

# herdr: Sindri starts Claude in its panes (a start from the widget or the
# phone, /ship). Kept running by ygg-herdr.service when herdr and tmux are
# here; started if it is down, never restarted, so the agents in its panes
# live through an install or an upgrade.
herdr_path="$HOME/.local/bin:$HOME/.cargo/bin:$HOME/bin:/usr/local/bin:/usr/bin:/bin"
if PATH="$herdr_path" command -v herdr >/dev/null 2>&1 && PATH="$herdr_path" command -v tmux >/dev/null 2>&1; then
	systemctl --user enable ygg-herdr.service
	systemctl --user start ygg-herdr.service || echo "  herdr did not start: journalctl --user -u ygg-herdr"
else
	echo "  Note: install herdr and tmux, then run this again, to keep herdr running (ygg-herdr.service): Sindri starts Claude in herdr"
fi

# set_env <name> <value>: name=value in .env, replacing the line that was there.
set_env() {
	touch .env
	grep -v "^$1=" .env >.env.tmp || true
	printf '%s=%s\n' "$1" "$2" >>.env.tmp
	mv .env.tmp .env
}

# Loki runs on the full profile, also on an install whose .env lists the
# container parts from before it: it is added to COMPOSE_PROFILES on every
# install and upgrade. YGG_LOKI=off in .env keeps it out (and takes it out).
loki_off() {
	grep -q '^YGG_LOKI=off$' .env 2>/dev/null
}
if full && loki_off; then
	containers=$(echo "$containers" | tr , '\n' | grep -vx loki | paste -sd , -)
fi
if full && grep -q '^COMPOSE_PROFILES=' .env 2>/dev/null; then
	current=$(sed -n 's/^COMPOSE_PROFILES=//p' .env | tail -n 1)
	has_loki=$(echo "$current" | tr , '\n' | grep -cx loki || true)
	if loki_off && [ "$has_loki" -gt 0 ]; then
		set_env COMPOSE_PROFILES "$(echo "$current" | tr , '\n' | grep -vx loki | paste -sd , -)"
		echo "  took loki out of COMPOSE_PROFILES in .env (YGG_LOKI=off)"
	elif ! loki_off && [ "$has_loki" -eq 0 ]; then
		set_env COMPOSE_PROFILES "${current:+$current,}loki"
		echo "  added loki to COMPOSE_PROFILES in .env (YGG_LOKI=off in .env to leave it out)"
	fi
fi

echo
if [ -n "$release" ]; then
	# The release's own image for every container part; the profiles once.
	grep -q '^COMPOSE_PROFILES=' .env 2>/dev/null || set_env COMPOSE_PROFILES "$containers"
	set_env YGG_IMAGE "$image:$release"
	if command -v docker >/dev/null 2>&1; then
		echo "Starting the container parts ($image:$release)..."
		# Images built on this machine (LanguageTool) are not on a registry:
		# pull only the others, so a local build is kept, not a failed pull.
		if docker compose pull --help 2>/dev/null | grep -q -- --ignore-buildable; then
			docker compose pull --quiet --ignore-buildable
		else
			docker compose pull --quiet --ignore-pull-failures
		fi
		docker compose up -d --remove-orphans
		# Out of the profiles, a Loki that ran before is still up: stop it too.
		if full && loki_off; then
			docker compose rm --stop --force loki >/dev/null 2>&1 || true
		fi
	else
		echo "  No docker here: start the container parts with docker compose up -d once it is."
	fi
	echo "Done: Yggdrasil $release. Your owner token (for the widget and curl) is in $config/owner.token."
else
	echo "Done. Your owner token (for the widget and curl) is in $config/owner.token."
	if [ ! -e .env ]; then
		echo "Next: echo COMPOSE_PROFILES=$containers >.env && docker compose up -d --build"
	else
		echo "Next: docker compose up -d --build (COMPOSE_PROFILES in .env: $containers for the $profile profile)"
	fi
fi
if [ -n "$tailscale" ]; then
	sh scripts/tailscale-serve.sh
fi
if [ -n "$work" ]; then
	echo "Work machine (YGG_WORK=on): no tailnet, no Sága. Run Tailscale here with shields up (docs/tailscale.md)."
fi
if ! full; then
	echo "On a VPS, keep the user units running after you log out: loginctl enable-linger $(id -un)"
fi
