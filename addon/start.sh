#!/bin/sh
# Hält Heim am Laufen und nimmt eine neue Version zurück, die nicht läuft.
B=${1:-/usr/local/addons/heim}
PROBEZEIT=${PROBEZEIT:-180}
LOG=/var/log/heim.log
[ -d /var/log ] || LOG=/dev/null
KIND=
trap 'touch "$B/.stopp"; [ -n "$KIND" ] && kill "$KIND" 2>/dev/null; wait; exit 0' TERM INT
rm -f "$B/.stopp"

zurueck() {
  ALT=$(cat "$B/probe" 2>/dev/null)
  NEU=$(cat "$B/aktuell" 2>/dev/null)
  if [ -x "$B/versionen/$ALT/heim" ] && [ "$ALT" != "$NEU" ]; then
    echo "$NEU" >>"$B/gesperrt"
    echo "$ALT" >"$B/aktuell.neu" && mv -f "$B/aktuell.neu" "$B/aktuell"
    logger -t heim "Version $NEU lief nicht, zurück zu $ALT" 2>/dev/null
    echo "Version $NEU lief nicht, zurück zu $ALT" >>"$LOG"
  fi
  rm -f "$B/probe"
  sync
}

while [ ! -e "$B/.stopp" ]; do
  V=$(cat "$B/aktuell" 2>/dev/null)
  # Protokoll liegt im Arbeitsspeicher und bleibt klein
  if [ -f "$LOG" ] && [ "$(wc -c <"$LOG")" -gt 1000000 ]; then : >"$LOG"; fi
  BEGINN=$(cut -d. -f1 /proc/uptime)
  "$B/versionen/$V/heim" -basis "$B" -daten "$B/daten" >>"$LOG" 2>&1 &
  KIND=$!
  while [ -e "$B/probe" ] && kill -0 "$KIND" 2>/dev/null; do
    if [ $(($(cut -d. -f1 /proc/uptime) - BEGINN)) -ge "$PROBEZEIT" ]; then
      kill -9 "$KIND" 2>/dev/null
      break
    fi
    sleep 1
  done
  wait "$KIND"
  CODE=$?
  KIND=
  [ -e "$B/.stopp" ] && break
  # 42: gewollter Wechsel auf eine andere Version
  if [ "$CODE" -eq 42 ]; then continue; fi
  if [ -e "$B/probe" ]; then zurueck; continue; fi
  echo "Heim beendet mit Code $CODE, Neustart" >>"$LOG"
  sleep 5
done
