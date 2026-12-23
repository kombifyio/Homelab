param(
    [string]$Version = "",
    [string]$InstallDir = "",
    [string]$StateDir = "",
    [string]$ExpectedRevision = "",
    [string]$SpecTemplatesPath = "",
    # gRPC uses LocalPort + 3; the isolated WebView probe uses LocalPort + 10.
    # Override when 5260/5263 are held by another workload (e.g. the compose dev stack).
    [ValidateRange(1024, 65525)]
    [int]$LocalPort = 5260,
    # portable: stage installer into an isolated user directory.
    # setup: the shipped kombify-Homelab-Setup.exe (WiX/Burn chaining the
    # per-machine MSI) into its product location, then its uninstaller.
    [ValidateSet("portable", "setup")]
    [string]$Installer = "portable",
    [string]$SetupPath = "",
    # Names the Windows Firewall group with which the caller blocks non-loopback
    # traffic of the client, runtime and WebView2 for the whole run. The rules
    # need administrator rights; the smoke itself runs with the person's own.
    [string]$OfflineFirewallGroup = "",
    # Receives runtime and PostgreSQL logs before the isolated state is removed.
    [string]$DiagnosticsDir = "",
    # Public unsigned installers authenticated by production-signed manifests.
    # Both versions/revisions must identify public releases; the installed
    # verifier and shell perform acquisition, application and recovery.
    [ValidateSet("none", "public-feed", "rollback")]
    [string]$UpdateProof = "none",
    [string]$UpdateSetupPath = "",
    [string]$UpdateVersion = "",
    [string]$UpdateRevision = "",
    # Require valid Authenticode signatures on Setup.exe, installed client and runtime.
    [switch]$RequireSigned,
    [switch]$SkipPackage,
    [switch]$KeepState,
    [switch]$KeepInstall
)

$ErrorActionPreference = "Stop"
if ($PSVersionTable.PSVersion.Major -ge 7) {
    $PSNativeCommandUseErrorActionPreference = $true
}

if ($RequireSigned -and $Installer -ne 'setup') {
    throw '-RequireSigned applies only to -Installer setup.'
}

$smokeId = [Guid]::NewGuid().ToString("N")
$root = (Resolve-Path (Join-Path $PSScriptRoot "..")).Path
if ([string]::IsNullOrWhiteSpace($ExpectedRevision)) {
    $ExpectedRevision = (& git -C $root rev-parse HEAD).Trim()
}
if ($ExpectedRevision -notmatch '^[0-9a-f]{40}$') {
    throw "Installed smoke requires an exact source revision."
}
if ([string]::IsNullOrWhiteSpace($Version)) {
    $Version = (& node (Join-Path $root "scripts/release-version.mjs") resolve $ExpectedRevision).Trim()
    if ($LASTEXITCODE -ne 0) { throw "Could not resolve the artifact version." }
}
$machineRegistration = 'HKLM:\Software\kombify\Homelab\Local'
$userRegistration = 'HKCU:\Software\kombify\Homelab\Local'
$setupInstallDir = Join-Path $env:ProgramFiles "kombify\homelab"
if ($Installer -eq "setup") {
    if (![string]::IsNullOrWhiteSpace($InstallDir)) {
        throw "The shipped installer owns its install location; -InstallDir applies only to -Installer portable."
    }
    if ($LocalPort -ne 5260) {
        throw "The shipped installer uses the product's default local port 5260."
    }
    if (Test-Path -LiteralPath $setupInstallDir) {
        throw "Refusing the setup smoke: kombify Homelab Runtime is already installed at $setupInstallDir."
    }
} elseif ([string]::IsNullOrWhiteSpace($InstallDir)) {
    $InstallDir = Join-Path $env:LOCALAPPDATA "Programs\kombify\homelab-smoke-$smokeId"
}
if ([string]::IsNullOrWhiteSpace($StateDir)) {
    $StateDir = Join-Path $env:LOCALAPPDATA "kombify\techstack-client-smoke-$smokeId"
}

. (Join-Path $PSScriptRoot 'windows-client-smoke-cleanup.ps1')

$allowedStateRoot = Get-NormalizedPath (Join-Path $env:LOCALAPPDATA "kombify")
$allowedInstallRoot = Get-NormalizedPath (Join-Path $env:LOCALAPPDATA "Programs\kombify")
$defaultProductState = Get-NormalizedPath (Join-Path $allowedStateRoot "techstack-client")
$defaultProductInstall = Get-NormalizedPath (Join-Path $allowedInstallRoot "homelab")
$requestedState = Get-NormalizedPath $StateDir
if (!(Test-StrictChildPath $requestedState $allowedStateRoot)) {
    throw "Refusing installed smoke state outside $allowedStateRoot`: $requestedState"
}
if ($requestedState.Equals($defaultProductState, [StringComparison]::OrdinalIgnoreCase)) {
    throw "Refusing to run installed smoke against the normal product state. Use an isolated StateDir."
}
Assert-NoReparsePointInBoundary $requestedState $allowedStateRoot
$StateDir = $requestedState
$stateInitiallyAbsent = !(Test-Path -LiteralPath $StateDir)
if ($Installer -eq "setup") {
    # The default download installs for the current user. Older releases
    # can install for all users. Both destinations must be unused.
    Assert-NoReparsePointInBoundary $defaultProductInstall $allowedInstallRoot
    if (@(Get-SmokeUninstallEntries).Count) {
        throw 'Refusing setup over an existing Homelab uninstall entry.'
    }
    if (Test-Path -LiteralPath $machineRegistration) {
        throw 'Refusing the setup smoke over a registered machine installation.'
    }
    if ((Test-Path -LiteralPath $defaultProductInstall) -or (Test-Path -LiteralPath $userRegistration)) {
        throw 'Refusing the setup smoke over an existing per-user installation.'
    }
    $InstallDir = Get-NormalizedPath $setupInstallDir
} else {
    $requestedInstall = Get-NormalizedPath $InstallDir
    if (!(Test-StrictChildPath $requestedInstall $allowedInstallRoot)) {
        throw "Refusing installed smoke binaries outside $allowedInstallRoot`: $requestedInstall"
    }
    if ($requestedInstall.Equals($defaultProductInstall, [StringComparison]::OrdinalIgnoreCase)) {
        throw "Refusing to run installed smoke against the normal product installation. Use an isolated InstallDir."
    }
    Assert-NoReparsePointInBoundary $requestedInstall $allowedInstallRoot
    $InstallDir = $requestedInstall
}
$previousEnvironment = [ordered]@{
    HOMELAB_CLIENT_STATE_DIR = [Environment]::GetEnvironmentVariable('HOMELAB_CLIENT_STATE_DIR')
    WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS = [Environment]::GetEnvironmentVariable('WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS')
    HOMELAB_SMOKE_BASE_URL = [Environment]::GetEnvironmentVariable('HOMELAB_SMOKE_BASE_URL')
    HOMELAB_SMOKE_CDP_URL = [Environment]::GetEnvironmentVariable('HOMELAB_SMOKE_CDP_URL')
    HOMELAB_SMOKE_MARKER_NAME = [Environment]::GetEnvironmentVariable('HOMELAB_SMOKE_MARKER_NAME')
    HOMELAB_SMOKE_MARKER_CREATE = [Environment]::GetEnvironmentVariable('HOMELAB_SMOKE_MARKER_CREATE')
}

$localOrigin = "http://127.0.0.1:$LocalPort"
$localGrpcPort = $LocalPort + 3
$webViewDebugPort = $LocalPort + 10

