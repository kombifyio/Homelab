#requires -Version 7.5

param(
    [Parameter(Mandatory = $true)][string]$OutputPath,
    [string]$ControllerCatalogOutputPath = "",
    # A signed Guard publication already owns the Linux tree. Build only the
    # native controller catalog/templates when packaging that immutable archive.
    [switch]$ControllerOnly,
    [string]$ExpectedReleaseTag = "",
    [string]$ExpectedLinuxArchiveSHA256 = "",
    # Directory holding <kit>/stack-spec.yaml produced by the SAME pinned
    # StackKits release on Linux. Supplied in CI; when empty the script falls
    # back to generating them with the Windows CLI, which is what a developer
    # running this by hand on a non-elevated workstation gets.
    [string]$SpecTemplatesPath = ""
)

$ErrorActionPreference = "Stop"
if ($ControllerOnly -and [string]::IsNullOrWhiteSpace($ControllerCatalogOutputPath)) {
    throw "ControllerOnly requires ControllerCatalogOutputPath."
}
# An expected value from the signed Guard can only constrain this lock.
# Versions and archive checksums cannot be overridden by packaging arguments.
$matrix = Get-Content -Raw -LiteralPath (Join-Path $PSScriptRoot "os-compat/depot-matrix.json") | ConvertFrom-Json -AsHashtable
$lock = $matrix.stackkits
if ($matrix.schemaVersion -cne "homelab.stackkits-linux-matrix/v1" -or $lock -isnot [System.Collections.IDictionary] -or
    $lock.repository -cne "kombifyio/StackKits" -or $lock.kit -cne "basement-kit" -or $lock.runtimeKit -cne "cloud-kit" -or
    $lock.release -isnot [string] -or $lock.release -cnotmatch '\Av(0|[1-9][0-9]*)(\.(0|[1-9][0-9]*)){2}\z') {
    throw "Invalid StackKits release lock. Run the verified repin."
}
foreach ($key in @("sourceCommit", "publicCommit")) {
    if ($lock[$key] -isnot [string] -or $lock[$key] -cnotmatch '\A[0-9a-f]{40}\z') { throw "Invalid StackKits $key." }
}
foreach ($key in @("archiveSha256", "windowsArchiveSha256", "indexSha256", "compatibilityManifestSha256", "useCaseCatalogSha256")) {
    if ($lock[$key] -isnot [string] -or $lock[$key] -cnotmatch '\A[0-9a-f]{64}\z') { throw "Invalid StackKits $key." }
}
$ReleaseTag = $lock.release
$ReleaseVersion = $ReleaseTag.Substring(1)
$LinuxArchiveSHA256 = $lock.archiveSha256
$WindowsArchiveSHA256 = $lock.windowsArchiveSha256
$ReleaseIndexSHA256 = $lock.indexSha256
$CompatibilityManifestSHA256 = $lock.compatibilityManifestSha256
$linuxName = $lock.archive
$windowsName = "stackkits-$($lock.kit)_${ReleaseVersion}_windows_amd64.zip"
if ($linuxName -cne "stackkits-$($lock.kit)_${ReleaseVersion}_linux_amd64.tar.gz") {
    throw "The Linux bootstrap archive does not match the StackKits release."
}
if ($ControllerOnly -and (!$ExpectedReleaseTag -or !$ExpectedLinuxArchiveSHA256)) {
    throw "ControllerOnly requires the signed Guard release and archive digest."
}
if ($ExpectedReleaseTag -ne "" -and $ExpectedReleaseTag -cne $ReleaseTag) {
    throw "The signed Guard and native controller pin different StackKits releases."
}
if ($ExpectedLinuxArchiveSHA256 -ne "" -and $ExpectedLinuxArchiveSHA256 -cne $LinuxArchiveSHA256) {
    throw "The signed Guard and native controller pin different Linux release archives."
}

