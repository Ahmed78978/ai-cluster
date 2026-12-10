#Requires -Version 5.1
[CmdletBinding()]
param(
    [ValidateSet('auto', 'cpu', 'vulkan', 'cuda')][string]$Backend = 'auto',
    [string]$Destination = (Join-Path (Get-Location) 'runtime')
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
if ($env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { throw 'This runtime package requires Windows x64.' }
$manifest = @(Get-Content -LiteralPath (Join-Path $PSScriptRoot 'runtime-assets.tsv'))
$tag = $manifest[0]
$target = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Destination)
if (Test-Path -LiteralPath $target) { throw "Runtime destination already exists: $target" }
$parent = Split-Path -Parent $target
New-Item -ItemType Directory -Path $parent -Force | Out-Null
$staging = Join-Path $parent ('.aicluster-download-' + [guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $staging | Out-Null

function Get-PinnedRuntime([string]$Kind) {
    $payload = Join-Path $staging $Kind
    New-Item -ItemType Directory -Path $payload | Out-Null
    $matches = @($manifest | Where-Object { $_ -like "win-$Kind *" })
    if (!$matches.Count) { throw "No Windows x64 runtime pinned for $Kind." }
    foreach ($line in $matches) {
        $asset = $line.Split(' ')
        $archive = Join-Path $staging $asset[2]
        Write-Host "Downloading $($asset[2])"
        $url = "https://github.com/ggml-org/llama.cpp/releases/download/$tag/$($asset[2])"
        & curl.exe --proto '=https' --fail --location --silent --show-error --retry 2 --output $archive $url
        if ($LASTEXITCODE -ne 0) { throw "Download failed for $($asset[2])." }
        if ((Get-FileHash -Algorithm SHA256 -LiteralPath $archive).Hash -ne $asset[1]) {
            throw "Checksum mismatch for $($asset[2])."
        }
        Expand-Archive -LiteralPath $archive -DestinationPath $payload -Force
    }

    $server = Join-Path $payload 'llama-server.exe'
    $rpc = Join-Path $payload 'ggml-rpc-server.exe'
    if (!(Test-Path -LiteralPath $server -PathType Leaf) -or !(Test-Path -LiteralPath $rpc -PathType Leaf)) {
        throw "Required engine binaries missing from $Kind package."
    }
    # Native tools write diagnostics to stderr, so capture both streams while checking the exit code.
    $previousPreference = $ErrorActionPreference
    $ErrorActionPreference = 'Continue'
    try { $devices = (& $server --list-devices 2>&1 | Out-String); $exit = $LASTEXITCODE }
    finally { $ErrorActionPreference = $previousPreference }
    if ($exit -ne 0) { throw "The $Kind engine failed to start. $devices" }
    if (($Kind -eq 'vulkan' -and $devices -notmatch '(?im)^\s*Vulkan[0-9]+:\s*(?![^\r\n]*(?:llvmpipe|lavapipe|software rasterizer))\S') -or
        ($Kind -eq 'cuda' -and $devices -notmatch '(?m)^\s*CUDA[0-9]+:')) {
        throw "The $Kind engine could not see a usable GPU. Check the GPU driver. $devices"
    }
    Set-Content -LiteralPath (Join-Path $payload 'aicluster-runtime.txt') -Value "$tag $Kind" -Encoding ASCII
    [IO.Directory]::Move($payload, $target)
    Write-Host "Runtime ready at $target ($tag $Kind)"
}

try {
    if ($Backend -eq 'auto') {
        try { Get-PinnedRuntime 'vulkan' }
        catch {
            Write-Warning "Vulkan unavailable. Preparing CPU runtime. $($_.Exception.Message)"
            Get-PinnedRuntime 'cpu'
        }
    } else { Get-PinnedRuntime $Backend }
} finally {
    # Only remove the unique staging directory created immediately under the selected destination's parent.
    if ([IO.Path]::GetFullPath((Split-Path -Parent $staging)) -eq [IO.Path]::GetFullPath($parent)) {
        Remove-Item -LiteralPath $staging -Recurse -Force -ErrorAction SilentlyContinue
    }
}