$root = Resolve-Path (Join-Path $PSScriptRoot "..")
$resetScript = Join-Path $root "scripts\reset-windows-client-state.ps1"
$packageScript = Join-Path $root "scripts\package-windows-client.ps1"
$installScript = Join-Path $root "dist\windows-client\stage\install-windows-client.ps1"
if ([string]::IsNullOrWhiteSpace($SetupPath)) {
    $SetupPath = Join-Path $root "dist\windows-client\kombify-Homelab-Setup.exe"
}
$clientExe = Join-Path $InstallDir "kombify-homelab-client.exe"
$runtimeExe = Join-Path $InstallDir "homelab.exe"
$updateRequested = $UpdateProof -ne "none"
if (!$updateRequested -and ($UpdateSetupPath -or $UpdateVersion -or $UpdateRevision)) {
    throw "Update arguments require -UpdateProof public-feed or rollback."
}
if ($updateRequested) {
    if ($KeepInstall -or $KeepState) { throw 'An update proof requires complete isolated cleanup.' }
    if ($OfflineFirewallGroup) { throw 'An update proof needs the public feed, so it cannot run offline.' }
    if (!$stateInitiallyAbsent) { throw 'An update proof requires a fresh isolated state directory.' }
    if ($Installer -ne "setup") { throw "The update proof requires -Installer setup." }
    foreach ($required in @($UpdateSetupPath, $UpdateVersion, $UpdateRevision)) {
        if ([string]::IsNullOrWhiteSpace($required)) { throw "The public update proof requires -UpdateSetupPath, -UpdateVersion and -UpdateRevision." }
    }
    if ($UpdateRevision -notmatch '^[0-9a-f]{40}$') { throw "-UpdateRevision must be a full source revision." }
    if ($Version -notmatch '^\d+\.\d+\.\d+$' -or $UpdateVersion -notmatch '^\d+\.\d+\.\d+$' -or
        [version]$UpdateVersion -le [version]$Version) { throw "The update must be a newer numeric public release." }
    $UpdateSetupPath = (Resolve-Path -LiteralPath $UpdateSetupPath).Path
}
$publicUpdateFeed = "https://github.com/kombifyio/Homelab/releases/latest/download/kombify-homelab-windows-update.json"
$clientConfigPath = Join-Path $StateDir "client.json"
$updatesDir = Join-Path $StateDir "updates"
$pendingPath = Join-Path $updatesDir "pending.json"
$updateObservations = $null
if ([string]::IsNullOrWhiteSpace($DiagnosticsDir)) {
    $DiagnosticsDir = Join-Path ([IO.Path]::GetTempPath()) "kombify-homelab-smoke-$smokeId"
}
New-Item -ItemType Directory -Force -Path $DiagnosticsDir | Out-Null

function Write-FirstStartFailure([string]$Reason) {
    # Never print raw logs, command lines or application data. Emit only
    # known milestones and error categories from this fresh installation.
    $markers = @(
        if (Test-Path -LiteralPath (Join-Path $StateDir 'webview2')) { 'webview-profile' }
        $root = Join-Path $StateDir 'runtime'
        $log = Join-Path $root 'homelab-runtime.log'
        if (Test-Path -LiteralPath $log) {
            $tail = (Get-Content -LiteralPath $log -Tail 160 -ErrorAction SilentlyContinue) -join "`n"
            'runtime-log'
            if ($tail -match 'required PostgreSQL bundle is missing') { 'missing-bundle' }
            if ($tail -match 'start embedded postgres') { 'postgres-start-error' }
            if ($tail -match 'prepare embedded postgres runtime owner') { 'database-owner-error' }
            if ($tail -match 'prepare native application') { 'application-setup-error' }
            if ($tail -match 'prepare native execution custody') { 'execution-setup-error' }
            if ($tail -match 'control-plane database refused|runtime system database:') { 'database-refused' }
            if ($tail -match 'migration .*failed|failed to migrate') { 'migration-error' }
            if ($tail -match 'address already in use|Only one usage of each socket address') { 'port-in-use' }
            if ($tail -match 'panic:') {
                'runtime-panic'
                if ($tail -match 'panic: .*nil pointer dereference') { 'nil-pointer' }
                if ($tail -match 'panic: pattern .*conflicts with pattern') { 'route-conflict' }
                if ($tail -match 'panic: .*index out of range') { 'index-error' }
            }
        }
        if (Test-Path -LiteralPath (Join-Path $root 'postgres\data\PG_VERSION')) { 'postgres-cluster' }
        if (Test-Path -LiteralPath (Join-Path $root 'postgres\postgres.log')) { 'postgres-log' }
        if (Test-Path -LiteralPath (Join-Path $root 'runtime-logs.jsonl')) { 'service-log' }
    )
    Write-Host "[windows-client-installed-smoke] first-start=$Reason markers=$($markers -join ',')"
}

function Wait-Endpoint {
    param(
        [string]$Url,
        # The local runtime only binds its HTTP listener AFTER embedded Postgres
        # is ready (HOMELAB_EMBEDDED_POSTGRES_START_TIMEOUT_SECONDS=120),
        # then control-plane migrations and the
        # PocketBase data-layer bootstrap. The readiness poll must therefore
        # exceed the embedded-Postgres start budget with init headroom, or a slow
        # first start races the deadline and the endpoint reads as "refused"
        # while the runtime is still coming up.
        [int]$TimeoutSeconds = 180,
        [Diagnostics.Process]$FirstStartClient
    )

    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    $last = $null
    $supervisor = $null
    try {
        while ((Get-Date) -lt $deadline) {
            if ($FirstStartClient) {
                # The shell shows a failure page after its direct supervisor
                # exits. A new start requires a user action the smoke never takes.
                if ($FirstStartClient.HasExited) {
                    Write-FirstStartFailure 'client-exited'
                    throw 'The installed shell exited before local readiness.'
                }
                if (!$supervisor) {
                    $child = Get-CimInstance Win32_Process -ErrorAction SilentlyContinue -Filter (
                        "ParentProcessId = $($FirstStartClient.Id) AND Name = 'homelab.exe'") |
                        Where-Object ExecutablePath -EQ $runtimeExe | Select-Object -First 1
                    if ($child) { $supervisor = Get-Process -Id $child.ProcessId -ErrorAction SilentlyContinue }
                }
                if ($supervisor -and $supervisor.HasExited) {
                    # Allow the shell to finish draining redirected output.
                    Start-Sleep -Milliseconds 300
                    Write-FirstStartFailure 'supervisor-exited'
                    throw 'The installed runtime exited before local readiness.'
                }
            }
            try {
                $response = Invoke-WebRequest -UseBasicParsing -Uri $Url -TimeoutSec 3
                if ($response.StatusCode -eq 200) {
                    return $response.Content
                }
            } catch {
                $last = $_.Exception.Message
                Start-Sleep -Milliseconds 500
            }
        }
    } finally {
        if ($supervisor) { $supervisor.Dispose() }
    }

    if ($FirstStartClient) { Write-FirstStartFailure 'deadline' }
    throw "Endpoint did not become ready: $Url. Last error: $last"
}

function Wait-LogLine {
    param(
        [string]$Path,
        [string]$Pattern,
        [int]$TimeoutSeconds = 45
    )

    $deadline = (Get-Date).AddSeconds($TimeoutSeconds)
    while ((Get-Date) -lt $deadline) {
        if (Test-Path -LiteralPath $Path) {
            $match = Select-String -LiteralPath $Path -Pattern $Pattern -SimpleMatch -Quiet
            if ($match) {
                return
            }
        }
        Start-Sleep -Milliseconds 500
    }

    throw "Log line not found in $Path`: $Pattern"
}

function Assert-AuthenticodeSigned {
    param(
        [Parameter(Mandatory = $true)][string]$Path,
        [Parameter(Mandatory = $true)][string]$Label
    )

    $signature = Get-AuthenticodeSignature -LiteralPath $Path
    if ($signature.Status -ne 'Valid') {
        throw "$Label is not Authenticode-signed: $($signature.Status)"
    }
}

function Invoke-NodeSmoke {
    param(
        [string]$Script
    )

    $Script | node --no-warnings -
    if ($LASTEXITCODE -ne 0) {
        throw "Node smoke failed with exit code $LASTEXITCODE"
    }
}

function Get-WindowsGenericCredentialSecret {
    param([Parameter(Mandatory = $true)][string]$Target)
    Initialize-SmokeCredentialReader
    return [KombifyCredentialReader]::Read($Target)
}

function Assert-WebViewDebugOwner {
    param([Parameter(Mandatory = $true)][int]$ClientProcessId)

    $listeners = @(Get-NetTCPConnection -LocalPort $webViewDebugPort -State Listen -ErrorAction Stop)
    $statePrefix = (Get-NormalizedPath $StateDir) + [IO.Path]::DirectorySeparatorChar
    foreach ($listener in $listeners) {
        if ($listener.LocalAddress -notin @("127.0.0.1", "::1")) {
            throw "WebView debugging must remain on loopback."
        }
        $owner = Get-CimInstance Win32_Process -Filter "ProcessId = $($listener.OwningProcess)"
        if ($owner.Name -ne "msedgewebview2.exe" -or
            !$owner.CommandLine -or $owner.CommandLine.IndexOf($statePrefix, [StringComparison]::OrdinalIgnoreCase) -lt 0) {
            throw "Debug port does not belong to the isolated WebView state."
        }
        if ($OfflineFirewallGroup -and $script:blockedPrograms -notcontains $owner.ExecutablePath) {
            throw "Outbound traffic of the running WebView2 is not blocked: $($owner.ExecutablePath)"
        }
        $ancestorId = $owner.ParentProcessId
        for ($depth = 0; $depth -lt 16 -and $ancestorId -ne $ClientProcessId -and $ancestorId -gt 0; $depth++) {
            $ancestor = Get-CimInstance Win32_Process -Filter "ProcessId = $ancestorId"
            if (!$ancestor) { break }
            $ancestorId = $ancestor.ParentProcessId
        }
        if ($ancestorId -ne $ClientProcessId) {
            throw "Debug port owner is not a child of the installed client."
        }
    }
    if (!$listeners.Count) { throw "The installed WebView has no debugging listener." }
}

