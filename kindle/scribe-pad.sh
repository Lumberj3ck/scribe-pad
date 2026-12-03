#!/bin/sh
# Name: Scribe Pad
# Author: scribe-pad
# Tap this book on the Kindle to switch USB tablet mode on / off.
# On: the PC sees a pen tablet (+ gestures); Jobman's USB networking/SSH, if it was on, keeps working.
# Off: the port goes back to what had it before (file transfer or Jobman's USB networking).
# A reboot also turns it off.
DIR=/var/local/scribe-pad # not /mnt/us: see hid-gadget.sh
msg() { /mnt/us/libkh/bin/fbink -q -m -y -5 "$1" 2>/dev/null || eips 1 1 "$1"; }
if [ -d /sys/kernel/config/usb_gadget/scribepad ]; then
    msg "Scribe Pad: USB tablet OFF"
    setsid sh "$DIR/hid-gadget.sh" down </dev/null >/dev/null 2>&1 &
else
    msg "Scribe Pad: USB tablet ON"
    setsid sh "$DIR/hid-gadget.sh" start </dev/null >/dev/null 2>&1 &
fi