# StackKits checks object ownership against TokenOwner, which can differ from
# TokenUser on elevated Windows. Its separate DACL check still grants access
# only to TokenUser; aligning ownership here does not change those access rules.
# Best-effort on purpose: where the two already match this is a no-op, and
# Set-Acl refuses SIDs the caller is not a member of, so a failure here must
# not fail the build - the CLI still enforces its own check either way.
function Set-CustodyOwner {
    param([Parameter(Mandatory = $true)][string]$Path)
    try {
        $tokenOwner = [Security.Principal.WindowsIdentity]::GetCurrent().Owner
        $acl = Get-Acl -LiteralPath $Path
        if ($acl.GetOwner([Security.Principal.SecurityIdentifier]) -eq $tokenOwner) { return }
        $acl.SetOwner($tokenOwner)
        Set-Acl -LiteralPath $Path -AclObject $acl
    } catch {
        Write-Host "custody owner alignment skipped for ${Path}: $($_.Exception.Message)"
    }
}

# Retain both token identities and path ownership when a native init fails.
function Write-CustodyDiagnostics {
    param([Parameter(Mandatory = $true)][string]$Label, [string[]]$Paths)
    try {
        $id = [Security.Principal.WindowsIdentity]::GetCurrent()
        Write-Host "[custody:$Label] token user  = $($id.User.Value)"
        Write-Host "[custody:$Label] token owner = $($id.Owner.Value)"
        Write-Host "[custody:$Label] STACKKIT_CUSTODY_DIR = '$($env:STACKKIT_CUSTODY_DIR)'"
        Write-Host "[custody:$Label] USERPROFILE = '$($env:USERPROFILE)'"
        foreach ($candidate in $Paths) {
            if ([string]::IsNullOrWhiteSpace($candidate)) { continue }
            if (Test-Path -LiteralPath $candidate) {
                $acl = Get-Acl -LiteralPath $candidate
                $sid = $acl.GetOwner([Security.Principal.SecurityIdentifier]).Value
                Write-Host "[custody:$Label] $candidate -> owner $($acl.Owner) ($sid)"
            } else {
                Write-Host "[custody:$Label] $candidate -> absent"
            }
        }
    } catch {
        Write-Host "[custody:$Label] diagnostics failed: $($_.Exception.Message)"
    }
}
$tempRoot = Join-Path ([IO.Path]::GetTempPath()) ("homelab-stackkit-bundle-" + [Guid]::NewGuid().ToString("N"))
New-Item -ItemType Directory -Force -Path $tempRoot | Out-Null
Set-CustodyOwner -Path $tempRoot
$releaseBase = "https://github.com/$($lock.repository)/releases/download/$ReleaseTag"
$releaseIndex = Join-Path $tempRoot "stackkits-release-index-v1.json"
$linuxArchive = Join-Path $tempRoot $linuxName
$windowsArchive = Join-Path $tempRoot $windowsName
$compatibilityManifest = Join-Path $tempRoot "stackkits-compatibility-v1.json"
$linuxRelease = Join-Path $tempRoot "linux-release"
$windowsRelease = Join-Path $tempRoot "windows-release"
$bundleRoot = Join-Path $tempRoot "bundle"
$stackKitRoot = Join-Path $bundleRoot ".stackkit"

function Assert-SHA256([string]$Path, [string]$Expected) {
    $actual = (Get-FileHash -Algorithm SHA256 -LiteralPath $Path).Hash.ToLowerInvariant()
    if ($actual -ne $Expected.ToLowerInvariant()) {
        throw "StackKits release digest mismatch for $(Split-Path -Leaf $Path): $actual"
    }
}

