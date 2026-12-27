#!/bin/bash
# What systemd does on a cloud box, for a box that is a container: the name server, the virtual display,
# its window manager, input method and session bus, then boxd.
#
# The host passes the box's user-data (controlUrl, boxId, bootToken) as base64 JSON in PP_USER_DATA; this script
# wraps it with the container's own address into the identity file boxd reads (SBX_IDENTITY_FILE).
set -euo pipefail

IP=$(hostname -i | awk '{print $1}')
BOX_ID=$(hostname)
if [ -z "${PP_USER_DATA:-}" ]; then
  echo "box-entrypoint: PP_USER_DATA is missing; the host passes the box's user-data there" >&2
  exit 1
fi
printf %s "$PP_USER_DATA" | base64 -d | jq --arg id "$BOX_ID" --arg ip "$IP" \
  '{instanceId: $id, privateIp: $ip, az: "local", instanceType: "docker", userData: .}' > "$SBX_IDENTITY_FILE"
unset PP_USER_DATA

# Names the box wires (sandbox_wire, services) resolve through dnsmasq; everything else goes to Docker's resolver.
UPSTREAM=$(awk '/^nameserver/ {print $2; exit}' /etc/resolv.conf)
if [ "$UPSTREAM" != "127.0.0.1" ]; then
  echo "$UPSTREAM" > /etc/sbx/upstream-dns
fi
UPSTREAM=$(cat /etc/sbx/upstream-dns 2>/dev/null || echo 1.1.1.1)
mkdir -p /etc/dnsmasq.d
cat > /etc/dnsmasq.d/sandbox.conf <<CONF
no-resolv
no-hosts
server=$UPSTREAM
addn-hosts=/etc/sbx/hosts
listen-address=127.0.0.1
bind-interfaces
cache-size=0
CONF
pkill -x dnsmasq 2>/dev/null || true
dnsmasq --conf-dir=/etc/dnsmasq.d
echo "nameserver 127.0.0.1" > /etc/resolv.conf

# People open box pages at http://<box>.localhost:<port>, where localhost is their computer. In here localhost is the
# box, so that port goes to the server: the same address opens the same page inside the box too (the pictures taken
# for the person, the AI's own checks).
APP_PORT=$(printf %s "${SBX_APP_ORIGINS:-}" | sed -nE 's#^http://localhost:([0-9]+).*#\1#p')
SERVER=$(jq -r '.userData.controlUrl // empty' "$SBX_IDENTITY_FILE" | sed -nE 's#^http://([^/:]+:[0-9]+).*#\1#p')
if [ -n "$APP_PORT" ] && [ -n "$SERVER" ]; then
  socat "TCP-LISTEN:$APP_PORT,bind=127.0.0.1,fork,reuseaddr" "TCP:$SERVER" >/tmp/server-port.log 2>&1 &
fi

# A thawed or restarted container keeps /tmp: an old lock would stop Xvfb from starting again.
rm -f /tmp/.X99-lock /tmp/.X11-unix/X99
Xvfb :99 -screen 0 1280x1280x24 -nolisten tcp -ac >/tmp/xvfb.log 2>&1 &
for _ in $(seq 1 50); do [ -S /tmp/.X11-unix/X99 ] && break; sleep 0.1; done

# boxd changes the screen size through custom RandR modes; Xvfb drops a mode when the client that made it leaves,
# so this keeper holds them (psbx-randr-modekeeper.service on a cloud box).
mkdir -p /run/psbx
(while true; do python3 /usr/local/lib/psbx-randr-modekeeper.py; sleep 1; done) >/tmp/randr-modekeeper.log 2>&1 &

mkdir -p /run/sbx-dbus /run/sbx-ibus
rm -f /run/sbx-dbus/bus /run/sbx-ibus/bus
dbus-daemon --config-file=/etc/sbx/dbus-session.conf --address=unix:path=/run/sbx-dbus/bus --fork --nopidfile --nosyslog
openbox --sm-disable --config-file /etc/sbx/openbox-rc.xml >/tmp/openbox.log 2>&1 &
# ibus-daemon quits when its parent is PID 1, so it gets a shell of its own (as sbx-ibus.service does).
sh -c 'ibus-daemon --panel=disable --config=disable --emoji-extension=disable --address=unix:path=/run/sbx-ibus/bus --replace; exit $?' >/tmp/ibus.log 2>&1 &

exec boxd serve
