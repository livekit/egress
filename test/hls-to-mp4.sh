#!/bin/sh
set -eu

helper=$(CDPATH= cd -- "$(dirname -- "$0")/../scripts" && pwd)/hls-to-mp4.sh
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd -- "$work"

# Egress writes room names verbatim, including a colon in the first path component.
room='Engineering: Weekly'
for format in mpegts fmp4; do
    mkdir "$format"
    ffmpeg -nostdin -loglevel error -f lavfi -i 'testsrc2=size=128x96:rate=10' \
        -frames:v 20 -c:v libx264 -g 10 -f hls -hls_time 1 -hls_playlist_type event \
        -hls_segment_type "$format" -hls_fmp4_init_filename "${room}_init.mp4" \
        "$format/$room.m3u8"
    cp "$format/$room.m3u8" original.m3u8
    "$helper" "$format/$room.m3u8" "$format.mp4"
    cmp original.m3u8 "$format/$room.m3u8"
    frames=$(ffprobe -v error -select_streams v:0 -count_frames \
        -show_entries stream=nb_read_frames -of csv=p=0 "$format.mp4")
    if [ "$frames" != 20 ]; then
        echo "Expected 20 frames in $format.mp4, got $frames" >&2
        exit 1
    fi
done
