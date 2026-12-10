#Requires -Version 5.1
#Requires -RunAsAdministrator
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$PairingFile,
    [ValidateSet('auto', 'cpu', 'vulkan', 'cuda')][string]$Backend = 'auto',
    [string]$RuntimeDir,
    [string]$VCRedistPath,
    [string]$LanControllerIPv4,
    [switch]$Lan
)

$ErrorActionPreference = 'Stop'
$serviceName = 'AIClusterWorker'
$firewallName = 'AIClusterWorker-LAN'
$source = Join-Path $PSScriptRoot 'aicluster.exe'
if (!(Test-Path -LiteralPath $source -PathType Leaf)) { throw 'Extract the installer next to aicluster.exe.' }
if (Get-Service -Name $serviceName -ErrorAction SilentlyContinue) {
    throw 'AIClusterWorker is already installed. Run uninstall-worker.ps1 before reinstalling.'
}
$pairing = Get-Item -LiteralPath $PairingFile
$config = Get-Content -LiteralPath $pairing.FullName -Raw | ConvertFrom-Json
if (!$config.id -or !$config.identity) { throw 'Use a worker pairing file created by the controller.' }
$port = 0
$lanRemoteAddress = 'LocalSubnet'
$lanProfiles = @('Private')
if ($LanControllerIPv4) {
    $controllerAddress = $null
    if (!$Lan -or ![Net.IPAddress]::TryParse($LanControllerIPv4, [ref]$controllerAddress) -or
        $controllerAddress.AddressFamily -ne [Net.Sockets.AddressFamily]::InterNetwork) {
        throw 'A LAN controller address requires -Lan and a valid IPv4 address.'
    }
    $lanRemoteAddress = $controllerAddress.ToString()
    $lanProfiles = @('Private', 'Domain')
}
if ($Lan) {
    if (!$config.listen -or $config.listen -notmatch ':(\d+)$') { throw 'This pairing file does not configure a LAN listener.' }
    $port = [int]$Matches[1]
    if ($port -lt 1 -or $port -gt 65535) { throw 'The pairing file contains an invalid LAN listener port.' }
}

$app = Join-Path $env:ProgramFiles 'AIClusterWorker'
$state = Join-Path $env:ProgramData 'AIClusterWorker'
$data = Join-Path $state 'data'
$runtime = Join-Path $app 'runtime'
$configPath = Join-Path $state 'worker.json'
$exe = Join-Path $app 'aicluster.exe'

function Protect-Directory([string]$Path, [System.Security.AccessControl.FileSystemRights]$ServiceAccess) {
    $directory = New-Item -ItemType Directory -Path $Path -Force
    if ($directory.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw "Unexpected reparse point: $Path" }
    $acl = New-Object System.Security.AccessControl.DirectorySecurity
    $acl.SetAccessRuleProtection($true, $false)
    $acl.SetOwner((New-Object System.Security.Principal.SecurityIdentifier('S-1-5-32-544')))
    $inherit = [System.Security.AccessControl.InheritanceFlags]'ContainerInherit, ObjectInherit'
    foreach ($sid in @('S-1-5-32-544', 'S-1-5-18', 'S-1-5-19')) {
        $identity = New-Object System.Security.Principal.SecurityIdentifier($sid)
        $permissions = if ($sid -eq 'S-1-5-19') { $ServiceAccess } else { 'FullControl' }
        $rule = New-Object System.Security.AccessControl.FileSystemAccessRule($identity, $permissions, $inherit, 'None', 'Allow')
        $acl.AddAccessRule($rule)
    }
    Set-Acl -LiteralPath $Path -AclObject $acl
}

function Invoke-ServiceControl([string[]]$Arguments) {
    & "$env:SystemRoot\System32\sc.exe" @Arguments
    if ($LASTEXITCODE -ne 0) { throw "Service Control Manager failed (exit $LASTEXITCODE)." }
}