function Invoke-LocalUiSmoke {
    param(
        [Parameter(Mandatory = $true)][int]$ClientProcessId,
        [switch]$CreateMarker
    )

    $env:HOMELAB_SMOKE_MARKER_CREATE = if ($CreateMarker) { "1" } else { "0" }
    Wait-Endpoint "http://127.0.0.1:$webViewDebugPort/json/version" | Out-Null
    Assert-WebViewDebugOwner -ClientProcessId $ClientProcessId
    $script = @'
(async () => {
  // Attach directly to the installed shell's loopback WebView2 CDP endpoint
  // with Node's built-in WebSocket/fetch (no npm install or Playwright needed).
  if (typeof WebSocket !== "function" || typeof fetch !== "function") {
    throw new Error("Node 22+ with built-in WebSocket and fetch is required");
  }
  const cdpURL = process.env.HOMELAB_SMOKE_CDP_URL;
  const baseURL = process.env.HOMELAB_SMOKE_BASE_URL || "http://127.0.0.1:5260";
  const create = process.env.HOMELAB_SMOKE_MARKER_CREATE === "1";
  const markerName = process.env.HOMELAB_SMOKE_MARKER_NAME;
  const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

  async function waitUntil(fn, timeoutMs, label) {
    const deadline = Date.now() + timeoutMs;
    let lastError = "";
    while (Date.now() < deadline) {
      try {
        const value = await fn();
        if (value) return value;
      } catch (error) {
        lastError = error?.message || String(error);
      }
      await sleep(250);
    }
    throw new Error(`Timed out waiting for ${label}${lastError ? `: ${lastError}` : ""}`);
  }

  const target = await waitUntil(async () => {
    const response = await fetch(`${cdpURL}/json/list`, { signal: AbortSignal.timeout(3000) });
    if (!response.ok) return null;
    const targets = await response.json();
    return targets.find(
      (entry) => entry.type === "page" && typeof entry.webSocketDebuggerUrl === "string" &&
        typeof entry.url === "string" && entry.url.startsWith(baseURL)
    ) || null;
  }, 30000, "installed WebView page target");
  const wsUrl = new URL(target.webSocketDebuggerUrl);
  if (!["127.0.0.1", "localhost", "[::1]"].includes(wsUrl.hostname)) {
    throw new Error("WebView debugging socket must stay on loopback");
  }

  const ws = new WebSocket(target.webSocketDebuggerUrl);
  await new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error("WebView CDP open timed out")), 15000);
    ws.addEventListener("open", () => { clearTimeout(timer); resolve(); }, { once: true });
    ws.addEventListener("error", () => { clearTimeout(timer); reject(new Error("WebView CDP open failed")); }, { once: true });
  });

  let nextId = 0;
  let trackFailures = false;
  const pending = new Map();
  const waiters = new Map();
  const requestUrls = new Map();
  const failures = [];

  function send(method, params = {}) {
    return new Promise((resolve, reject) => {
      if (ws.readyState !== WebSocket.OPEN) return reject(new Error(`CDP socket closed before ${method}`));
      const id = ++nextId;
      const timer = setTimeout(() => {
        pending.delete(id);
        reject(new Error(`CDP ${method} timed out`));
      }, 30000);
      pending.set(id, { resolve, reject, timer });
      ws.send(JSON.stringify({ id, method, params }));
    });
  }

  function waitEvent(method, timeoutMs = 30000) {
    return new Promise((resolve, reject) => {
      const set = waiters.get(method) || new Set();
      waiters.set(method, set);
      const timer = setTimeout(() => {
        set.delete(entry);
        reject(new Error(`Timed out waiting for ${method}`));
      }, timeoutMs);
      const entry = { resolve: (params) => { clearTimeout(timer); set.delete(entry); resolve(params); },
        reject: (err) => { clearTimeout(timer); set.delete(entry); reject(err); } };
      set.add(entry);
    });
  }

  ws.addEventListener("message", (event) => {
    const msg = JSON.parse(String(event.data));
    if (msg.id != null) {
      const entry = pending.get(msg.id);
      if (!entry) return;
      pending.delete(msg.id);
      clearTimeout(entry.timer);
      if (msg.error) entry.reject(new Error(msg.error.message || `CDP error ${msg.error.code}`));
      else entry.resolve(msg.result || {});
      return;
    }
    if (msg.method === "Fetch.requestPaused") {
      const { requestId, request } = msg.params;
      let sameOrigin = false;
      try { sameOrigin = new URL(request.url).origin === baseURL; } catch {}
      (sameOrigin
        ? send("Fetch.continueRequest", { requestId })
        : send("Fetch.failRequest", { requestId, errorReason: "InternetDisconnected" })
      ).catch(() => {});
    } else if (msg.method === "Network.requestWillBeSent") {
      requestUrls.set(msg.params.requestId, msg.params.request?.url || "");
    } else if (trackFailures && msg.method === "Network.responseReceived") {
      const { url, status } = msg.params.response || {};
      if (url && url.includes("/_app/") && status >= 400) failures.push(`${status} ${url}`);
    } else if (trackFailures && msg.method === "Network.loadingFailed") {
      const url = requestUrls.get(msg.params.requestId) || "";
      if (url.includes("/_app/") && msg.params.errorText !== "net::ERR_ABORTED") {
        failures.push(`${url} ${msg.params.errorText}`);
      }
    } else if (trackFailures && msg.method === "Runtime.exceptionThrown") {
      const d = msg.params.exceptionDetails || {};
      failures.push(`pageerror ${d.exception?.description || d.text || "unknown"}`);
    }
    const set = waiters.get(msg.method);
    if (set) for (const entry of [...set]) entry.resolve(msg.params);
  });
  ws.addEventListener("close", () => {
    const err = new Error("WebView CDP socket closed");
    for (const entry of pending.values()) { clearTimeout(entry.timer); entry.reject(err); }
    pending.clear();
    for (const set of waiters.values()) for (const entry of [...set]) entry.reject(err);
    waiters.clear();
  });

  async function evalValue(expression) {
    const result = await send("Runtime.evaluate", { expression, returnByValue: true, awaitPromise: true });
    if (result.exceptionDetails) {
      throw new Error(result.exceptionDetails.exception?.description || result.exceptionDetails.text || "WebView evaluation failed");
    }
    return result.result?.value;
  }

  async function waitVisible(selector, expectedPath, timeoutMs = 30000) {
    const sel = JSON.stringify(selector);
    const pathCheck = expectedPath ? `location.pathname === ${JSON.stringify(expectedPath)} && ` : "";
    await waitUntil(() => evalValue(`(() => {
      if (!(${pathCheck}document.readyState === "complete")) return false;
      const el = document.querySelector(${sel});
      if (!el) return false;
      const style = getComputedStyle(el);
      const rect = el.getBoundingClientRect();
      return style.display !== "none" && style.visibility !== "hidden" && rect.width > 0 && rect.height > 0;
    })()`), timeoutMs, selector);
  }

  async function navigateTo(url, expectedPath, selector) {
    const loaded = waitEvent("Page.loadEventFired", 30000);
    loaded.catch(() => {});
    await send("Page.navigate", { url });
    await loaded;
    await waitVisible(selector, expectedPath, 30000);
  }

  try {
    await send("Runtime.enable");
    await send("Page.enable");
    await send("Network.enable");

    const isLocalChoice = (url) => url.origin === baseURL && url.pathname === "/client/onboarding";
    const initialHref = await waitUntil(async () => {
      const href = await evalValue("location.href");
      if (typeof href !== "string") return null;
      const url = new URL(href);
      if ((url.origin === baseURL && /^\/(?:dashboard|stacks)(?:\/|$)/.test(url.pathname)) ||
        (create && isLocalChoice(url))) return href;
      throw new Error(`still at ${url.pathname}`);
    }, 30000, "initial Homelab route");

    if (create && isLocalChoice(new URL(initialHref))) {
      await waitUntil(() => evalValue(`(() => {
        const btn = document.querySelector('[data-testid="client-first-start-local"] [data-testid="client-first-start-continue"]');
        if (!btn || btn.disabled) return false;
        btn.click();
        return true;
      })()`), 30000, "client-first-start-continue button");
      const nextHref = await waitUntil(async () => {
        const href = await evalValue("location.href");
        if (typeof href !== "string") return null;
        const url = new URL(href);
        return url.origin === baseURL && ["/stacks/new", "/dashboard", "/stacks"].includes(url.pathname) ? href : null;
      }, 30000, "post-onboarding route");
      if (new URL(nextHref).pathname === "/stacks/new") {
        await navigateTo(`${baseURL}/dashboard`, "/dashboard", '[data-testid="stacks-dashboard"]');
      }
    }
    await waitUntil(() => evalValue('document.readyState === "complete"'), 30000, "document load");

    const identity = await evalValue(`(async () => {
      const response = await fetch("/api/v2/whoami", { credentials: "include" });
      if (!response.ok) throw new Error("native session identity failed " + response.status);
      return response.json();
    })()`);
    if (!identity?.subject || identity.role !== "admin") {
      throw new Error("Native WebView has no local operator session");
    }

    const lang = await waitUntil(async () => {
      const value = await evalValue("document.documentElement.lang || ''");
      return typeof value === "string" && /^[a-z]{2,3}(?:-[A-Za-z0-9]{2,8})*$/.test(value) ? value : null;
    }, 10000, "rendered document language");

    // Retained state: the first start stores an encrypted Wallet secret (it
    // needs the runtime encryption key from Credential Manager); later starts
    // must still list it.
    const markerId = await evalValue(`(async () => {
      const name = ${JSON.stringify(markerName)};
      if (${create ? "true" : "false"}) {
        const csrf = await fetch("/api/v1/csrf", { credentials: "include" });
        if (!csrf.ok) throw new Error("csrf token failed " + csrf.status);
        const token = csrf.headers.get("x-csrf-token") || (await csrf.json()).token;
        const created = await fetch("/api/v1/wallet", {
          method: "POST",
          credentials: "include",
          headers: { "content-type": "application/json", "x-csrf-token": token },
          body: JSON.stringify({ name, kind: "password", username: "retained-state", secret: crypto.randomUUID() }),
        });
        if (!created.ok) throw new Error("encrypted wallet write failed " + created.status);
      }
      const listed = await fetch("/api/v1/wallet", { credentials: "include" });
      if (!listed.ok) throw new Error("wallet read failed " + listed.status);
      const items = (await listed.json())?.data?.items || [];
      const marker = items.find((item) => item.name === name && item.has_secret === true);
      if (!marker) throw new Error("retained encrypted wallet item is missing");
      return marker.id;
    })()`);

    await send("Fetch.enable", { patterns: [{ urlPattern: "http://*" }, { urlPattern: "https://*" }] });
    trackFailures = true;

    const reloaded = waitEvent("Page.loadEventFired", 30000);
    reloaded.catch(() => {});
    await send("Page.reload");
    await reloaded;
    await waitVisible('[data-testid="stacks-dashboard"]', null, 30000);
    if (create) {
      // The Wallet address leads to the local secrets in Settings.
      await navigateTo(`${baseURL}/wallet`, "/settings", "[data-wallet-tab-nav]");
      await navigateTo(`${baseURL}/stacks/new?target=new`, "/stacks/new", '[data-testid="easy-wizard"]');
    }

    // The WebView writes its storage to disk up to five seconds later. The hard stop before the
    // restart would lose the answer to the first-start question.
    if (create) await new Promise((resolve) => setTimeout(resolve, 6000));

    if (failures.length > 0) {
      throw new Error(`frontend asset/page failures:\n${failures.join("\n")}`);
    }
    console.log(JSON.stringify({ ...identity, markerId, lang }));
  } finally {
    try { ws.close(); } catch {}
  }
})().catch((error) => {
  console.error(error);
  process.exit(1);
});
'@
    $identityJson = Invoke-NodeSmoke $script
    $parsed = $identityJson | ConvertFrom-Json
    Write-Host "[windows-client-installed-smoke] ui locale=$($parsed.lang)"
    Write-Host "[windows-client-installed-smoke] installed WebView device UI ok; external browser requests blocked"
    return $parsed
}

