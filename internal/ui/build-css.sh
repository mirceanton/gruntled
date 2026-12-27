#!/usr/bin/env bash
# Builds assets/gruntled.css with Tailwind's standalone program, which it downloads and checks first. Run it after
# changing the templates, css/ or the classes in assets/app.js, and commit the result. Tailwind only looks for classes in
# those, so Go code may only use classes that css/app.css defines itself, such as the tones. It needs no Node.
# Usage: internal/ui/build-css.sh [--check]. With --check, it changes nothing and fails if the committed file is outdated.
set -euo pipefail

# To update Tailwind, take the checksums from sha256sums.txt of the new release.
version=v4.3.5
case "$(uname -s)-$(uname -m)" in
  Linux-x86_64) build=linux-x64 checksum=e47695cee3f0d90623a91f3939b08bdee610eb5ad99340adff9d4145b284d6cc ;;
  Linux-aarch64 | Linux-arm64) build=linux-arm64 checksum=ffcd0d21dbd7c605dc12743ff0c0b47debc963c86b399674084c1c8f2c96ecad ;;
  Darwin-x86_64) build=macos-x64 checksum=a63702686a3ed048b3135d84a73be49ea9d47f880c9b20e54b3ef60934ad8cdf ;;
  Darwin-arm64) build=macos-arm64 checksum=f3f4f5d1727e2b693b8f1c9a1492b5dd87008c86ea286bee1589cb458e6235fc ;;
  *)
    echo "there is no Tailwind program for $(uname -s) on $(uname -m)" >&2
    exit 1
    ;;
esac

here=$(cd "$(dirname "$0")" && pwd)
temporary=$(mktemp -d)
trap 'rm -rf "$temporary"' EXIT

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1"; else shasum -a 256 "$1"; fi | cut -d ' ' -f 1
}

# The program is about 100 MB, so it is kept. It is checked every time, because anything could have changed it since.
cache=${XDG_CACHE_HOME:-$HOME/.cache}/gruntled
program=$cache/tailwindcss-$version-$build
if [[ ! -e $program ]]; then
  mkdir -p "$cache"
  curl --fail --silent --show-error --location --retry 3 --output "$temporary/tailwindcss" \
    "https://github.com/tailwindlabs/tailwindcss/releases/download/$version/tailwindcss-$build"
  mv "$temporary/tailwindcss" "$program"
fi
if [[ $(sha256 "$program") != "$checksum" ]]; then
  rm -f "$program"
  echo "the Tailwind program has the wrong checksum, so it was deleted without running it" >&2
  exit 1
fi
chmod +x "$program"

"$program" --input "$here/css/app.css" --output "$temporary/gruntled.css" --minify
if [[ ${1:-} == --check ]]; then
  if ! cmp "$temporary/gruntled.css" "$here/assets/gruntled.css"; then
    echo "assets/gruntled.css is outdated: run internal/ui/build-css.sh and commit the result" >&2
    exit 1
  fi
else
  cp "$temporary/gruntled.css" "$here/assets/gruntled.css"
fi
