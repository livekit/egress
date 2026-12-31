#!/bin/sh
set -eu

if [ "$#" -ne 2 ]; then
    echo "Usage: $0 <recording.m3u8> <output.mp4>" >&2
    exit 2
fi

playlist=$1
output=$2
if [ -e "$output" ]; then
    echo "Output already exists: $output" >&2
    exit 1
fi

# FFmpeg may skip a missing segment and still report success.
directory=$(dirname -- "$playlist")
cr=$(printf '\r')
full_playlist=false
finished=false
while IFS= read -r line || [ -n "$line" ]; do
    entry=${line%"$cr"}
    case "$entry" in
        '#EXT-X-PLAYLIST-TYPE:EVENT'|'#EXT-X-PLAYLIST-TYPE:VOD') full_playlist=true ;;
        '#EXT-X-ENDLIST') finished=true ;;
        ''|'#'*) ;;
        *)
            if [ ! -s "$directory/$entry" ]; then
                echo "Missing or empty segment: $directory/$entry" >&2
                exit 1
            fi
            ;;
    esac
done < "$playlist"
if [ "$full_playlist" != true ] || [ "$finished" != true ]; then
    echo "Use the completed recording playlist (playlist_name)." >&2
    exit 1
fi

# Publish the output only after FFmpeg finishes successfully.
temp_dir=$(mktemp -d -- "$(dirname -- "$output")/.hls-to-mp4.XXXXXX")
trap 'rm -f -- "$temp_dir/recording.mp4"; rmdir -- "$temp_dir"' EXIT
trap 'exit 1' HUP INT TERM
ffmpeg -nostdin -hide_banner -loglevel error -n -i "file:$playlist" -c copy "file:$temp_dir/recording.mp4"
mv -n -- "$temp_dir/recording.mp4" "$output"
if [ -e "$temp_dir/recording.mp4" ]; then
    echo "Output already exists: $output" >&2
    exit 1
fi
