#!/bin/bash
# SPDX-FileCopyrightText: 2026 MR Electrical & Automation Ltd (ModBee)
# SPDX-License-Identifier: AGPL-3.0-only
#
# The network adapter of modbee-vpn proven on Linux, in containers of its own that it removes: a person's computer and
# a device that meet at a server, and a machine on the device's network that the person has no way to but the tunnel.
# The computer has NET_ADMIN and /dev/net/tun; nothing of the host's network is touched but the two docker networks.
#
#   vpn/rig/run.sh          prints each check; ends with 1 when one failed
set -u
cd "$(dirname "$0")/../.."
P=modbee-fabric-vpn-adapter
# What this run makes carries its label, and only that is removed.
MINE=modbee.vpn.adapter.run=$$-$(date +%s)
OUT=10.213.77 PLANT=10.213.78
BIN=$(mktemp -d "${TMPDIR:-$HOME/.cache}/vpn-rig-XXXX") || exit 1
FAILED=0

clean() {
  docker ps -aq --filter "label=$MINE" | xargs -r docker rm -f >/dev/null 2>&1
  docker network ls -q --filter "label=$MINE" | xargs -r docker network rm >/dev/null 2>&1
  docker images -q --filter "label=$MINE" | xargs -r docker image rm -f >/dev/null 2>&1
  rm -rf "${BIN:?}"
}
trap clean EXIT

check() { # what, 0 when it holds
  if [ "$2" = 0 ]; then echo "PASS $1"; else echo "FAIL $1${3:+: $3}"; FAILED=1; fi
}
has() { case "$2" in *"$3"*) check "$1" 0 ;; *) check "$1" 1 "$2" ;; esac; }
same() { [ "$2" = "$3" ]; check "$1" $? "$(diff <(echo "$2") <(echo "$3"))"; }

CGO_ENABLED=0 go build -p 2 -o "$BIN/" ./cmd/modbee-vpn ./vpn/rig || exit 1
docker build -q --label "$MINE" -t $P-person vpn/rig >/dev/null || exit 1
docker network create --label "$MINE" --internal --subnet $OUT.0/24 $P-out >/dev/null || exit 1
docker network create --label "$MINE" --internal --subnet $PLANT.0/24 $P-plant >/dev/null || exit 1
RUN="docker run -d --label $MINE --memory 128m -v $BIN:/rig:ro"
$RUN --name $P-server --network $P-out --ip $OUT.5 alpine:3.22 /rig/rig server 1001 1002 >/dev/null || exit 1
$RUN --name $P-plc --network $P-plant --ip $PLANT.10 alpine:3.22 /rig/rig machine PLC >/dev/null || exit 1
$RUN --name $P-site --network $P-out --ip $OUT.6 alpine:3.22 sleep 3600 >/dev/null || exit 1
docker network connect --ip $PLANT.6 $P-plant $P-site || exit 1
docker network connect --ip $OUT.8 $P-out $P-plc || exit 1
docker exec -d $P-site /rig/rig machine DEVICE
$RUN --name $P-person --network $P-out --ip $OUT.7 --cap-add NET_ADMIN --device /dev/net/tun $P-person sleep 3600 >/dev/null || exit 1

in_person() { docker exec $P-person "$@" 2>&1; }
# What the session may change on the computer, as it is now.
computer() { in_person sh -c 'ip -4 route show table all; ip -br link; ip -4 -br addr; cat /etc/resolv.conf'; }

