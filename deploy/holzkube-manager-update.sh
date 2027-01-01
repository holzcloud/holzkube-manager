#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 holzcloud.ch
# SPDX-License-Identifier: AGPL-3.0-only
#
# Aktualisiert holzkube-managerd auf dem Host aus dem neuesten GitHub-Release.
#
#   sudo holzkube-manager-update           # aktualisieren, wenn es etwas Neues gibt
#   sudo holzkube-manager-update --check   # nur nachsehen, nichts anfassen
#   sudo holzkube-manager-update --force   # auch neu installieren, wenn die Version gleich ist
#   sudo holzkube-manager-update --rollback
#   sudo holzkube-manager-update --allow-downgrade  # auch auf ein aelteres Release
#
# Installiert wird nur, was nach Semver NEUER ist als das Installierte: aus den
# veroeffentlichten Releases wird das hoechste gewaehlt (nicht das erste der
# Liste), Tags mit Zusatz (-rc.1, -beta.1) werden uebergangen, und ein
# aelteres Release ersetzt nie eine neuere Installation, ausser mit
# --allow-downgrade. Eine Version, die nach dem Update nicht gesund wurde, wird
# in $STATUS_DIR/bad-version gemerkt und nicht erneut installiert, bis ein
# neueres Release erscheint oder --force sie ausdruecklich verlangt.
#
# Voraussetzungen auf dem Host: curl, tar, python3, systemd. Alle sind auf einem
# Debian-Standardsystem vorhanden; jq bewusst nicht, weil es das nicht ist.
#
# Und der Aufbau, fuer den das Release gebaut ist: der Daemon als
# /usr/local/bin/holzkube-managerd, gestartet von holzkube-manager.service,
# erreichbar unter https://127.0.0.1:8443 (das voreingestellte --listen, oder
# 0.0.0.0:8443). Ein Lauf, der installieren darf, prueft das, bevor er
# irgendetwas laedt, und verweigert sich sonst mit einem Grund (docs/guide.md,
# "Running it as a service").
#
# Ist das Repository oeffentlich, braucht es nichts weiter. Ist es privat, legt
# man einen fine-grained PAT mit "Contents: read" auf genau dieses Repository
# nach /etc/holzkube-manager/github-token, root-only 0600 - mehr Rechte braucht
# es nicht, und ein Token, das mehr kann, liegt dort ohne Grund. Das Skript
# merkt selbst, welcher Fall vorliegt.
#
# Was dieses Skript ausdruecklich NICHT anfasst:
#
#   - Das Datenverzeichnis. Konto, Sessions, Audit-Log und das TLS-Zertifikat
#     bleiben, wo sie sind.
#   - Das Zertifikat. Es wird einmal erzeugt und danach wiederverwendet, und
#     genau darauf verlaesst sich die BackendTLSPolicy im Cluster, die es
#     gepinnt hat. Ein Update, das ein neues Zertifikat erzeugte, wuerde
#     manager.example.com mit 503 beantworten, bis der ConfigMap-Block im
#     Infra-Repo ersetzt ist.
#   - Die Unit. Konfiguration bleibt Konfiguration; dieses Skript tauscht ein
#     Binary aus.
set -euo pipefail

# Wo dieses Skript liegt, bevor es das Verzeichnis wechselt: $0 darf relativ
# sein (sudo ./holzkube-manager-update.sh), und nach dem cd zeigte es ins Leere
# -- oder, schlimmer, auf eine andere Datei, die sich nach einem gesunden Update
# mit dem neuen Skript ueberschreiben liesse.
SELF=$(readlink -f "$0")
# Nichts hier haengt vom Verzeichnis des Aufrufers ab, und es laeuft als root:
# wer `sudo holzkube-manager-update` in /tmp oder einem fremden Checkout
# aufruft, soll dort nichts ausfuehren, was ein anderer hingelegt hat. python3
# laeuft zusaetzlich ueberall mit -I (isoliert): ohne das stellt `python3 -`
# und `python3 -c` das aktuelle Verzeichnis an den Anfang von sys.path und
# liest PYTHONPATH, und ein json.py oder datetime.py dort liefe als root.
cd /

# Pfade, die die Umgebung ueberschreiben darf. Im Betrieb setzt sie niemand:
# die Unit nicht, und sudo verwirft sie mit env_reset. Es gibt sie fuer den
# Test in internal/host/updatestatus, der eine Kopie dieses Skripts gegen
# Attrappen laufen laesst und dabei weder die Konfiguration noch das Binary
# dieses Hosts anfassen darf:
#
#   HOLZKUBE_MANAGER_UPDATE_CONF        /etc/holzkube-manager/update.conf
#   HOLZKUBE_MANAGER_SERVICE            holzkube-manager.service
#   HOLZKUBE_MANAGER_BIN                /usr/local/bin/holzkube-managerd
#   HOLZKUBE_MANAGER_PREVIOUS           /usr/local/lib/holzkube-manager/holzkube-managerd.previous
#   HOLZKUBE_MANAGER_TOKEN_FILE         /etc/holzkube-manager/github-token
#   HOLZKUBE_MANAGER_HEALTH_URL         https://127.0.0.1:8443/api/v1/system/status
#   HOLZKUBE_MANAGER_UPDATE_STATUS_DIR  /var/lib/holzkube-manager-update
#   HOLZKUBE_MANAGER_UPDATE_LOCK_WAIT   60 mit --check, sonst 600 (Sekunden)
#
# update.conf wird unten gelesen, bevor diese Werte gelten, und darf darum
# zwei davon fuer einen Host setzen, der anders aufgebaut ist:
# HOLZKUBE_MANAGER_SERVICE (die Unit des Daemons heisst anders) und
# HOLZKUBE_MANAGER_HEALTH_URL (der Daemon lauscht nicht auf 127.0.0.1:8443).
# Die Pfade nicht: holzkube-manager-update.service darf nur die
# voreingestellten schreiben.

# Woher die Releases kommen. Ein Repo, seit die beiden am 2026-09-03 wieder
# zusammengelegt wurden. CONF darf es ueberschreiben, ohne das Skript zu
# aendern:
#
#   echo 'REPO=holzcloud/anderes-repo' > /etc/holzkube-manager/update.conf
REPO=${REPO:-holzcloud/holzkube-manager}
CONF=${HOLZKUBE_MANAGER_UPDATE_CONF:-/etc/holzkube-manager/update.conf}
# shellcheck source=/dev/null
[[ -r $CONF ]] && . "$CONF"

SERVICE=${HOLZKUBE_MANAGER_SERVICE:-holzkube-manager.service}
BIN=${HOLZKUBE_MANAGER_BIN:-/usr/local/bin/holzkube-managerd}
PREVIOUS=${HOLZKUBE_MANAGER_PREVIOUS:-/usr/local/lib/holzkube-manager/holzkube-managerd.previous}
TOKEN_FILE=${HOLZKUBE_MANAGER_TOKEN_FILE:-/etc/holzkube-manager/github-token}
HEALTH_URL=${HOLZKUBE_MANAGER_HEALTH_URL:-https://127.0.0.1:8443/api/v1/system/status}
STATUS_DIR=${HOLZKUBE_MANAGER_UPDATE_STATUS_DIR:-/var/lib/holzkube-manager-update}
# Wer Releases signieren darf. Leer: der eingebettete oeffentliche Schluessel
# unten. Nur ein Test setzt das.
SIGNERS_FILE=${HOLZKUBE_MANAGER_RELEASE_SIGNERS:-}
# Der oeffentliche Teil des Schluessels, mit dem checksums.txt jedes Releases
# signiert wird (ssh-keygen -Y sign, Namespace holzkube-manager-release). Der
# private Teil liegt nicht bei GitHub: wer nur Schreibrechte auf ein Release
# hat, kann dort eine Pruefsumme austauschen, aber keine gueltige Signatur dazu
# liefern.
RELEASE_SIGNER_KEY='ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINg4v7jDsz88brUAWFm/PSsOQbCzbxA6njNrz81hV5KP'

# Die Architektur wird nicht angenommen, sondern gelesen: dasselbe Skript soll
# auf dem Pi und auf einem amd64-Host dasselbe tun.
case "$(uname -m)" in
  aarch64|arm64) ARCH=arm64 ;;
  x86_64|amd64)  ARCH=amd64 ;;
  *) echo "FEHLER: keine Release-Architektur fuer $(uname -m)" >&2; exit 1 ;;
