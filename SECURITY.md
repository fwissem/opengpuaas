# Security policy

## Supported versions

| Version | Security fixes |
|---|---|
| 0.2.x | Yes |
| Older than 0.2 | No |
| `dev` branch | Fixed before the next release, not as a separate patch |

## Reporting a vulnerability

Please do not open a public issue, pull request or discussion for a security problem.

Report it privately instead:

1. Preferred: use GitHub's **Report a vulnerability** button on the **Security** tab of this repository.
2. If that is not possible, send an email to **support@opengpuaas.io** with "SECURITY" at the start of the subject.

Please include:

- the version or commit you tested;
- what an attacker can do, and what they need first (for example a user account in a team namespace, or cluster administrator rights);
- the steps to reproduce it, on a test cluster;
- any logs or output, with tokens, passwords and cluster addresses removed.

## What happens next

- We confirm that we received the report within 5 working days.
- We tell you whether we can reproduce it, and what we plan to do, within 15 working days.
- We fix confirmed problems in a supported version, then publish a GitHub security advisory that describes the problem and the fixed version. We credit you there, unless you ask us not to.
- Please keep the problem private until the advisory is published, or for 90 days after your report if no fix is ready by then.

## Scope

In scope: the operator and controller, the web portal, the admission policies, the CRDs, the install and upgrade manifests and scripts in this repository, and the container image built from it.

Out of scope: OpenShift, Kubernetes, the NVIDIA GPU Operator and DRA driver, and other third-party components. Please report problems in those to their own projects. The [architecture guide](docs/architecture.md) (section 9) describes the security model.

## Testing

Test only on clusters you own or are allowed to test. Do not run denial-of-service tests, and do not access or change other people's data.
