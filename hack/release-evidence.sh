#!/usr/bin/env bash
# Owner-run verification only. Use an isolated trusted keyring and a pinned public key.
set -euo pipefail
if (( $# != 5 )); then
  echo 'usage: release-evidence.sh TAG COMMIT IMAGE@sha256:DIGEST OWNER/REPO PUBLIC_KEY' >&2
  exit 2
fi
tag=$1 commit=$2 image=$3 repo=$4 key=$5
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9.-]+)?$ ]] || exit 2
[[ $commit =~ ^[0-9a-f]{40}$ ]] || exit 2
[[ $image =~ ^[a-z0-9][a-z0-9.-]*(:[0-9]+)?/[a-z0-9][a-z0-9._/-]*@sha256:[a-f0-9]{64}$ ]] || exit 2
[[ $repo =~ ^[A-Za-z0-9][A-Za-z0-9.-]*/[A-Za-z0-9._-]+$ && -f $key ]] || exit 2
git verify-tag "refs/tags/$tag"
[[ $(git rev-parse --verify "refs/tags/$tag^{commit}") == "$commit" ]] || exit 1
cosign verify --key "$key" "$image" >/dev/null
for predicate in https://slsa.dev/provenance/v1 https://spdx.dev/Document; do
  gh attestation verify "oci://$image" --repo "$repo" --source-digest "$commit" \
    --source-ref "refs/tags/$tag" --deny-self-hosted-runners --predicate-type "$predicate"
done
trivy image --image-src remote --scanners vuln --severity HIGH,CRITICAL --exit-code 1 "$image"
