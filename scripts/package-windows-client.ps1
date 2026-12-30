#requires -Version 7.5

param(
    [string]$Configuration = "Release",
    [string]$Runtime = "win-x64",
    [string]$Version = "",
    [ValidateSet("Local", "Cloud")][string]$DesktopEdition = "Local",
    [string]$RuntimeExe = "",
    [string]$LinuxRuntimeExe = "",
    [string]$GuardReleaseDirectory = "",
    [string]$GuardReleaseTool = "",
    [string]$OutputDir = "dist\windows-client",
    # Spec templates produced by the same pinned StackKits release on Linux.
    # Passed through to the bundle builder so the Windows CLI never has to
    # generate them here; see kombify-Techstack-uxss.
    [string]$SpecTemplatesPath = "",
    # The desktop Companion installer this client carries: the newest published release, resolved and
    # verified by scripts/read-companion-installer.ps1, which writes companion-carry.json (version, size,
    # sha256 the release published) beside the MSI. This script verifies it again, embeds that file in the
    # client and stages both. A build without it (the public export, a development build) carries no
    # Companion and the client then shows no Companion tab unless one is already installed. Nothing is
    # downloaded here.
    [string]$CompanionInstaller = "",
    # The Ubuntu WSL root filesystem the isolated Home Node distribution is
    # imported from (staged as home-node\ubuntu-base-amd64.tar.gz). It comes
    # from scripts/read-home-node-rootfs.ps1, which pins the release by exact
    # version and SHA-256 and writes home-node-rootfs-carry.json beside it; this
    # script verifies the file against that record again and stages both, and a
    # missing record, size or digest mismatch fails the build. A build without
    # it (the public export, a development build) still installs; the Home Node
    # dialog then asks for a repair instead of importing. Nothing is downloaded here.
    [string]$HomeNodeRootfs = "",
    # Connected edition only: a prebuilt kombify-homelab-cloud-updater.exe (Delivery builds it with the
    # runtime pair, where the Go toolchain and private modules are available). Empty builds it here.
    [string]$CloudUpdaterExe = "",
    # All is the local, pull-request and public self-host path: it stages,
    # zips, builds the MSI and Burn setup and writes UNSIGNED-WINDOWS-RELEASE.txt.
    # Private Delivery signs between separate passes (platform-o5ul20):
    #   Stage     stage the client; Delivery signs the staged first-party PE files
    #   Archive   zip the signed stage and build the MSI; Delivery signs the MSI
    #   Bundle    build the Burn setup from the signed MSI, so the setup embeds the
    #             signed MSI, and detach its engine; Delivery signs the engine
    #   Reattach  reattach the signed engine to the setup; Delivery signs the setup
    #   Checksums hash what is published, after every signature
    # A Burn setup with an attached container must never be signed in place without
    # the detach/reattach of its engine: the signature breaks the container offsets
    # and the setup then fails with "Failed to resolve source for payload".
    [ValidateSet("All", "Stage", "Archive", "Bundle", "Reattach", "Checksums")]
    [string]$Phase = "All",
    # Signed Delivery omits UNSIGNED-WINDOWS-RELEASE.txt. Leave this off for
    # local and public self-host invocations.
    [switch]$SignedRelease
)

$ErrorActionPreference = "Stop"
if ($PSVersionTable.PSVersion.Major -ge 7) {
    $PSNativeCommandUseErrorActionPreference = $true
}
$hasRuntimeInputs = @($RuntimeExe, $LinuxRuntimeExe) |
    Where-Object { -not [string]::IsNullOrWhiteSpace($_) }
