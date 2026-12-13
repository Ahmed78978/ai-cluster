#Requires -Version 5.1
[CmdletBinding()]
param(
    [Parameter(Mandatory)][string]$Worker,
    [Parameter(Mandatory)][string]$Output,
    [Parameter(Mandatory)][ValidatePattern('^[0-9]{1,5}\.[0-9]{1,5}\.[0-9]{1,5}$')][string]$Version,
    [switch]$Unsigned
)

$ErrorActionPreference = 'Stop'
$buildVersion = "$Version.0"
$workerPath = (Resolve-Path -LiteralPath $Worker).Path
$metadata = [Diagnostics.FileVersionInfo]::GetVersionInfo($workerPath)
if ($metadata.ProductName -ne 'AI Cluster' -or $metadata.ProductVersion -ne $buildVersion) {
    throw "Use the AI Cluster worker with ProductVersion $buildVersion."
}
$outputPath = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($Output)
if ([IO.Path]::GetExtension($outputPath) -ne '.exe' -or (Test-Path -LiteralPath $outputPath)) {
    throw 'Choose a new Windows Setup .exe path.'
}
$root = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '../..')).Path
$outputDirectory = Split-Path -Parent $outputPath
$null = New-Item -ItemType Directory -Path $outputDirectory -Force

Add-Type -AssemblyName System.IO.Compression, System.IO.Compression.FileSystem
$nonce = [Guid]::NewGuid().ToString('N')
$bundlePath = Join-Path $outputDirectory "$nonce.zip"
$buildInfo = Join-Path $outputDirectory "$nonce.cs"
$tempExe = Join-Path $outputDirectory "$nonce.exe"
try {
    $archive = [IO.Compression.ZipFile]::Open($bundlePath, [IO.Compression.ZipArchiveMode]::Create)
    try {
        $compression = [IO.Compression.CompressionLevel]::Optimal
        $null = [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $workerPath, 'aicluster.exe', $compression)
        $assets = Join-Path $root 'packaging/runtime-assets.tsv'
        $null = [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $assets, 'runtime-assets.tsv', $compression)
        $license = Join-Path $root 'LICENSE'
        $null = [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $license, 'third-party/AICluster-LICENSE.txt', $compression)
        foreach ($file in Get-ChildItem -LiteralPath (Join-Path $root 'third-party') -File -Filter '*.txt' | Sort-Object Name) {
            $null = [IO.Compression.ZipFileExtensions]::CreateEntryFromFile($archive, $file.FullName, "third-party/$($file.Name)", $compression)
        }
    } finally { $archive.Dispose() }

    @"
using System.Reflection;
[assembly: AssemblyVersion("$buildVersion")]
[assembly: AssemblyFileVersion("$buildVersion")]
[assembly: AssemblyInformationalVersion("$buildVersion")]
"@ | Set-Content -LiteralPath $buildInfo -Encoding ASCII

    $compiler = Join-Path $env:SystemRoot 'Microsoft.NET\Framework64\v4.0.30319\csc.exe'
    $manifest = Join-Path $PSScriptRoot 'PublicWorkerSetup.manifest'
    $compilerArguments = @(
        '/nologo', '/warnaserror+', '/target:winexe', '/platform:x64', '/optimize+',
        "/out:$tempExe", "/win32manifest:$manifest", "/resource:$bundlePath,AICluster.PublicBundle.zip",
        '/r:System.Windows.Forms.dll', '/r:System.Drawing.dll', '/r:System.IO.Compression.dll',
        '/r:System.Web.Extensions.dll', '/r:System.ServiceProcess.dll',
        (Join-Path $PSScriptRoot 'PublicWorkerSetup.cs'),
        (Join-Path $PSScriptRoot 'RemoteInvitation.cs'),
        (Join-Path $PSScriptRoot 'NativeWorkerInstall.cs'),
        $buildInfo
    )
    if ($Unsigned) { $compilerArguments += '/define:UNSIGNED_RELEASE' }
    & $compiler @compilerArguments
    if ($LASTEXITCODE -ne 0) { throw 'Windows Setup compilation failed.' }
    $setupMetadata = [Diagnostics.FileVersionInfo]::GetVersionInfo($tempExe)
    if ($setupMetadata.ProductName -ne 'AI Cluster' -or $setupMetadata.ProductVersion -ne $buildVersion) {
        throw 'Windows Setup was built with unexpected product metadata.'
    }
    [IO.File]::Move($tempExe, $outputPath)
} finally {
    foreach ($file in @($bundlePath, $buildInfo, $tempExe)) {
        if (Test-Path -LiteralPath $file -PathType Leaf) { Remove-Item -LiteralPath $file -Force }
    }
}