esac

CHECK_ONLY=0
FORCE=0
ROLLBACK=0
ALLOW_DOWNGRADE=0
for arg in "$@"; do
  case "$arg" in
    --check)    CHECK_ONLY=1 ;;
    --force)    FORCE=1 ;;
    --rollback) ROLLBACK=1 ;;
    --allow-downgrade) ALLOW_DOWNGRADE=1 ;;
    -h|--help)  awk 'NR == 1 { next } /^#/ { sub(/^# ?/, ""); print; next } { exit }' "$SELF"; exit 0 ;;
    *) echo "FEHLER: unbekannte Option $arg" >&2; exit 1 ;;
  esac
done

log()  { printf '%s\n' "$*"; }
fail() { printf 'FEHLER: %s\n' "$*" >&2; exit 1; }

# atomic_install legt $1 als $2 ab, ohne dass $2 je halb geschrieben ist: erst
# nach $2.new im selben Verzeichnis (dasselbe Dateisystem, sonst waere mv kein
# rename), auf die Platte, dann mv -f. Ein Absturz oder Stromausfall mitten drin
# laesst das alte $2 oder das ganze neue, nie ein abgeschnittenes Binary. Bei
# jedem Hindernis wird $2.new wieder entfernt und 1 geliefert.
atomic_install() {
  local src=$1 dst=$2
  if install -p -o root -g root -m 0755 "$src" "$dst.new" \
    && { sync "$dst.new" 2>/dev/null || sync; } \
    && mv -f "$dst.new" "$dst"; then
    return 0
  fi
  rm -f "$dst.new"
  return 1
}

# vercmp REMOTE LOCAL: 1, wenn REMOTE nach Semver neuer ist, 0 bei gleich, -1 bei
# aelter. Ein Installiertes, das sich nicht als X.Y.Z lesen laesst (leer, "keine",
# ein Dev-Stand), ist kleiner als jedes Release; ein Zusatz (-dirty) macht
# dieselbe X.Y.Z kleiner als das Release ohne.
vercmp() {
  python3 -I -c '
import re, sys
def key(v):
    m = re.match(r"^v?(\d+)\.(\d+)\.(\d+)(.*)$", v)
    if not m:
        return None
    return (int(m[1]), int(m[2]), int(m[3]), 0 if m[4] else 1)
r, l = key(sys.argv[1]), key(sys.argv[2])
if r is None:
    sys.exit("Release-Version nicht lesbar: " + sys.argv[1])
if l is None:
    print(0 if sys.argv[1].lstrip("v") == sys.argv[2].lstrip("v") else 1)
else:
    print((r > l) - (r < l))
' "$1" "$2"
}

# --- Gemerkte schlechte Version ---------------------------------------------
# Eine Version, die nach dem Update nicht gesund wurde, steht in
# $STATUS_DIR/bad-version. Ohne das installierte der stuendliche Lauf sie jede
# Stunde neu, startete den Dienst jedes Mal mit ihr neu und rollte zurueck.
# Das Merken ist Nebensache wie das Festhalten: es scheitert still.
bad_version() {
  local f=$STATUS_DIR/bad-version
  [[ -n ${STATUS_DIR:-} && -f $f && ! -L $f ]] || return 0
  tr -d ' \t\r\n' < "$f" 2>/dev/null | head -c 64 || true
}

mark_bad() {
  local f=$STATUS_DIR/bad-version t
  status_dir_ok >/dev/null 2>&1 || return 0
  t=$(mktemp "$STATUS_DIR/.bad.XXXXXX") || return 0
  if printf '%s\n' "$1" > "$t" && chmod 0644 "$t" && mv -f "$t" "$f"; then
    return 0
  fi
  rm -f "$t"
  return 0
}

clear_bad() {
  [[ -n ${STATUS_DIR:-} && ! -L $STATUS_DIR ]] || return 0
  rm -f "$STATUS_DIR/bad-version" 2>/dev/null || true
}

# --- Aufgeschoben, weil ein Job laeuft ---------------------------------------
# Ein Update startet den Daemon neu, und ein Neustart unterbricht den Job, der
# gerade laeuft: bestenfalls setzt der Daemon ihn danach fort, schlimmstenfalls
# stand er in einem Schritt, von dem sich nicht pruefen laesst, ob er gewirkt
# hat, und wartet dann auf einen Menschen -- ein Upgrade, das auf halbem Weg
# stehen bleibt, weil der stuendliche Timer dazwischenkam. Der Daemon sagt
# unter $HEALTH_URL, ob er gerade einen Job ausfuehrt ("busy":true), und dann
# wartet der Lauf auf die naechste Stunde.
#
# Nicht fuer immer: ein Job, der haengt, hielte sonst genau das Update auf, das
# ihn repariert. Seit wann aufgeschoben wird, steht in
# $STATUS_DIR/deferred-since; nach BUSY_MAX_SECONDS wird trotzdem installiert.
# --force wartet gar nicht.
#
# Ein Daemon, der die Frage nicht kennt (aelter als dieses Skript), nicht
# laeuft oder nicht antwortet, gilt als frei: dann gibt es keinen Job zu
# unterbrechen, oder das Update ist das, was ihn zurueckbringt.
BUSY_MAX_SECONDS=$((24 * 3600))

busy() {
  systemctl is-active --quiet "$SERVICE" \
    && status_body | grep -q '"busy":true'
}

deferred_since() {
  local f=$STATUS_DIR/deferred-since
  [[ -n ${STATUS_DIR:-} && -f $f && ! -L $f ]] || return 0
  tr -cd '0-9' < "$f" 2>/dev/null | head -c 12 || true
}

mark_deferred() {
  local f=$STATUS_DIR/deferred-since t
  status_dir_ok >/dev/null 2>&1 || return 0
  t=$(mktemp "$STATUS_DIR/.deferred.XXXXXX") || return 0
  if printf '%s\n' "$1" > "$t" && chmod 0644 "$t" && mv -f "$t" "$f"; then
    return 0
  fi
  rm -f "$t"
  return 0
}

clear_deferred() {
  [[ -n ${STATUS_DIR:-} && ! -L $STATUS_DIR ]] || return 0
  rm -f "$STATUS_DIR/deferred-since" 2>/dev/null || true
}

