#!/usr/bin/env bash
# Exercise the release checks without network access or signing credentials.
set -euo pipefail
cd "$(dirname "$0")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export PATH="$tmp:$PATH" LOG="$tmp/log"
for tool in git gh cosign trivy; do
  cat > "$tmp/$tool" <<'STUB'
#!/usr/bin/env bash
echo "$(basename "$0") $*" >> "$LOG"
if [[ $(basename "$0") == "${FAIL_TOOL:-}" ]]; then exit 1; fi
if [[ $1 == verify-tag ]]; then echo "[GNUPG:] VALIDSIG ${SIGNER:-$PIN} 2026-01-01" >&2; fi
if [[ $1 == rev-parse ]]; then echo "$EXPECTED"; fi
STUB
  chmod +x "$tmp/$tool"
done
export PIN=0123456789ABCDEF0123456789ABCDEF01234567
export EXPECTED=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
image=registry.example.invalid/project/app@sha256:$(printf '%064d' 1)
check() { bash release-evidence.sh "$1" "$2" "$3" example/project "$tmp/public.pem" "$PIN" release.yml; }
touch "$tmp/public.pem"
check v1.2.3 "$EXPECTED" "$image"
grep -q 'git verify-tag' "$LOG"
grep -Fq "cosign verify --key $tmp/public.pem $image" "$LOG"
grep -q 'trivy image .*HIGH,CRITICAL' "$LOG"
grep -q 'gh attestation verify .*--source-digest' "$LOG"
grep -q 'gh attestation verify .*--deny-self-hosted-runners' "$LOG"
grep -Fq -- '--signer-workflow example/project/.github/workflows/release.yml' "$LOG"
grep -q 'https://spdx.dev/Document' "$LOG"
reject() { if "$@" >/dev/null 2>&1; then echo 'unexpected acceptance' >&2; exit 1; fi; }
SIGNER=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA reject check v1.2.3 "$EXPECTED" "$image"
reject check v1.2.3 "$EXPECTED" app:latest
reject check --help "$EXPECTED" "$image"
reject check v1.2.3 bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb "$image"
for tool in git gh cosign trivy; do
  FAIL_TOOL=$tool reject check v1.2.3 "$EXPECTED" "$image"
done
echo 'release evidence tests passed'