# start USER: the client, as a program that uses it starts it.
start() {
  coproc C { docker exec -i -u "$1" $P-person /rig/modbee-vpn client 2>&1; }
  exec 7<&"${C[0]}" 8>&"${C[1]}"
  C_JOB=$C_PID
}
stop() { exec 8>&-; eval "exec ${C[1]}>&-" 2>/dev/null; wait "$C_JOB" 2>/dev/null; exec 7<&-; }
say() { echo "$1" >&8; }
hear() { # reads lines until one has $1; it is in LINE
  while read -r -t "${2:-30}" -u 7 LINE; do case "$LINE" in *"$1"*) return 0 ;; esac; done
  LINE="nothing with $1 was said"
  return 1
}
ask() { say "$1"; hear "\"id\":$(expr "$1" : '{"id":\([0-9]*\)')," "${2:-30}"; }
# session NETWORKS: a key at the person's side and a device that opens for it; PEER is the device's key.
session() {
  ask '{"id":1,"cmd":"key","session":"s"}'
  local pub; pub=$(expr "$LINE" : '.*"publicKey":"\([^"]*\)"')
  docker exec $P-site pkill -f 'rig site' 2>/dev/null
  docker exec -d $P-site sh -c "/rig/rig site $OUT.5:1001 '$pub' $1 > /tmp/key 2>/tmp/log"
  sleep 1
  PEER=$(docker exec $P-site cat /tmp/key)
}
up() { # NETWORKS as JSON, more fields
  ask "{\"id\":2,\"cmd\":\"up\",\"session\":\"s\",\"server\":\"$OUT.5:1002\",\"peerKey\":\"$PEER\",\"address\":\"100.64.7.2\",\"peerAddress\":\"100.64.7.1\",\"networks\":[$1],\"mode\":\"adapter\"${2:-}}"
}
no_adapter() { for _ in $(seq 20); do in_person ip link | grep -q modbee || return 0; sleep 0.5; done; return 1; }

echo "== with administrator rights"
BEFORE=$(computer)
in_person curl -s -m 3 http://$PLANT.10/ >/dev/null; [ $? != 0 ]; check "the PLC is out of reach without a session" $?
start root
session $PLANT.0/24
up "\"$PLANT.0/24\""
has "up" "$LINE" '"ok":true'
hear '"state":"connected"'; check "connected" $? "$LINE"
has "the PLC answers at its own address, asked by the device" "$(in_person curl -s -m 10 http://$PLANT.10/)" "PLC asked by $PLANT.6"
in_person curl -s -m 5 http://$PLANT.6/ >/dev/null; [ $? != 0 ]; check "a port the device does not offer is shut at its own address on the network too" $?
has "1 MB comes over" "$(in_person sh -c "curl -s -m 20 http://$PLANT.10/big | wc -c")" 1048576
has "udp" "$(in_person sh -c "echo hi | nc -u -w 2 $PLANT.10 80")" "PLC over udp"
in_person ping -c 2 -W 5 $PLANT.10 >/dev/null; check "ping" $?
ask "{\"id\":3,\"cmd\":\"forward\",\"session\":\"s\",\"to\":\"$PLANT.10:80\"}"
PORT=$(expr "$LINE" : '.*"port":\([0-9]*\)')
has "a forwarded port" "$(in_person curl -s -m 10 "http://127.0.0.1:$PORT/")" "PLC asked by"
ask '{"id":4,"cmd":"status","session":"s"}'; echo "     $LINE"
has "status" "$LINE" '"adapter":"modbee0"'
NEW=$(diff <(echo "$BEFORE") <(computer))
echo "$NEW" | sed 's/^/     /'
[ -z "$(echo "$NEW" | grep '^<')" ]; check "nothing the computer had is changed" $?
[ -z "$(echo "$NEW" | grep '^>' | grep -v modbee0)" ]; check "everything new is on the adapter" $?
[ -z "$(echo "$NEW" | grep default)" ]; check "no default route" $?
ask '{"id":5,"cmd":"down","session":"s"}'; has "down" "$LINE" '"ok":true'
same "nothing is left behind" "$BEFORE" "$(computer)"