# --- Was zuletzt geschah ----------------------------------------------------
# Nach jedem Lauf, der zu einer Entscheidung kommt, steht in
# $STATUS_DIR/status.json, wann nachgesehen wurde, was installiert war, was das
# neueste Release war und was daraus wurde: current, available, updated,
# rolled-back oder failed. Die Host-Seite des Daemons liest genau diese Datei
# (internal/host/updatestatus) - sonst weiss dort niemand, was dieser Timer
# stuendlich tut.
#
# Das Verzeichnis gehoert root und liegt ausdruecklich nicht im
# Datenverzeichnis des Daemons: das gehoert dem Dienstbenutzer, und root, das in
# ein Verzeichnis schreibt, das ein anderer kontrolliert, schreibt dorthin, wo
# dessen Symlink hinzeigt.
#
# Das Festhalten ist Nebensache. Es darf kein Update scheitern lassen und
# keinen Exit-Code aendern; darum laeuft es aus genau einer EXIT-Falle, mit
# set +e und || true, und gibt bei jedem Hindernis still auf.
#
# Die Variablen werden hier geleert, nicht aus der Umgebung uebernommen: TMP
# zumal ist in manchen Umgebungen gesetzt (TMP=/tmp), und die Falle loescht,
# was darin steht.
OUTCOME=""
INSTALLED=""
LATEST=""
TMP=""

# status_dir_ok sagt, ob in $STATUS_DIR geschrieben werden darf, und legt es als
# root an, wenn es fehlt. Dieselbe Frage stellen das Festhalten und die Sperre
# unten: wer festhalten darf, sperrt, und wer nicht festhalten darf, braucht
# keine Sperre.
#
# 1 heisst: verweigert, weil das Verzeichnis nicht sicher ist (oder ohne root
# nicht schreibbar). 2 heisst: root kann es nicht anlegen oder nicht
# schreiben -- ein Dateisystem, das fuer diesen Prozess nur lesbar ist, wie
# ProtectSystem=strict alles ausser ReadWritePaths= macht. Das zweite beendet
# einen Lauf als root weiter unten, statt still nichts festzuhalten.
status_dir_ok() {
  local dir=${STATUS_DIR:-}
  [[ -n $dir ]] || return 1
  # Ein Symlink wird nicht verfolgt, von niemandem.
  [[ ! -L $dir ]] || return 1
  if [[ ! -d $dir ]]; then
    # Anlegen darf es nur root, und dann so, wie es gehoert.
    [[ $EUID -eq 0 ]] || return 1
    install -d -o root -g root -m 0755 "$dir" 2>/dev/null || return 2
  fi
  # Als root nur in ein Verzeichnis, das root gehoert und in das niemand sonst
  # schreiben kann. Gehoert es root, ist aber gruppen- oder weltschreibbar,
  # kann ein anderer die Datei von mktemp zwischen mktemp und der Umleitung
  # unten gegen einen Symlink tauschen, und root schriebe dorthin, wo er zeigt
  # -- auch mit Sticky-Bit, denn die Datei, die er tauschte, waere dann seine.
  # Die Pruefung laeuft in python3, weil stat(1) auf Linux und BSD
  # verschiedene Schalter hat, und mit lstat, damit sie keinem Symlink folgt.
  if [[ $EUID -eq 0 ]]; then
    python3 -I -c 'import os, stat, sys; s = os.lstat(sys.argv[1]); sys.exit(0 if stat.S_ISDIR(s.st_mode) and s.st_uid == 0 and not s.st_mode & 0o022 else 1)' "$dir" \
      || return 1
    [[ -w $dir ]] || return 2
    return 0
  fi
  # --check ohne root: nicht schreibbar heisst nichts festhalten.
  [[ -w $dir ]]
}

record_status() {
  local rc=$1 outcome=${OUTCOME:-} dir=${STATUS_DIR:-} tmp
  if [[ -z $outcome && $rc -ne 0 ]]; then
    outcome=failed
  fi
  # Nur ein gescheiterter Lauf darf eine Version offen lassen; so liest es
  # internal/host/updatestatus, und eine Datei, die der Leser verweigert,
  # zeigte die Seite als "nicht lesbar" statt als das, was geschah. Wer nicht
  # sagen kann, was installiert ist, hat nicht "aktualisiert".
  if [[ -n $outcome && $outcome != failed && ( -z ${INSTALLED:-} || -z ${LATEST:-} ) ]]; then
    outcome=failed
  fi
  [[ -n $outcome && -n $dir ]] || return 0
  status_dir_ok || return 0

  tmp=$(mktemp "$dir/.status.XXXXXX") || return 0
  # Die Werte gehen als argv hinein und als JSON heraus. Tag-Namen kommen von
  # GitHub; sie in JSON-Text einzusetzen hiesse, GitHub die Syntax der Datei
  # bestimmen zu lassen.
  if ! python3 -I - "$outcome" "${INSTALLED:-}" "${LATEST:-}" > "$tmp" <<'PY'
import datetime, json, sys
outcome, installed, latest = sys.argv[1:4]
json.dump({
    "checked_at": datetime.datetime.now(datetime.timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    "installed": installed or None,
    "latest": latest or None,
    "outcome": outcome,
}, sys.stdout)
sys.stdout.write("\n")
PY
  then
    rm -f "$tmp"
    return 0
  fi
  if ! { chmod 0644 "$tmp" && mv -f "$tmp" "$dir/status.json"; }; then
    rm -f "$tmp"
  fi
  return 0
}

# Die einzige EXIT-Falle. Sie raeumt das Arbeitsverzeichnis weg und haelt fest,
# was geschah. Sie ruft nie exit, also bleibt der Exit-Code der, den das Skript
# ohnehin hatte; und set +e, weil unter set -e jeder scheiternde Befehl in der
# Falle das Skript mit seinem eigenen Status beenden wuerde.
on_exit() {
  local rc=$?
  set +e
  if [[ -n ${TMP:-} ]]; then
    rm -rf "$TMP"
  fi
  # Festgehalten wird, was jetzt auf der Platte liegt, nicht was vor dem Lauf
  # dort lag: ein Lauf, der nach dem install scheitert oder abgebrochen wird,
  # hat das neue Binary schon hingelegt, und ein Rollback das vorige zurueck.
  # Antwortet es nicht, ist die Version unbekannt -- leer, nicht die alte.
  INSTALLED=$("$BIN" --version 2>/dev/null | awk '{print $NF}')
  record_status "$rc" >/dev/null 2>&1 || true
}

# root braucht nur, wer etwas veraendert. --check sieht nach und fasst nichts
# an; es dafuer sudo zu verlangen, erzieht dazu, alles mit sudo aufzurufen.
if [[ $CHECK_ONLY -eq 0 ]]; then
  [[ $EUID -eq 0 ]] || fail "muss als root laufen (sudo $0)"
fi

# --- Ein Lauf nach dem anderen ----------------------------------------------
# Der stuendliche Lauf (holzkube-manager-update.service) und das Nachsehen
# (holzkube-manager-update-check.service, das der Host-Helfer startet) fuehren
# dieses Skript aus, und nichts ordnet die beiden Units gegeneinander. Ohne
# Sperre sah ein Nachsehen vor dem Installieren nach, hielt danach fest und
# ueberschrieb "updated" mit "available" -- fuer ein Release, das da schon
# installiert war.
#
# Also nimmt jeder Lauf, der festhalten darf, zuerst eine Sperre: flock(1) auf
# $STATUS_DIR/.lock. Was das sicher macht:
#
#   - Die Sperre gehoert dem Kernel, nicht der Datei. Sie endet mit dem
#     letzten Prozess, der die Datei offen haelt, auch bei SIGKILL oder einem
#     Absturz; eine liegengebliebene .lock sperrt nichts. Die Kinder dieses
#     Skripts erben den Deskriptor; das laengste ist curl mit --max-time 300.
#   - Gewartet wird begrenzt: mit --check 60 s, damit Warten und Nachsehen
#     (curl --max-time 30) unter TimeoutStartSec=2min der Check-Unit bleiben;
#     sonst 600 s, mehr als das Nachsehen je dauert (die Unit beendet es nach
#     hoechstens 2min40s). Bleibt sie laenger gehalten, endet der Lauf mit 1
#     und haelt nichts fest: festhalten wird der, der sie haelt, und ein
#     Eintrag daneben waere genau das Rennen. Der Timer startet die naechste
#     Stunde wie immer.
#   - Die Datei ist 0600 und gehoert root. Lesen kann sie sonst niemand, also
#     kann auch niemand anderes sie sperren -- der Dienstbenutzer des Daemons,
#     der status.json liest, haelt so kein Update auf.
#   - Was die Sperre selbst verhindert, haelt kein Update auf: fehlt flock, ist
#     das Verzeichnis nicht verwendbar, die Datei nicht zu oeffnen oder scheitert
#     flock an etwas anderem als einer gehaltenen Sperre, laeuft das Skript wie
#     vorher ohne. Nur eine Sperre, die ein anderer Lauf
#     wirklich haelt, laesst es warten.
#
# Ohne Sperre bleiben --help, eine unbekannte Option und die Weigerung ohne
# root: sie enden oben und halten nichts fest. --rollback sperrt wie jeder
# Lauf, der etwas aendert, und haelt "rolled-back" fest. Ein --check ohne root
# darf nicht festhalten und sperrt darum auch nicht.
take_lock() {
  local wait=$1 lock old
  command -v flock >/dev/null || { log "WARNUNG: flock fehlt - dieser Lauf laeuft ohne Sperre."; return 0; }
  status_dir_ok >/dev/null 2>&1 || return 0
  lock=$STATUS_DIR/.lock
  [[ ! -L $lock ]] || return 0
  old=$(umask)
  umask 077
  if ! exec 9>>"$lock"; then
    umask "$old"
    return 0
  fi
  umask "$old"
  # Nur 75 heisst "gehalten" (-E). Jeder andere Fehler von flock ist einer
  # von flock selbst und kein anderer Lauf; dann geht es ohne Sperre weiter,
  # statt jede Stunde zu warten und aufzugeben.
  local rc=0
  flock -n -E 75 9 || rc=$?
  case $rc in
    0)  return 0 ;;
    75) ;;
    *)  log "WARNUNG: flock endete mit $rc - dieser Lauf laeuft ohne Sperre."; return 0 ;;
  esac
  log "Ein anderer Lauf des Update-Skripts laeuft; warte hoechstens $wait s auf ihn ..."
  rc=0
  flock -w "$wait" -E 75 9 || rc=$?
  case $rc in
    0)  return 0 ;;
    75) fail "ein anderer Lauf des Update-Skripts haelt $lock seit ueber $wait s.
