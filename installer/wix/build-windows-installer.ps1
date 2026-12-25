#requires -Version 7.5

<##
.SYNOPSIS
Build the WiX v4 MSI and Burn setup.exe from the staged Windows client.

.DESCRIPTION
The stage is produced by scripts/package-windows-client.ps1. This script does
not build or copy product binaries itself. It creates two scopes per edition
(Cloud adds -Cloud after kombify-Homelab):

  kombify-Homelab-x64.msi           per-user MSI (the default, no administrator rights)
  kombify-Homelab-Setup.exe         per-user Burn setup (the default download)
  kombify-Homelab-Machine-x64.msi   all-users MSI (managed/IT deployment)
  kombify-Homelab-Machine-Setup.exe all-users Burn setup (managed/IT deployment)

This script does not sign. Private Delivery signs the staged first-party
executables before it runs, builds the MSI alone (-Part Msi), signs it, then
builds the Burn setup from that signed MSI (-Part Bundle) so the bundle embeds
the signed MSI. The packager then detaches, signs and reattaches the Burn
engine before the setup itself is signed. Local packaging and the public
self-host export build both parts at once (-Part All) and stay unsigned.
##>

param(
    [Parameter(Mandatory = $true)]
    [string]$StageDir,
    [Parameter(Mandatory = $true)]
    [string]$Version,
    [string]$OutputDir = "dist\windows-client",
    [ValidateSet("Local", "Cloud")][string]$DesktopEdition = "Local",
    # Msi builds only the MSI, Bundle only the Burn setup from the MSI already in
    # OutputDir, All both in one pass (local and public self-host builds).
    [ValidateSet("All", "Msi", "Bundle")][string]$Part = "All"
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

# The setup window of one language, made from the theme: Chinese in its own typeface, because Windows in another language
# draws it with an old one, and Arabic read from the right. A theme measures from the right edge with negative numbers,
# so left and right change places. The pictures stay in the folder above the language's own.
function New-LanguageTheme([string]$ThemePath, [string]$LanguagePath, [string]$Typeface = "", [switch]$RightToLeft) {
    $theme = [xml]::new()
    $theme.PreserveWhitespace = $true
    $theme.Load($ThemePath)
    if ($Typeface) { foreach ($font in $theme.SelectNodes("//*[local-name()='Font']")) { $font.InnerText = $Typeface } }
    foreach ($control in @(if ($RightToLeft) { $theme.SelectNodes("//*[@X]") })) {
        $x = [int]$control.X
        if ([int]$control.Width -gt 0) {
            $control.X = [string](-$x)
        } else {
            $control.X = [string](-[int]$control.Width)
            $control.Width = [string](-$x)
        }
        # SS_RIGHT and LWS_RIGHT.
        if ($control.LocalName -eq "Label") { $control.SetAttribute("HexStyle", "2") }
        if ($control.LocalName -eq "Hypertext") { $control.SetAttribute("HexStyle", "20") }
    }
    foreach ($image in $theme.SelectNodes("//*[@ImageFile]")) { $image.ImageFile = "..\$($image.ImageFile)" }
    $theme.Save($LanguagePath)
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
# Both scopes install the same files. The second MSI takes the finished cabinets of the first instead of compressing
# them again; WiX compares every file's id, size and time before it reuses one.
$cabinets = Join-Path $intermediate "cabinets"
$suffix = if ($DesktopEdition -eq "Cloud") { "-Cloud" } else { "" }
# Local runs without an account, Cloud with the kombify account. People read one name, "Homelab Runtime"
# (D-2026-12-24-18); these identifiers stay in file names, install folders, upgrade codes and registry keys.
$installDirectoryName = if ($DesktopEdition -eq "Cloud") { "homelab-cloud" } else { "homelab" }
# Permanent codes; never regenerate them. The all-users codes are the ones every release up to
# 0.56.x shipped, so an existing all-users installation upgrades only through the -Machine package.
# The per-user packages have their own codes: Burn and Windows Installer then never treat an
# all-users installation as related to a per-user one (which would need elevation to remove it).
$scopes = @(
    [ordered]@{
        Name              = "user"
        InstallScope      = "perUser"
        InstallRoot       = "[LocalAppDataFolder]Programs\"
        MsiPath           = Join-Path $output "kombify-Homelab$suffix-x64.msi"
        BundlePath        = Join-Path $output "kombify-Homelab$suffix-Setup.exe"
        MsiUpgradeCode    = if ($DesktopEdition -eq "Cloud") { "{D386484F-E668-4210-9789-921AB95194A7}" } else { "{8B8F5AE4-C951-4E07-ADF6-93BFF200DE51}" }
        BundleUpgradeCode = if ($DesktopEdition -eq "Cloud") { "{B8C710B8-E348-432D-A10A-F67DC6D2656C}" } else { "{BDA7F7E2-24F1-4AAF-BF07-E1A365C59D58}" }
    },
    [ordered]@{
        Name              = "machine"
        InstallScope      = "perMachine"
        InstallRoot       = "[ProgramFiles6432Folder]"
        MsiPath           = Join-Path $output "kombify-Homelab$suffix-Machine-x64.msi"
        BundlePath        = Join-Path $output "kombify-Homelab$suffix-Machine-Setup.exe"
        MsiUpgradeCode    = if ($DesktopEdition -eq "Cloud") { "{E509478A-80C8-4AD4-994E-5D409AD5FB00}" } else { "{F85F01B8-7612-47AB-9666-29BEC1BE0E10}" }
        BundleUpgradeCode = if ($DesktopEdition -eq "Cloud") { "{DB4EAFA7-84CD-4F2B-BFB6-E81427A5F6BC}" } else { "{E832F922-4AEC-4C41-A7B6-9546279CD913}" }
    }
)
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
    throw "The Windows stage without an account is incomplete; missing homelab.exe"
}
if ($DesktopEdition -eq "Cloud" -and (Test-Path -LiteralPath (Join-Path $stage "homelab.exe"))) {
    throw "The Windows stage with the kombify account cannot contain the local Homelab Runtime."
}

$buildMsi = $Part -ne "Bundle"
$buildBundle = $Part -ne "Msi"
New-Item -ItemType Directory -Force -Path $output | Out-Null
if ($buildMsi) {
    if (Test-Path -LiteralPath $intermediate) {
        Remove-Item -LiteralPath $intermediate -Recurse -Force
    }
    foreach ($scope in $scopes) { Remove-Item -LiteralPath $scope.MsiPath -Force -ErrorAction SilentlyContinue }
} else {
    foreach ($scope in $scopes) {
        if (!(Test-Path -LiteralPath $scope.MsiPath -PathType Leaf)) {
            throw "The Burn setup is built from the MSI beside it; build the MSI first (-Part Msi): $($scope.MsiPath)"
        }
    }
}
New-Item -ItemType Directory -Force -Path $intermediate, $cabinets | Out-Null
foreach ($scope in $scopes) {
    Remove-Item -LiteralPath $scope.BundlePath -Force -ErrorAction SilentlyContinue
    $bundleIntermediate = Join-Path $intermediate "bundle-$($scope.Name)"
    if ($buildBundle -and (Test-Path -LiteralPath $bundleIntermediate)) {
        Remove-Item -LiteralPath $bundleIntermediate -Recurse -Force
    }
}
if ($buildMsi) { New-StageFragment -StagePath $stage -FragmentPath $stageFragment }
$arabicTheme = Join-Path $intermediate "thm-arabic.xml"
$chineseTheme = Join-Path $intermediate "thm-chinese.xml"
if ($buildBundle) {
    $theme = Join-Path $PSScriptRoot "theme\thm.xml"
    New-LanguageTheme -ThemePath $theme -LanguagePath $arabicTheme -RightToLeft
    New-LanguageTheme -ThemePath $theme -LanguagePath $chineseTheme -Typeface "Microsoft YaHei UI"
}

$built = @()
foreach ($scope in $scopes) {
    if ($buildMsi) {
        Write-Host "Building $($scope.InstallScope) MSI from stage: $stage"
        Invoke-Wix @(
            "build",
            "-arch", "x64",
            "-ext", "WixToolset.Firewall.wixext",
            "-intermediatefolder", (Join-Path $intermediate "msi-$($scope.Name)"),
            "-cabcache", $cabinets,
            "-d", "HomelabVersion=$Version",
            "-d", "StageDir=$stage",
            "-d", "DesktopEdition=$DesktopEdition",
            "-d", "InstallDirectoryName=$installDirectoryName",
            "-d", "InstallScope=$($scope.InstallScope)",
            "-d", "MsiUpgradeCode=$($scope.MsiUpgradeCode)",
            $msiSource,
            $stageFragment,
            "-out", $scope.MsiPath
        )
        $built += $scope.MsiPath
    }
    if ($buildBundle) {
        Write-Host "Building $($scope.InstallScope) Burn setup.exe from MSI: $($scope.MsiPath)"
        Invoke-Wix @(
            "build",
            "-arch", "x64",
            "-ext", "WixToolset.Bal.wixext",
            "-intermediatefolder", (Join-Path $intermediate "bundle-$($scope.Name)"),
            "-d", "HomelabVersion=$Version",
            "-d", "StageDir=$stage",
            "-d", "DesktopEdition=$DesktopEdition",
            "-d", "ArabicTheme=$arabicTheme",
            "-d", "ChineseTheme=$chineseTheme",
            "-d", "InstallDirectoryName=$installDirectoryName",
            "-d", "InstallRoot=$($scope.InstallRoot)",
            "-d", "BundleUpgradeCode=$($scope.BundleUpgradeCode)",
            "-d", "MsiPath=$($scope.MsiPath)",
            $bundleSource,
            "-out", $scope.BundlePath
        )
        $built += $scope.BundlePath
    }
}

foreach ($artifact in $built) {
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
