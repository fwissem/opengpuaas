# Contributing to OpenGPUaaS

On the **Security** tab, choose **Report a vulnerability** to report a problem privately.
Keep credentials, cluster addresses, customer data and unredacted logs out of public issues and pull requests.

Open a focused pull request against `dev`. Include a failing regression test for a fix,
then run `make fast` and `make verify-after-fast`. Explain any checks you could not run.
Regenerate vendored dependencies when changing Go modules. Pin CI actions to full commit hashes.

## Maintainer review

Treat issue text, patches, generated files and build instructions as untrusted input.
Review the exact commit, including workflow and build changes, before approving external CI.
Use isolated hosted runners with read-only tokens. Never run an untrusted contribution
on a workstation or a cluster with credentials. Never give PR code release credentials.
Recheck every update before admitting a change to the integration queue.

Obtain independent security review for changes to authentication, tenant isolation,
resource allocation, billing, admission, installation, CI or release permissions.
Resolve review threads and check the successful run for the proposed tree.
Only the owner promotes a tested release to `main` and publishes signed artifacts.

## Release evidence

Keep the existing release checks and owner approval. Before distribution, verify
each staged image (including the bundle and catalog) by immutable digest.
Use the approved commit from the release gate and an independently trusted
image verification key. Obtain the uppercase OpenPGP signing key fingerprint
(including the specific signing subkey when applicable) from a trusted source
independent of the tag. Run in a clean checkout with only authorized tag signers trusted.

```sh
bash hack/release-evidence.sh "$TAG" "$TAG_COMMIT" "$IMAGE_BY_DIGEST" "$REPOSITORY" "$PUBLIC_KEY" "$TAG_SIGNER_FINGERPRINT" "$WORKFLOW_FILE"
```

Set `WORKFLOW_FILE` to the approved release workflow filename. Both attestations
must be issued by that workflow. The check requires a signed annotated tag, a matching image signature, hosted
build provenance and an SPDX SBOM attestation for the same tag, commit and
digest. The final scan rejects high and critical vulnerabilities. Install
Git, Cosign, gh and Trivy from verified distributions. Authenticate for
read access to the staged image and attestations. Missing evidence fails
the check. The command creates no tags, signatures or releases.

Keep signing and attestation generation in a separately reviewed release
process with owner approval. Do not grant publication or identity-token
permissions to pull requests. Exercise the local failure cases with
`bash hack/release-evidence-test.sh`.
