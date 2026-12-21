#!/usr/bin/env bash
# Owner-run verification only. Use an isolated trusted keyring and a pinned public key.
set -euo pipefail
if (( $# != 7 )); then
  echo 'usage: release-evidence.sh TAG COMMIT IMAGE@sha256:DIGEST OWNER/REPO PUBLIC_KEY TAG_SIGNER_FINGERPRINT WORKFLOW_FILE' >&2
  exit 2
fi
tag=$1 commit=$2 image=$3 repo=$4 key=$5 signer=$6 workflow=$7
[[ $workflow =~ ^[a-zA-Z0-9_-]+[.]ya?ml$ ]] || exit 2
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9.-]+)?$ ]] || exit 2
[[ $commit =~ ^[0-9a-f]{40}$ ]] || exit 2
[[ $image =~ ^[a-z0-9][a-z0-9.-]*(:[0-9]+)?/[a-z0-9][a-z0-9._/-]*@sha256:[a-f0-9]{64}$ ]] || exit 2
[[ $repo =~ ^[A-Za-z0-9][A-Za-z0-9.-]*/[A-Za-z0-9._-]+$ && -f $key ]] || exit 2
[[ $signer =~ ^([A-F0-9]{40}|[A-F0-9]{64})$ ]] || exit 2
status=$(git verify-tag --raw "refs/tags/$tag" 2>&1) || exit 1
actual=$(awk '$1 == "[GNUPG:]" && $2 == "VALIDSIG" {print $3}' <<< "$status")
if [[ $actual != "$signer" ]]; then
  echo 'Tag signature does not match the authorized signing fingerprint.' >&2
  exit 1
fi
[[ $(git rev-parse --verify "refs/tags/$tag^{commit}") == "$commit" ]] || exit 1
cosign verify --key "$key" "$image" >/dev/null
for predicate in https://slsa.dev/provenance/v1 https://spdx.dev/Document; do
  gh attestation verify "oci://$image" --repo "$repo" --source-digest "$commit" \
    --signer-workflow "$repo/.github/workflows/$workflow" --source-ref "refs/tags/$tag" --deny-self-hosted-runners --predicate-type "$predicate"
done
trivy image --image-src remote --scanners vuln --severity HIGH,CRITICAL --exit-code 1 "$image"
