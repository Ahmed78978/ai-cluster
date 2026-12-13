# AI Cluster

Run a local GGUF language model on your own PC, send it to a named PC, or split one generation across several PCs. Windows and Linux workers can start when the machine boots. Your controller shows which workers are ready, their available CPU, RAM and VRAM, and which models they have loaded.

[Code signing policy](docs/code-signing-policy.md) · [Privacy and installation disclosures](docs/privacy.md) · [Release signing](docs/release-signing.md)

The source and build workflow are public. Windows Setup can be built as an unsigned executable using the commands below.

Windows Setup installs an automatic `LocalService` service that runs before sign-in. Windows restarts a failed worker after 5 seconds, then 15 seconds, then 30 seconds for subsequent failures. The worker reconnects when its configured relay becomes available. The PC must be powered on, awake and connected for workloads to run.

## Build from source

Install the Go version specified in [go.mod](go.mod). Run these commands from the repository root.

```sh
go test ./...
go build -trimpath .
```

AI Cluster source is available under the [MIT License](LICENSE). Dependencies and separately distributed runtime components retain their [own licenses](third-party/). Recipients of binaries built with the MPL-licensed yamux component can obtain its [corresponding source at v0.1.2](https://github.com/hashicorp/yamux/tree/v0.1.2).

To build the unsigned Windows Setup from source, run the following from an x64 Windows developer PowerShell. This build identifies itself as unsigned and can show Windows or browser warnings. It installs the worker through native Windows APIs with administrator consent.

```powershell
./packaging/windows-setup/Build-WorkerBinary.ps1 -Version 0.1.5 -Output dist/aicluster.exe
./packaging/windows-setup/Build-PublicWorkerSetup.ps1 -Version 0.1.5 -Worker dist/aicluster.exe -Output dist/AIClusterSetup.exe -Unsigned
```

## One Windows installer for remote workers

The public Windows Setup uses a short-lived invitation to pair through a configured HTTPS relay. The same Setup EXE can install any worker. Setup displays the computer name and asks for administrator consent to install the automatic AI Cluster Worker service.

1. On the worker PC, open Setup and read the computer name it displays.
2. On the controller, open an invitation for that name. Use a relay built from the same version of AI Cluster. Keep the invitation command running until setup completes.

```powershell
aicluster enroll-remote --worker PC-NAME --invite .\pc-invite.json
```

3. Open the invitation file in another window and transfer its contents privately to the worker operator. Paste the invitation into Setup and select **Install**. Setup pairs over the relay and retrieves the pinned runtime it needs.
4. Run `aicluster status --details` on the controller to see the worker.

To remove the worker on Windows, select **AI Cluster Worker** under **Settings → Apps → Installed apps**. Cached models stay on the worker.

For a controller hosted on Windows through the Cloudflare relay supervisor, `packaging/cloudflare-relay/install-controller-task.ps1` registers a separate boot task under `LocalService`. It copies the existing relay credentials into protected machine storage and uses the installed Python interpreter. Start the task after transferring the running relay to it. This lets the relay start before the controller operator signs in.

## Requirements

- Windows 11 x64 or Linux x64 with systemd and glibc 2.34 or newer, such as Ubuntu 22.04 or Debian 12.
- A compatible Vulkan GPU driver for GPU inference. The archives include a pinned llama.cpp Vulkan runtime. The optional runtime installer can retrieve verified CPU and NVIDIA CUDA 12 builds.
- A single-file GGUF model. A small instruct model is the easiest first test. Whole models are transferred once and cached on the worker. Split models are read by the controller, which sends tensors to the selected devices.
- A private LAN for direct links, or one reachable HTTPS relay for devices on different networks. Devices need a reachable path to participate in a run.

## Set up on one LAN

Extract the appropriate archive on each PC. Keep the executable, scripts and `runtime` folder together.

On your Windows controller, open PowerShell in the extracted folder:

```powershell
.\aicluster.exe init
.\aicluster.exe pair pc-01 --direct https://192.168.1.101:7443 --out pc-01.json
.\aicluster.exe pair pc-02 --direct https://192.168.1.102:7443 --out pc-02.json
```

Use each worker's real local IP or LAN hostname in `--direct`. A router DHCP reservation or stable hostname keeps the address consistent. A Linux controller uses the same commands with `./aicluster`.

Copy each private pairing file to its named PC. Then install its worker from an administrator PowerShell window on Windows or from the Linux terminal:

```powershell
.\install-worker.ps1 -PairingFile .\pc-01.json -Lan
```

```sh
sudo sh ./install-worker.sh --pairing ./pc-02.json
```

`-Lan` configures the Windows worker firewall for its private local subnet. If a Linux host firewall is active, allow the configured worker TCP port from the private LAN. For the first test, choose PCs on wired Ethernet. The worker is a visible Windows service or Linux systemd unit and uses no desktop interface.

The worker installer checks that the engine can start. If the Microsoft Visual C++ x64 Redistributable is missing, the Windows installer retrieves and verifies the Microsoft-signed installer. For an offline setup, pass an existing signed installer with `-VCRedistPath`. On a minimal Ubuntu or Debian installation, add `--install-deps` to let the Linux installer install missing runtime packages. The worker's own GPU access is checked from your controller with `status --details` after installation.

For a controller-only setup, run the executable from the extracted folder. To check runtime prerequisites first, use `.\test-runtime.ps1 -RuntimeDir .\runtime` on Windows or `sh ./test-runtime.sh --runtime ./runtime` on Linux.

From your controller:

```powershell
.\aicluster.exe status --details
.\aicluster.exe run "D:\Models\small.gguf" --on pc-01 --prompt "Write a short welcome message."
.\aicluster.exe pin large "D:\Models\large.gguf" --workers pc-01,pc-02
.\aicluster.exe run large --context 4096
.\aicluster.exe stop --on pc-01
```

`run` opens an interactive chat when used without `--prompt` or `--serve`. Use `/clear` to reset chat and `/exit` or Ctrl+C to end it. A whole model on a worker stays loaded until `stop`, while a local or split run stops with its controller command. To substitute another model on a busy worker, stop the previous model first. Saved assignments remain available as names for later launches.

## Pick a placement

- `run MODEL.gguf --mode auto` uses a capacity and link heuristic. It prefers a model that fits on the controller, then a whole-model worker, then enough split devices to fit the estimated requirement. It prefers direct links when choosing split devices. The estimate uses free memory, model file size and context length. Compare real token rates with the same model and context to choose a manual placement if you need the fastest option for your hardware.
- `--on pc-01` pins the whole model to a specific worker. `--gpu-layers 0` is useful for a CPU-only run, and the default `--gpu-layers -1` lets the engine choose how many layers to offload.
- `--mode split --workers pc-01,pc-02` uses the named workers. Add `--include-local` to include the controller's GPUs or `--allow-cpu-shards` to let CPU-only workers participate. CPU shards tend to increase latency. Use `pair … --devices Vulkan1` to contribute only selected device IDs. Runtime device names are printed by `llama-server --list-devices` and shown in detailed status.
- `--serve 8080` exposes an OpenAI-compatible API at `http://127.0.0.1:8080/v1` on the controller while the command runs. Keep this listener local. Use the model returned by `GET /v1/models`.

`status --details` shows measured link figures, system stats, per-device memory, running whole models and active split connections. Split startup also prints the number of layers the engine actually assigned. Model size, quantization and context affect memory use. A selected device can receive zero layers when weights do not divide evenly. Start with two workers and compare time and tokens per second against one worker before adding more.

## Connect across networks

Use an internet-reachable Linux x64 server you control. Point a DNS name such as `relay.example.com` at it and allow inbound HTTPS on TCP 443. Caddy's automatic HTTPS also normally uses TCP 80 for certificate validation or HTTP redirects. Both the controller and each remote worker need outbound access to the HTTPS endpoint. Workers behind separate routers can connect outbound without a router port forward at each worker's location. [Caddy automatic HTTPS](https://caddyserver.com/docs/automatic-https)

### Prepare the relay

On an existing Windows controller, set the relay URL and export its private relay key. Replace the example host with your server's DNS name. A fresh controller can use `init --relay` instead.

```powershell
aicluster relay-config --url wss://relay.example.com
$clusterDir = Join-Path $env:APPDATA AICluster
$relayKey = Join-Path $clusterDir relay.key
aicluster relay-key --out $relayKey
```

The relay setting retains the controller's pairing identity and saved model assignments. Export the key once. Transfer that key privately to the relay server with your SSH or SFTP client along with the Linux release archive. Keep the controller configuration on your own PC.

On the Linux server, extract the release and run the relay installer:

```sh
mkdir -p ~/aicluster-relay
tar -xzf ~/AICluster-0.1.3-Linux-x64.tar.gz -C ~/aicluster-relay
cd ~/aicluster-relay
sudo sh ./install-relay.sh --token-file "$HOME/relay.key"
```

That enables a boot service on `127.0.0.1:7444`. [Install Caddy](https://caddyserver.com/docs/install) if needed, then add a site block to the server's Caddyfile. Keep any existing site blocks.

```caddyfile
relay.example.com {
    reverse_proxy 127.0.0.1:7444
}
```

Validate and reload the Caddy service. Caddy serves the public TLS connection and forwards WebSocket upgrades to the relay. [Caddy reverse proxy](https://caddyserver.com/docs/caddyfile/directives/reverse_proxy)

```sh
sudo caddy validate --config /etc/caddy/Caddyfile
sudo systemctl reload caddy
systemctl is-active aicluster-relay caddy
```

From Windows, `Test-NetConnection relay.example.com -Port 443` checks that the relay host is reachable. The worker status check below verifies authentication and connection through the relay.

### Pair and install a remote worker

On the controller, create a pairing file after configuring the relay. Give each worker a distinct name.

```powershell
aicluster pair remote-01 --out "$env:APPDATA\AICluster\remote-01.json"
```

Transfer that file privately to the named remote PC. Extract the matching Windows or Linux package there, then run the corresponding installer from the extracted folder:

```powershell
.\install-worker.ps1 -PairingFile .\remote-01.json
```

```sh
sudo sh ./install-worker.sh --pairing ./remote-01.json
```

Back on the controller, run `aicluster status --details`. Look for the worker name and the `relay` route. Then run a small GGUF model on that PC:

```powershell
aicluster run "D:\Models\test.gguf" --on remote-01 --prompt "Write a short welcome message."
```

If a worker can use both routes, include `--direct https://WORKER-LAN-IP:7443` when creating its pairing file after setting the relay. Use `-Lan` when installing this Windows worker to allow direct connections from a private local subnet. The controller prefers its configured LAN address when reachable. Pairing files retain the relay settings current when they were issued, so configure the relay first for PCs that will move between networks.

The relay forwards end-to-end authenticated TLS traffic. Keep the controller configuration, pairing files and relay key private. The bundled inference engine uses llama.cpp's experimental RPC backend, which the app binds to loopback. Use split workers on machines you manage and trust, and expose the relay's HTTPS frontend for public connectivity.

## Worker administration

| | Windows | Linux |
|---|---|---|
| Service | `AIClusterWorker` in Services | `systemctl status aicluster-worker` |
| Logs | `C:\ProgramData\AIClusterWorker\data\worker.log` | `sudo journalctl -u aicluster-worker` |
| Remove service | Run `.\uninstall-worker.ps1` as administrator | `sudo sh ./uninstall-worker.sh` |

The uninstaller preserves model data. Cached models and split tensors can take significant disk space.

### Verify locked and before sign-in

On Windows the worker is an automatic Windows service under LocalService. On Linux it is an enabled systemd system service. The worker can come online at the sign-in screen, after the OS boots and the network connects. Ethernet is the simplest way to provide networking before sign-in. For Wi-Fi, use a connection that is available to the machine before users sign in. Keep the worker awake during a run.

Reboot a worker after installation and leave it at the sign-in screen. On the controller, run `aicluster status --details`. Look for the worker and an `Engine` line for the GPU you want to use. Then run a small model and look for actual layers on that worker's GPU. For example, when the controller also has a GPU:

```powershell
.\aicluster.exe run "D:\Models\test.gguf" --mode split --workers pc-01 --include-local --context 512 --prompt "Write one short sentence."
```

A line such as `Placement: pc-01/Vulkan1 loaded 4 layers`, followed by a generated response, confirms GPU inference before sign-in. Repeat while the worker's desktop is locked to cover that case separately. If the worker is online and its GPU is absent from the engine device list, check the worker service log and driver or runtime backend.

## Update a worker remotely

Workers installed with 0.1.2 or later start under a supervisor that can apply approved updates. For an existing 0.1.0 or 0.1.1 worker, install 0.1.2 locally once. Keep a private copy of the existing pairing file before running the uninstaller, which removes the installed copy. Use that pairing file, the same backend and the same LAN option with the new installer. The worker keeps its identity and model cache.

From your controller, select a trusted AI Cluster release archive for the worker's operating system. Keep the archive intact. A Windows controller can update both Windows and Linux workers.

```powershell
.\aicluster.exe status --details
.\aicluster.exe update --on pc-01 path\to\newer-worker-release.zip
```

For a Linux worker, supply the corresponding `.tar.gz`. The controller checks the archive's executable and signs an approval for the selected worker using the pairing authority. The worker verifies that approval, requires a newer version, restarts, and confirms the version from the controller. Keep controller configuration backed up and private, since it contains the private approval key.

Apply one update at a time so other workers stay available. An active split, model upload, or loaded whole model holds the worker busy. When you are ready to take a whole model offline, use `aicluster stop --on pc-01` before updating. If the new worker fails its startup check, the supervisor restores the previous version and reports the failure in `status --details`.

Remote releases update the worker executable. Installer changes, the boot supervisor, GPU drivers and the bundled llama.cpp engine are serviced through the local installer. Status and update requests use the same authenticated LAN or relay route as other controller commands.

## Source build

Build from the source archive using Go 1.26 or newer:

```sh
go test ./...
go vet ./...
go build -trimpath .
```

The `packaging` directory has the installers, the pinned runtime manifest, and standalone runtime fetch scripts. See [llama.cpp b13132](https://github.com/ggml-org/llama.cpp/releases/tag/b13132) for upstream runtime assets and [RPC documentation](https://github.com/ggml-org/llama.cpp/blob/b13132/tools/rpc/README.md) for backend details.