Dieser Lauf hat nichts nachgesehen, nichts installiert und nichts festgehalten." ;;
    *)  log "WARNUNG: flock endete mit $rc - dieser Lauf laeuft ohne Sperre."; return 0 ;;
  esac
}

# Als root muss das Statusverzeichnis schreibbar sein. Ist es das nicht --
# meist ein HOLZKUBE_MANAGER_UPDATE_STATUS_DIR in update.conf, das aus dem
# heraus zeigt, was holzkube-manager-update.service schreiben darf --, liefe
# jeder Lauf ohne Sperre und hielte nichts fest, und die Host-Seite zeigte
# fuer immer den letzten Lauf davor. Also endet er hier,
# laut, bevor er nachsieht. Ein Verzeichnis, das aus Sicherheitsgruenden
# nicht benutzt wird (Symlink, nicht root's, fuer andere schreibbar), haelt
# wie bisher kein Update auf; das steht als Warnung im Journal.
if [[ $EUID -eq 0 ]]; then
  sd_rc=0
  status_dir_ok || sd_rc=$?
  case $sd_rc in
    0) ;;
    2) fail "$STATUS_DIR ist fuer diesen Lauf nicht schreibbar und nicht anzulegen.
Ohne das Verzeichnis gaebe es weder Sperre noch Festhalten. Die Unit darf nur
/var/lib/holzkube-manager-update schreiben; ein
HOLZKUBE_MANAGER_UPDATE_STATUS_DIR in $CONF, das woanders hinzeigt, geht dort
nicht. Nichts nachgesehen, nichts installiert." ;;
    *) log "WARNUNG: $STATUS_DIR wird nicht benutzt (ein Symlink, nicht root's oder fuer andere schreibbar): dieser Lauf haelt nichts fest und laeuft ohne Sperre." ;;
  esac
fi

LOCK_WAIT=${HOLZKUBE_MANAGER_UPDATE_LOCK_WAIT:-}
if [[ ! $LOCK_WAIT =~ ^[0-9]+$ ]]; then
  LOCK_WAIT=600
  [[ $CHECK_ONLY -eq 1 ]] && LOCK_WAIT=60
fi
take_lock "$LOCK_WAIT"

# Ab hier kommt jeder Lauf zu einer Entscheidung, und die wird festgehalten.
# --help, eine unbekannte Option und die Weigerung ohne root enden oben und
# halten nichts fest; ein Lauf, der die Sperre nicht bekam, auch nicht.
trap on_exit EXIT
# Ein Signal beendet den Lauf ueber exit, mit 128 + Signalnummer. Ohne diese
# Fallen laeuft die EXIT-Falle bei SIGTERM zwar auch, sieht in $? aber den
# Status des letzten fertigen Befehls, meist 0 -- und ein Lauf, den
# `systemctl stop`, ein Herunterfahren oder Strg-C mitten im Update beendet,
# hielte nichts fest, waehrend die Seite den vorigen Lauf weiter anzeigt.
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

# Was vor dem Lauf installiert ist, fuer den Vergleich mit dem Release. Was
# festgehalten wird, liest on_exit erst am Ende neu.
LOCAL_VERSION=$("$BIN" --version 2>/dev/null | awk '{print $NF}' || echo "keine")

# --- Rollback ---------------------------------------------------------------
# Steht vor allem anderen, was Netz braucht, weil es der Pfad ist, den jemand
# unter Zeitdruck sucht: kein Netz, kein Token, keine API. Es nimmt die Sperre
# wie jeder Lauf, der etwas aendert (ein stuendlicher Lauf mitten im Tausch
# waere sonst ein Rennen um $BIN), und haelt "rolled-back" fest. Die Version,
# die es ersetzt, wird als schlecht gemerkt: sonst installierte der naechste
# stuendliche Lauf sie wieder. Das ist die Absicht des Operators und gilt, bis
# ein neueres Release kommt oder --force sie verlangt.
if [[ $ROLLBACK -eq 1 ]]; then
  [[ -x $PREVIOUS ]] || fail "keine vorherige Version unter $PREVIOUS"
  BACK_VERSION=$("$PREVIOUS" --version 2>&1) || fail "die vorherige Version laeuft hier nicht: $BACK_VERSION"
  log "Zurueck auf: $BACK_VERSION"
  # Das zuletzt bekannte neueste Release bleibt stehen; ohne Netz weiss dieser
  # Lauf kein neueres. Gibt es keines, gilt das Zurueckgerollte.
  LATEST=$(python3 -I -c 'import json, sys; print(json.load(open(sys.argv[1]))["latest"] or "")' "$STATUS_DIR/status.json" 2>/dev/null || true)
  [[ -n $LATEST ]] || LATEST=$(awk '{print $NF}' <<<"$BACK_VERSION")
  # Nur, wenn wirklich eine andere Version verlassen wird. Ein zweites
  # --rollback findet die zurueckgeholte schon installiert: sie zu merken,
  # sperrte die gute Version und ersetzte die Erinnerung an die schlechte, die
  # der naechste stuendliche Lauf dann wieder installierte.
  if [[ -n $LOCAL_VERSION && $LOCAL_VERSION != keine && $LOCAL_VERSION != "$(awk '{print $NF}' <<<"$BACK_VERSION")" ]]; then
    mark_bad "$LOCAL_VERSION"
  fi
  atomic_install "$PREVIOUS" "$BIN" || fail "$PREVIOUS liess sich nicht nach $BIN legen"
  systemctl restart "$SERVICE"
  OUTCOME=rolled-back
  log "Zurueckgerollt. Die Datei unter $PREVIOUS bleibt liegen."
  exit 0
