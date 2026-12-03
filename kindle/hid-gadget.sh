#!/bin/sh
# Switch the Kindle's USB port to a configfs HID pen tablet and back to whatever
# had it before: Amazon's file transfer (MTP) or Jobman's USB networking (g_ether).
# With Jobman's USB networking on, tablet mode keeps it (ECM, same MACs/IP, SSH).
#
#   hid-gadget.sh start    # tablet mode (what the Scribe Pad scriptlet runs); reverts on failure
#   hid-gadget.sh down     # give the port back (file transfer or USB networking)
#   hid-gadget.sh deadman  # start, then revert unless /tmp/scribe-pad-keep appears within 90 s
#   hid-gadget.sh up       # bare setup step, no cleanup on failure
#
# volumd (Amazon's USB manager) only leaves the port alone while its useUsbForNetwork
# is 1 (Jobman sets it for USB networking), so tablet mode sets it too and restores it.
#
# Run detached (setsid nohup … &): switching drops any SSH-over-USB session.
#
# Everything lives in /var/local/scribe-pad (ext3), not on /mnt/us: that is a FUSE
# filesystem volumd locks around USB changes, and a write or page fault blocked on
# it wedged scribe-hid right after a switch.
G=/sys/kernel/config/usb_gadget/scribepad
FFS=/dev/usb-ffs/hid
DIR=/var/local/scribe-pad
LOG=$DIR/hid-gadget.log
KINDLE_IP=192.168.15.244
DEV_MAC=ee:19:00:00:00:00
HOST_MAC=ee:49:00:00:00:00
HID_ARGS=${HID_ARGS:-}
MTP_G=/sys/kernel/config/usb_gadget/mtpgadget
PREV_FILE=/tmp/scribe-pad-prev # usbnet | mtp: who had the port before tablet mode

log() { echo "$(date +%T) $*" >> "$LOG"; }

