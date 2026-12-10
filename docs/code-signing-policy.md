# Code signing policy

AI Cluster publishes source and identifies the signing status of each Windows download in its release notes. A release may name SignPath Foundation as its publisher only after the Foundation accepts the project and the release has a verified signature under that certificate. Private cluster installers use their own trust and enrollment arrangements.

## Build and approval

- Release builds originate from tagged source in the project repository. Build instructions, package inputs, pinned upstream versions and the release workflow are available with that source.
- The SignPath Foundation process uses GitHub-hosted runners, GitHub Actions artifacts and SignPath origin verification. A designated approver reviews each release signing request against its tag, build run and artifact. Acceptance into the program and manual approval of each signing request are separate decisions.
- Signing covers AI Cluster binaries and installer code built from this repository. Bundled upstream open-source files keep their original signatures and license notices. Signed AI Cluster executables carry a consistent product name and version.
- Final release notes identify the tag, signing status and SHA-256 digests of the published files. Files with a verified Foundation signature identify `SignPath Foundation` as the Windows publisher.

## Team roles

| Role | Responsibility |
| --- | --- |
| Authors | [Ahmed78978](https://github.com/Ahmed78978), the repository owner. |
| Reviewers | [Ahmed78978](https://github.com/Ahmed78978) reviews proposed changes. |
| Approvers | Designated during SignPath onboarding and listed here before the first signed release. |

Before using Foundation signing, the project publishes the members or public repository groups assigned to each role. Team members use multi-factor authentication for repository and SignPath access. The signing workflow receives submission permission through protected CI credentials. The approvers retain the ability to approve signing requests.

Foundation-backed releases carry the following attribution under the [SignPath Foundation terms](https://signpath.org/terms.html).

> Free code signing provided by [SignPath.io](https://signpath.io/), certificate by [SignPath Foundation](https://signpath.org/)

See the [privacy and installation disclosures](privacy.md) and the [release process](release-signing.md).
