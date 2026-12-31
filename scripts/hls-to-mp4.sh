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

directory=$(dirname -- "$playlist")
output_dir=$(CDPATH= cd -P -- "$(dirname -- "$output")" && pwd -P)
temp_dir=$(mktemp -d -- "$output_dir/.hls-to-mp4.XXXXXX")
trap 'rm -f -- "$temp_dir/playlist.m3u8" "$temp_dir/recording.mp4"; rmdir -- "$temp_dir"' EXIT
trap 'exit 1' HUP INT TERM

# Make local references explicit so names like "Engineering: Weekly" are not read as URLs.
cr=$(printf '\r')
full_playlist=false
finished=false
while IFS= read -r line || [ -n "$line" ]; do
    entry=${line%"$cr"}
    case "$entry" in
        '#EXT-X-PLAYLIST-TYPE:EVENT'|'#EXT-X-PLAYLIST-TYPE:VOD') full_playlist=true ;;
        '#EXT-X-ENDLIST') finished=true ;;
        '#EXT-X-MAP:'*)
            entry=$(printf '%s\n' "$entry" | sed 's|URI="|URI="file:./|')
            ;;
        ''|'#'*) ;;
        *)
            # FFmpeg may skip a missing segment and still report success.
            if [ ! -s "$directory/$entry" ]; then
                echo "Missing or empty segment: $directory/$entry" >&2
                exit 1
            fi
            entry="file:./$entry"
            ;;
    esac
    printf '%s\n' "$entry"
done < "$playlist" > "$temp_dir/playlist.m3u8"
if [ "$full_playlist" != true ] || [ "$finished" != true ]; then
    echo "Use the completed recording playlist (playlist_name)." >&2
    exit 1
fi

# Resolve the staged playlist's file:./ references from the original directory.
(
    CDPATH= cd -P -- "$directory"
    ffmpeg -nostdin -hide_banner -loglevel error -n -i "$temp_dir/playlist.m3u8" -c copy "$temp_dir/recording.mp4"
)
mv -n -- "$temp_dir/recording.mp4" "$output"
if [ -e "$temp_dir/recording.mp4" ]; then
    echo "Output already exists: $output" >&2
    exit 1
fi