fi

command -v curl    >/dev/null || fail "curl fehlt"
command -v tar     >/dev/null || fail "tar fehlt"
command -v python3 >/dev/null || fail "python3 fehlt"

# status_body fragt den Daemon einmal nach seinem Status. Eine Stelle, damit
# jede Frage an $HEALTH_URL dieselbe Frist hat und der Zeitvertrag der Unit
# (internal/host/hostaction, TestTheUpdateTimingContract) sie zaehlen kann.
status_body() {
  curl -sk --max-time 5 "$HEALTH_URL"
}

# healthy fragt einmal, ob der Dienst laeuft und unter $HEALTH_URL antwortet.
healthy() {
  systemctl is-active --quiet "$SERVICE" \
    && status_body | grep -q '"audit_chain"'
}

# service_ident ist, woran man einen Neustart des Dienstes erkennt: die PID des
# Hauptprozesses und der Zaehler der Neustarts durch systemd (Restart=). Kann
# systemd das nicht sagen, ist es leer, und der Vergleich entscheidet nichts.
service_ident() {
  systemctl show -p MainPID -p NRestarts "$SERVICE" 2>/dev/null | tr '\n' ' ' || true
}

# wait_stable fragt hoechstens $1 Mal, mit einer Sekunde Pause, und verlangt $2
# gesunde Antworten HINTEREINANDER, ohne dass der Dienst dazwischen neu
# gestartet wurde. Eine einzige Antwort genuegt nicht: ein Daemon, der kurz
# antwortet und dann abstuerzt (und von systemd neu gestartet wird), besteht eine
# Einzelpruefung und ist trotzdem kaputt. Aendert sich die PID oder der
# Neustart-Zaehler, faengt die Zaehlung von vorn an.
wait_stable() {
  local tries=$1 need=$2 streak=0 ident base="" i
  for ((i = 0; i < tries; i++)); do
    if healthy; then
      ident=$(service_ident)
      if [[ $streak -eq 0 || $ident != "$base" ]]; then
        # Erste Antwort oder neuer Prozess: hier beginnt die Zaehlung.
        base=$ident
        streak=1
      else
        streak=$((streak + 1))
      fi
      [[ $streak -ge $need ]] && return 0
    else
      streak=0
    fi
    sleep 1
  done
  return 1
}

# wait_healthy fragt hoechstens $1 Mal, mit einer Sekunde Pause dazwischen.
wait_healthy() {
  local tries=$1
  for _ in $(seq 1 "$tries"); do
    healthy && return 0
    sleep 1
  done
  return 1
}

# --- Passt dieser Host zu dem, was das Skript ersetzt? ----------------------
# Ein Update ersetzt $BIN und startet $SERVICE neu, und "updated" oder
# "current" ist nur dort wahr, wo $SERVICE genau $BIN startet und unter
# $HEALTH_URL antwortet. Sonst installierte das Skript ein Binary, das niemand
# startet, und hielte es ab der naechsten Stunde fuer aktuell; oder es hielte
# "updated" fest, waehrend der alte Prozess weiterlaeuft; oder es rollte jede
# Stunde zurueck, weil die Pruefung eine Adresse fragt, auf der niemand
# lauscht. Darum fragt jeder Lauf, der installieren darf,
# zuerst -- ohne Netz, ohne etwas anzufassen -- und verweigert sich sonst: das
# haelt "failed" fest, und hier steht, warum.
#
# Gefragt wird, was der Neustart ausfuehren wird: ExecStart= der geladenen
# Unit, wie PID 1 sie kennt. Ein Pfad, der ueber einen Symlink auf $BIN zeigt,
# zaehlt; ein Wrapper, ein anderer Pfad oder mehr als ein ExecStart= nicht.
# Laeuft der Dienst gerade nicht, wird er vorher nicht gefragt: das Update
# kann das sein, was ihn zurueckbringt, und die Pruefung nach dem Neustart
# entscheidet.
#
# --check fragt das nicht: es installiert nichts und startet nichts neu.
writable_dir() {
  local dir=$1 what=$2
  [[ -d $dir && -w $dir ]] || fail "$dir ist nicht schreibbar ($what).
Die Unit darf nur /usr/local/bin, /usr/local/sbin und
/usr/local/lib/holzkube-manager schreiben (das letzte nur, wenn es schon da
ist); ein HOLZKUBE_MANAGER_BIN oder HOLZKUBE_MANAGER_PREVIOUS in $CONF, das
woanders hinzeigt, geht dort nicht. Nichts geladen, nichts installiert."
}

check_host() {
  local load exec_paths resolved
  load=$(systemctl show --value -p LoadState "$SERVICE" 2>/dev/null) || load=""
  [[ $load == loaded ]] || fail "$SERVICE ist hier nicht installiert (LoadState=${load:-unbekannt}).
Dieses Skript ersetzt $BIN und startet $SERVICE neu. Ohne diese Unit laege ein
neues Binary da, das niemand startet, und die naechste Stunde hielte es fuer
aktuell. Wie der Daemon als $SERVICE laeuft, sagt docs/guide.md, \"Running it
as a service\"; heisst seine Unit anders, gehoert ihr Name als
HOLZKUBE_MANAGER_SERVICE nach $CONF. Nichts geladen, nichts installiert."

  exec_paths=$(systemctl show --value -p ExecStart "$SERVICE" 2>/dev/null \
    | sed -n 's/^{ path=\([^ ;]*\) ;.*$/\1/p') || exec_paths=""
  if [[ -z $exec_paths || $exec_paths == *$'\n'* ]]; then
    fail "$SERVICE hat nicht genau ein ExecStart=, das sich lesen laesst.
Ein Update ersetzt $BIN; ob der Neustart das ausfuehrt, ist so nicht zu sagen.
Nichts geladen, nichts installiert."
  fi
  resolved=$(readlink -f -- "$exec_paths" 2>/dev/null) || resolved=""
  [[ $exec_paths == "$BIN" || $resolved == "$BIN" ]] || fail "$SERVICE startet $exec_paths, nicht $BIN.
Ein Update ersetzte $BIN, der Neustart liesse $exec_paths laufen, und die
Pruefung danach saehe den alten Prozess als das neue Release. Nichts geladen,
nichts installiert."

  # Schreiben darf holzkube-manager-update.service nur in die voreingestellten
  # Verzeichnisse. Zeigt update.conf $BIN oder $PREVIOUS woanders hin, scheiterte
  # das install mitten im Lauf; das wird vorher gesagt.
  writable_dir "$(dirname "$BIN")" "das Verzeichnis des Daemons"
  local prev_dir
  prev_dir=$(dirname "$PREVIOUS")
  if [[ -d $prev_dir ]]; then
    writable_dir "$prev_dir" "das Verzeichnis der vorigen Version"
  else
    writable_dir "$(dirname "$prev_dir")" "das Verzeichnis, in dem $prev_dir angelegt wird"
  fi

  if systemctl is-active --quiet "$SERVICE"; then
    wait_healthy 3 || fail "$SERVICE laeuft, antwortet aber nicht unter $HEALTH_URL.
Nach einem Update scheiterte dieselbe Pruefung, und jede Stunde rollte zurueck.
Lauscht der Daemon nicht auf 127.0.0.1:8443 (--listen), gehoert die Adresse,
unter der er antwortet, als HOLZKUBE_MANAGER_HEALTH_URL nach $CONF. Nichts
geladen, nichts installiert."
  else
    log "$SERVICE laeuft gerade nicht; ob es unter $HEALTH_URL antwortet, zeigt der Neustart."
  fi
}

