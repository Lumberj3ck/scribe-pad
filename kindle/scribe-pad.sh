#!/bin/sh
# Name: Scribe Pad
# Author: scribe-pad
# Tap this book on the Kindle to start / stop the scribe-pad daemon.
DIR=/mnt/us/scribe-pad
if pidof scribe-padd >/dev/null; then
    kill $(pidof scribe-padd)
    echo "Scribe Pad stopped"
else
    nohup "$DIR/scribe-padd" >"$DIR/log.txt" 2>&1 &
    echo "Scribe Pad started (port 8234)"
fi
sleep 2
