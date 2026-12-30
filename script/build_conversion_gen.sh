#!/usr/bin/env bash
# Build conversion-gen (k8s.io/code-generator) with function names that fit
# Tinkerbell's API packages.
#
# conversion-gen names a conversion function after the last element of the
# import paths of the two types it converts. In Kubernetes that element is the
# API version (.../apps/v1), which gives Convert_v1_X_To_v2_X. Tinkerbell's API
# packages end in the API group instead (api/v1alpha1/tinkerbell,
# api/v1alpha2/tinkerbell, api/v1alpha1/bmc, api/v1alpha2/tinkerbell/bmc), so
# both directions of a conversion would be named
# Convert_tinkerbell_X_To_tinkerbell_X and the generated code would not
# compile. The tool has no flag for the names: they come from one function in
# its sources. This script builds the tool from a copy of those sources in
# which that function leaves the group names out, so the element used is the
# version: Convert_v1alpha1_X_To_v1alpha2_X.
#
# Usage:
#   build_conversion_gen.sh VERSION OUT
#
# Arguments:
#   VERSION  Version of the k8s.io/code-generator module (e.g. v0.36.7).
#   OUT      Path of the binary to write.

set -euo pipefail

if [[ $# -ne 2 ]]; then
	echo "usage: $0 VERSION OUT" >&2
	exit 2
fi

VERSION=$1
OUT=$2

# The path elements conversion-gen must not name functions after.
IGNORED='"tinkerbell": true, "bmc": true'

mkdir -p "$(dirname "$OUT")"
OUT_DIR=$(cd "$(dirname "$OUT")" && pwd)
OUT_FILE="$OUT_DIR/$(basename "$OUT")"

# A scratch directory outside the repository: the sources are a Go module of
# their own, and nothing of them should be picked up by the repo's tools.
WORK=$(mktemp -d)
trap 'rm -rf "$WORK"' EXIT

# The tool is a module of its own, whatever workspace the caller is in.
export GOWORK=off

(cd "$WORK" && go mod download "k8s.io/code-generator@$VERSION")
# The module cache is read-only, so the sources are patched in a copy.
cp -r "$(go env GOMODCACHE)/k8s.io/code-generator@$VERSION" "$WORK/src"
chmod -R u+w "$WORK/src"

NAMER="$WORK/src/cmd/conversion-gen/generators/conversion.go"
sed "s/PrependPackageNames: 1,/PrependPackageNames: 1, IgnoreWords: map[string]bool{$IGNORED},/" "$NAMER" >"$NAMER.patched"
# Fail when the sources changed and the line is no longer there, rather than
# build a tool that generates other names.
if [[ $(grep -c "IgnoreWords: map\[string\]bool{$IGNORED}" "$NAMER.patched") -ne 1 ]]; then
	echo "$0: the function names of conversion-gen $VERSION are not where this script changes them (conversionNamer in cmd/conversion-gen/generators/conversion.go)" >&2
	exit 1
fi
mv "$NAMER.patched" "$NAMER"

(cd "$WORK/src" && go build -o "$OUT_FILE" ./cmd/conversion-gen)