if [[ $CHECK_ONLY -eq 0 ]]; then
  check_host
fi

# Der Token ist optional, und zwar nach Lage des Repositories statt nach
# Konfiguration: ein oeffentliches Release laedt anonym, ein privates nicht. Die
# Datei wird gelesen, wenn sie da ist, und sonst nicht vermisst - so muss beim
# Umschalten von privat auf oeffentlich nichts nachgezogen werden.
TOKEN=""
if [[ -r $TOKEN_FILE ]]; then
  TOKEN=$(tr -d ' \t\r\n' < "$TOKEN_FILE")
  [[ -n $TOKEN ]] || fail "$TOKEN_FILE existiert, ist aber leer.
Entweder einen Token hineinschreiben oder die Datei loeschen - eine leere Datei
sieht aus wie eine Konfiguration und ist keine."
fi

# Der Token geht nicht auf die Kommandozeile: /proc/<pid>/cmdline liest jeder
# Benutzer des Hosts, solange curl laeuft. curl liest den Header darum von
# seiner Standardeingabe (-H @-), und den here-string schreibt bash selbst, ohne
# ein weiteres Programm mit Argumenten. Ohne Token gibt es keinen Header.
github_curl() {
  if [[ -n $TOKEN ]]; then
    curl -H @- "$@" <<<"Authorization: Bearer $TOKEN"
  else
    curl "$@"
  fi
}

api() {
  # Metadaten. --fail-with-body, damit ein 404 als Fehler ankommt und trotzdem
  # sagt, was GitHub geantwortet hat. Ein stiller leerer Body waere hier die
  # schlechteste aller Rueckmeldungen.
  #
  # Ohne Token wird der Header weggelassen statt leer gesetzt: ein
  # "Authorization: Bearer " ohne Wert beantwortet GitHub mit 401, was dann wie
  # ein falscher Token aussaehe statt wie gar keiner.
  github_curl -sS --fail-with-body --max-time 30 \
    -H "Accept: application/vnd.github+json" \
    -H "X-GitHub-Api-Version: 2022-11-28" \
    "$@"
}

# download holt ein Release-Asset. Eine eigene Funktion, und das ist keine
# Kosmetik: der Asset-Endpunkt liefert die Datei nur bei
# "Accept: application/octet-stream" und sonst seine eigenen Metadaten. Als
# api() den JSON-Accept setzte und die Aufrufstelle den Octet-Stream-Accept
# dazuhaengte, schickte curl beide, GitHub bediente den ersten - und das Skript
# lud 1818 Bytes JSON, wo ein Tarball hingehoerte. Aufgefallen ist es nur, weil
# die Pruefsumme nicht passte; ohne sie waere der Fehler ein `tar`-Absturz nach
# dem Stoppen des Dienstes gewesen.
#
# Zwei Funktionen koennen sich nicht gegenseitig einen Header unterschieben.
download() {
  github_curl -sSL --fail-with-body --max-time 300 \
    -H "Accept: application/octet-stream" \
    "$@"
}

# --- Welches Release ist das neueste? ---------------------------------------
# Jedes Release ist ein Prerelease (seit 2026-09-26: das Produkt ist Alpha, und
# GitHub soll das auch so zeigen). /releases/latest ueberspringt Prereleases und
# fand darum ab da nichts mehr. Gelesen wird deshalb die Liste; ein Entwurf ist
# ausdruecklich noch nicht freigegeben, ein Prerelease hier der Normalfall.
#
# Gewaehlt wird das nach Semver HOECHSTE Release, nicht das erste der Liste:
# GitHub sortiert nach Erstellungsdatum, und ein spaeter angelegtes Release
# eines aelteren Zweigs (ein Hotfix v0.3.3 nach v0.4.0) stuende sonst oben und
# machte aus dem Update ein Downgrade. Tags mit Zusatz (v0.5.0-rc.1,
# -beta.1) und solche, die nicht X.Y.Z sind, werden uebergangen.
RELEASES_JSON=$(api "https://api.github.com/repos/$REPO/releases?per_page=20" 2>/dev/null) \
  || fail "die Release-Liste von $REPO ist nicht lesbar"
