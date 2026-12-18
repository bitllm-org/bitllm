#!/bin/sh
# Renders the README images from the HTML in this folder, light and dark, at 2x.
# Needs Chromium, ImageMagick, and poppins-600.woff2 from bitllm-org/landing-page
# (public/fonts/) copied next to this script. Run from anywhere.
set -eu
src=$(cd "$(dirname "$0")" && pwd)
out=$src/..
[ -f "$src/poppins-600.woff2" ] || { echo "copy poppins-600.woff2 from landing-page/public/fonts here first" >&2; exit 1; }
shot() { # file size output
  chromium --headless=new --disable-gpu --hide-scrollbars --force-device-scale-factor=2 \
    --default-background-color=00000000 --window-size="$2" --virtual-time-budget=3000 \
    --screenshot="$3" "file://$src/$1" 2>/dev/null
  magick "$3" -strip -define png:compression-level=9 "$3"
}
shot banner.html 1280,400 "$out/banner-light.png"
shot 'banner.html#dark' 1280,400 "$out/banner-dark.png"
shot flow.html 1280,446 "$out/flow-light.png"
shot 'flow.html#dark' 1280,446 "$out/flow-dark.png"
