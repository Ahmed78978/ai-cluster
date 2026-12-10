# Public release and signing process

Publish the versioned source, workflow and generic release artifacts from the project's GitHub repository. Identify the Windows artifacts as unsigned until the signing route for those artifacts has been approved and their signatures verified. A privately signed build is intended for machines that trust that private signer.

## SignPath Foundation application

The Foundation evaluates already-released, documented and actively maintained open-source projects. It also evaluates the reputation of projects that distribute executable programs. A public repository and successful build provide evidence for the application. Foundation acceptance is a separate decision. [SignPath Foundation terms](https://signpath.org/terms.html)

1. Link to public releases, installation and removal instructions, the [Code signing policy](code-signing-policy.md), and the [privacy disclosures](privacy.md) from the project home and release pages. Identify maintainers and signing approvers using their public project roles.
2. Prepare the repository and release URLs, an example tagged build run, the build and packaging instructions, and the public artifact list with dependency licenses. Describe the Windows boot service, optional LAN firewall rule and operator-selected relay.
3. Apply through the [SignPath Foundation application](https://signpath.org/apply). Use the Foundation's project settings and release approval process after acceptance.

## GitHub Actions provenance

1. Build the reviewed tag on a GitHub-hosted runner. Record the commit, workflow run and release version. Use locked Go dependencies and the [pinned runtime archive digests](../packaging/runtime-assets.tsv) for any upstream binaries included in the package.
2. Upload the unsigned input with `actions/upload-artifact` v4 or later and pass its output artifact ID to `signpath/github-action-submit-signing-request`. Configure origin verification for this repository and use a protected, submit-only CI API token. The SignPath artifact configuration must match the archive shape received from GitHub. GitHub normally wraps uploaded files in a ZIP, even when a file inside is itself an archive.
3. Restrict signing to the planned AI Cluster executables, scripts and installer outputs. Set the same product version and the `AI Cluster` product name on signed executables and enforce those attributes in the artifact configuration. Treat the release workflow and packaging scripts as part of the reviewed source.
4. Have a designated approver review and approve each request in SignPath. Allow enough time for manual approval. Keep workflow artifacts and SignPath output associated with the same release tag.
5. When signing changes the bytes of an embedded executable, calculate `aicluster-release.json` from the signed executable. Build the final package around those exact bytes. If it has an outer Windows setup executable, sign that executable after embedding the final payload. Calculate published file checksums after all signing and packaging are complete.
6. Verify the final Windows Authenticode signatures, publisher and version on a fresh Windows installation with ordinary system trust. Test installation and removal, and validate the updater manifest against the exact binary in each release archive. Publish the final checksums and release provenance with the downloads.

See the [SignPath GitHub Actions integration](https://docs.signpath.io/trusted-build-systems/github) and [SignPath origin verification documentation](https://docs.signpath.io/origin-verification/).

After approval, configure the repository's signing environment for the [Windows signing workflow](../.github/workflows/sign-windows.yml). Set the SignPath organization, project, policy and two artifact configuration variables shown in that workflow. Store the submit-only token as its environment secret. The worker configuration signs aicluster.exe inside the GitHub artifact ZIP. The Setup configuration signs AIClusterSetup.exe inside its artifact ZIP. Dispatch the workflow on a vMAJOR.MINOR.PATCH tag. The workflow verifies the signed worker before building Setup and verifies the signed Setup before saving the release files.

## Third-party files and enrollment boundary

- Include the [third-party notices](../third-party) for the dependencies present in the release. AI Cluster's Go dependency `github.com/hashicorp/yamux` v0.1.2 is covered by MPL 2.0. Executable recipients can obtain the [corresponding yamux v0.1.2 source](https://github.com/hashicorp/yamux/tree/v0.1.2) or [Go module source archive](https://proxy.golang.org/github.com/hashicorp/yamux/@v/v0.1.2.zip). If builds change these covered files, make the matching modified source available to recipients as required by [MPL 2.0 section 3.2](https://www.mozilla.org/en-US/MPL/2.0/).
- Carry the MIT license and notices for the pinned [llama.cpp release](https://github.com/ggml-org/llama.cpp/releases/tag/b13132) and the notices for any other shipped runtime components. Inspect the actual package contents, including auxiliary DLLs. An upstream asset can include components with terms different from the main source project. Optional proprietary runtimes, such as NVIDIA CUDA redistribution DLLs, belong outside the Foundation-signed artifact unless the Foundation confirms the applicable terms allow them. Leave upstream binaries untouched by the AI Cluster signing step.
- The [public Windows setup](../packaging/windows-setup/PublicWorkerSetup.cs) is a generic executable. It verifies the Authenticode signatures of Setup and the embedded worker. The operator provides a short-lived invitation to the running Setup separately. The HTTPS relay and controller must support the remote enrollment command from this release.
- Keep controller private keys, worker pairing files, enrollment invitations, relay credentials, download credentials, signing keys and CI tokens out of Git, CI artifacts, release downloads and support uploads. Exclude generated user configuration, models and logs from public artifacts. A signing workflow builds public source and generic configuration without receiving cluster enrollment authority.

## Chrome download review

Publish the generic installer at a stable HTTPS URL without a login or download password, with the signed file's SHA-256 and version on the release page. Explain the installer and its system changes before download. [Google's unwanted software policy](https://www.google.com/about/unwanted-software-policy.html)

Chrome may flag unfamiliar downloads while Safe Browsing evaluates them. If a project-controlled, verified website's Search Console **Security Issues** report lists **Uncommon downloads** or a relevant safety issue, confirm that the download and site follow Google's guidelines, resolve any issues shown, and use **Request Review** from that report. A GitHub release can serve as the public distribution URL. Search Console review requires control of the property that Google identifies. Review materials may use the generic public artifact and its provenance. Keep privately provisioned installers out of those materials. [Chrome download warnings](https://support.google.com/chrome/answer/6261569?hl=en) · [Search Console security issues](https://support.google.com/webmasters/answer/9044101?hl=en)

Windows SmartScreen evaluates download reputation independently, including the signatures of new releases. Windows still requests administrator approval to install the worker service. [Microsoft SmartScreen reputation](https://learn.microsoft.com/en-us/windows/apps/package-and-deploy/smartscreen-reputation)