echo "== a network the computer is on"
session $OUT.0/24
up "\"$OUT.0/24\""
has "refused" "$LINE" '"code":"overlap"'; echo "     $LINE"
same "nothing was set up" "$BEFORE" "$(computer)"
up "\"$OUT.0/24\"" ',"allowOverlap":true'
has "allowed when asked for" "$LINE" '"ok":true'
hear '"state":"connected"'; check "connected, the server being in that network" $? "$LINE"
has "the server keeps its way" "$(in_person ip route get $OUT.5)" "dev eth0"
has "the rest of it is at the other end" "$(in_person curl -s -m 10 http://$OUT.8/)" "PLC asked by $OUT.6"
has "over the tunnel" "$(in_person ip route get $OUT.8)" "dev modbee0"
docker exec $P-person pkill -9 -f 'modbee-vpn client'
wait "$C_JOB" 2>/dev/null; exec 7<&- 8>&-
no_adapter; check "killed, its adapter is gone" $?
LEFT=$(diff <(echo "$BEFORE") <(computer)); echo "     left by a kill -9: ${LEFT:-nothing}"
start root
session $PLANT.0/24
up "\"$PLANT.0/24\""
hear '"state":"connected"'; check "connected again after a kill" $? "$LINE"
ask '{"id":5,"cmd":"down","session":"s"}'; stop
same "the next session removes what the killed one left" "$BEFORE" "$(computer)"

echo "== a network behind another router of the site"
FIELD=10.213.79
docker network create --label "$MINE" --internal --subnet $FIELD.0/24 $P-field >/dev/null || exit 1
$RUN --name $P-router --network $P-plant --ip $PLANT.20 --sysctl net.ipv4.ip_forward=1 alpine:3.22 sleep 3600 >/dev/null || exit 1
docker network connect --ip $FIELD.20 $P-field $P-router || exit 1
$RUN --name $P-drive --network $P-field --ip $FIELD.50 --cap-add NET_ADMIN alpine:3.22 /rig/rig machine DRIVE >/dev/null || exit 1
$RUN --name $P-meter --network $P-field --ip $FIELD.51 --cap-add NET_ADMIN alpine:3.22 /rig/rig machine METER >/dev/null || exit 1
# The device knows the way there, and the machines the way back: to their own router.
docker run --rm --label "$MINE" --network container:$P-site --cap-add NET_ADMIN alpine:3.22 ip route add $FIELD.0/24 via $PLANT.20 || exit 1
for c in drive meter; do docker exec $P-$c ip route add default via $FIELD.20 || exit 1; done
start root
session "$PLANT.0/24 $FIELD.50/32"
up "\"$PLANT.0/24\",\"$FIELD.50/32\""
has "up" "$LINE" '"ok":true'
hear '"state":"connected"'; check "connected" $? "$LINE"
has "a drive there answers, asked by the device" "$(in_person curl -s -m 10 http://$FIELD.50/)" "DRIVE asked by $PLANT.6"
has "the PLC beside the device still does" "$(in_person curl -s -m 10 http://$PLANT.10/)" "PLC asked by $PLANT.6"
in_person ip route add $FIELD.51/32 dev modbee0
in_person curl -s -m 5 http://$FIELD.51/ >/dev/null; [ $? != 0 ]; check "the meter beside it, not listed, stays out of reach though it is sent into the tunnel" $?
in_person ip route del $FIELD.51/32 dev modbee0 >/dev/null
ask '{"id":5,"cmd":"down","session":"s"}'; stop
same "nothing is left behind" "$BEFORE" "$(computer)"