LATEST_JSON=$(printf '%s' "$RELEASES_JSON" | python3 -I -c "
import json,sys
rs = json.load(sys.stdin)
import re
def key(r):
    m = re.fullmatch(r'v?(\d+)\.(\d+)\.(\d+)', r.get('tag_name', ''))
    return tuple(int(x) for x in m.groups()) if m else None
published = [r for r in rs if not r.get('draft') and key(r) is not None]
if not published:
    skipped = ', '.join(r['tag_name'] for r in rs if r.get('draft') or key(r) is None)
    sys.exit('kein stabiles veroeffentlichtes Release' + (' (uebergangen: ' + skipped + ')' if skipped else ''))
json.dump(max(published, key=key), sys.stdout)
") || fail "kein Release in $REPO gefunden, das installiert werden koennte."

# Ein Release traegt seit v1.16 ZWEI Archive pro Architektur: den Daemon und
# holzkubectl, das sein eigenes bekommen hat, damit niemand einen Server mit
# eingebauter Oberflaeche laedt, um an ein Kommandozeilenwerkzeug zu kommen.
# Beide Namen enden auf "linux_<arch>.tar.gz", also hat die alte Auswahl -- das
# erste Asset, dessen Name so endet -- ab diesem Release eine Muenze geworfen.
# Traf sie holzkubectl, scheiterte das Update am tar weiter unten, mit der
# Meldung "Archiv enthaelt kein holzkube-managerd": wahr, und sie beschuldigt
# das Archiv statt die Auswahl. Der Dienst wird dabei nicht angefasst, der
# Schaden ist also ein Abend und kein Ausfall.
#
# Genommen wird darum genau der Name, den das Release mit diesem Tag haben muss:
# holzkube-manager_<Version>_linux_<arch>.tar.gz. Das unterscheidet den Daemon
# von holzkubectl, und es bindet das Archiv an die Release-Nummer. Die Signatur
# sagt nur, dass checksums.txt irgendwann mit dem Release-Schluessel signiert
# wurde, nicht fuer welche Version: wer an einem Release schreiben darf, koennte
# sonst Archiv, checksums.txt und Signatur eines alten, echten Release unter
# einem neuen Tag ablegen, und der Host installierte den alten Stand als neuen.
# Der Name steht in der signierten checksums.txt, und unten muss das Binary
# ausserdem selbst diese Version nennen.
#
# Neben jedem Archiv liegt ausserdem eine SBOM, <archiv>.tar.gz.sbom.json. Ihr
# Name beginnt mit demselben Praefix, endet aber nicht auf .tar.gz; dass die
# Auswahl auf das Ende des Namens prueft und nicht bloss auf ein Vorkommen darin,
# ist darum keine Zierde (die Tests unter internal/host/updatestatus fuehren
# SBOMs vor dem Archiv auf).
read -r TAG ASSET_ID ASSET_NAME SUMS_ID SIG_ID < <(printf '%s' "$LATEST_JSON" | python3 -I -c "
import json,sys
r = json.load(sys.stdin)
want = 'holzkube-manager_' + r['tag_name'].removeprefix('v') + '_linux_${ARCH}.tar.gz'
hits = [a for a in r['assets'] if a['name'] == want]
sums = next((a for a in r['assets'] if a['name'] == 'checksums.txt'), None)
sig = next((a for a in r['assets'] if a['name'] == 'checksums.txt.sig'), None)
if not hits:
    sys.exit('kein Archiv ' + want + ' in ' + r['tag_name'] + ' (ein Archiv mit anderer Versionsnummer wird nicht genommen)')
if len(hits) > 1:
    sys.exit('mehrdeutig: ' + ', '.join(a['name'] for a in hits))
asset = hits[0]
print(r['tag_name'], asset['id'], asset['name'], sums['id'] if sums else '-', sig['id'] if sig else '-')
") || fail "Release-Metadaten nicht lesbar"

REMOTE_VERSION=${TAG#v}
LATEST=$REMOTE_VERSION

log "installiert: $LOCAL_VERSION"
log "neuestes Release: $TAG ($ASSET_NAME)"

# Was zu tun ist, entscheidet die Semver-Ordnung, nicht Ungleichheit: ein
# Release, das nicht NEUER ist als das Installierte, ersetzt es nie -- auch
# nicht, wenn GitHub es als neuestes liefert (ein zurueckgezogenes oder
# nachgereichtes Release). Zurueck geht es nur mit --allow-downgrade; --force
# installiert dieselbe Version neu.
CMP=$(vercmp "$REMOTE_VERSION" "$LOCAL_VERSION") || fail "Versionen nicht vergleichbar: $REMOTE_VERSION gegen $LOCAL_VERSION"
BAD=$(bad_version)
WANT=install
if [[ $CMP -lt 0 && $ALLOW_DOWNGRADE -eq 0 ]]; then
  WANT="newer-installed"
elif [[ $CMP -eq 0 && $FORCE -eq 0 ]]; then
  WANT=current
elif [[ -n $BAD && $BAD == "$REMOTE_VERSION" && $FORCE -eq 0 ]]; then
  WANT=bad
fi

if [[ $CHECK_ONLY -eq 1 ]]; then
  case $WANT in
    install) OUTCOME=available; log "Update verfuegbar." ;;
    bad)     OUTCOME=current;   log "$REMOTE_VERSION ist verfuegbar, wurde aber nach einem frueheren Update nicht gesund und wird uebergangen (--force verlangt sie ausdruecklich)." ;;
    newer-installed) OUTCOME=current; log "Installiert ($LOCAL_VERSION) ist neuer als das neueste Release ($REMOTE_VERSION); kein Downgrade ohne --allow-downgrade." ;;
    *)       OUTCOME=current;   log "aktuell." ;;
  esac
  exit 0
fi

case $WANT in
  current) OUTCOME=current; log "Bereits aktuell. --force installiert trotzdem neu."; exit 0 ;;
  newer-installed)
    OUTCOME=current
    log "Installiert ($LOCAL_VERSION) ist neuer als das neueste Release ($REMOTE_VERSION). Kein Downgrade; --allow-downgrade erlaubt es ausdruecklich."
    exit 0 ;;
  bad)
    OUTCOME=current
    log "$REMOTE_VERSION wurde nach einem frueheren Update nicht gesund (oder per --rollback verlassen) und wird uebergangen, bis ein neueres Release kommt. --force installiert sie trotzdem."
    exit 0 ;;
esac

# Bis hierher steht fest, dass installiert werden soll. Vor dem Laden die
# Frage, ob der Daemon gerade einen Job ausfuehrt (siehe busy oben).
if [[ $FORCE -eq 0 ]] && busy; then
  NOW=$(date +%s)
  SINCE=$(deferred_since)
  if [[ -z $SINCE ]]; then
    SINCE=$NOW
    mark_deferred "$NOW"
  fi
  if (( NOW - SINCE < BUSY_MAX_SECONDS )); then
    OUTCOME=available
    log "$REMOTE_VERSION ist verfuegbar, wird aber jetzt nicht installiert: der Daemon fuehrt gerade einen Job aus, und der Neustart unterbraeche ihn. Der naechste Lauf fragt wieder; --force installiert sofort."
    exit 0
  fi
  log "Der Daemon fuehrt seit mehr als $((BUSY_MAX_SECONDS / 3600)) Stunden bei jedem Lauf einen Job aus. Es wird trotzdem installiert: ein Job, der haengt, darf das Update nicht aufhalten, das ihn repariert."
fi
clear_deferred

# Ohne Pruefsumme wird nichts installiert. Ein Release ohne checksums.txt ist
# kaputt oder manipuliert, und eine Warnung, die niemand liest, lieferte ein
# ungeprueftes Binary als root aus.
[[ $SUMS_ID != - ]] || fail "das Release $TAG enthaelt keine checksums.txt - Integritaet nicht pruefbar, nichts installiert."
# Dasselbe fuer die Signatur: eine Pruefsumme aus demselben Release wie das
# Archiv beweist nichts, wenn jemand beides austauschen kann.
[[ $SIG_ID != - ]] || fail "das Release $TAG enthaelt keine checksums.txt.sig - Herkunft nicht pruefbar, nichts installiert."
command -v ssh-keygen >/dev/null || fail "ssh-keygen fehlt (Paket openssh-client) - die Signatur von $TAG ist nicht pruefbar, nichts installiert."

# --- Herunterladen und pruefen ----------------------------------------------
# Aufgeraeumt wird es von on_exit. Eine zweite EXIT-Falle hier wuerde die
# erste ersetzen, und ab dann hielte kein Lauf mehr fest, was geschah.
TMP=$(mktemp -d /tmp/holzkube-manager-update.XXXXXX)

log "lade $ASSET_NAME ..."
# GitHub leitet auf einen Speicher-Host um; curl schickt den
# Authorization-Header ueber eine Host-Grenze hinweg nicht mit, was hier genau
# richtig ist - der Token hat auf dem Speicher-Host nichts zu suchen und wuerde
# dort einen 400 ausloesen.
download -o "$TMP/$ASSET_NAME" \
  "https://api.github.com/repos/$REPO/releases/assets/$ASSET_ID" \
  || fail "Download fehlgeschlagen"

download -o "$TMP/checksums.txt" \
  "https://api.github.com/repos/$REPO/releases/assets/$SUMS_ID" \
  || fail "checksums.txt nicht ladbar"

download -o "$TMP/checksums.txt.sig" \
  "https://api.github.com/repos/$REPO/releases/assets/$SIG_ID" \
  || fail "checksums.txt.sig nicht ladbar"

# Erst die Signatur, dann wird irgendeine Zeile aus checksums.txt geglaubt.
SIGNERS="$TMP/allowed_signers"
if [[ -n $SIGNERS_FILE ]]; then
  cp "$SIGNERS_FILE" "$SIGNERS" || fail "Signaturschluessel $SIGNERS_FILE nicht lesbar"