function Install-Runtime([string]$SourceDir, [string]$RuntimePath, [string]$BackendName) {
    $parent = Split-Path -Parent $RuntimePath
    $nonce = [guid]::NewGuid().ToString('N')
    $next = Join-Path $parent "runtime-next-$nonce"
    $previous = Join-Path $parent "runtime-previous-$nonce"
    try {
        if ($SourceDir) {
            if (!(Test-Path -LiteralPath (Join-Path $SourceDir 'llama-server.exe') -PathType Leaf) -or
                !(Test-Path -LiteralPath (Join-Path $SourceDir 'ggml-rpc-server.exe') -PathType Leaf)) {
                throw 'The supplied runtime directory must contain llama-server.exe and ggml-rpc-server.exe.'
            }
            New-Item -Path $next -ItemType Directory | Out-Null
            Get-ChildItem -LiteralPath $SourceDir -Force | Copy-Item -Destination $next -Recurse -Force
        } else {
            & (Join-Path $PSScriptRoot 'test-runtime.ps1') -Bootstrap -PrerequisitesOnly -VCRedistPath $VCRedistPath
            & (Join-Path $PSScriptRoot 'get-runtime.ps1') -Backend $BackendName -Destination $next
        }
        if (Test-Path -LiteralPath $RuntimePath) { [IO.Directory]::Move($RuntimePath, $previous) }
        try { [IO.Directory]::Move($next, $RuntimePath) }
        catch {
            if (Test-Path -LiteralPath $previous) { [IO.Directory]::Move($previous, $RuntimePath) }
            throw
        }
        if (Test-Path -LiteralPath $previous) { Remove-Item -LiteralPath $previous -Recurse -Force }
    } finally {
        if (Test-Path -LiteralPath $next) { Remove-Item -LiteralPath $next -Recurse -Force }
    }
}

Protect-Directory $app 'ReadAndExecute'
Protect-Directory $state 'ReadAndExecute'
Protect-Directory $data 'Modify'
foreach ($path in @($runtime, $configPath, $exe)) {
    if ((Test-Path -LiteralPath $path) -and ((Get-Item -LiteralPath $path -Force).Attributes -band [IO.FileAttributes]::ReparsePoint)) {
        throw "Unexpected reparse point: $path"
    }
}
$bundledRuntime = Join-Path $PSScriptRoot 'runtime'
$bundledMarker = Join-Path $bundledRuntime 'aicluster-runtime.txt'
$tag = Get-Content -LiteralPath (Join-Path $PSScriptRoot 'runtime-assets.tsv') -TotalCount 1
if ($RuntimeDir) { $RuntimeDir = (Get-Item -LiteralPath $RuntimeDir).FullName }
elseif ($Backend -in @('auto', 'vulkan') -and (Test-Path -LiteralPath $bundledMarker -PathType Leaf) -and
    (Get-Content -LiteralPath $bundledMarker -Raw).Trim() -eq "$tag vulkan") {
    $RuntimeDir = $bundledRuntime
}
Install-Runtime $RuntimeDir $runtime $Backend
$requireGpu = $Backend -in @('vulkan', 'cuda')
& (Join-Path $PSScriptRoot 'test-runtime.ps1') -RuntimeDir $runtime -Bootstrap -VCRedistPath $VCRedistPath -RequireGpu:$requireGpu
Copy-Item -LiteralPath $source -Destination $exe -Force
Copy-Item -LiteralPath $pairing.FullName -Destination $configPath -Force

$command = '"{0}" worker --service --managed --config "{1}" --runtime "{2}" --data "{3}"' -f $exe, $configPath, $runtime, $data
$serviceCreated = $false
$firewallCreated = $false
try {
    New-Service -Name $serviceName -DisplayName 'AI Cluster Worker' -Description 'Serves model workloads for your paired AI cluster controller.' -BinaryPathName $command -StartupType Manual | Out-Null
    $serviceCreated = $true
    Invoke-ServiceControl @('config', $serviceName, 'obj=', 'NT AUTHORITY\LocalService', 'start=', 'auto')
    Invoke-ServiceControl @('failure', $serviceName, 'reset=', '86400', 'actions=', 'restart/5000/restart/15000/restart/30000')
    Invoke-ServiceControl @('failureflag', $serviceName, '1')
    if ($Lan) {
        New-NetFirewallRule -Name $firewallName -DisplayName 'AI Cluster Worker (LAN controller)' -Direction Inbound -Action Allow -Protocol TCP -LocalPort $port -RemoteAddress $lanRemoteAddress -Profile $lanProfiles | Out-Null
        $firewallCreated = $true
    }
    Start-Service -Name $serviceName
    Write-Host "AI Cluster Worker '$($config.id)' installed and running. Check it from the controller with aicluster status."
} catch {
    if ($firewallCreated) { Remove-NetFirewallRule -Name $firewallName -ErrorAction SilentlyContinue }
    if ($serviceCreated) {
        Stop-Service -Name $serviceName -ErrorAction SilentlyContinue
        & "$env:SystemRoot\System32\sc.exe" delete $serviceName | Out-Null
    }
    throw
}