try {
    New-Item -ItemType Directory -Force -Path $tempRoot, $linuxRelease, $windowsRelease, $stackKitRoot | Out-Null
    Invoke-WebRequest -UseBasicParsing "$releaseBase/stackkits-release-index-v1.json" -OutFile $releaseIndex
    Assert-SHA256 $releaseIndex $ReleaseIndexSHA256
    $index = Get-Content -Raw -LiteralPath $releaseIndex | ConvertFrom-Json
    if ($index.schemaVersion -cne "stackkits-release-index/v1" -or $index.release.version -cne $ReleaseTag -or
        $index.release.repository -ne $lock.repository) {
        throw "The published index does not match the StackKits release."
    }
    foreach ($platform in @("linux", "windows")) {
        $assets = @($index.assets | Where-Object { $_.kit -ceq $lock.kit -and $_.platform.os -ceq $platform -and $_.platform.arch -ceq "amd64" })
        $expectedName = if ($platform -eq "linux") { $linuxName } else { $windowsName }
        $expectedDigest = if ($platform -eq "linux") { $LinuxArchiveSHA256 } else { $WindowsArchiveSHA256 }
        if ($assets.Count -ne 1 -or $assets[0].version -cne $ReleaseTag -or $assets[0].channel -cne "stable" -or
            $assets[0].archive.name -cne $expectedName -or $assets[0].archive.sha256 -cne $expectedDigest) {
            throw "StackKits $platform archive differs from the published release index."
        }
    }
    if (-not $ControllerOnly) {
        Invoke-WebRequest -UseBasicParsing "$releaseBase/$linuxName" -OutFile $linuxArchive
    }
    Invoke-WebRequest -UseBasicParsing "$releaseBase/$windowsName" -OutFile $windowsArchive
    Invoke-WebRequest -UseBasicParsing "$releaseBase/stackkits-compatibility-v1.json" -OutFile $compatibilityManifest
    if (-not $ControllerOnly) { Assert-SHA256 $linuxArchive $LinuxArchiveSHA256 }
    Assert-SHA256 $windowsArchive $WindowsArchiveSHA256
    Assert-SHA256 $compatibilityManifest $CompatibilityManifestSHA256
    $compatibility = Get-Content -Raw -LiteralPath $compatibilityManifest | ConvertFrom-Json
    if ($compatibility.schemaVersion -cne "stackkits-compatibility/v1" -or $compatibility.release.tag -cne $ReleaseTag -or
        $compatibility.release.version -cne $ReleaseVersion -or $compatibility.release.sourceSha -cne $lock.sourceCommit -or
        $compatibility.release.publicSourceSha -cne $lock.publicCommit) {
        throw "StackKits compatibility manifest does not match $ReleaseTag."
    }
    if (-not $ControllerOnly) {
        tar --extract --gzip --file $linuxArchive --directory $linuxRelease
        if ($LASTEXITCODE -ne 0) { throw "Could not extract the pinned Linux StackKits release." }
    }
    Expand-Archive -LiteralPath $windowsArchive -DestinationPath $windowsRelease

    $linuxBinary = Join-Path $linuxRelease "stackkit"
    $windowsBinary = Join-Path $windowsRelease "stackkit.exe"
    if ((!$ControllerOnly -and !(Test-Path -LiteralPath $linuxBinary -PathType Leaf)) -or !(Test-Path -LiteralPath $windowsBinary -PathType Leaf)) {
        throw "Pinned StackKits release is missing its platform executable."
    }

    # The Windows executable ships even when Linux has already authored
    # every template. Check its build before writing controller artifacts.
    $identity = @(& $windowsBinary --no-log version)
    if ($LASTEXITCODE -ne 0 -or $identity.Count -lt 2 -or $identity[0] -cne "stackkit version $ReleaseVersion" -or
        ([string]$identity[1]).Trim() -cne "Git commit: $($lock.publicCommit)") {
        throw "Windows CLI identity differs from the published StackKits release."
    }

    if (![string]::IsNullOrWhiteSpace($ControllerCatalogOutputPath)) {
        $resolvedCatalog = [IO.Path]::GetFullPath($ControllerCatalogOutputPath)
        if (Test-Path -LiteralPath $resolvedCatalog) { Remove-Item -Recurse -Force -LiteralPath $resolvedCatalog }
        New-Item -ItemType Directory -Force -Path $resolvedCatalog | Out-Null
        # `foundation`, not `base`: StackKits renamed the shared CUE schema
        # package in 300b5e6b and ships no `base` directory any more, so this
        # list threw on the first entry for every pinned release since.
        foreach ($catalogEntry in @("foundation", "basement-kit", "modules", "cue.mod", "addons")) {
            $catalogSource = Join-Path $windowsRelease $catalogEntry
            if (!(Test-Path -LiteralPath $catalogSource -PathType Container)) {
                throw "Pinned StackKits release is missing controller catalog directory $catalogEntry."
            }
            Copy-Item -Recurse -Force -LiteralPath $catalogSource -Destination (Join-Path $resolvedCatalog $catalogEntry)
        }
        # StackKits replaced its single LICENSE with LICENSE-APACHE,
        # LICENSE-GPL-3.0-or-later and LICENSING.md; carry whatever license
        # files the pinned release ships instead of one fixed name.
        $licenseFiles = @(Get-ChildItem -LiteralPath $windowsRelease -File | Where-Object { $_.Name -like "LICENSE*" -or $_.Name -eq "LICENSING.md" })
        if ($licenseFiles.Count -eq 0) {
            throw "Pinned StackKits release carries no license file."
        }
        foreach ($licenseFile in $licenseFiles) {
            Copy-Item -Force -LiteralPath $licenseFile.FullName -Destination (Join-Path $resolvedCatalog $licenseFile.Name)
        }
        Copy-Item -Force -LiteralPath $compatibilityManifest -Destination (Join-Path $resolvedCatalog "stackkits-compatibility-v1.json")
        $controllerBinaryDir = Join-Path $resolvedCatalog "bin"
        New-Item -ItemType Directory -Force -Path $controllerBinaryDir | Out-Null
        Copy-Item -Force -LiteralPath $windowsBinary -Destination (Join-Path $controllerBinaryDir "stackkit.exe")
        # Retain the verified cross-platform provenance for controller-side
        # address planning during later Advanced change sets. Runtime admission
        # rechecks this exact executable and the Linux target's release identity.
        $controllerAddressPlanner = [ordered]@{
            schemaVersion = "homelab.controller-address-planner/v1"
            linuxArchiveSha256 = $LinuxArchiveSHA256
            controller = [ordered]@{
                schemaVersion = "homelab.stackkit-release-pin/v2"
                # The planner and its Linux target serve the same runtime
                # kit. Both executables came from the bootstrap kit archives.
                kit = $lock.runtimeKit
                version = $ReleaseTag
                platform = [ordered]@{ os = "windows"; arch = "amd64" }
                archiveSha256 = $WindowsArchiveSHA256
                indexSha256 = $ReleaseIndexSHA256
                binarySha256 = (Get-FileHash -Algorithm SHA256 -LiteralPath $windowsBinary).Hash.ToLowerInvariant()
                binaryPath = "bin/stackkit.exe"
            }
        }
        $controllerAddressPlanner | ConvertTo-Json -Depth 5 -Compress | Set-Content -Encoding utf8NoBOM -LiteralPath (Join-Path $resolvedCatalog "stackkits-controller-address-planner.json")
    }

    if (-not $ControllerOnly) {
        $binaryDir = Join-Path $stackKitRoot "bin"
        New-Item -ItemType Directory -Force -Path $binaryDir | Out-Null
        Copy-Item -LiteralPath $linuxBinary -Destination (Join-Path $binaryDir "stackkit")
        Copy-Item -LiteralPath $compatibilityManifest -Destination (Join-Path $stackKitRoot "stackkits-compatibility-v1.json")
    }

    $prebuiltTemplates = ""
    if (-not [string]::IsNullOrWhiteSpace($SpecTemplatesPath)) {
        $prebuiltTemplates = [IO.Path]::GetFullPath($SpecTemplatesPath)
        if (-not (Test-Path -LiteralPath $prebuiltTemplates -PathType Container)) {
            throw "SpecTemplatesPath '$prebuiltTemplates' does not exist."
        }
        $receipt = Get-Content -Raw -LiteralPath (Join-Path $prebuiltTemplates "stackkits-template-receipt.json") | ConvertFrom-Json -AsHashtable
        if ($receipt.release -cne $ReleaseTag -or $receipt.archiveSha256 -cne $LinuxArchiveSHA256 -or $receipt.indexSha256 -cne $ReleaseIndexSHA256) {
            throw "Prebuilt templates were not authored by the pinned Linux release."
        }
        Write-Host "Using spec templates prepared by the pinned Linux release: $prebuiltTemplates"
    }

    foreach ($kit in @("basement-kit", "cloud-kit", "modern-homelab")) {
        $templateWork = Join-Path $tempRoot ("template-work-" + $kit)
        New-Item -ItemType Directory -Force -Path $templateWork | Out-Null
        Set-CustodyOwner -Path $templateWork
        # Take the custody location out of the guesswork: the CLI offers this
        # override, so point it at a directory this script creates and owns.
        $custodyDir = Join-Path $templateWork ".stackkit-custody"
        New-Item -ItemType Directory -Force -Path $custodyDir | Out-Null
        Set-CustodyOwner -Path $custodyDir
        $env:STACKKIT_CUSTODY_DIR = $custodyDir
        Write-CustodyDiagnostics -Label $kit -Paths @(
            [IO.Path]::GetTempPath(),
            $tempRoot,
            $templateWork,
            $custodyDir,
            (Join-Path $env:USERPROFILE ".stackkit"),
            (Join-Path $env:LOCALAPPDATA "stackkit")
        )
        if ($prebuiltTemplates -ne "") {
            # The templates are platform-independent YAML produced by the same
            # pinned release, so the Windows CLI never has to run here. That
            # matters: StackKits refuses to write custody state on an elevated
            # runner (kombify-Techstack-uxss), and every attempt to satisfy
            # that check from this side failed, while the container build has
            # been generating these three templates on Linux all along.
            $source = Join-Path $prebuiltTemplates ($kit + "/stack-spec.yaml")
            if (-not (Test-Path -LiteralPath $source -PathType Leaf)) {
                throw "prepared spec template for $kit is missing at $source"
            }
            Assert-SHA256 $source $receipt.templates[$kit]
            Copy-Item -Force -LiteralPath $source -Destination (Join-Path $templateWork "stack-spec.yaml")
        } else {
        Push-Location $templateWork
        try {
            # Keep native catalog defaults and the template domain rule aligned
            # with the Docker template stage: init refuses a reserved --domain,
            # remote access is the default for every kit (D-2026-12-16-06) so
            # Basement opts into its offline lab.home template through
            # STACKKIT_LOCAL_ONLY, and Cloud and Modern require the
            # kombify-owned placeholder the projection never lets a deployment
            # inherit.
            $localOnly = "0"
            $authoringArgs = @("--api-version", "stackkit/v2alpha2", "--catalog-defaults")
            switch ($kit) {
                "basement-kit" { $localOnly = "1"; $authoringArgs += "--local-only" }
                "cloud-kit" { $authoringArgs += @("--address-zone", "custom-domain", "--domain", "template.smoke.stackkit.cc") }
                "modern-homelab" { $authoringArgs += @("--address-zone", "custom-domain", "--domain", "template.smoke.stackkit.cc") }
                default { throw "Unsupported StackKits template kit: $kit" }
            }
            # A template is not a host install: keep Basement's placement
            # admission off this runner's public address.
            $env:STACKKIT_NETWORK_ENV = "home"
            $env:STACKKIT_LOCAL_ONLY = $localOnly
            & $windowsBinary --no-log init $kit --non-interactive --name homelab-spec-template --owner-source=local --owner-email owner@smoke.stackkit.cc --owner-username owner @authoringArgs
            if ($LASTEXITCODE -ne 0) { throw "StackKits template initialization failed for $kit." }
        } finally {
            Remove-Item Env:STACKKIT_NETWORK_ENV -ErrorAction SilentlyContinue
            Remove-Item Env:STACKKIT_LOCAL_ONLY -ErrorAction SilentlyContinue
            Pop-Location
        }
        }
        $template = Get-Content -Raw -LiteralPath (Join-Path $templateWork "stack-spec.yaml") | ConvertFrom-Json
        if ($template.apiVersion -ne "stackkit/v2alpha2" -or $template.kind -ne "StackSpec" -or $template.kit.slug -ne $kit) {
            throw "StackKits template for $kit must be a native stackkit/v2alpha2 StackSpec."
        }
        if (-not $ControllerOnly) {
            $templateDir = Join-Path $stackKitRoot ("spec-templates\" + $kit)
            New-Item -ItemType Directory -Force -Path $templateDir | Out-Null
            Copy-Item -LiteralPath (Join-Path $templateWork "stack-spec.yaml") -Destination (Join-Path $templateDir "stack-spec.yaml")
        }
        if (![string]::IsNullOrWhiteSpace($ControllerCatalogOutputPath)) {
            $controllerTemplateDir = Join-Path $resolvedCatalog ("spec-templates\" + $kit)
            New-Item -ItemType Directory -Force -Path $controllerTemplateDir | Out-Null
            Copy-Item -LiteralPath (Join-Path $templateWork "stack-spec.yaml") -Destination (Join-Path $controllerTemplateDir "stack-spec.yaml")
        }
    }

    if ($ControllerOnly) {
        Write-Host "StackKits native controller catalog: $resolvedCatalog"
        return
    }
    $binarySHA256 = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $binaryDir "stackkit")).Hash.ToLowerInvariant()
    $pin = [ordered]@{
        schemaVersion = "homelab.stackkit-release-pin/v2"
        kit = $lock.runtimeKit
        version = $ReleaseTag
        platform = [ordered]@{ os = "linux"; arch = "amd64" }
        archiveSha256 = $LinuxArchiveSHA256
        indexSha256 = $ReleaseIndexSHA256
        binarySha256 = $binarySHA256
        binaryPath = "/app/.stackkit/bin/stackkit"
    }
    $pin | ConvertTo-Json -Depth 4 -Compress | Set-Content -Encoding UTF8 -LiteralPath (Join-Path $stackKitRoot "stackkits-release-pin.json")

    $resolvedOutput = [IO.Path]::GetFullPath($OutputPath)
    New-Item -ItemType Directory -Force -Path (Split-Path -Parent $resolvedOutput) | Out-Null
    if (Test-Path -LiteralPath $resolvedOutput) { Remove-Item -Force -LiteralPath $resolvedOutput }
    $gitTar = Join-Path (Split-Path -Parent (Split-Path -Parent (Get-Command git).Source)) "usr\bin\tar.exe"
    if (!(Test-Path -LiteralPath $gitTar -PathType Leaf)) {
        throw "Git for Windows tar is required to preserve executable Linux bundle permissions."
    }
    $gitTools = Split-Path -Parent $gitTar
    $cygpath = Join-Path $gitTools "cygpath.exe"
    $tarOutput = (& $cygpath -u $resolvedOutput).Trim()
    $tarRoot = (& $cygpath -u $bundleRoot).Trim()
    $previousPath = $env:PATH
    try {
        $env:PATH = "$gitTools;$previousPath"
        & $gitTar --create --gzip --mode=0755 --file $tarOutput --directory $tarRoot .stackkit
    } finally {
        $env:PATH = $previousPath
    }
    if ($LASTEXITCODE -ne 0 -or !(Test-Path -LiteralPath $resolvedOutput -PathType Leaf)) {
        throw "Could not create the StackKits Linux release bundle."
    }
    Write-Host "StackKits Linux bundle: $resolvedOutput"
} finally {
    if (Test-Path -LiteralPath $tempRoot) { Remove-Item -Recurse -Force -LiteralPath $tempRoot }
}
