#!/bin/sh
# Fail unless every Go patch pin agrees (nagus-2vf): the GitHub setup-go
# go-version values, the GitLab lint job's GOTOOLCHAIN, and the digest shared by
# GO_IMAGE and the Dockerfile amd64 stage. Run by the GitLab lint job.
set -eu
cd "$(dirname "$0")/.."

want=$(sed -n 's/^ *GOTOOLCHAIN: "go\(.*\)"$/\1/p' .gitlab-ci.yml)
[ "$(echo "$want" | wc -l)" = 1 ] && [ -n "$want" ] || { echo "no single GOTOOLCHAIN in .gitlab-ci.yml" >&2; exit 1; }

n=0 rc=0
for v in $(sed -n 's/^ *go-version: "\(.*\)"$/\1/p' .github/workflows/*.yml); do
	n=$((n + 1))
	[ "$v" = "$want" ] || { echo "setup-go go-version $v != GitLab GOTOOLCHAIN go$want" >&2; rc=1; }
done
[ "$n" -gt 0 ] || { echo "no setup-go go-version found" >&2; exit 1; }

img=$(sed -n 's/^ *GO_IMAGE: ".*@\(sha256:[0-9a-f]*\)"$/\1/p' .gitlab-ci.yml)
grep -q "@$img AS build-amd64" Dockerfile || { echo "Dockerfile build-amd64 digest != GO_IMAGE $img" >&2; rc=1; }
[ "$rc" = 0 ] && echo "go pin ok: $want ($n setup-go steps)"
exit "$rc"
