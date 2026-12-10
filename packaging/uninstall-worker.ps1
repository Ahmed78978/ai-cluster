#Requires -Version 5.1
#Requires -RunAsAdministrator
[CmdletBinding()]
param()

$ErrorActionPreference = 'Stop'
$serviceName = 'AIClusterWorker'
$service = Get-Service -Name $serviceName -ErrorAction SilentlyContinue
if ($service) {
    Stop-Service -InputObject $service
    $service.WaitForStatus([ServiceProcess.ServiceControllerStatus]::Stopped, [TimeSpan]::FromSeconds(20))
    $service.Dispose()
    & "$env:SystemRoot\System32\sc.exe" delete $serviceName
    if ($LASTEXITCODE -ne 0) { throw 'Could not remove AI Cluster Worker service.' }
}
Remove-NetFirewallRule -Name 'AIClusterWorker-LAN' -ErrorAction SilentlyContinue
$config = Join-Path $env:ProgramData 'AIClusterWorker\worker.json'
if (Test-Path -LiteralPath $config) { Remove-Item -LiteralPath $config -Force }

$app = [IO.Path]::GetFullPath((Join-Path $env:ProgramFiles 'AIClusterWorker'))
$expectedParent = [IO.Path]::GetFullPath($env:ProgramFiles).TrimEnd('\')
if (Test-Path -LiteralPath $app) {
    $directory = Get-Item -LiteralPath $app
    if ($directory.Parent.FullName -ne $expectedParent -or $directory.Name -ne 'AIClusterWorker' -or
        ($directory.Attributes -band [IO.FileAttributes]::ReparsePoint)) { throw 'Unexpected worker installation path.' }
    Remove-Item -LiteralPath $app -Recurse -Force
}
Write-Host "AI Cluster Worker uninstalled. Cached models are retained in $(Join-Path $env:ProgramData 'AIClusterWorker\data')."