function Assert-InstalledRuntime {
    param([string]$ExpectVersion = $Version, [string]$ExpectRevision = $ExpectedRevision)
    $info = (Invoke-RestMethod -Uri "$localOrigin/api/v1/info" -TimeoutSec 10).data
    if ($info.environment -ne "local" -or $info.database_backend -ne "postgres" -or
        $info.revision -ne $ExpectRevision -or $info.version -ne $ExpectVersion) {
        throw "Installed runtime does not match the expected local PostgreSQL artifact ($ExpectVersion, $ExpectRevision)."
    }
    $auth = (Invoke-RestMethod -Uri "$localOrigin/api/v1/auth/mode" -TimeoutSec 10).data
    if ($auth.mode -ne 'local' -or $auth.edition -ne 'selfhost-oss' -or $auth.deployment_mode -ne 'self-hosted' -or
        $auth.cloud_auth_url -or $auth.portal_url -or !$auth.allow_local_login) {
        throw 'The installed runtime is not account-free selfhost OSS.'
    }
    if ($updateObservations) {
        $script:updateObservations.accountFree = @{ mode = $auth.mode; edition = $auth.edition
            deploymentMode = $auth.deployment_mode; cloudAuthUrlAbsent = !$auth.cloud_auth_url
            portalAbsent = !$auth.portal_url; offlineFirstStart = [bool]$OfflineFirewallGroup }
    }
    Write-Host "[windows-client-installed-smoke] artifact version=$($info.version) revision=$($info.revision) backend=$($info.database_backend)"
}

function Invoke-ShippedSetup {
    param([Parameter(Mandatory = $true)][string]$Action, [string]$BundlePath = $SetupPath)

    $arguments = @("/quiet", "/norestart", "/log", (Join-Path $DiagnosticsDir "setup-$Action.log"))
    if ($Action -eq "uninstall") { $arguments = @("/uninstall") + $arguments }
    if ((Get-FileHash -LiteralPath $BundlePath -Algorithm SHA256).Hash -ne $setupDigests[$BundlePath]) {
        throw 'The verified Setup.exe changed during the installed smoke.'
    }
    $setup = Start-Process -FilePath $BundlePath -ArgumentList $arguments -Wait -PassThru
    if ($setup.ExitCode -notin @(0, 3010)) {
        throw "kombify-Homelab-Setup.exe $Action failed with exit code $($setup.ExitCode)."
    }
}

function Assert-PrivateLANEnrollmentFirewall {
    param([string]$ExpectedShellVersion = "$Version+$ExpectedRevision")
    if ((Get-InstalledShellVersion) -ne $ExpectedShellVersion) {
        throw 'Enrollment firewall assertion requires the exact installed candidate shell.'
    }
    $rules = @(Get-NetFirewallRule -DisplayName 'kombify Homelab Runtime private LAN enrollment' -ErrorAction Stop)
    if ($rules.Count -ne 1) { throw 'Expected exactly one installed LAN enrollment firewall rule.' }
    $rule = $rules[0]
    $port = $rule | Get-NetFirewallPortFilter
    $address = $rule | Get-NetFirewallAddressFilter
    $remoteAddresses = @($address.RemoteAddress)
    if ([string]$rule.Profile -ne 'Private' -or [string]$rule.Enabled -ne 'True' -or
        [string]$rule.Direction -ne 'Inbound' -or [string]$rule.Action -ne 'Allow' -or
        [string]$port.Protocol -ne 'TCP' -or [string]$port.LocalPort -ne '5264' -or
        $remoteAddresses.Count -ne 1 -or [string]$remoteAddresses[0] -ne 'LocalSubnet') {
        throw 'Installed LAN enrollment firewall must allow only Private inbound TCP/5264 from LocalSubnet.'
    }
    if ((Get-InstalledShellVersion) -ne $ExpectedShellVersion) {
        throw 'Installed candidate changed while observing its enrollment firewall rule.'
    }
    [ordered]@{ shellProductVersion = $ExpectedShellVersion; profile = [string]$rule.Profile; protocol = [string]$port.Protocol;
        port = [string]$port.LocalPort; remoteAddress = $remoteAddresses } |
        ConvertTo-Json | Set-Content -LiteralPath (Join-Path $DiagnosticsDir 'installed-firewall.json') -Encoding utf8
    Write-Host '[windows-client-installed-smoke] installed LAN enrollment firewall is Private TCP/5264 LocalSubnet'
}

function Assert-OutboundBlocked {
    $blocked = @(Get-NetFirewallRule -Group $OfflineFirewallGroup -ErrorAction Stop |
        Where-Object { [string]$_.Enabled -eq 'True' -and [string]$_.Direction -eq 'Outbound' -and [string]$_.Action -eq 'Block' } |
        Get-NetFirewallApplicationFilter | ForEach-Object Program)
    $script:blockedPrograms = $blocked
    foreach ($program in $clientExe, $runtimeExe) {
        if ($blocked -notcontains $program) { throw "Outbound traffic of $program is not blocked." }
    }
    Write-Host "[windows-client-installed-smoke] outbound network blocked for client, runtime and $($blocked.Count - 2) WebView2 executable(s)"
}

