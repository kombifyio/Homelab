#requires -Version 7.5

<##
.SYNOPSIS
Build the WiX v4 MSI and Burn setup.exe from the staged Windows client.

.DESCRIPTION
The stage is produced by scripts/package-windows-client.ps1. This script does
not build or copy product binaries itself. It creates:

  kombify-Homelab-x64.msi
  kombify-Homelab-Setup.exe

This script does not sign. Private Delivery signs the staged first-party
executables before it runs, then signs the MSI and Burn setup. Local
packaging and the public self-host export stay unsigned.
##>

param(
    [Parameter(Mandatory = $true)]
    [string]$StageDir,
    [Parameter(Mandatory = $true)]
    [string]$Version,
    [string]$OutputDir = "dist\windows-client",
    [ValidateSet("Local", "Cloud")][string]$DesktopEdition = "Local"
)

$ErrorActionPreference = "Stop"
if ($PSVersionTable.PSVersion.Major -ge 7) {
    $PSNativeCommandUseErrorActionPreference = $true
}

function Resolve-RequiredPath([string]$Path, [string]$Description) {
    if ([string]::IsNullOrWhiteSpace($Path)) {
        throw "$Description is required."
    }
    $resolved = Resolve-Path -LiteralPath $Path -ErrorAction Stop
    return $resolved.Path
}

function Invoke-Wix([string[]]$Arguments) {
    & wix @Arguments
    if ($LASTEXITCODE -ne 0) {
        throw "WiX build failed with exit code $LASTEXITCODE."
    }
}

function ConvertTo-WixIdentifier([string]$Value) {
    $identifier = [regex]::Replace($Value, "[^A-Za-z0-9_]", "_")
    if ($identifier -notmatch "^[A-Za-z_]") {
        $identifier = "_$identifier"
    }
    return $identifier
}

function Escape-Xml([string]$Value) {
    return [System.Security.SecurityElement]::Escape($Value)
}

