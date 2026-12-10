#Requires -Version 5.1
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Output,
    [Parameter(Mandatory)][ValidatePattern('^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}$')][string]$Version
)

$ErrorActionPreference = 'Stop'
if ($env:PROCESSOR_ARCHITECTURE -ne 'AMD64') {
    throw 'Build the Windows x64 worker on a Windows x64 host.'
}
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '../..')).Path
$outputPath = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Output)
if ([IO.Path]::GetExtension($outputPath) -ne '.exe' -or (Test-Path -LiteralPath $outputPath)) {
    throw 'Choose a new worker .exe path.'
}
$null = New-Item -ItemType Directory -Path (Split-Path -Parent $outputPath) -Force
$objectName = "release_$([Guid]::NewGuid().ToString('N'))"
$objectPath = Join-Path $root ($objectName + '_windows_amd64.syso')
$buildVersion = "$Version.0"
$resourceArguments = @(
    'simply', '--arch', 'amd64', '--out', $objectName, '--manifest', 'cli',
    '--product-name', 'AI Cluster', '--file-description', 'AI Cluster controller and worker',
    '--original-filename', 'aicluster.exe', '--file-version', $buildVersion, '--product-version', $buildVersion
)

Push-Location -LiteralPath $root
try {
    & go run 'github.com/tc-hib/go-winres@v0.3.3' @resourceArguments
    if ($LASTEXITCODE -ne 0 -or !(Test-Path -LiteralPath $objectPath -PathType Leaf)) {
        throw 'Windows resource generation failed.'
    }
    & go build -trimpath -ldflags "-s -w -X main.version=$Version" -o $outputPath .
    if ($LASTEXITCODE -ne 0) { throw 'AI Cluster worker compilation failed.' }
    $metadata = [Diagnostics.FileVersionInfo]::GetVersionInfo($outputPath)
    if ($metadata.ProductName -ne 'AI Cluster' -or $metadata.ProductVersion -ne $buildVersion) {
        throw 'AI Cluster worker was built with unexpected product metadata.'
    }
} finally {
    if (Test-Path -LiteralPath $objectPath -PathType Leaf) { Remove-Item -LiteralPath $objectPath -Force }
    Pop-Location
}
