#!/usr/bin/env bash
# Usage: delivery_version.sh <logos_delivery package dir>
# Prints the version logos-delivery's own flake builds with, v<version>-g<revision>,
# or n/a, its own default, when the package doesn't record both.
set -uo pipefail

dir="$1"
version=$(sed -n -E 's/^version *= *"([^"]+)".*/\1/p' "$dir/logos_delivery.nimble" 2>/dev/null | head -n 1)
revision=$(sed -n -E 's/.*"vcsRevision": *"([0-9a-f]{6}).*/\1/p' "$dir/nimblemeta.json" 2>/dev/null | head -n 1)
if [ -z "$version" ] || [ -z "$revision" ]; then
  echo "delivery_version.sh: no version or revision in $dir, using n/a" >&2
  echo "n/a"
  exit 0
fi
echo "v$version-g$revision"