udc_state() { cat /sys/class/udc/*/state 2>/dev/null; }

# After a gadget swap the controller (mtu3) sometimes stays silent until a replug.
# Wait for the host to configure us; if it doesn't, re-announce with a soft disconnect.
wait_configured() {
    for try in 1 2 3; do
        for i in $(seq 10); do
            [ "$(udc_state)" = configured ] && { log "$1: udc configured"; return 0; }
            usleep 500000
        done
        log "$1: udc state=$(udc_state), soft reconnect #$try"
        echo disconnect > /sys/class/udc/*/soft_connect
        sleep 1
        echo connect > /sys/class/udc/*/soft_connect
    done
    log "$1: still not configured: $(udc_state)"
    return 1
}

volumd_net() { lipc-get-prop com.lab126.volumd useUsbForNetwork 2>/dev/null; }

# Record who has the port and make volumd/MTP let go of it.
take_port() {
    if lsmod | grep -q '^g_ether ' || [ "$(volumd_net)" = 1 ]; then
        PREV=usbnet
    else
        PREV=mtp
        lipc-set-prop com.lab126.volumd useUsbForNetwork 1 2>>"$LOG"
        for i in $(seq 20); do [ -z "$(cat $MTP_G/UDC 2>/dev/null)" ] && break; usleep 200000; done
        if [ -n "$(cat $MTP_G/UDC 2>/dev/null)" ]; then
            log "take: MTP still bound, unbinding it"
            echo "" > $MTP_G/UDC
        fi
    fi
    echo $PREV > $PREV_FILE
    log "take: port was $PREV (volumd useUsbForNetwork now $(volumd_net))"
    rmmod g_ether 2>/dev/null
    return 0
}

# Hand the port back to whoever had it.
give_back() {
    PREV=$(cat $PREV_FILE 2>/dev/null || echo usbnet)
    log "give back: $PREV"
    if [ "$PREV" = mtp ]; then
        lipc-set-prop com.lab126.volumd useUsbForNetwork 0 2>>"$LOG"
        for i in $(seq 20); do [ -n "$(cat $MTP_G/UDC 2>/dev/null)" ] && break; usleep 200000; done
        if [ -z "$(cat $MTP_G/UDC 2>/dev/null)" ]; then
            log "give back: volumd didn't rebind MTP, running mtp.sh udc enable"
            /usr/bin/mtp.sh udc enable 2>>"$LOG"
        fi
        log "give back: MTP udc=$(cat $MTP_G/UDC 2>/dev/null) state=$(udc_state)"
    else
        modprobe g_ether dev_addr=$DEV_MAC host_addr=$HOST_MAC 2>>"$LOG" || log "give back: modprobe g_ether failed"
        wait_configured down
        ifconfig usb0 $KINDLE_IP netmask 255.255.255.0 up 2>>"$LOG" || log "give back: ifconfig usb0 failed"
        start_ssh
    fi
    rm -f $PREV_FILE
}

up() {
    UDC=$(ls /sys/class/udc | head -1)
    take_port
    log "up: udc=$UDC, previous owner $PREV"
    mkdir -p "$G" || return 1
    echo 0x1949 > "$G/idVendor"
    echo 0x5c20 > "$G/idProduct"
    echo 0x0200 > "$G/bcdUSB"
    echo 0x0100 > "$G/bcdDevice"
    mkdir -p "$G/strings/0x409"
    echo "scribe-pad" > "$G/strings/0x409/manufacturer"
    echo "Kindle Scribe Pad" > "$G/strings/0x409/product"
    echo "scribepad0" > "$G/strings/0x409/serialnumber"
    mkdir -p "$G/configs/c.1/strings/0x409"
    echo "pen" > "$G/configs/c.1/strings/0x409/configuration"
    echo 500 > "$G/configs/c.1/MaxPower"

    NET=
    if [ "$PREV" = usbnet ]; then # keep Jobman's USB networking (and SSH) alongside
        if mkdir "$G/functions/ecm.usb0" 2>>"$LOG"; then NET=ecm.usb0
        elif mkdir "$G/functions/rndis.usb0" 2>>"$LOG"; then NET=rndis.usb0
        else log "no ecm/rndis function"; return 1; fi
        echo $DEV_MAC > "$G/functions/$NET/dev_addr"
        echo $HOST_MAC > "$G/functions/$NET/host_addr"
    fi

    mkdir "$G/functions/ffs.hid" || return 1
    mkdir -p $FFS
    mount -t functionfs hid $FFS || { log "functionfs mount failed"; return 1; }
    rm -f /tmp/scribe-hid-ready
    $DIR/scribe-hid $HID_ARGS -ready /tmp/scribe-hid-ready >> "$LOG" 2>&1 &
    echo $! > /tmp/scribe-hid.pid
    for i in $(seq 50); do [ -e /tmp/scribe-hid-ready ] && break; usleep 100000; done
    [ -e /tmp/scribe-hid-ready ] || { log "scribe-hid not ready"; return 1; }

    [ -n "$NET" ] && { ln -s "$G/functions/$NET" "$G/configs/c.1/" || return 1; }
    ln -s "$G/functions/ffs.hid" "$G/configs/c.1/" || return 1
    echo "$UDC" > "$G/UDC" || { log "binding $UDC failed"; return 1; }
    wait_configured up
    if [ -n "$NET" ]; then
        IF=$(cat "$G/functions/$NET/ifname")
        ifconfig "$IF" $KINDLE_IP netmask 255.255.255.0 up
        log "up: bound, net=$NET ifname=$IF"
        start_ssh
    else
        log "up: bound (tablet only, no USB networking)"
    fi
}

# Jobman's dropbear binds to usb0 (-lusb0). After a gadget swap its listener still
# shows in netstat but is tied to the vanished interface, and every session over the
# old link is dead anyway: replace it with a fresh one started the way Jobman does.
start_ssh() {
    J=/mnt/us/jobman
    killall dropbearmulti 2>/dev/null
    usleep 300000
    $J/bin/dropbearmulti dropbear -R -H/mnt/us -p22 -lusb0 -Ykindle 2>/dev/null \
        && log "ssh: restarted dropbear on usb0:22" || log "ssh: dropbear failed"
}

down() {
    log "down"
    [ -d "$G" ] && echo "" > "$G/UDC" 2>/dev/null
    PID=$(cat /tmp/scribe-hid.pid 2>/dev/null)
    if [ -n "$PID" ]; then
        kill $PID 2>/dev/null
        for i in $(seq 10); do kill -0 $PID 2>/dev/null || break; usleep 200000; done
        kill -0 $PID 2>/dev/null && { log "down: scribe-hid ignored SIGTERM, killing"; kill -9 $PID; usleep 300000; }
    fi
    rm -f "$G/configs/c.1/ecm.usb0" "$G/configs/c.1/rndis.usb0" "$G/configs/c.1/ffs.hid"
    rmdir "$G/configs/c.1/strings/0x409" "$G/configs/c.1" 2>/dev/null
    umount $FFS 2>/dev/null
    rmdir "$G/functions/ffs.hid" "$G/functions/ecm.usb0" "$G/functions/rndis.usb0" 2>/dev/null
    rmdir "$G/strings/0x409" "$G" 2>/dev/null
    give_back
}

start() {
    [ -d "$G" ] && down
    if ! up; then log "up failed, reverting"; down; return 1; fi
}

deadman() {
    rm -f /tmp/scribe-pad-keep
    start || return
    for i in $(seq 90); do
        [ -e /tmp/scribe-pad-keep ] && { log "keep received"; return; }
        sleep 1
    done
    log "no keep within 90 s, reverting"
    down
}

case "$1" in
    up) up ;;
    start) start ;;
    down) down ;;
    deadman) deadman ;;
    *) echo "usage: $0 start|down|deadman|up" >&2; exit 2 ;;
esac