else
  printf 'holzkube-manager-release %s\n' "$RELEASE_SIGNER_KEY" > "$SIGNERS"
fi
ssh-keygen -Y verify -f "$SIGNERS" -I holzkube-manager-release -n holzkube-manager-release \
  -s "$TMP/checksums.txt.sig" < "$TMP/checksums.txt" >/dev/null 2>&1 \
  || fail "die Signatur von checksums.txt ($TAG) ist ungueltig - nichts installiert."
log "Signatur ok."

# Nur die eine Zeile pruefen. `sha256sum -c` ueber die ganze Datei wuerde an
# den Archiven scheitern, die hier gar nicht liegen, und ein Fehler waere
# dann nicht mehr von einem echten Integritaetsproblem zu unterscheiden.
EXPECTED=$(awk -v n="$ASSET_NAME" '$2 == n || $2 == "*" n {print $1}' "$TMP/checksums.txt")
[[ -n $EXPECTED ]] || fail "keine Pruefsumme fuer $ASSET_NAME in checksums.txt"
ACTUAL=$(sha256sum "$TMP/$ASSET_NAME" | awk '{print $1}')
[[ $EXPECTED == "$ACTUAL" ]] || fail "Pruefsumme stimmt nicht.
  erwartet: $EXPECTED
  bekommen: $ACTUAL"
log "Pruefsumme ok."

tar -xzf "$TMP/$ASSET_NAME" -C "$TMP" holzkube-managerd || fail "Archiv enthaelt kein holzkube-managerd"
chmod +x "$TMP/holzkube-managerd"

# Das neue Binary muss auf diesem Host ueberhaupt starten koennen. --version
# laeuft ohne Datenverzeichnis und ohne Netz und faengt die falsche
# Architektur und ein kaputtes Archiv ab, bevor der Dienst angefasst wird.
NEW_VERSION=$("$TMP/holzkube-managerd" --version 2>&1) || fail "das neue Binary laeuft hier nicht: $NEW_VERSION"
# Und es muss die Version sein, unter der es angeboten wird, siehe die Auswahl
# des Archivs oben.
[[ $(awk '{print $NF}' <<<"$NEW_VERSION") == "$REMOTE_VERSION" ]] \
  || fail "das Archiv von $TAG enthaelt \"$NEW_VERSION\", nicht Version $REMOTE_VERSION - nichts installiert."
log "geladen: $NEW_VERSION"

# --- Installieren -----------------------------------------------------------
install -d -o root -g root -m 0755 "$(dirname "$PREVIOUS")"
# Beide Kopien gehen atomar an ihren Platz (atomic_install): $PREVIOUS ist der
# Rueckweg, und ein halb geschriebener Rueckweg ist keiner.
if [[ -x $BIN ]]; then
  atomic_install "$BIN" "$PREVIOUS" || fail "vorherige Version liess sich nicht nach $PREVIOUS sichern; nichts installiert."
  log "vorherige Version gesichert: $PREVIOUS"
fi

# Der laufende Prozess haelt seine alte Inode, also passiert bis zum Neustart
# nichts.
atomic_install "$TMP/holzkube-managerd" "$BIN" || fail "das neue Binary liess sich nicht nach $BIN legen."

# --- Nachsehen, ob es wirklich laeuft ---------------------------------------
# Ein Update, das den Dienst kaputtmacht und "fertig" meldet, ist schlimmer als
# eines, das scheitert: niemand sieht nach.
#
# Ein gescheiterter Neustart geht denselben Weg wie eine gescheiterte
# Pruefung: zurueck. Unter set -e endete der Lauf frueher genau hier -- ohne
# Pruefung, ohne Rueckweg, das neue Binary unter dem alten Prozess, und ab der
# naechsten Stunde "current". Gefragt wird nach einem
# gescheiterten Neustart auch nicht mehr: antwortet dann der alte Prozess, ist
# das nicht das neue Release.
HEALTH_STREAK=3
HEALTH_TRIES=25
ok=0
if systemctl restart "$SERVICE"; then
  # Mindestens HEALTH_STREAK gesunde Antworten hintereinander, ohne Neustart
  # des Dienstes dazwischen, innerhalb von HEALTH_TRIES Fragen.
  wait_stable "$HEALTH_TRIES" "$HEALTH_STREAK" && ok=1
else
  log "systemctl restart $SERVICE scheiterte."
fi

if [[ $ok -eq 1 ]]; then
  # Das Archiv traegt dieses Skript mit. Es ersetzt sich erst, nachdem der
  # Dienst gesund ist: ein neues Skript, das mit einem kaputten Update kaeme,
  # soll nicht auch noch den Rueckweg tragen muessen. So braucht eine Aenderung
  # am Update-Weg -- wie die Umstellung auf Prereleases -- nie wieder Handarbeit
  # auf dem Host.
  #
  # Ein Skript, das nicht einmal parst, wuerde jede Stunde scheitern und sich
  # nie selbst reparieren: darum `bash -n` vor dem Tausch, und das bisherige
  # bleibt als $SELF.previous liegen. Getauscht wird atomar ($SELF.new, dann mv).
  if tar -xzf "$TMP/$ASSET_NAME" -C "$TMP" deploy/holzkube-manager-update.sh 2>/dev/null; then
    if ! cmp -s "$TMP/deploy/holzkube-manager-update.sh" "$SELF"; then
      if ! bash -n "$TMP/deploy/holzkube-manager-update.sh" 2>/dev/null; then
        log "WARNUNG: das Update-Skript aus dem Archiv ist kein gueltiges Bash (bash -n); $SELF bleibt das bisherige Skript."
      # Ein Verzeichnis, das sich nicht schreiben laesst, macht aus einem
      # gesunden Update kein gescheitertes; das alte Skript bleibt.
      elif cp -p "$SELF" "$SELF.previous" 2>/dev/null \
        && atomic_install "$TMP/deploy/holzkube-manager-update.sh" "$SELF"; then
        log "Update-Skript erneuert: $SELF (das bisherige: $SELF.previous)"
      else
        log "WARNUNG: $SELF liess sich nicht ersetzen; es bleibt das bisherige Skript."
      fi
    fi
  fi
  clear_bad
  OUTCOME=updated
  log ""
  log "Aktualisiert auf $("$BIN" --version)."
  log "Zuruecknehmen mit: sudo $0 --rollback"
  exit 0
fi

log ""
log "Der Dienst ist nach dem Update nicht gesund geworden - rolle zurueck."
journalctl -u "$SERVICE" --no-pager -n 20 -o cat || true
# Die Version merken, damit der naechste Lauf sie nicht wieder installiert.
mark_bad "$REMOTE_VERSION"
if [[ -x $PREVIOUS ]]; then
  atomic_install "$PREVIOUS" "$BIN" || log "WARNUNG: $PREVIOUS liess sich nicht nach $BIN legen."
  # Scheitert auch dieser Neustart, liegt die vorige Version trotzdem wieder
  # da, und das wird festgehalten; warum er scheiterte, sagt das Journal des
  # Dienstes.
  if ! systemctl restart "$SERVICE"; then
    log "WARNUNG: auch der Neustart mit der vorigen Version scheiterte; journalctl -u $SERVICE sagt warum."
  fi
  # Ohne vorherige Version bleibt OUTCOME leer, und Exit 1 wird zu "failed".
  OUTCOME=rolled-back
  log "Zurueckgerollt auf $("$BIN" --version)."
fi
exit 1