# Atomic changes preserve unrelated settings and prevent the install
# coordinator's shell reading a partial isolated configuration.
function Set-SmokeClientConfig([hashtable]$Changes) {
    $config = if (Test-Path -LiteralPath $clientConfigPath) {
        Get-Content -Raw -LiteralPath $clientConfigPath | ConvertFrom-Json -AsHashtable
    } else { @{} }
    foreach ($key in $Changes.Keys) { $config[$key] = $Changes[$key] }
    $temporary = "$clientConfigPath.$smokeId.tmp"
    try {
        [IO.File]::WriteAllText($temporary, ($config | ConvertTo-Json -Depth 20))
        [IO.File]::Move($temporary, $clientConfigPath, $true)
    } finally { Remove-Item -LiteralPath $temporary -Force -ErrorAction SilentlyContinue }
}

function Assert-PublicUpdateFeed {
    $manifest = Invoke-RestMethod -Uri $publicUpdateFeed -TimeoutSec 30
    $digest = (Get-FileHash -Algorithm SHA256 -LiteralPath $UpdateSetupPath).Hash.ToLowerInvariant()
    if ($manifest.version -ne $UpdateVersion -or $manifest.channel -ne 'stable' -or
        $manifest.package_url -ne "https://github.com/kombifyio/Homelab/releases/download/v$UpdateVersion/kombify-Homelab-Setup.exe" -or
        $manifest.package_sha256 -ne $digest -or $manifest.package_size -ne (Get-Item -LiteralPath $UpdateSetupPath).Length) {
        throw "The public feed drifted from pinned update v$UpdateVersion; no other release is admitted."
    }
}

function Assert-InstalledLayout([string]$ExpectedShellVersion) {
    if ($InstallDir -ne $defaultProductInstall) {
        if ($updateRequested) { throw 'Installed updates require the registered per-user release.' }
        Assert-PrivateLANEnrollmentFirewall -ExpectedShellVersion $ExpectedShellVersion
        return
    }
    Assert-NoReparsePointInBoundary $defaultProductInstall $allowedInstallRoot
    $registered = (Get-ItemProperty -LiteralPath $userRegistration -Name InstallFolder -ErrorAction Stop).InstallFolder
    if ((Get-NormalizedPath $registered) -ne $defaultProductInstall -or
        (Test-Path -LiteralPath $setupInstallDir) -or (Test-Path -LiteralPath $machineRegistration)) {
        throw 'Expected one per-user installation at the registered Local path.'
    }
    if ((Get-InstalledShellVersion) -ne $ExpectedShellVersion) {
        throw 'The installed per-user shell does not match the selected release and source.'
    }
    $rules = @(Get-NetFirewallRule -ErrorAction Stop | Where-Object DisplayName -In @(
        'kombify Homelab Runtime private LAN enrollment', 'kombify Techstack private LAN enrollment'))
    if ($rules.Count) { throw 'Unexpected machine enrollment rule for a per-user installation.' }
}

function Get-InstalledShellVersion {
    if (!(Test-Path -LiteralPath $clientExe)) { return '' }
    return [Diagnostics.FileVersionInfo]::GetVersionInfo($clientExe).ProductVersion
}

function Wait-SmokeRuntimeStopped {
    $deadline = (Get-Date).AddSeconds(45)
    $statePrefix = (Get-NormalizedPath $StateDir) + [IO.Path]::DirectorySeparatorChar
    do {
        $ports = @(Get-NetTCPConnection -LocalPort $LocalPort, $localGrpcPort -State Listen -ErrorAction SilentlyContinue)
        $postgres = @(Get-CimInstance Win32_Process -Filter "Name = 'postgres.exe'" | Where-Object {
            $_.ExecutablePath -and $_.ExecutablePath.StartsWith($statePrefix, [StringComparison]::OrdinalIgnoreCase)
        })
        if (!$ports.Count -and !$postgres.Count) { return }
        Start-Sleep -Milliseconds 500
    } while ((Get-Date) -lt $deadline)
    throw 'The local runtime or embedded PostgreSQL still runs; update admission would defer.'
}

function Read-SmokePendingUpdate {
    # Cursor replacement is atomic, and successful recovery deletes it. A
    # deletion between existence check and read is a normal commit transition.
    try { $raw = [IO.File]::ReadAllText($pendingPath) }
    catch [IO.FileNotFoundException] { return $null }
    catch [IO.DirectoryNotFoundException] { return $null }
    $pending = $raw | ConvertFrom-Json
    if ($pending.from -ne $Version -or $pending.to -ne $UpdateVersion -or
        $pending.phase -notin @('applying', 'rolling-back')) {
        throw 'The recovery cursor does not bind the pinned public releases.'
    }
    return $pending
}

function Wait-InstalledRollback {
    $snapshot = Join-Path $updatesDir 'snapshot'
    $sentinel = Join-Path $StateDir "runtime\rollback-sentinel-$smokeId.txt"
    $added = Join-Path $StateDir "runtime\rollback-added-$smokeId.txt"
    $original = "before-update-$smokeId"
    # This non-log sidecar proves snapshot restoration without modifying SQL.
    [IO.File]::WriteAllText($sentinel, $original)
    Set-SmokeClientConfig @{ autoStartRuntime = $false }
    $script:updateObservations.fault = 'autoStartRuntime=false in isolated client configuration'
    Start-Process -FilePath $clientExe -WindowStyle Hidden | Out-Null
    $applying = $false
    $rollingBack = $false
    $deadline = (Get-Date).AddMinutes(15)
    do {
        $pending = Read-SmokePendingUpdate
        if ($pending -and !$applying) {
            if ($pending.phase -ne 'applying' -or !(Test-Path -LiteralPath (Join-Path $snapshot (Split-Path -Leaf $sentinel)))) {
                throw 'Applying cursor and pre-update snapshot were not observed; restoration proof is inconclusive.'
            }
            [IO.File]::WriteAllText($sentinel, 'changed-after-snapshot')
            [IO.File]::WriteAllText($added, 'created-after-snapshot')
            $afterMutation = Read-SmokePendingUpdate
            if (!$afterMutation -or ($afterMutation.phase -eq 'rolling-back' -and
                (Get-InstalledShellVersion).Split('+')[0] -ne $UpdateVersion)) {
                throw 'Snapshot mutation was not proven to precede recovery of the original installation.'
            }
            $applying = $true
            $script:updateObservations.phases += 'applying'
        }
        if ($pending.phase -eq 'rolling-back' -and !$rollingBack) {
            $shellVersion = Get-InstalledShellVersion
            if ($shellVersion.Split('+')[0] -ne $UpdateVersion) {
                throw 'The updated installed shell was not observed when it committed rollback.'
            }
            Assert-InstalledLayout "$UpdateVersion+$UpdateRevision"
            Assert-PublicUpdateFeed
            $rollingBack = $true
            $script:updateObservations.phases += 'rolling-back'
            $script:updateObservations.updatedShellProductVersion = $shellVersion
        }
        $rollbackLine = "client update rolled back to $Version; runtime data restored from the pre-update snapshot"
        $committed = $applying -and $rollingBack -and !$pending -and
            (Get-InstalledShellVersion).Split('+')[0] -eq $Version -and
            !(Test-Path -LiteralPath $snapshot) -and
            (Test-Path -LiteralPath $runtimeLog) -and
            (Select-String -LiteralPath $runtimeLog -Pattern $rollbackLine -SimpleMatch -Quiet)
        if ($committed) {
            if ((Get-Content -Raw -LiteralPath $sentinel) -cne $original -or (Test-Path -LiteralPath $added)) {
                throw 'Rollback did not restore the pre-update sentinel and remove the post-snapshot file.'
            }
            if (!(Test-Path -LiteralPath (Join-Path $updatesDir "$UpdateVersion\failed"))) {
                throw 'Rollback did not mark the failed update.'
            }
            Assert-PublicUpdateFeed
            $script:updateObservations.phases += 'recovery-committed'
            $script:updateObservations.snapshotSentinelRestored = $true
            $script:updateObservations.postSnapshotFileRemoved = $true
            $script:updateObservations.rollbackLog = $rollbackLine
            # Preserve the fault through original reinstall AND recovery commit.
            # Explicitly relaunch after stopping the coordinator-launched shell.
            Stop-SmokeProcesses -InstallDir $InstallDir -StateDir $StateDir
            Wait-SmokeRuntimeStopped
            Set-SmokeClientConfig @{ autoStartRuntime = $true }
            return Start-Process -FilePath $clientExe -WindowStyle Hidden -PassThru
        }
        Start-Sleep -Milliseconds 200
    } while ((Get-Date) -lt $deadline)
    throw 'The installed client did not commit automatic rollback of the pinned update.'
}