if ($hasRuntimeInputs.Count -ne 0 -and $hasRuntimeInputs.Count -ne 2) {
    throw "Prebuilt Windows and Linux runtimes must be supplied together."
}
if ($DesktopEdition -eq "Cloud" -and $hasRuntimeInputs.Count -ne 0) {
    throw "The installer with the kombify account cannot contain a local product runtime."
}
if ($DesktopEdition -ne "Cloud" -and -not [string]::IsNullOrWhiteSpace($CloudUpdaterExe)) {
    throw "Only the installer with the kombify account carries the Cloud update verifier."
}
$root = Resolve-Path (Join-Path $PSScriptRoot "..")
$sourceRevision = (& git -C $root rev-parse HEAD).Trim()
if ($LASTEXITCODE -ne 0 -or $sourceRevision -notmatch '^[0-9a-f]{40}$') {
    throw "Windows client packaging requires an exact Git source revision."
}
$publicProfile = Test-Path -LiteralPath (Join-Path $root ".homelab-public-export.json")
if ($DesktopEdition -eq "Local" -and $publicProfile -and [string]::IsNullOrWhiteSpace($GuardReleaseDirectory)) {
    throw "Public Local packaging requires the exact-source signed Guard publication."
}
$signedGuardDirectory = ""
if (-not [string]::IsNullOrWhiteSpace($GuardReleaseDirectory)) {
    if ($DesktopEdition -ne "Local" -or [string]::IsNullOrWhiteSpace($GuardReleaseTool)) {
        throw "A signed Guard seed requires Local packaging and its canonical release verifier."
    }
    $signedGuardDirectory = (Resolve-Path -LiteralPath $GuardReleaseDirectory).Path
    $verifier = (Resolve-Path -LiteralPath $GuardReleaseTool).Path
    & $verifier verify $signedGuardDirectory --expected-source $sourceRevision --require-runtime-bundles
    if ($LASTEXITCODE -ne 0) { throw "The signed Guard publication does not match this source/runtime." }
    $signedManifest = Get-Content -Raw -LiteralPath (Join-Path $signedGuardDirectory "release-manifest.json") | ConvertFrom-Json
}
# Pre-1.0 packaging produces the requested artifacts only. The optional
# client checks remain independent diagnostics and are not release dependencies.
$project = Join-Path $root "clients\windows\Kombify.Homelab.Client\Kombify.Homelab.Client.csproj"
$editionDir = if ($DesktopEdition -eq "Cloud") { "windows-client-cloud" } else { "windows-client" }
if ($DesktopEdition -eq "Cloud" -and $OutputDir -eq "dist\windows-client") { $OutputDir = "dist\windows-client-cloud" }
$publishDir = Join-Path $root "dist\$editionDir\native"
$stageDir = Join-Path $root "dist\$editionDir\stage"
$zipDir = Join-Path $root $OutputDir
$safeDistRoot = [IO.Path]::GetFullPath((Join-Path $root "dist"))
foreach ($target in @($publishDir, $stageDir)) {
    $absolute = [IO.Path]::GetFullPath($target)
    if (!$absolute.StartsWith($safeDistRoot + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) {
        throw "Packaging target escapes the workspace dist directory: $absolute"
    }
}

if ([string]::IsNullOrWhiteSpace($Version)) {
    # The public source tree carries its version in a generated VERSION file.
    $versionFile = Join-Path $root "VERSION"
    if (Test-Path -LiteralPath $versionFile -PathType Leaf) {
        $Version = (Get-Content -Raw -LiteralPath $versionFile).Trim()
    } else {
        try {
            $Version = & node (Join-Path $PSScriptRoot "release-version.mjs") local $sourceRevision
            if ($LASTEXITCODE -ne 0) { throw "Version lookup failed." }
        } catch {
            throw "Cannot resolve the Homelab version from this source. Check origin/main and the release tags or specify -Version."
        }
    }
    if ($Version -cnotmatch '^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$') {
        throw "The Homelab source must provide a numeric MAJOR.MINOR.PATCH version."
    }
}

$runStage = $Phase -eq "All" -or $Phase -eq "Stage"
$runArchive = $Phase -eq "All" -or $Phase -eq "Archive"
$runReattach = $Phase -eq "Reattach"
$runChecksums = $Phase -eq "All" -or $Phase -eq "Checksums"
$suffix = if ($DesktopEdition -eq "Cloud") { "-Cloud" } else { "" }
$zipName = if ($DesktopEdition -eq "Cloud") { "kombify-homelab-cloud-client_${Version}_Windows_x86_64.zip" } else { "kombify-homelab-client_${Version}_Windows_x86_64.zip" }
$zipPath = Join-Path $zipDir $zipName
# The per-user MSI and setup are the default downloads (no administrator rights); the -Machine
# pair is the all-users package for managed/IT deployment (platform-o5ul20).
$msiPath = Join-Path $zipDir "kombify-Homelab$suffix-x64.msi"
$setupPath = Join-Path $zipDir "kombify-Homelab$suffix-Setup.exe"
$machineMsiPath = Join-Path $zipDir "kombify-Homelab$suffix-Machine-x64.msi"
$machineSetupPath = Join-Path $zipDir "kombify-Homelab$suffix-Machine-Setup.exe"
$msiPaths = @($msiPath, $machineMsiPath)
$setupPaths = @($setupPath, $machineSetupPath)
$peSignListName = "first-party-pe-sign-list.txt"
# Delivery sign lists (names only, one per signing pass) and the detached Burn engine.
$msiSignListName = "msi-sign-list.txt"
$engineSignListName = "bundle-engine-sign-list.txt"
$bundleSignListName = "bundle-sign-list.txt"
$engineDir = Join-Path $zipDir "burn-engine"
function Get-EnginePath([string]$SetupFile) {
    Join-Path $engineDir ([IO.Path]::GetFileNameWithoutExtension($SetupFile) + "-engine.exe")
}
function Write-SignList([string]$Path, [string[]]$Names) {
    $listUtf8 = New-Object System.Text.UTF8Encoding $false
    [System.IO.File]::WriteAllText($Path, (($Names -join "`n") + "`n"), $listUtf8)
}

if ($runStage) {
if (Test-Path $publishDir) { Remove-Item -Recurse -Force $publishDir }
if (Test-Path $stageDir) { Remove-Item -Recurse -Force $stageDir }
New-Item -ItemType Directory -Force -Path $publishDir, $stageDir, $zipDir | Out-Null

$companionSource = $null
$companionCarryFile = $null
$companion = $null
$companionPublishArgs = @()
if (-not [string]::IsNullOrWhiteSpace($CompanionInstaller)) {
    $companionSource = (Resolve-Path -LiteralPath $CompanionInstaller -ErrorAction Stop).Path
    if (!(Test-Path -LiteralPath $companionSource -PathType Leaf)) { throw "CompanionInstaller ($CompanionInstaller) is not a file." }
    $companionCarryFile = Join-Path (Split-Path -Parent $companionSource) "companion-carry.json"
    if (!(Test-Path -LiteralPath $companionCarryFile -PathType Leaf)) {
        throw "No companion-carry.json beside ${companionSource}: the Companion installer must come from scripts/read-companion-installer.ps1."
    }
    $companion = Get-Content -Raw -LiteralPath $companionCarryFile | ConvertFrom-Json
    if ($companion.file -notmatch '^[A-Za-z0-9._-]+\.msi$' -or $companion.sha256 -notmatch '^[0-9a-f]{64}$' -or [long]$companion.size -le 0) {
        throw "companion-carry.json needs a plain .msi file name, a lowercase sha256 and a size."
    }
    if ((Split-Path -Leaf $companionSource) -ne $companion.file) {
        throw "The Companion installer is $(Split-Path -Leaf $companionSource), companion-carry.json names $($companion.file). Refusing to carry it."
    }
    if ((Get-Item -LiteralPath $companionSource).Length -ne [long]$companion.size) {
        throw "The Companion installer is not the resolved $($companion.size) bytes. Refusing to carry it."
    }
    $companionActual = (Get-FileHash -Algorithm SHA256 -LiteralPath $companionSource).Hash.ToLowerInvariant()
    if ($companionActual -ne $companion.sha256) {
        throw "Checksum mismatch for the Companion installer (expected $($companion.sha256), got $companionActual). Refusing to carry it."
    }
    # The client hands the carried version to CompanionInstaller, which compares it with what Windows Installer
    # reports, and recognizes the product by its UpgradeCode: both must be the MSI's own (Property table).
    if ($companion.version -notmatch '^\d+\.\d+\.\d+$') { throw "companion-carry.json version must be major.minor.build." }
    $companionProductVersion = & (Join-Path $PSScriptRoot "msi-property.ps1") -Path $companionSource -Property ProductVersion
    if ($companionProductVersion -ne $companion.version) {
        throw "The Companion installer's ProductVersion is $companionProductVersion, the resolved release says $($companion.version). Refusing to carry it."
    }
    $companionUpgradeCode = & (Join-Path $PSScriptRoot "msi-property.ps1") -Path $companionSource -Property UpgradeCode
    if ($companionUpgradeCode -ne "{16167BF4-5DFC-4CF5-8A93-5F89D0F72B39}") {
        throw "The Companion installer's UpgradeCode is $companionUpgradeCode, not the one the client installs by. Refusing to carry it."
    }
    $companionPublishArgs = @("-p:CompanionCarryFile=$companionCarryFile")
    Write-Host "COMPANION_CARRIED version=$($companion.version) file=$($companion.file) size=$($companion.size) sha256=$($companion.sha256)"
}

dotnet publish $project -c $Configuration -r $Runtime --self-contained true -o $publishDir `
    -p:PublishSingleFile=true `
    -p:IncludeNativeLibrariesForSelfExtract=true `
    -p:EnableCompressionInSingleFile=true `
    -p:Version=$Version `
    -p:DesktopEdition=$DesktopEdition `
    @companionPublishArgs
if ($LASTEXITCODE -ne 0) { throw "dotnet publish failed with exit code $LASTEXITCODE" }
Copy-Item -Recurse -Force -Path (Join-Path $publishDir "*") -Destination $stageDir

if ($DesktopEdition -eq "Cloud") {
    $cloudUpdaterStage = Join-Path $stageDir "kombify-homelab-cloud-updater.exe"
    if (-not [string]::IsNullOrWhiteSpace($CloudUpdaterExe)) {
        $cloudUpdaterSource = (Resolve-Path -LiteralPath $CloudUpdaterExe -ErrorAction Stop).Path
        $cloudUpdaterMagic = [IO.File]::ReadAllBytes($cloudUpdaterSource)[0..1]
        if ($cloudUpdaterMagic[0] -ne 0x4D -or $cloudUpdaterMagic[1] -ne 0x5A) { throw "CloudUpdaterExe is not a Windows PE binary." }
        Copy-Item -LiteralPath $cloudUpdaterSource -Destination $cloudUpdaterStage
    } else {
        & (Join-Path $PSScriptRoot "build-windows-cloud-updater.ps1") -Version $Version -OutputPath $cloudUpdaterStage
        if ($LASTEXITCODE -ne 0) { throw "Cloud update verifier packaging failed with exit code $LASTEXITCODE" }
    }
    Copy-Item -LiteralPath (Join-Path $root "THIRD-PARTY-NOTICES.md") -Destination $stageDir
}

if ($DesktopEdition -eq "Local") {
$runtimeDestination = Join-Path $stageDir "homelab.exe"
$linuxRuntimeDestination = Join-Path $stageDir "homelab-linux-amd64"
if ($hasRuntimeInputs.Count -eq 2) {
    $runtimeExePath = Resolve-Path $RuntimeExe
    $linuxRuntimeExePath = Resolve-Path $LinuxRuntimeExe
    Copy-Item -Force -Path $runtimeExePath -Destination $runtimeDestination
    Copy-Item -Force -Path $linuxRuntimeExePath -Destination $linuxRuntimeDestination
} else {
    & (Join-Path $PSScriptRoot "build-windows-runtime-pair.ps1") `
        -Version $Version `
        -SourceRevision $sourceRevision `
        -WindowsOutputPath $runtimeDestination `
        -LinuxOutputPath $linuxRuntimeDestination
}

Copy-Item -Force -Path (Join-Path $root "scripts\install-windows-client.ps1") -Destination $stageDir
& (Join-Path $PSScriptRoot "new-windows-postgres-bundle.ps1") -OutputDirectory (Join-Path $stageDir "postgres")
Copy-Item -Force -Path (Join-Path $root "install.sh") -Destination (Join-Path $stageDir "install.sh")
Copy-Item -Force -Path (Join-Path $root "install.ps1") -Destination (Join-Path $stageDir "install.ps1")
$bundleArgs = @{
    OutputPath                  = (Join-Path $stageDir "stackkit-release-linux-amd64.tar.gz")
    ControllerCatalogOutputPath = (Join-Path $stageDir "stackkits")
}
if (-not [string]::IsNullOrWhiteSpace($SpecTemplatesPath)) {
    $bundleArgs.SpecTemplatesPath = $SpecTemplatesPath
}
if ($signedGuardDirectory -ne "" -and $signedManifest.version -ne $Version) {
    throw "The signed Guard version must match the product being packaged."
}
if ($signedGuardDirectory -ne "") {
    $bundleArgs.ControllerOnly = $true
    $bundleArgs.ExpectedReleaseTag = $signedManifest.stackkits.version
    $bundleArgs.ExpectedLinuxArchiveSHA256 = $signedManifest.stackkits.archiveSha256
}
& (Join-Path $PSScriptRoot "new-windows-stackkit-bundle.ps1") @bundleArgs
if ($LASTEXITCODE -ne 0) { throw "StackKits Linux bundle build failed with exit code $LASTEXITCODE" }
if ($signedGuardDirectory -ne "") {
    $seedDestination = Join-Path $stageDir "guard-release"
    New-Item -ItemType Directory -Force -Path $seedDestination | Out-Null
    foreach ($asset in @("release-manifest.json", "release-manifest.sigstore.json", "release-manifest-seed.json", "release-manifest-seed.sigstore.json", "homelab-linux-amd64", "homelab-linux-amd64.sigstore.json", "homelab-linux-arm64", "homelab-linux-arm64.sigstore.json", "stackkit-runtime-linux-amd64.tar.gz", "stackkit-runtime-linux-arm64.tar.gz")) {
        Copy-Item -Force -LiteralPath (Join-Path $signedGuardDirectory $asset) -Destination (Join-Path $seedDestination $asset)
    }
    # The consumer serves the producer's exact archive, never a Windows repack.
    Copy-Item -Force -LiteralPath (Join-Path $seedDestination "stackkit-runtime-linux-amd64.tar.gz") -Destination $bundleArgs.OutputPath
    Copy-Item -Force -LiteralPath (Join-Path $seedDestination "homelab-linux-amd64") -Destination $linuxRuntimeDestination
    $metadataDirectory = [IO.Path]::GetFullPath((Join-Path $stageDir "signed-runtime-metadata"))
    if (!$metadataDirectory.StartsWith($safeDistRoot + [IO.Path]::DirectorySeparatorChar, [StringComparison]::OrdinalIgnoreCase)) {
        throw "Signed runtime metadata target escapes the workspace dist directory."
    }
    New-Item -ItemType Directory -Force -Path $metadataDirectory | Out-Null
    try {
        tar --extract --gzip --file $bundleArgs.OutputPath --directory $metadataDirectory .stackkit/stackkits-release-pin.json .stackkit/stackkits-use-case-catalog-v1.json .stackkit/stackkits-advanced-operations-v1.json
        if ($LASTEXITCODE -ne 0) { throw "Could not read the verified runtime catalogs." }
        $linuxPin = Get-Content -Raw -LiteralPath (Join-Path $metadataDirectory ".stackkit\stackkits-release-pin.json") | ConvertFrom-Json
        $controllerPlanner = Get-Content -Raw -LiteralPath (Join-Path $bundleArgs.ControllerCatalogOutputPath "stackkits-controller-address-planner.json") | ConvertFrom-Json
        $lock = (Get-Content -Raw -LiteralPath (Join-Path $PSScriptRoot "os-compat/depot-matrix.json") | ConvertFrom-Json).stackkits
        if ($linuxPin.schemaVersion -cne "homelab.stackkit-release-pin/v2" -or $linuxPin.platform.os -cne "linux" -or
            $linuxPin.platform.arch -cne "amd64" -or $linuxPin.kit -cne $lock.runtimeKit -or
            $linuxPin.kit -cne $controllerPlanner.controller.kit -or
            $controllerPlanner.controller.platform.os -cne "windows" -or $controllerPlanner.controller.platform.arch -cne "amd64" -or
            $controllerPlanner.controller.archiveSha256 -cne $lock.windowsArchiveSha256 -or
            $linuxPin.version -cne $controllerPlanner.controller.version -or $linuxPin.version -cne $lock.release -or
            $linuxPin.archiveSha256 -cne $controllerPlanner.linuxArchiveSha256 -or $linuxPin.archiveSha256 -cne $lock.archiveSha256 -or
            $linuxPin.binarySha256 -cne $signedManifest.stackkits.binarySha256 -or
            $linuxPin.indexSha256 -cne $controllerPlanner.controller.indexSha256 -or $linuxPin.indexSha256 -cne $lock.indexSha256) {
            throw "The signed Guard and native controller pin different StackKits releases."
        }
        $catalogHash = (Get-FileHash -Algorithm SHA256 -LiteralPath (Join-Path $metadataDirectory ".stackkit\stackkits-use-case-catalog-v1.json")).Hash.ToLowerInvariant()
        if ($catalogHash -cne $lock.useCaseCatalogSha256) { throw "The signed Guard catalog differs from the release lock." }
        foreach ($catalog in @("stackkits-use-case-catalog-v1.json", "stackkits-advanced-operations-v1.json")) {
            Copy-Item -Force -LiteralPath (Join-Path $metadataDirectory ".stackkit\$catalog") -Destination (Join-Path $bundleArgs.ControllerCatalogOutputPath $catalog)
        }
    } finally {
        Remove-Item -LiteralPath $metadataDirectory -Recurse -Force
    }
}
Copy-Item -Force -Path (Join-Path $root "scripts\uninstall-windows-client.ps1") -Destination $stageDir
Copy-Item -Force -Path (Join-Path $root "scripts\reset-windows-client-state.ps1") -Destination $stageDir
} else {
    Copy-Item -Force -Path (Join-Path $root "scripts\install-windows-cloud-client.ps1") -Destination $stageDir
}
if ($companionSource) {
    $companionStage = Join-Path $stageDir "companion"
    New-Item -ItemType Directory -Force -Path $companionStage | Out-Null
    Copy-Item -LiteralPath $companionSource -Destination (Join-Path $companionStage $companion.file)
    # The generated record of which Companion this build carries (also embedded in the client).
    Copy-Item -LiteralPath $companionCarryFile -Destination (Join-Path $companionStage "companion-carry.json")
}
if (-not [string]::IsNullOrWhiteSpace($HomeNodeRootfs)) {
    $homeNodeSource = (Resolve-Path -LiteralPath $HomeNodeRootfs -ErrorAction Stop).Path
    if (!(Test-Path -LiteralPath $homeNodeSource -PathType Leaf)) { throw "HomeNodeRootfs ($HomeNodeRootfs) is not a file." }
    $homeNodeCarryFile = Join-Path (Split-Path -Parent $homeNodeSource) "home-node-rootfs-carry.json"
    if (!(Test-Path -LiteralPath $homeNodeCarryFile -PathType Leaf)) {
        throw "No home-node-rootfs-carry.json beside ${homeNodeSource}: the Home Node root filesystem must come from scripts/read-home-node-rootfs.ps1."
    }
    $homeNode = Get-Content -Raw -LiteralPath $homeNodeCarryFile | ConvertFrom-Json
    if ($homeNode.file -notmatch '^[A-Za-z0-9._-]+\.wsl$' -or $homeNode.sha256 -notmatch '^[0-9a-f]{64}$' -or [long]$homeNode.size -le 0 -or $homeNode.version -notmatch '^\d+\.\d+(\.\d+)?$') {
        throw "home-node-rootfs-carry.json needs a plain .wsl file name, a version, a lowercase sha256 and a size."
    }
    if ((Split-Path -Leaf $homeNodeSource) -ne $homeNode.file) {
        throw "The Home Node root filesystem is $(Split-Path -Leaf $homeNodeSource), home-node-rootfs-carry.json names $($homeNode.file). Refusing to carry it."
    }
    if ((Get-Item -LiteralPath $homeNodeSource).Length -ne [long]$homeNode.size) {
        throw "The Home Node root filesystem is not the pinned $($homeNode.size) bytes. Refusing to carry it."
    }
    $homeNodeActual = (Get-FileHash -Algorithm SHA256 -LiteralPath $homeNodeSource).Hash.ToLowerInvariant()
    if ($homeNodeActual -ne $homeNode.sha256) {
        throw "Checksum mismatch for the Home Node root filesystem (expected $($homeNode.sha256), got $homeNodeActual). Refusing to carry it."
    }
    $homeNodeStage = Join-Path $stageDir "home-node"
    New-Item -ItemType Directory -Force -Path $homeNodeStage | Out-Null
    Copy-Item -LiteralPath $homeNodeSource -Destination (Join-Path $homeNodeStage "ubuntu-base-amd64.tar.gz")
    Copy-Item -LiteralPath $homeNodeCarryFile -Destination (Join-Path $homeNodeStage "home-node-rootfs-carry.json")
    Write-Host "HOME_NODE_ROOTFS_CARRIED version=$($homeNode.version) file=$($homeNode.file) size=$($homeNode.size) sha256=$($homeNode.sha256)"
}
Copy-Item -Force -Path (Join-Path $root "clients\windows\README.md") -Destination (Join-Path $stageDir "README.md")
$stageAssetsDir = Join-Path $stageDir "Assets"
New-Item -ItemType Directory -Force -Path $stageAssetsDir | Out-Null
Copy-Item -Force -Path (Join-Path $root "clients\windows\Kombify.Homelab.Client\Assets\kombify-navy.ico") -Destination $stageAssetsDir

# Names only. Delivery signs these staged PE files before Archive zips them
# and before WiX embeds them. PostgreSQL, the Linux runtime and the carried
# Companion MSI are never listed.
$signable = [System.Collections.Generic.List[string]]::new()
$signable.Add("kombify-homelab-client.exe")
if ($DesktopEdition -eq "Local") { $signable.Add("homelab.exe") }
$cloudUpdater = "kombify-homelab-cloud-updater.exe"
if ($DesktopEdition -eq "Cloud" -or (Test-Path -LiteralPath (Join-Path $stageDir $cloudUpdater) -PathType Leaf)) {
    if (-not $signable.Contains($cloudUpdater)) { $signable.Add($cloudUpdater) }
}
$allowedPe = @("kombify-homelab-client.exe", "homelab.exe", "kombify-homelab-cloud-updater.exe")
foreach ($peName in $signable) {
    if ($allowedPe -notcontains $peName) { throw "Refusing to list $peName for Authenticode." }
    if (-not (Test-Path -LiteralPath (Join-Path $stageDir $peName) -PathType Leaf)) {
        throw "First-party PE missing from the Windows client stage: $peName"
    }
}
$utf8 = New-Object System.Text.UTF8Encoding $false
[System.IO.File]::WriteAllText((Join-Path $stageDir $peSignListName), (($signable -join "`n") + "`n"), $utf8)
}

if ($runArchive) {
    New-Item -ItemType Directory -Force -Path $zipDir | Out-Null
    $stagedSignList = Join-Path $stageDir $peSignListName
    if (Test-Path -LiteralPath $stagedSignList) { Remove-Item -LiteralPath $stagedSignList -Force }
    if (-not (Test-Path -LiteralPath (Join-Path $stageDir "kombify-homelab-client.exe") -PathType Leaf)) {
        throw "Windows client stage is missing. Run -Phase Stage before -Phase Archive."
    }
    if (Test-Path $zipPath) { Remove-Item -Force $zipPath }
    # The ZIP remains the portable artifact. WiX builds the MSI from this same
    # stage, after first-party PE signing when Delivery runs -Phase Stage and
    # -Phase Archive as separate passes.
    Compress-Archive -Path (Join-Path $stageDir "*") -DestinationPath $zipPath -Force
    (Get-FileHash -Algorithm SHA256 $zipPath).Hash | Set-Content -Encoding ASCII -Path "$zipPath.sha256"
    # All builds the MSI and the Burn setup in one WiX pass; Delivery builds the MSI
    # alone here and the setup in -Phase Bundle, after the MSI is signed.
    $installerPart = if ($Phase -eq "All") { "All" } else { "Msi" }
    $installerBuilder = Join-Path $PSScriptRoot "..\installer\wix\build-windows-installer.ps1"
    & $installerBuilder -StageDir $stageDir -Version $Version -OutputDir $OutputDir -DesktopEdition $DesktopEdition -Part $installerPart
    if ($LASTEXITCODE -ne 0) { throw "WiX Windows installer build failed with exit code $LASTEXITCODE" }
    foreach ($built in $msiPaths) {
        if (!(Test-Path -LiteralPath $built -PathType Leaf)) { throw "Missing WiX Windows release artifact: $built" }
    }
    if ($Phase -eq "Archive") { Write-SignList (Join-Path $zipDir $msiSignListName) @($msiPaths | ForEach-Object { Split-Path -Leaf $_ }) }
}

if ($Phase -eq "Bundle") {
    # Delivery only: the Burn setup is built from the MSI Delivery has just signed,
    # so the setup embeds (and its manifest hashes) the signed MSI.
    foreach ($signedMsi in $msiPaths) {
        if (!(Test-Path -LiteralPath $signedMsi -PathType Leaf)) {
            throw "The MSI is missing. Run -Phase Archive and sign the MSI before -Phase Bundle: $signedMsi"
        }
        $msiSignature = Get-AuthenticodeSignature -LiteralPath $signedMsi
        if ($SignedRelease -and $msiSignature.Status -ne "Valid") {
            throw "The Burn setup must embed the signed MSI; $(Split-Path -Leaf $signedMsi) is $($msiSignature.Status)."
        }
    }
    $installerBuilder = Join-Path $PSScriptRoot "..\installer\wix\build-windows-installer.ps1"
    & $installerBuilder -StageDir $stageDir -Version $Version -OutputDir $OutputDir -DesktopEdition $DesktopEdition -Part Bundle
    if ($LASTEXITCODE -ne 0) { throw "WiX Burn setup build failed with exit code $LASTEXITCODE" }
    # WiX v4 signing of a bundle with an attached container: detach the engine,
    # sign it, reattach it, then sign the bundle.
    if (Test-Path -LiteralPath $engineDir) { Remove-Item -LiteralPath $engineDir -Recurse -Force }
    New-Item -ItemType Directory -Force -Path $engineDir | Out-Null
    foreach ($builtSetup in $setupPaths) {
        if (!(Test-Path -LiteralPath $builtSetup -PathType Leaf)) { throw "Missing WiX Windows release artifact: $builtSetup" }
        $enginePath = Get-EnginePath $builtSetup
        & wix burn detach $builtSetup -engine $enginePath
        if ($LASTEXITCODE -ne 0) { throw "wix burn detach failed with exit code $LASTEXITCODE" }
        if (!(Test-Path -LiteralPath $enginePath -PathType Leaf)) { throw "wix burn detach wrote no engine: $enginePath" }
    }
    Write-SignList (Join-Path $engineDir $engineSignListName) @($setupPaths | ForEach-Object { Split-Path -Leaf (Get-EnginePath $_) })
}

if ($runReattach) {
    # Written beside the setup and moved over it, so WiX never reads and writes one file.
    $reattachDir = Join-Path $engineDir "reattached"
    if (Test-Path -LiteralPath $reattachDir) { Remove-Item -LiteralPath $reattachDir -Recurse -Force }
    New-Item -ItemType Directory -Force -Path $reattachDir | Out-Null
    foreach ($builtSetup in $setupPaths) {
        $enginePath = Get-EnginePath $builtSetup
        foreach ($required in @($builtSetup, $enginePath)) {
            if (!(Test-Path -LiteralPath $required -PathType Leaf)) { throw "Run -Phase Bundle before -Phase Reattach; missing $required" }
        }
        $engineSignature = Get-AuthenticodeSignature -LiteralPath $enginePath
        if ($SignedRelease -and $engineSignature.Status -ne "Valid") {
            throw "The detached Burn engine must be signed before it is reattached; $(Split-Path -Leaf $enginePath) is $($engineSignature.Status)."
        }
        $reattached = Join-Path $reattachDir (Split-Path -Leaf $builtSetup)
        & wix burn reattach $builtSetup -engine $enginePath -o $reattached
        if ($LASTEXITCODE -ne 0) { throw "wix burn reattach failed with exit code $LASTEXITCODE" }
        if (!(Test-Path -LiteralPath $reattached -PathType Leaf) -or (Get-Item -LiteralPath $reattached).Length -le (Get-Item -LiteralPath $enginePath).Length) {
            throw "wix burn reattach produced no setup with its attached container: $(Split-Path -Leaf $builtSetup)"
        }
        Move-Item -LiteralPath $reattached -Destination $builtSetup -Force
    }
    Remove-Item -LiteralPath $reattachDir -Recurse -Force
    Write-SignList (Join-Path $zipDir $bundleSignListName) @($setupPaths | ForEach-Object { Split-Path -Leaf $_ })
}

if ($runChecksums) {
    $releaseAssets = @($zipPath) + $msiPaths + $setupPaths
    foreach ($releaseArtifact in $releaseAssets) {
        if (!(Test-Path -LiteralPath $releaseArtifact -PathType Leaf)) {
            throw "Missing Windows release artifact for checksums: $releaseArtifact"
        }
    }
    $checksumLines = foreach ($asset in $releaseAssets) {
        $hash = (Get-FileHash -Algorithm SHA256 -LiteralPath $asset).Hash.ToLowerInvariant()
        "$hash *$(Split-Path -Leaf $asset)"
    }
    $checksumPath = Join-Path $zipDir "SHA256SUMS.txt"
    $checksumLines | Set-Content -Encoding ASCII -Path $checksumPath
    $unsignedMarker = Join-Path $zipDir "UNSIGNED-WINDOWS-RELEASE.txt"
    foreach ($helperName in @($peSignListName, $msiSignListName, $bundleSignListName)) {
        $helperPath = Join-Path $zipDir $helperName
        if (Test-Path -LiteralPath $helperPath) { Remove-Item -LiteralPath $helperPath -Force }
    }
    if ($SignedRelease) {
        if (Test-Path -LiteralPath $unsignedMarker) { Remove-Item -LiteralPath $unsignedMarker -Force }
    } else {
        @"
Homelab Runtime for Windows $Version, $(if ($DesktopEdition -eq "Cloud") { "with your kombify account" } else { "without an account" })

The Windows MSI and Burn setup.exe in this release are not signed, so Windows
names their publisher as unknown. Verify the downloaded assets against
SHA256SUMS.txt before installing.

Assets:
- $(Split-Path -Leaf $setupPath) (installer for your Windows account, no administrator rights)
- $(Split-Path -Leaf $msiPath) (per-user MSI)
- $(Split-Path -Leaf $machineSetupPath) (all-users installer for managed or IT deployment)
- $(Split-Path -Leaf $machineMsiPath) (all-users MSI for managed or IT deployment)
- $(Split-Path -Leaf $zipPath) (portable ZIP)
"@ | Set-Content -Encoding UTF8 -Path $unsignedMarker
    }
}

Write-Host "Windows client package: $zipPath"