function New-StageFragment([string]$StagePath, [string]$FragmentPath) {
    $files = @(Get-ChildItem -LiteralPath $StagePath -Recurse -File | Sort-Object FullName)
    if ($files.Count -eq 0) {
        throw "Windows client stage contains no files: $StagePath"
    }

    $directories = @{
        "" = [ordered]@{ Relative = ""; Id = "INSTALLFOLDER"; Name = ""; Files = [Collections.Generic.List[object]]::new(); Children = [Collections.Generic.List[string]]::new() }
    }
    $componentRefs = [Collections.Generic.List[string]]::new()

    foreach ($file in $files) {
        $relative = [IO.Path]::GetRelativePath($StagePath, $file.FullName).Replace("/", "\")
        $directoryRelative = Split-Path -Parent $relative
        if ($null -eq $directoryRelative) { $directoryRelative = "" }
        $current = ""
        foreach ($part in @($directoryRelative -split "\\" | Where-Object { $_ })) {
            $child = if ([string]::IsNullOrEmpty($current)) { $part } else { "$current\$part" }
            if (!$directories.ContainsKey($child)) {
                $id = ConvertTo-WixIdentifier "StageDirectory_$child"
                $directories[$child] = [ordered]@{ Relative = $child; Id = $id; Name = $part; Files = [Collections.Generic.List[object]]::new(); Children = [Collections.Generic.List[string]]::new() }
                $directories[$current].Children.Add($child)
            }
            $current = $child
        }
        $digest = [Security.Cryptography.SHA256]::HashData([Text.Encoding]::UTF8.GetBytes($relative))
        $suffix = ([BitConverter]::ToString($digest) -replace "-", "").ToLowerInvariant().Substring(0, 16)
        $componentId = "StageFile_$suffix"
        $directories[$current].Files.Add([ordered]@{ Relative = $relative; FullName = $file.FullName; ComponentId = $componentId; FileId = "${componentId}_Payload" })
        $componentRefs.Add($componentId)
    }

    $lines = [Collections.Generic.List[string]]::new()
    $lines.Add('<?xml version="1.0" encoding="utf-8"?>')
    $lines.Add('<Wix xmlns="http://wixtoolset.org/schemas/v4/wxs">')
    $lines.Add('  <Fragment>')
    $lines.Add('    <DirectoryRef Id="INSTALLFOLDER">')

    function Write-Directory([string]$Relative, [int]$Indent) {
        $directory = $directories[$Relative]
        $prefix = " " * $Indent
        if ($Relative -ne "") {
            $lines.Add(("{0}<Directory Id=`"{1}`" Name=`"{2}`">" -f $prefix, $directory.Id, (Escape-Xml $directory.Name)))
        }
        $componentIndent = if ($Relative -eq "") { $Indent } else { $Indent + 2 }
        $componentPrefix = " " * $componentIndent
        foreach ($file in $directory.Files) {
            $lines.Add(("{0}<Component Id=`"{1}`" Guid=`"*`">" -f $componentPrefix, $file.ComponentId))
            $lines.Add(("{0}  <File Id=`"{1}`" Source=`"{2}`" KeyPath=`"yes`" />" -f $componentPrefix, $file.FileId, (Escape-Xml $file.FullName)))
            $lines.Add(("{0}</Component>" -f $componentPrefix))
        }
        foreach ($child in $directory.Children) {
            Write-Directory $child ($componentIndent)
        }
        if ($Relative -ne "") {
            $lines.Add(("{0}</Directory>" -f $prefix))
        }
    }

    Write-Directory "" 6
    $lines.Add('    </DirectoryRef>')
    $lines.Add('    <ComponentGroup Id="StageFiles">')
    foreach ($componentId in $componentRefs) {
        $lines.Add(("      <ComponentRef Id=`"{0}`" />" -f $componentId))
    }
    $lines.Add('    </ComponentGroup>')
    $lines.Add('  </Fragment>')
    $lines.Add('</Wix>')
    [IO.File]::WriteAllLines($FragmentPath, $lines, [Text.UTF8Encoding]::new($false))
}

$root = Resolve-Path (Join-Path $PSScriptRoot "..\..")
$stage = Resolve-RequiredPath $StageDir "StageDir"
$output = if ([IO.Path]::IsPathRooted($OutputDir)) {
    [IO.Path]::GetFullPath($OutputDir)
} else {
    [IO.Path]::GetFullPath((Join-Path $root $OutputDir))
}
$intermediate = Join-Path $output "wix-intermediate"
$stageFragment = Join-Path $intermediate "stage-files.wxs"
$suffix = if ($DesktopEdition -eq "Cloud") { "-Cloud" } else { "" }
# Customer-visible edition name (D-2026-11-11-05). $DesktopEdition stays the engineering identifier
# (feed, file names, install folder, upgrade codes, registry key); only display text uses this value.
$desktopEditionName = if ($DesktopEdition -eq "Cloud") { "Connected" } else { "Standalone" }
$msiPath = Join-Path $output "kombify-Homelab$suffix-x64.msi"
$bundlePath = Join-Path $output "kombify-Homelab$suffix-Setup.exe"
$installDirectoryName = if ($DesktopEdition -eq "Cloud") { "homelab-cloud" } else { "homelab" }
$msiUpgradeCode = if ($DesktopEdition -eq "Cloud") { "{E509478A-80C8-4AD4-994E-5D409AD5FB00}" } else { "{F85F01B8-7612-47AB-9666-29BEC1BE0E10}" }
$bundleUpgradeCode = if ($DesktopEdition -eq "Cloud") { "{DB4EAFA7-84CD-4F2B-BFB6-E81427A5F6BC}" } else { "{E832F922-4AEC-4C41-A7B6-9546279CD913}" }
$msiSource = Join-Path $root "installer\wix\Homelab.wxs"
$bundleSource = Join-Path $root "installer\wix\Homelab.Bundle.wxs"

foreach ($required in @(
    (Join-Path $stage "kombify-homelab-client.exe"),
    (Join-Path $stage "Assets\kombify-navy.ico")
)) {
    if (!(Test-Path -LiteralPath $required -PathType Leaf)) {
        throw "Windows client stage is incomplete; missing $required"
    }
}
if ($DesktopEdition -eq "Local" -and !(Test-Path -LiteralPath (Join-Path $stage "homelab.exe") -PathType Leaf)) {
    throw "Standalone Windows client stage is incomplete; missing homelab.exe"
}
if ($DesktopEdition -eq "Cloud" -and (Test-Path -LiteralPath (Join-Path $stage "homelab.exe"))) {
    throw "Connected Windows client stage cannot contain the local Homelab Runtime."
}

New-Item -ItemType Directory -Force -Path $output | Out-Null
if (Test-Path -LiteralPath $intermediate) {
    Remove-Item -LiteralPath $intermediate -Recurse -Force
}
New-Item -ItemType Directory -Force -Path $intermediate | Out-Null
Remove-Item -LiteralPath $msiPath, $bundlePath -Force -ErrorAction SilentlyContinue
New-StageFragment -StagePath $stage -FragmentPath $stageFragment

Write-Host "Building MSI from stage: $stage"
Invoke-Wix @(
    "build",
    "-arch", "x64",
    "-ext", "WixToolset.Firewall.wixext",
    "-intermediatefolder", (Join-Path $intermediate "msi"),
    "-d", "HomelabVersion=$Version",
    "-d", "StageDir=$stage",
    "-d", "DesktopEdition=$DesktopEdition",
    "-d", "DesktopEditionName=$desktopEditionName",
    "-d", "InstallDirectoryName=$installDirectoryName",
    "-d", "MsiUpgradeCode=$msiUpgradeCode",
    $msiSource,
    $stageFragment,
    "-out", $msiPath
)

Write-Host "Building Burn setup.exe from MSI: $msiPath"
Invoke-Wix @(
    "build",
    "-arch", "x64",
    "-ext", "WixToolset.Bal.wixext",
    "-intermediatefolder", (Join-Path $intermediate "bundle"),
    "-d", "HomelabVersion=$Version",
    "-d", "StageDir=$stage",
    "-d", "DesktopEdition=$DesktopEdition",
    "-d", "DesktopEditionName=$desktopEditionName",
    "-d", "InstallDirectoryName=$installDirectoryName",
    "-d", "BundleUpgradeCode=$bundleUpgradeCode",
    "-d", "MsiPath=$msiPath",
    $bundleSource,
    "-out", $bundlePath
)

foreach ($artifact in @($msiPath, $bundlePath)) {
    if (!(Test-Path -LiteralPath $artifact -PathType Leaf)) {
        throw "WiX did not produce the expected artifact: $artifact"
    }
    $item = Get-Item -LiteralPath $artifact
    if ($item.Length -le 0) {
        throw "WiX produced an empty artifact: $artifact"
    }
    Write-Host ("  {0} ({1:N0} bytes)" -f $item.FullName, $item.Length)
}

Write-Host "WiX installer build completed."
