#!/bin/sh
# Switch the Kindle's USB port between Jobman's plain USB networking (g_ether) and a
# composite configfs gadget: USB networking (ECM, same MACs/IP) + HID pen tablet.
#
#   hid-gadget.sh up       # composite gadget, scribe-hid serving the pen
#   hid-gadget.sh down     # back to g_ether, exactly as Jobman/usbnet set it up
#   hid-gadget.sh deadman  # up, then revert unless /tmp/scribe-pad-keep appears within 90 s
#
# Run detached (setsid nohup … &): unloading g_ether drops the SSH-over-USB session.
G=/sys/kernel/config/usb_gadget/scribepad
FFS=/dev/usb-ffs/hid
DIR=/mnt/us/scribe-pad
LOG=$DIR/hid-gadget.log
KINDLE_IP=192.168.15.244
DEV_MAC=ee:19:00:00:00:00
HOST_MAC=ee:49:00:00:00:00
HID_ARGS=${HID_ARGS:--fake}

log() { echo "$(date +%T) $*" >> "$LOG"; }

up() {
    UDC=$(ls /sys/class/udc | head -1)
    log "up: udc=$UDC, unloading g_ether"
    rmmod g_ether 2>>"$LOG"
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
    echo "pen+net" > "$G/configs/c.1/strings/0x409/configuration"
    echo 500 > "$G/configs/c.1/MaxPower"

    if mkdir "$G/functions/ecm.usb0" 2>>"$LOG"; then NET=ecm.usb0
    elif mkdir "$G/functions/rndis.usb0" 2>>"$LOG"; then NET=rndis.usb0
    else log "no ecm/rndis function"; return 1; fi
    echo $DEV_MAC > "$G/functions/$NET/dev_addr"
    echo $HOST_MAC > "$G/functions/$NET/host_addr"

    mkdir "$G/functions/ffs.hid" || return 1
    mkdir -p $FFS
    mount -t functionfs hid $FFS || { log "functionfs mount failed"; return 1; }
    rm -f /tmp/scribe-hid-ready
    $DIR/scribe-hid $HID_ARGS -ready /tmp/scribe-hid-ready >> "$LOG" 2>&1 &
    echo $! > /tmp/scribe-hid.pid
    for i in $(seq 50); do [ -e /tmp/scribe-hid-ready ] && break; usleep 100000; done
    [ -e /tmp/scribe-hid-ready ] || { log "scribe-hid not ready"; return 1; }

    ln -s "$G/functions/$NET" "$G/configs/c.1/" || return 1
    ln -s "$G/functions/ffs.hid" "$G/configs/c.1/" || return 1
    echo "$UDC" > "$G/UDC" || { log "binding $UDC failed"; return 1; }
    sleep 1
    IF=$(cat "$G/functions/$NET/ifname")
    ifconfig "$IF" $KINDLE_IP netmask 255.255.255.0 up
    log "up: bound, net=$NET ifname=$IF"
}

down() {
    log "down"
    [ -d "$G" ] && echo "" > "$G/UDC" 2>/dev/null
    kill $(cat /tmp/scribe-hid.pid 2>/dev/null) 2>/dev/null
    usleep 300000
    rm -f "$G/configs/c.1/ecm.usb0" "$G/configs/c.1/rndis.usb0" "$G/configs/c.1/ffs.hid"
    rmdir "$G/configs/c.1/strings/0x409" "$G/configs/c.1" 2>/dev/null
    umount $FFS 2>/dev/null
    rmdir "$G/functions/ffs.hid" "$G/functions/ecm.usb0" "$G/functions/rndis.usb0" 2>/dev/null
    rmdir "$G/strings/0x409" "$G" 2>/dev/null
    modprobe g_ether dev_addr=$DEV_MAC host_addr=$HOST_MAC 2>>"$LOG"
    sleep 1
    ifconfig usb0 $KINDLE_IP netmask 255.255.255.0 up
    log "down: g_ether restored"
}

deadman() {
    rm -f /tmp/scribe-pad-keep
    if ! up; then log "up failed, reverting"; down; return; fi
    for i in $(seq 90); do
        [ -e /tmp/scribe-pad-keep ] && { log "keep received"; return; }
        sleep 1
    done
    log "no keep within 90 s, reverting"
    down
}

case "$1" in
    up) up ;;
    down) down ;;
    deadman) deadman ;;
    *) echo "usage: $0 up|down|deadman" >&2; exit 2 ;;
esac
