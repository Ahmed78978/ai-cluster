#Requires -Version 5.1
[CmdletBinding()]
param(
    [string]$RuntimeDir,
    [switch]$Bootstrap,
    [switch]$PrerequisitesOnly,
    [switch]$RequireGpu,
    [string]$VCRedistPath
)

$ErrorActionPreference = 'Stop'
if ($env:PROCESSOR_ARCHITECTURE -ne 'AMD64') { throw 'This runtime requires Windows x64.' }
$required = @('msvcp140.dll', 'vcruntime140.dll', 'vcruntime140_1.dll')
$system = Join-Path $env:SystemRoot 'System32'

function Get-MissingVCRuntime {
    foreach ($name in $required) {
        $bundled = $RuntimeDir -and (Test-Path -LiteralPath (Join-Path $RuntimeDir $name) -PathType Leaf)
        if (!$bundled -and !(Test-Path -LiteralPath (Join-Path $system $name) -PathType Leaf)) { $name }
    }
}

$missing = @(Get-MissingVCRuntime)
if ($missing.Count) {
    if (!$Bootstrap) { throw "Microsoft Visual C++ x64 Redistributable required. Missing $($missing -join ', '). Run with -Bootstrap or install https://aka.ms/vc14/vc_redist.x64.exe." }
    $protectedRoot = [Environment]::GetFolderPath([Environment+SpecialFolder]::ProgramFiles)
    if (-not [IO.Directory]::Exists($protectedRoot)) { throw 'A protected Program Files directory is required to install the runtime.' }
    $staging = Join-Path $protectedRoot ('aicluster-vcredist-' + [guid]::NewGuid().ToString('N'))
    $redist = Join-Path $staging 'vc_redist.x64.exe'
    $createdStaging = $false
    try {
        New-Item -ItemType Directory -Path $staging | Out-Null
        $createdStaging = $true
        if ($VCRedistPath) {
            Copy-Item -LiteralPath $VCRedistPath -Destination $redist
        } else {
            Write-Host 'Downloading the Microsoft Visual C++ x64 Redistributable.'
            & (Join-Path $system 'curl.exe') --proto '=https' --proto-redir '=https' --fail --location --silent --show-error --retry 2 'https://aka.ms/vc14/vc_redist.x64.exe' --output $redist
            if ($LASTEXITCODE -ne 0) { throw 'Microsoft VC++ download failed. Supply the official installer with -VCRedistPath on the offline PC.' }
        }
        $signature = Get-AuthenticodeSignature -LiteralPath $redist
        if ($signature.Status -ne 'Valid' -or $signature.SignerCertificate.Subject -notmatch '(^|,\s*)O=Microsoft Corporation(,|$)') {
            throw "Microsoft VC++ installer signature could not be verified ($($signature.Status))."
        }
        $process = Start-Process -FilePath $redist -WorkingDirectory $staging -ArgumentList '/install','/quiet','/norestart' -WindowStyle Hidden -Wait -PassThru
        if ($process.ExitCode -notin @(0, 3010, 1638)) { throw "Microsoft VC++ installer failed (exit $($process.ExitCode))." }
        $missing = @(Get-MissingVCRuntime)
        if ($missing.Count) { throw "Microsoft VC++ runtime still missing $($missing -join ', '). Restart Windows if requested and rerun setup." }
    } finally {
        if ($createdStaging) {
            Remove-Item -LiteralPath $redist -Force -ErrorAction SilentlyContinue
            Remove-Item -LiteralPath $staging -ErrorAction SilentlyContinue
        }
    }
}
if ($PrerequisitesOnly) { return }
if (!$RuntimeDir) { throw 'Provide -RuntimeDir to check the engine.' }

function Invoke-RuntimeProbe([string]$BinaryName, [string]$Argument) {
    $binary = Join-Path $RuntimeDir $BinaryName
    if (!(Test-Path -LiteralPath $binary -PathType Leaf)) { throw "Missing runtime executable $binary." }
    $ErrorActionPreference = 'Continue'
    $result = & $binary $Argument 2>&1 | Out-String
    if ($LASTEXITCODE -ne 0 -or [string]::IsNullOrWhiteSpace($result)) {
        throw "$BinaryName $Argument failed. Check the Microsoft Visual C++ runtime and the GPU driver. $result"
    }
    $result
}

$devices = Invoke-RuntimeProbe 'llama-server.exe' '--list-devices'
$rpcHelp = Invoke-RuntimeProbe 'ggml-rpc-server.exe' '--help'
if ($rpcHelp -notmatch '--port') { throw 'The bundled RPC engine did not return the expected options.' }
if ($devices -match '(?im)^\s*(?:Vulkan|CUDA)[0-9]+:\s*(?![^\r\n]*(?:llvmpipe|lavapipe|software rasterizer))\S') {
    Write-Host 'Runtime check passed. A GPU was detected in this Windows session.'
} elseif ($RequireGpu) {
    throw "No usable GPU detected by the selected backend. Check the GPU driver's Vulkan or CUDA support. $devices"
} else {
    Write-Host 'Runtime check passed in CPU mode. A GPU was not detected by this backend.'
}