function Get-InstalledClientProcess {
    $installPrefix = (Get-NormalizedPath $InstallDir) + [IO.Path]::DirectorySeparatorChar
    return Get-CimInstance Win32_Process -Filter "Name = 'kombify-homelab-client.exe'" |
        Where-Object { $_.ExecutablePath -and $_.ExecutablePath.StartsWith($installPrefix, [StringComparison]::OrdinalIgnoreCase) } |
        Select-Object -First 1
}

function Save-SmokeDiagnostics {
    $runtimeRoot = Join-Path $StateDir "runtime"
    if (!(Test-Path -LiteralPath $runtimeRoot)) { return }
    Get-ChildItem -LiteralPath $runtimeRoot -Recurse -File -Include *.log, *.jsonl -ErrorAction SilentlyContinue |
        Where-Object { $_.FullName -notmatch '\\postgres\\data\\' -and $_.Length -lt 50MB } |
        ForEach-Object {
            $relative = $_.FullName.Substring($runtimeRoot.Length).TrimStart('\') -replace '[\\/]', '__'
            Copy-Item -LiteralPath $_.FullName -Destination (Join-Path $DiagnosticsDir $relative) -Force
        }
}

$smokePorts = @($LocalPort, $localGrpcPort, $webViewDebugPort)
# The first-start local choice can activate the installation's LAN bridge.
if ($Installer -eq 'setup') { $smokePorts += 5264 }
foreach ($requiredPort in $smokePorts) {
    $occupiedLocalRuntime = Get-NetTCPConnection -LocalPort $requiredPort -State Listen -ErrorAction SilentlyContinue
    if ($occupiedLocalRuntime) {
        $owners = ($occupiedLocalRuntime | Select-Object -ExpandProperty OwningProcess -Unique) -join ","
        throw "Refusing to run installed-client smoke while port $requiredPort is already in use (pid=$owners). Pass -LocalPort to use a free port pair."
    }
}

if (!$SkipPackage) {
    & $packageScript -Version $Version -SpecTemplatesPath $SpecTemplatesPath
}
$installerPath = if ($Installer -eq "setup") { $SetupPath } else { $installScript }
if (!(Test-Path -LiteralPath $installerPath)) {
    throw "Missing $Installer installer: $installerPath"
}
# Burn re-launches itself from a cache and resolves its payload from the
# original location, so it needs an absolute path.
if ($Installer -eq "setup") {
    $SetupPath = (Resolve-Path -LiteralPath $SetupPath).Path
    if ($RequireSigned) { Assert-AuthenticodeSigned -Path $SetupPath -Label 'kombify-Homelab-Setup.exe' }
    $setupDigests = @{}
    foreach ($bundle in @($SetupPath, $UpdateSetupPath)) {
        if ($bundle) { $setupDigests[$bundle] = (Get-FileHash -Algorithm SHA256 -LiteralPath $bundle).Hash }
    }
}

Initialize-SmokeCredentialReader
$flowPassed = $false
try {
    Stop-SmokeProcesses -InstallDir $InstallDir -StateDir $StateDir
    & $resetScript -StateDir $StateDir -InstallDir $InstallDir -IncludeClientConfig -Discard -RequireStopped

    if ($Installer -eq "setup") {
        Invoke-ShippedSetup -Action install
    } else {
        & $installScript -InstallDir $InstallDir -StateDir $StateDir -Mode local -NoShortcuts `
            -LocalUiUrl "$localOrigin/" `
            -LocalOnboardingUrl "$localOrigin/client/local?client=windows"
    }
    if ($Installer -eq 'setup' -and (Test-Path -LiteralPath $defaultProductInstall)) {
        $InstallDir = $defaultProductInstall
        $clientExe = Join-Path $InstallDir "kombify-homelab-client.exe"
        $runtimeExe = Join-Path $InstallDir "homelab.exe"
    }
    if ($Installer -eq 'setup') { Assert-InstalledLayout "$Version+$ExpectedRevision" }
    if ($updateRequested) {
        New-Item -ItemType Directory -Force -Path $StateDir | Out-Null
        Set-SmokeClientConfig @{ mode = 'local'; updateManifestUrl = $publicUpdateFeed; updateChannel = 'stable'; autoUpdate = $false }
        $updateObservations = [ordered]@{
            schema = 'homelab.installed-update-observations/v2'
            result = 'PENDING'; mode = $UpdateProof; repository = 'kombifyio/Homelab'
            statePath = $StateDir; smokeId = $smokeId; initialStateAbsent = $stateInitiallyAbsent
            workflowRun = $env:GITHUB_RUN_ID; workflowAttempt = $env:GITHUB_RUN_ATTEMPT; harnessRevision = $env:GITHUB_SHA
            from = @{ tag = "v$Version"; version = $Version; publicSource = $ExpectedRevision
                setupSha256 = (Get-FileHash -Algorithm SHA256 -LiteralPath $SetupPath).Hash.ToLowerInvariant() }
            to = @{ tag = "v$UpdateVersion"; version = $UpdateVersion; publicSource = $UpdateRevision
                setupSha256 = (Get-FileHash -Algorithm SHA256 -LiteralPath $UpdateSetupPath).Hash.ToLowerInvariant() }
            phases = @(); startedAt = (Get-Date).ToUniversalTime().ToString('o')
            scope = if ($UpdateProof -eq 'rollback') { 'installed recovery with runtime startup disabled; no migration rollback claim' }
                else { 'installed public-feed upgrade and retained owner/Wallet state' }
        }
    }
    if (!(Test-Path -LiteralPath $clientExe) -or !(Test-Path -LiteralPath $runtimeExe)) {
        throw "The $Installer installer did not install the client and runtime into $InstallDir"
    }
    if ($RequireSigned) {
        Assert-AuthenticodeSigned -Path $clientExe -Label 'kombify-homelab-client.exe'
        Assert-AuthenticodeSigned -Path $runtimeExe -Label 'homelab.exe'
        Write-Host '[windows-client-installed-smoke] authenticode signature valid for setup, client and runtime'
    }
    Write-Host "[windows-client-installed-smoke] installed through the $Installer installer at $InstallDir"
    if ($OfflineFirewallGroup) { Assert-OutboundBlocked }

    $env:HOMELAB_CLIENT_STATE_DIR = $StateDir
    $env:HOMELAB_SMOKE_BASE_URL = $localOrigin
    $env:HOMELAB_SMOKE_CDP_URL = "http://127.0.0.1:$webViewDebugPort"
    $env:HOMELAB_SMOKE_MARKER_NAME = "installed-smoke-$smokeId"
    $env:WEBVIEW2_ADDITIONAL_BROWSER_ARGUMENTS = "--remote-debugging-address=127.0.0.1 --remote-debugging-port=$webViewDebugPort --lang=en-US"
    $process = Start-Process -FilePath $clientExe -WindowStyle Hidden -PassThru
    Write-Host "[windows-client-installed-smoke] started client pid=$($process.Id)"
    Wait-Endpoint "$localOrigin/api/v1/auth/mode" -TimeoutSeconds 180 -FirstStartClient $process | Out-Null
    Assert-InstalledRuntime
    if (!$updateRequested) {
        $workerTarget = Get-StateScopedCredentialTarget -BaseTarget 'kombify/techstack/local/worker-signing' -StateDir $StateDir
        if (![KombifyCredentialReader]::Exists($workerTarget)) {
            throw 'The offline first start did not establish its own local worker signing configuration.'
        }
    }
    $runtimeLog = Join-Path $StateDir "runtime\homelab-runtime.log"
    Wait-LogLine -Path $runtimeLog -Pattern "local device session restored"

    foreach ($forbiddenSecretFile in @("device-token.txt", "session-secret.txt")) {
        $forbiddenPath = Join-Path $StateDir "runtime\$forbiddenSecretFile"
        if (Test-Path -LiteralPath $forbiddenPath) {
            throw "Local secret was written to disk: $forbiddenPath"
        }
    }
    $deviceCredentialTarget = Get-StateScopedCredentialTarget `
        -BaseTarget "kombify/techstack/local/device-session-token" `
        -StateDir $StateDir
    $deviceToken = (Get-WindowsGenericCredentialSecret -Target $deviceCredentialTarget).Trim()
    if ($deviceToken.Length -lt 32) {
        throw "Local device token is unexpectedly short."
    }
    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $deviceDigest = $sha.ComputeHash([Text.Encoding]::UTF8.GetBytes($deviceToken))
        $expectedSubject = "device:" + ([BitConverter]::ToString($deviceDigest)).Replace("-", "").ToLowerInvariant()
    } finally { $sha.Dispose() }
    $firstIdentity = Invoke-LocalUiSmoke -ClientProcessId $process.Id -CreateMarker
    if ($firstIdentity.subject -ne $expectedSubject) {
        throw "Native WebView identity does not match this installation's device credential."
    }
    if ($updateRequested) {
        $updateObservations.originalShellProductVersion = Get-InstalledShellVersion
        if ($updateObservations.originalShellProductVersion -ne "$Version+$ExpectedRevision") {
            throw 'The original installed shell does not match the pinned public release.'
        }
        Assert-PublicUpdateFeed
        Stop-SmokeProcesses -InstallDir $InstallDir -StateDir $StateDir
        Wait-SmokeRuntimeStopped
        Set-SmokeClientConfig @{ autoUpdate = $true }
        $process = Start-Process -FilePath $clientExe -WindowStyle Hidden -PassThru
        Wait-Endpoint "$localOrigin/api/v1/auth/mode" | Out-Null
        Assert-InstalledRuntime
    }

    $restartVersion = $Version
    $restartRevision = $ExpectedRevision
    if ($updateRequested) {
        $stageDescriptor = Join-Path $StateDir "updates\$UpdateVersion\stage.json"
        $stagedManifest = Join-Path $StateDir "updates\$UpdateVersion\manifest.json"
        $stageDeadline = (Get-Date).AddMinutes(10)
        while ((!(Test-Path -LiteralPath $stageDescriptor) -or !(Test-Path -LiteralPath $stagedManifest)) -and (Get-Date) -lt $stageDeadline) {
            Start-Sleep -Seconds 2
        }
        if (!(Test-Path -LiteralPath $stageDescriptor) -or !(Test-Path -LiteralPath $stagedManifest)) {
            throw "The installed client did not stage the signed update $UpdateVersion."
        }
        Assert-PublicUpdateFeed
        $verifiedUpdate = & $runtimeExe client-update --staging-dir $updatesDir --channel stable --verify-staged-version $UpdateVersion | ConvertFrom-Json
        if ($LASTEXITCODE -ne 0 -or $verifiedUpdate.status -ne 'verified-update' -or
            $verifiedUpdate.package_sha256 -ne $updateObservations.to.setupSha256) {
            throw 'The installed verifier did not authenticate the pinned public update package.'
        }
        $verifiedRecovery = & $runtimeExe client-update --staging-dir (Join-Path $updatesDir 'rollback') --channel stable `
            --verify-staged-version $Version --recovery-version $Version | ConvertFrom-Json
        if ($LASTEXITCODE -ne 0 -or $verifiedRecovery.status -ne 'verified-recovery' -or
            $verifiedRecovery.package_sha256 -ne $updateObservations.from.setupSha256) {
            throw 'The installed verifier did not authenticate the original public recovery package.'
        }
        $updateObservations.signedPackageVerification = @{
            update = @{ status = $verifiedUpdate.status; sha256 = $verifiedUpdate.package_sha256; size = $verifiedUpdate.package_size }
            recovery = @{ status = $verifiedRecovery.status; sha256 = $verifiedRecovery.package_sha256; size = $verifiedRecovery.package_size }
        }
        $updateObservations.phases += 'signed-update-and-recovery-staged'
        Write-Host "[windows-client-installed-smoke] installed client verified and staged update $UpdateVersion"
        $restartVersion = $UpdateVersion
        $restartRevision = $UpdateRevision
    }

    Stop-SmokeProcesses -InstallDir $InstallDir -StateDir $StateDir
    if ($updateRequested) { Wait-SmokeRuntimeStopped }
    Move-Item -LiteralPath $runtimeLog -Destination (Join-Path $StateDir "runtime\homelab-runtime-first-start.log")
    if ($UpdateProof -eq 'rollback') {
        $process = Wait-InstalledRollback
        $restartVersion = $Version
        $restartRevision = $ExpectedRevision
    } else {
        $process = Start-Process -FilePath $clientExe -WindowStyle Hidden -PassThru
    }
    Write-Host "[windows-client-installed-smoke] restarted client pid=$($process.Id)"
    if ($UpdateProof -eq 'public-feed') {
        # The previous version applies the staged installer and restarts as
        # the new version; its runtime must come back on the retained data.
        $updateDeadline = (Get-Date).AddMinutes(10)
        $observedVersion = ""
        while ((Get-Date) -lt $updateDeadline) {
            try {
                $observedVersion = (Invoke-RestMethod -Uri "$localOrigin/api/v1/info" -TimeoutSec 3).data.version
                if ($observedVersion -eq $UpdateVersion) { break }
            } catch {
                $observedVersion = ""
            }
            Start-Sleep -Seconds 3
        }
        if ($observedVersion -ne $UpdateVersion) {
            throw "The client did not come back as $UpdateVersion after applying its staged update (last seen: $observedVersion)."
        }
        $process = Get-InstalledClientProcess
        if (!$process) { throw "The updated client is not running from $InstallDir." }
        $process = Get-Process -Id $process.ProcessId
    }
    $restartClient = if (!$updateRequested) { $process }
    Wait-Endpoint "$localOrigin/api/v1/auth/mode" -FirstStartClient $restartClient | Out-Null
    Assert-InstalledRuntime -ExpectVersion $restartVersion -ExpectRevision $restartRevision
    if ($updateRequested) { Assert-InstalledLayout "$restartVersion+$restartRevision" }
    Wait-LogLine -Path $runtimeLog -Pattern "local device session restored"
    if ($UpdateProof -eq 'public-feed') {
        Wait-LogLine -Path $runtimeLog -Pattern "client update applied: $Version -> $UpdateVersion"
        if (Test-Path -LiteralPath (Join-Path $StateDir "updates\pending.json")) {
            throw "The applied update left its pending marker behind."
        }
        Write-Host "[windows-client-installed-smoke] update $Version -> $UpdateVersion applied by the installed client"
        Assert-PublicUpdateFeed
        $updateObservations.phases += 'update-committed'
    }
    $restartedIdentity = Invoke-LocalUiSmoke -ClientProcessId $process.Id
    if ($restartedIdentity.subject -ne $firstIdentity.subject -or
        $restartedIdentity.tenantId -ne $firstIdentity.tenantId -or
        $restartedIdentity.email -ne $firstIdentity.email) {
        throw "Local operator identity changed after client restart."
    }
    if ($restartedIdentity.markerId -ne $firstIdentity.markerId) {
        throw "Retained encrypted state changed after client restart."
    }
    Write-Host "[windows-client-installed-smoke] restart retained the operator identity and encrypted Wallet state"

    if ($updateRequested) {
        if (Test-Path -LiteralPath $pendingPath) { throw 'Recovery remains pending after the final runtime start.' }
        if ($UpdateProof -eq 'rollback' -and !(Test-Path -LiteralPath (Join-Path $updatesDir "$UpdateVersion\failed"))) {
            throw 'The recovered installation did not retain its failed-update marker.'
        }
        $updateObservations.finalShellProductVersion = Get-InstalledShellVersion
        if ($updateObservations.finalShellProductVersion -ne "$restartVersion+$restartRevision") {
            throw 'The final installed shell and runtime versions differ.'
        }
        $updateObservations.finalRuntime = @{ version = $restartVersion; publicSource = $restartRevision }
        $updateObservations.identity = @{ subjectBefore = $firstIdentity.subject; subjectAfter = $restartedIdentity.subject
            tenantBefore = $firstIdentity.tenantId; tenantAfter = $restartedIdentity.tenantId
            markerBefore = $firstIdentity.markerId; markerAfter = $restartedIdentity.markerId }
        $updateObservations.identityRetained = $true
        $updateObservations.encryptedWalletMarkerRetained = $true
        $updateObservations.pendingConsumed = $true
        $updateObservations.result = 'PENDING_CLEANUP'
        $updateObservations.finishedAt = (Get-Date).ToUniversalTime().ToString('o')
    }
    if ($Installer -eq "setup" -and !$KeepInstall) {
        Stop-SmokeProcesses -InstallDir $InstallDir -StateDir $StateDir
        $activeBundle = if ($UpdateProof -eq 'public-feed') { $UpdateSetupPath } else { $SetupPath }
        Invoke-ShippedSetup -Action uninstall -BundlePath $activeBundle
        if ((Test-Path -LiteralPath $clientExe) -or (Test-Path -LiteralPath $runtimeExe)) {
            throw "The shipped uninstaller left Homelab Runtime binaries in $InstallDir"
        }
        if (!(Test-Path -LiteralPath (Join-Path $StateDir "runtime\postgres\data\PG_VERSION"))) {
            throw "Uninstall removed the retained local PostgreSQL data."
        }
        if ((Get-WindowsGenericCredentialSecret -Target $deviceCredentialTarget).Trim() -ne $deviceToken) {
            throw "Uninstall removed the retained local device credential."
        }
        Write-Host "[windows-client-installed-smoke] uninstall removed the binaries and retained local data and credentials"
    }
    $flowPassed = $true
    Write-Host "[windows-client-installed-smoke] flow complete; reconciling cleanup"
} catch {
    if ($updateObservations) {
        $updateObservations.result = 'FAIL'
        $updateObservations.failure = ($_.Exception.Message -split "`r?`n")[0]
        $updateObservations.finishedAt = (Get-Date).ToUniversalTime().ToString('o')
    }
    throw
} finally {
    # Every action gets its own guard: a diagnostics/uninstall/reset failure must
    # never prevent the remaining custody, firewall and process cleanup.
    $cleanupErrors = [Collections.Generic.List[string]]::new()
    $cleanup = [ordered]@{ result = 'PENDING'; errors = @(); errorDetails = @() }
    function Invoke-SmokeCleanup([string]$Name, [scriptblock]$Action) {
        try { & $Action | Out-Null } catch {
            $cleanupErrors.Add($Name)
            $cause = $_.Exception
            while ($cause.InnerException) { $cause = $cause.InnerException }
            # Keep errors actionable without logging credential values or messages.
            $cleanup.errorDetails += [ordered]@{ action = $Name; line = $_.InvocationInfo.ScriptLineNumber
                exceptionType = $cause.GetType().FullName; hresult = $cause.HResult
                win32 = if ($cause -is [ComponentModel.Win32Exception]) { $cause.NativeErrorCode } else { $null } }
        }
    }
    # Setup can abort after launching per-user binaries but before reporting
    # their location. Both setup roots were checked to be empty on admission.
    $cleanupRoots = if ($Installer -eq 'setup') { @($defaultProductInstall, $setupInstallDir) } else { @($InstallDir) }
    foreach ($cleanupRoot in $cleanupRoots) {
        Invoke-SmokeCleanup 'stop-processes' { Stop-SmokeProcesses -InstallDir $cleanupRoot -StateDir $StateDir }
    }
    Invoke-SmokeCleanup 'diagnostics' { Save-SmokeDiagnostics }
    foreach ($entry in $previousEnvironment.GetEnumerator()) {
        Invoke-SmokeCleanup ('environment-' + $entry.Key) {
            # PowerShell binds $null to an empty string; NullString restores absence.
            if ($null -eq $entry.Value) {
                [Environment]::SetEnvironmentVariable($entry.Key, [NullString]::Value)
            } else {
                [Environment]::SetEnvironmentVariable($entry.Key, $entry.Value)
            }
        }
    }
    if (!$KeepInstall) {
        Invoke-SmokeCleanup 'uninstall' {
            if ($Installer -eq 'setup') {
                # Either Burn registration can survive an interrupted handoff,
                # even if the client binary was already moved or deleted.
                $bundles = if ($updateRequested) { @($UpdateSetupPath, $SetupPath) } else { @($SetupPath) }
                foreach ($bundle in $bundles) {
                    if (!(Test-SmokeSetupPresent $defaultProductInstall $setupInstallDir)) { break }
                    Invoke-SmokeCleanup 'uninstall-bundle' { Invoke-ShippedSetup -Action uninstall -BundlePath $bundle }
                }
            } elseif (Test-Path -LiteralPath $InstallDir) {
                $resolvedInstallDir = Get-NormalizedPath ((Resolve-Path -LiteralPath $InstallDir).Path)
                if (!(Test-StrictChildPath $resolvedInstallDir $allowedInstallRoot) -or
                    $resolvedInstallDir.Equals($defaultProductInstall, [StringComparison]::OrdinalIgnoreCase)) {
                    throw 'Portable cleanup escaped its isolated boundary.'
                }
                Assert-NoReparsePointInBoundary $resolvedInstallDir $allowedInstallRoot
                Remove-Item -LiteralPath $resolvedInstallDir -Recurse -Force
            }
        }
    }
    # Stop again if an installer coordinator restarted the shell during uninstall.
    foreach ($cleanupRoot in $cleanupRoots) {
        Invoke-SmokeCleanup 'stop-after-uninstall' { Stop-SmokeProcesses -InstallDir $cleanupRoot -StateDir $StateDir }
    }
    if (!$KeepState) {
        Invoke-SmokeCleanup 'reset-state-and-credentials' {
            & $resetScript -StateDir $StateDir -InstallDir $InstallDir -IncludeClientConfig -Discard -RequireStopped
        }
        Invoke-SmokeCleanup 'remove-fresh-state' {
            if ($stateInitiallyAbsent -and (Test-Path -LiteralPath $StateDir)) {
                if (!(Test-StrictChildPath $StateDir $allowedStateRoot) -or $StateDir -eq $defaultProductState) {
                    throw 'State cleanup escaped its isolated boundary.'
                }
                Assert-NoReparsePointInBoundary $StateDir $allowedStateRoot
                Remove-Item -LiteralPath $StateDir -Recurse -Force
            }
        }
    }
    Invoke-SmokeCleanup 'readback' {
        $cleanup.processesAbsent = @(foreach ($cleanupRoot in $cleanupRoots) {
            Get-SmokeProcesses -InstallDir $cleanupRoot -StateDir $StateDir
        }).Count -eq 0
        $cleanup.portsFree = @(Get-NetTCPConnection -State Listen -ErrorAction Stop | Where-Object LocalPort -In $smokePorts).Count -eq 0
        $cleanup.binariesAbsent = !(Test-Path -LiteralPath $clientExe) -and !(Test-Path -LiteralPath $runtimeExe)
        if ($Installer -eq 'setup') {
            $cleanup.userInstallAbsent = !(Test-Path -LiteralPath $defaultProductInstall) -and !(Test-Path -LiteralPath $userRegistration)
            $cleanup.machineInstallAbsent = !(Test-Path -LiteralPath $setupInstallDir) -and !(Test-Path -LiteralPath $machineRegistration)
            $cleanup.uninstallEntriesAbsent = @(Get-SmokeUninstallEntries).Count -eq 0
            $cleanup.binariesAbsent = $cleanup.binariesAbsent -and $cleanup.userInstallAbsent -and
                $cleanup.machineInstallAbsent -and $cleanup.uninstallEntriesAbsent
        }
        $cleanup.enrollmentFirewallAbsent = $Installer -ne 'setup' -or $KeepInstall -or
            @(Get-NetFirewallRule -ErrorAction Stop | Where-Object DisplayName -In @(
                'kombify Homelab Runtime private LAN enrollment', 'kombify Techstack private LAN enrollment')).Count -eq 0
        $cleanup.stateAbsent = !(Test-Path -LiteralPath $StateDir)
        $cleanup.credentialsAbsent = $false
        if ('KombifyCredentialReader' -as [type]) {
            $cleanup.credentialsAbsent = Test-SmokeCredentialsAbsent $StateDir
        } else { throw 'Credential readback is unavailable.' }
        $cleanup.environmentMismatchNames = @($previousEnvironment.GetEnumerator() | Where-Object {
            ![object]::Equals([Environment]::GetEnvironmentVariable($_.Key), $_.Value)
        } | ForEach-Object { $_.Key })
        $cleanup.environmentRestored = $cleanup.environmentMismatchNames.Count -eq 0
        if (!$cleanup.processesAbsent -or !$cleanup.portsFree -or !$cleanup.enrollmentFirewallAbsent -or !$cleanup.environmentRestored -or
            (!$KeepInstall -and !$cleanup.binariesAbsent) -or (!$KeepState -and
            (!$cleanup.credentialsAbsent -or ($stateInitiallyAbsent -and !$cleanup.stateAbsent)))) {
            throw 'Smoke cleanup readback found residue.'
        }
    }
    Invoke-SmokeCleanup 'cleanup-receipt' {
        $cleanup.errors = $cleanupErrors.ToArray()
        $cleanup.result = if ($cleanupErrors.Count -eq 0) { 'PASS' } else { 'FAIL' }
        $cleanup | ConvertTo-Json -Depth 8 |
            Set-Content -LiteralPath (Join-Path $DiagnosticsDir 'cleanup-readback.json') -Encoding utf8
    }
    $cleanup.errors = $cleanupErrors.ToArray()
    $cleanup.result = if ($cleanupErrors.Count -eq 0) { 'PASS' } else { 'FAIL' }
    if ($updateObservations) {
        $updateObservations.cleanup = $cleanup
        $updateObservations.result = if ($flowPassed -and $cleanup.result -eq 'PASS') { 'PASS' } else { 'FAIL' }
        $updateObservations.finishedAt = (Get-Date).ToUniversalTime().ToString('o')
        $updateObservations | ConvertTo-Json -Depth 35 |
            Set-Content -LiteralPath (Join-Path $DiagnosticsDir 'update-observations.json') -Encoding UTF8
    }
    if ($cleanupErrors.Count -gt 0) { throw ('Smoke cleanup failed: ' + ($cleanupErrors -join ',')) }
}

# The native device lane admits success only after the full flow and cleanup.
if ($flowPassed) {
    Write-Host '[windows-client-installed-smoke] ok'
}
