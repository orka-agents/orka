#!/bin/bash
set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
out="${1:?usage: build.sh <output directory>}"
source="$here/calm-sea.png"
work="$(mktemp -d)"
trap 'rm -rf -- "${work:?}"' EXIT

ff=(ffmpeg -hide_banner -loglevel error -y)
erase="between(X,345,525)*between(Y,32,106)*min(1,(X-345)/14)*min(1,(525-X)/14)*min(1,(106-Y)/10)"

"${ff[@]}" -i "$source" -vf "format=gray,negate,crop=864:230:80:420,geq=lum='p(X,Y)*(1-$erase)'" -frames:v 1 "$work/m-sea.png"
"${ff[@]}" -i "$source" -vf "format=gray,negate,crop=864:230:80:420,geq=lum='p(X,Y)*(1-$erase)+p(X+200,Y)*($erase)'" -frames:v 1 "$work/m-empty.png"
"${ff[@]}" -i "$source" -vf "format=gray,negate,crop=180:74:425:452,geq=lum='p(X,Y)*min(1,X/14)*min(1,(180-X)/14)*min(1,(74-Y)/10)'" -frames:v 1 "$work/m-fin.png"

for mask in m-sea m-empty m-fin; do
  "${ff[@]}" -i "$work/$mask.png" -c:v libwebp -quality 82 "$work/$mask.webp"
done

python3 -I "$here/botart.py" "$work" "$out"
