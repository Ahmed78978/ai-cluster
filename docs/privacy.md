# Privacy and installation disclosures

AI Cluster runs GGUF language models on computers selected by the operator. It uses the system and model data described here to run the cluster. The controller and workers communicate directly on the local network or through a relay the operator configures.

## Data used by the cluster

- A paired controller can request each worker's operating system, CPU usage and logical CPU count, RAM, accelerator details and reported VRAM, and run status. The controller can measure link latency and throughput and use the results to select model placement.
- A local run keeps inference on the controller PC. For whole-model remote inference the selected worker receives the model and prompt and returns generated output. In split inference the controller sends model tensors and computation data to the selected workers. Model files and split data can be cached on worker disks.
- Direct cluster traffic uses authenticated TLS. An optional HTTPS relay forwards authenticated TLS traffic between controller and worker. The relay and its hosting or proxy provider can observe connection metadata, such as addresses, timing and traffic volume. The relay also handles routing identifiers and the relay access token. Select a relay you trust and keep its credentials private.
- The controller and paired worker retain identity material and cluster configuration on their respective disks. A worker's private pairing file is intended for that worker only. Transfer enrollment invitations and pairing files privately.

AI Cluster does not send inference content or hardware statistics to a project analytics service. The operator chooses the machines and relay that process cluster traffic. A relay-enabled worker retries its relay connection while the service is running. See the [setup and worker administration documentation](../README.md).

## Downloads and prerequisites

Online packages fetch the selected, pinned llama.cpp engine through GitHub. Windows setup can fetch the Microsoft Visual C++ Redistributable when required. The optional Linux dependency installation contacts the distribution's configured package repositories. These providers can see ordinary download metadata, such as IP address and requested file, under their own privacy terms. See [GitHub's privacy statement](https://docs.github.com/en/site-policy/privacy-policies/github-general-privacy-statement) and the [Microsoft privacy statement](https://privacy.microsoft.com/en-us/privacystatement).

## What worker installation changes

Windows installation requires administrator consent and registers `AIClusterWorker` as an automatic service running under LocalService. Linux installation requires root and enables `aicluster-worker` as a systemd service under a dedicated local account. Both can start before desktop sign-in. They write program files, protected configuration and local worker logs. Windows direct-LAN setup can add a narrowly scoped inbound firewall rule if selected. The installer tells the user about the service and applicable installation choices.

Use the Windows Services console or Linux `systemctl` to inspect or stop the worker. Public Windows Setup registers removal under **Settings → Apps → Installed apps**. Script installations include [Windows](../packaging/uninstall-worker.ps1) and [Linux](../packaging/uninstall-worker.sh) uninstallers. They remove the service, program files and the installed pairing configuration. The Windows script uninstaller also removes the worker's firewall rule. Cached model data is retained in `%ProgramData%\AIClusterWorker\data` on Windows or `/var/lib/aicluster` on Linux.

For a managed worker, the paired controller can send a release that its operator selects. The worker checks the controller's approval and the binary before replacing its worker application and restarting. This uses the cluster's authenticated connection.
