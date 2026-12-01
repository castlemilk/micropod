#!/bin/sh
# Throwaway-only guest agent for scripts/gates/battle.sh: runs the scripts the
# host drops in <workspace>/.battle-agent as root in the guest, so the gate can
# read what no API reports (containerd's snapshot count, the kernel log, df).
# battle.sh copies it into its own clone of the payload (never the rig's) and
# writes the workspace path over @WORKSPACE@; start.sh starts it beside the
# engine. Same idea as the 1202 throwaway's dbg-agent.sh.
ws=""
i=0
while [ $i -lt 1200 ]; do
    ws=$(awk '$2 == "@WORKSPACE@" {print $2; exit}' /proc/mounts)
    [ -n "$ws" ] && break
    i=$((i + 1))
    sleep 0.5
done
[ -n "$ws" ] || exit 0
q="$ws/.battle-agent"
mkdir -p "$q"
echo "agent up $(date -u +%FT%TZ) boot $(cat /proc/sys/kernel/random/boot_id)" >"$q/agent.log"
while :; do
    for f in "$q"/*.req; do
        [ -e "$f" ] || continue
        b="${f%.req}"
        mv "$f" "$b.run" 2>/dev/null || continue
        (
            sh "$b.run" >"$b.out" 2>&1
            echo "rc=$?" >>"$b.out"
            mv "$b.run" "$b.done"
        ) &
    done
    sleep 0.2
done
