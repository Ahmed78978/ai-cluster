#Requires -Version 5.1
#Requires -RunAsAdministrator
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Source,
    [Parameter(Mandatory)][string]$PrivateState,
    [Parameter(Mandatory)][string]$Python,
    [Parameter(Mandatory)][string]$Supervisor,
    [Parameter(Mandatory)][string]$RelayBinary
)

$ErrorActionPreference = 'Stop'
$taskName = 'AI Cluster Controller Relay'
$app = Join-Path $env:ProgramFiles 'AIClusterRelay'
$state = Join-Path $env:ProgramData 'AIClusterRelay'
if (Get-ScheduledTask -TaskName $taskName -ErrorAction SilentlyContinue) {
    throw 'The controller boot task is already registered.'
}
if ((Test-Path -LiteralPath $app) -or (Test-Path -LiteralPath $state)) {
    throw 'An existing machine relay installation needs to be checked before continuing.'
}
foreach ($path in @($Python, $Supervisor, $RelayBinary,
    (Join-Path $Source 'cloudflared.exe'), (Join-Path $Source 'relay-settings.json'),
    (Join-Path $PrivateState 'cloudflare-relay-link.key'),
    (Join-Path $PrivateState 'cloudflare-relay-origin-key.txt'))) {
    if (!(Test-Path -LiteralPath $path -PathType Leaf) -or $path.Contains('"')) {
        throw 'A required relay input is missing or has an invalid path.'
    }
}
$settings = Get-Content -LiteralPath (Join-Path $Source 'relay-settings.json') -Raw | ConvertFrom-Json
if ($settings.worker -notmatch '\Ahttps://[a-z0-9-]+\.[a-z0-9-]+\.workers\.dev/?\z') {
    throw 'The controller relay must use its configured HTTPS workers.dev endpoint.'
}

function Protect-RelayDirectory([string]$Path, [string]$ServiceRights) {
    $directory = New-Item -Path $Path -ItemType Directory
    $security = New-Object Security.AccessControl.DirectorySecurity
    $security.SetAccessRuleProtection($true, $false)
    $security.SetOwner((New-Object Security.Principal.SecurityIdentifier('S-1-5-32-544')))
    foreach ($sid in @('S-1-5-32-544', 'S-1-5-18', 'S-1-5-19')) {
        $rights = if ($sid -eq 'S-1-5-19') { $ServiceRights } else { 'FullControl' }
        $security.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule(
            (New-Object Security.Principal.SecurityIdentifier($sid)), $rights,
            'ContainerInherit, ObjectInherit', 'None', 'Allow')))
    }
    Set-Acl -LiteralPath $directory.FullName -AclObject $security
}

Protect-RelayDirectory $app 'ReadAndExecute'
Protect-RelayDirectory $state 'Modify'
Copy-Item -LiteralPath $RelayBinary -Destination (Join-Path $app 'aicluster.exe')
Copy-Item -LiteralPath $Supervisor -Destination (Join-Path $app 'supervise.py')
Copy-Item -LiteralPath (Join-Path $Source 'cloudflared.exe') -Destination $app
foreach ($name in @('cloudflare-relay-link.key', 'cloudflare-relay-origin-key.txt')) {
    Copy-Item -LiteralPath (Join-Path $PrivateState $name) -Destination $state
}
$arguments = '"{0}" --aicluster "{1}" --cloudflared "{2}" --token-file "{3}" --origin-key-file "{4}" --worker "{5}"' -f (
    (Join-Path $app 'supervise.py'), (Join-Path $app 'aicluster.exe'),
    (Join-Path $app 'cloudflared.exe'), (Join-Path $state 'cloudflare-relay-link.key'),
    (Join-Path $state 'cloudflare-relay-origin-key.txt'), $settings.worker)
$action = New-ScheduledTaskAction -Execute $Python -Argument $arguments -WorkingDirectory $app
$trigger = New-ScheduledTaskTrigger -AtStartup
$principal = New-ScheduledTaskPrincipal -UserId 'S-1-5-19' -LogonType ServiceAccount
$options = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries `
    -StartWhenAvailable -ExecutionTimeLimit ([TimeSpan]::Zero) `
    -RestartCount 999 -RestartInterval ([TimeSpan]::FromMinutes(1)) -MultipleInstances IgnoreNew
Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Principal $principal `
    -Settings $options -Description 'Keeps the authenticated AI Cluster controller relay online before Windows sign-in.' | Out-Null
Write-Output 'Registered the controller relay boot task under LocalService.'