echo "== two sites that are copies of each other"
# Two networks of their own, and the same addresses on both: a gateway at .2 and a PLC at .10.
TWIN=192.168.77
for i in 1 2; do
  docker network create --label "$MINE" --internal --subnet 10.213.8$i.0/24 $P-twin$i >/dev/null || exit 1
  $RUN --name $P-twinsite$i --network $P-out --cap-add NET_ADMIN alpine:3.22 sleep 3600 >/dev/null || exit 1
  docker network connect --ip 10.213.8$i.2 $P-twin$i $P-twinsite$i || exit 1
  $RUN --name $P-twinplc$i --network $P-twin$i --ip 10.213.8$i.10 --cap-add NET_ADMIN alpine:3.22 /rig/rig machine "PLC-$i" >/dev/null || exit 1
  $RUN --name $P-twinserver$i --network $P-out --ip $OUT.2$i alpine:3.22 /rig/rig server 1001 1002 >/dev/null || exit 1
  for c in twinsite$i:2 twinplc$i:10; do
    dev=$(docker exec $P-${c%:*} ip -o -4 addr show | awk -v n="10.213.8$i." 'index($4, n) == 1 { print $2 }')
    docker exec $P-${c%:*} ip addr add $TWIN.${c#*:}/24 dev "$dev" || exit 1
  done
done
$RUN --name $P-person2 --network $P-out --ip $OUT.9 --cap-add NET_ADMIN --device /dev/net/tun $P-person sleep 3600 >/dev/null || exit 1
# twin SITE MODE: a session with that site; in "program" mode a port of its own leads to the PLC, and is in PORT.
twin() {
  ask "{\"id\":1,\"cmd\":\"key\",\"session\":\"t$1\"}"
  local pub peer; pub=$(expr "$LINE" : '.*"publicKey":"\([^"]*\)"')
  docker exec $P-twinsite$1 pkill -f 'rig site' 2>/dev/null
  docker exec -d $P-twinsite$1 sh -c "/rig/rig site $OUT.2$1:1001 '$pub' $TWIN.0/24 > /tmp/key 2>/tmp/log"
  sleep 1
  peer=$(docker exec $P-twinsite$1 cat /tmp/key)
  ask "{\"id\":2,\"cmd\":\"up\",\"session\":\"t$1\",\"server\":\"$OUT.2$1:1002\",\"peerKey\":\"$peer\",\"address\":\"100.64.7.2\",\"peerAddress\":\"100.64.7.1\",\"networks\":[\"$TWIN.0/24\"],\"mode\":\"$2\"}"
  UP=$LINE
  if [ "$2" = program ]; then
    ask "{\"id\":3,\"cmd\":\"forward\",\"session\":\"t$1\",\"to\":\"$TWIN.10:80\"}"
    PORT=$(expr "$LINE" : '.*"port":\([0-9]*\)')
  fi
}
start root
twin 1 program; ONE=$PORT
twin 2 program; TWO=$PORT
for _ in 1 2 3; do
  has "one computer, both sites at once by ports: the first" "$(in_person curl -s -m 10 "http://127.0.0.1:$ONE/")" "PLC-1 asked by $TWIN.2"
  has "and the second" "$(in_person curl -s -m 10 "http://127.0.0.1:$TWO/")" "PLC-2 asked by $TWIN.2"
done
ask '{"id":5,"cmd":"down","session":"t1"}'; ask '{"id":5,"cmd":"down","session":"t2"}'
twin 1 adapter; has "the first site as an adapter" "$UP" '"ok":true'
has "its PLC at its own address" "$(in_person curl -s -m 15 http://$TWIN.10/)" "PLC-1 asked by $TWIN.2"
twin 2 adapter; has "the second on the same computer is refused" "$UP" '"code":"overlap"'; echo "     $UP"
has "the first goes on" "$(in_person curl -s -m 15 http://$TWIN.10/)" "PLC-1 asked by $TWIN.2"
# A second person, at the second site, while the first is at the first.
SECOND=$(docker exec -i $P-person2 sh -c 'mkfifo /tmp/in; (/rig/modbee-vpn client < /tmp/in > /tmp/out 2>&1 &) ; exec 9>/tmp/in; echo "{\"id\":1,\"cmd\":\"key\",\"session\":\"p\"}" >&9; sleep 1; cat /tmp/out; (sleep 600 >&9 &)')
PUB=$(expr "$SECOND" : '.*"publicKey":"\([^"]*\)"')
docker exec $P-twinsite2 pkill -f 'rig site' 2>/dev/null
docker exec -d $P-twinsite2 sh -c "/rig/rig site $OUT.22:1001 '$PUB' $TWIN.0/24 > /tmp/key 2>/tmp/log"; sleep 1
PEER2=$(docker exec $P-twinsite2 cat /tmp/key)
docker exec $P-person2 sh -c "echo '{\"id\":2,\"cmd\":\"up\",\"session\":\"p\",\"server\":\"$OUT.22:1002\",\"peerKey\":\"$PEER2\",\"address\":\"100.64.7.2\",\"peerAddress\":\"100.64.7.1\",\"networks\":[\"$TWIN.0/24\"],\"mode\":\"adapter\"}' > /tmp/in"; sleep 3
for _ in 1 2 3; do
  has "two people at the same address at once: the first reaches the first site's PLC" "$(in_person curl -s -m 15 http://$TWIN.10/)" "PLC-1 asked by $TWIN.2"
  has "and the second person the second's" "$(docker exec $P-person2 curl -s -m 15 http://$TWIN.10/ 2>&1)" "PLC-2 asked by $TWIN.2"
done
ask '{"id":5,"cmd":"down","session":"t1"}'; stop
same "nothing is left behind" "$BEFORE" "$(computer)"

echo "== an ordinary user, through polkit"
docker exec $P-person sh -c 'dbus-daemon --system --fork; mkdir -p /etc/polkit-1/rules.d
cat > /etc/polkit-1/rules.d/10-rig.rules <<R
polkit.addRule(function(a, s) { if (a.id == "org.freedesktop.policykit.exec" && s.user == "engineer") return polkit.Result.YES; });
R
chmod 755 /etc/polkit-1/rules.d; chmod 644 /etc/polkit-1/rules.d/10-rig.rules'
docker exec -d $P-person sh -c '/usr/lib/polkit-1/polkitd --no-debug >/tmp/polkitd 2>&1'
sleep 2
BEFORE=$(computer)
start engineer
session $PLANT.0/24
up "\"$PLANT.0/24\""
has "up" "$LINE" '"ok":true'
hear '"state":"connected"'; check "connected" $? "$LINE"
has "the PLC answers" "$(in_person curl -s -m 10 http://$PLANT.10/)" "PLC asked by $PLANT.6"
PROCS=$(in_person ps -eo user,args | grep '[m]odbee-vpn'); echo "$PROCS" | sed 's/^/     /'
has "the adapter is held by root" "$(echo "$PROCS" | grep 'vpn adapter')" root
[ -z "$(in_person find /home/engineer/.cache -name 'modbee-vpn-*')" ]; check "the secret's file is gone" $?
ask '{"id":5,"cmd":"down","session":"s"}'; has "down" "$LINE" '"ok":true'
same "nothing is left behind" "$BEFORE" "$(computer)"
session $PLANT.0/24
up "\"$PLANT.0/24\""
hear '"state":"connected"'; check "connected again" $? "$LINE"
docker exec $P-person pkill -9 -f 'modbee-vpn client'
wait "$C_JOB" 2>/dev/null; exec 7<&- 8>&-
no_adapter
same "the client killed, the process with the rights removes everything and ends" "$BEFORE" "$(computer)"
[ -z "$(in_person pgrep -f 'modbee-vpn adapter')" ]; check "it is not running any more" $?
start engineer
session $PLANT.0/24
up "\"$PLANT.0/24\""
stop
no_adapter
same "stdin closed: nothing is left behind" "$BEFORE" "$(computer)"
docker exec $P-person sh -c 'sed -i s/Result.YES/Result.NO/ /etc/polkit-1/rules.d/10-rig.rules'; sleep 2
start engineer
session $PLANT.0/24
up "\"$PLANT.0/24\""
has "rights refused" "$LINE" '"code":"needs-admin"'; echo "     $LINE"
stop
same "nothing was set up" "$BEFORE" "$(computer)"
exit $FAILED
