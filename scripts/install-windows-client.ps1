param(
    [string]$InstallDir = "$env:LOCALAPPDATA\Programs\kombify\homelab",
    [ValidateSet("local", "server")]
    [string]$Mode = "local",
    [string]$ServerUrl = "",
    [string]$LocalUiUrl = "http://127.0.0.1:5260/",
    [string]$LocalOnboardingUrl = "http://127.0.0.1:5260/client/local?client=windows",
    [string]$StateDir = "$env:LOCALAPPDATA\kombify\techstack-client",
    [string]$RuntimeDataDir = "",
    [int]$RuntimeStartupTimeoutSeconds = 120,
    [switch]$NoRuntimeStart,
    [switch]$NoShortcuts,
    [switch]$DesktopShortcut,
    [switch]$Launch
)

$ErrorActionPreference = "Stop"
$sourceDir = Split-Path -Parent $MyInvocation.MyCommand.Path
$clientExe = Join-Path $sourceDir "kombify-homelab-client.exe"
$runtimeExe = Join-Path $sourceDir "homelab.exe"

if (!(Test-Path $clientExe)) { throw "kombify-homelab-client.exe not found: $clientExe" }
if (!(Test-Path $runtimeExe)) { throw "homelab.exe not found: $runtimeExe" }
if ($Mode -eq "server" -and [string]::IsNullOrWhiteSpace($ServerUrl)) { throw "Mode server requires -ServerUrl." }

New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
Get-ChildItem -Path $sourceDir -File | Where-Object { $_.Name -ne "install-windows-client.ps1" } | ForEach-Object {
    Copy-Item -Force -Path $_.FullName -Destination (Join-Path $InstallDir $_.Name)
}

foreach ($dir in @("Assets", "runtimes", "postgres", "stackkits", "home-node")) {
    $source = Join-Path $sourceDir $dir
    if (Test-Path $source) { Copy-Item -Recurse -Force -Path $source -Destination $InstallDir }
}

New-Item -ItemType Directory -Force -Path $stateDir | Out-Null
if ([string]::IsNullOrWhiteSpace($RuntimeDataDir)) {
    $RuntimeDataDir = Join-Path $stateDir "runtime"
}
New-Item -ItemType Directory -Force -Path $RuntimeDataDir | Out-Null
$config = [ordered]@{
    mode = $Mode
    localUiUrl = $LocalUiUrl
    localOnboardingUrl = $LocalOnboardingUrl
    runtimeExecutablePath = (Join-Path $InstallDir "homelab.exe")
    runtimeDataDir = $RuntimeDataDir
    runtimeStartupTimeoutSeconds = $RuntimeStartupTimeoutSeconds
    autoStartRuntime = -not $NoRuntimeStart.IsPresent
}
if ($Mode -eq "server") { $config.serverUrl = $ServerUrl }
$config | ConvertTo-Json -Depth 4 | Set-Content -Encoding UTF8 -Path (Join-Path $stateDir "client.json")

if (!$NoShortcuts) {
    $programsDir = Join-Path $env:APPDATA "Microsoft\Windows\Start Menu\Programs\kombify"
    New-Item -ItemType Directory -Force -Path $programsDir | Out-Null
    $shell = New-Object -ComObject WScript.Shell
    # Earlier releases named the shortcut "kombify TechStack Client" and then "Techstack Client"; both are removed.
    Remove-Item -LiteralPath (Join-Path $programsDir "kombify TechStack Client.lnk") -Force -ErrorAction SilentlyContinue
    Remove-Item -LiteralPath (Join-Path $programsDir "Techstack Client.lnk") -Force -ErrorAction SilentlyContinue
    $shortcut = $shell.CreateShortcut((Join-Path $programsDir "Homelab Runtime Desktop Client.lnk"))
    $shortcut.TargetPath = Join-Path $InstallDir "kombify-homelab-client.exe"
    $shortcut.WorkingDirectory = $InstallDir
    $shortcut.Description = "Homelab Runtime Desktop Client"
    $shortcut.IconLocation = Join-Path $InstallDir "kombify-homelab-client.exe"
    $shortcut.Save()

    if ($DesktopShortcut) {
        Remove-Item -LiteralPath (Join-Path ([Environment]::GetFolderPath("Desktop")) "kombify TechStack Client.lnk") -Force -ErrorAction SilentlyContinue
        Remove-Item -LiteralPath (Join-Path ([Environment]::GetFolderPath("Desktop")) "Techstack Client.lnk") -Force -ErrorAction SilentlyContinue
        $desktopShortcut = $shell.CreateShortcut((Join-Path ([Environment]::GetFolderPath("Desktop")) "Homelab Runtime Desktop Client.lnk"))
        $desktopShortcut.TargetPath = Join-Path $InstallDir "kombify-homelab-client.exe"
        $desktopShortcut.WorkingDirectory = $InstallDir
        $desktopShortcut.Description = "Homelab Runtime Desktop Client"
        $desktopShortcut.IconLocation = Join-Path $InstallDir "kombify-homelab-client.exe"
        $desktopShortcut.Save()
    }
}

Write-Host "Homelab Runtime Desktop Client installed at $InstallDir"
if ($Launch) { Start-Process -FilePath (Join-Path $InstallDir "kombify-homelab-client.exe") }
