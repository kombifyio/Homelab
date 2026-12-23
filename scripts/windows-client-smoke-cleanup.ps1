# Used by the isolated installed smoke and its outer same-host finalizer.
# Callers admit both empty setup roots before the first installation.
function Get-NormalizedPath([string]$Path) {
    if ([string]::IsNullOrWhiteSpace($Path)) {
        throw "Path is required."
    }
    return [IO.Path]::GetFullPath($Path).TrimEnd("\", "/")
}

function Get-SmokeProcesses {
    param([string[]]$InstallDir, [string[]]$StateDir, [switch]$HostReadback)

    $installPrefixes = foreach ($dir in $InstallDir) { (Get-NormalizedPath $dir) + [IO.Path]::DirectorySeparatorChar }
    $statePrefixes = foreach ($dir in $StateDir) { (Get-NormalizedPath $dir) + [IO.Path]::DirectorySeparatorChar }
    foreach ($record in Get-CimInstance Win32_Process -ErrorAction Stop) {
        $exe = [string]$record.ExecutablePath
        $cmd = [string]$record.CommandLine
        $client = $record.Name -in @('kombify-homelab-client.exe', 'homelab.exe')
        $installed = $stateExecutable = $stateCommand = $false
        foreach ($prefix in $installPrefixes) {
            if ($exe.StartsWith($prefix, [StringComparison]::OrdinalIgnoreCase)) { $installed = $true; break }
        }
        foreach ($prefix in $statePrefixes) {
            if ($exe.StartsWith($prefix, [StringComparison]::OrdinalIgnoreCase)) { $stateExecutable = $true }
            if ($cmd.IndexOf($prefix, [StringComparison]::OrdinalIgnoreCase) -ge 0) { $stateCommand = $true }
        }

        # Readback may reject an unexpected process. Termination requires a
        # known image and one of this run's own installation or state paths.
        if ($HostReadback) {
            if ($client -or $installed -or $stateExecutable -or $stateCommand) { $record }
        } elseif (($client -and $installed) -or
            ($record.Name -eq 'msedgewebview2.exe' -and $stateCommand) -or
            ($record.Name -eq 'postgres.exe' -and $stateExecutable) -or
            ($record.Name -eq 'cmd.exe' -and $stateCommand -and $cmd.IndexOf('postgres.exe', [StringComparison]::OrdinalIgnoreCase) -ge 0)) {
            $record
        }
    }
}

function Get-SmokeProcessImage([IntPtr]$Handle) {
    if (!('KombifySmokeProcess' -as [type])) {
        Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Text;
public static class KombifySmokeProcess {
    [DllImport("kernel32.dll", CharSet=CharSet.Unicode, ExactSpelling=true, SetLastError=true)]
    private static extern bool QueryFullProcessImageNameW(IntPtr process, uint flags, StringBuilder path, ref uint size);
    public static string Image(IntPtr process) {
        var path = new StringBuilder(32768);
        uint size = (uint)path.Capacity;
        if (!QueryFullProcessImageNameW(process, 0, path, ref size)) throw new Win32Exception(Marshal.GetLastWin32Error());
        return path.ToString();
    }
}
'@
    }
    return [KombifySmokeProcess]::Image($Handle)
}

function Open-SmokeProcess($Record) {
    if ($Record.CreationDate -isnot [datetime] -or !$Record.ExecutablePath -or !$Record.ProcessId) {
        throw 'Missing process identity.'
    }
    $expectedImage = Get-NormalizedPath $Record.ExecutablePath
    $expected = $Record.CreationDate.ToUniversalTime().Ticks
    try { $process = [Diagnostics.Process]::GetProcessById([int]$Record.ProcessId) }
    catch [ArgumentException] { return } # already gone
    $keep = $false
    $handle = $null
    try {
        try {
            # GetProcessById does not yet hold the Windows process open.
            $handle = $process.Handle
            if ($null -eq $handle -or $handle -eq [IntPtr]::Zero) { throw 'No process handle.' }
            if ($process.HasExited) { return }
            $actual = $process.StartTime.ToUniversalTime().Ticks
            # CIM has microsecond resolution. Query the image on the same
            # handle used for termination, without reading a dying child's PEB.
            $sameIdentity = ($actual - $actual % 10) -eq ($expected - $expected % 10) -and
                [string]::Equals((Get-NormalizedPath (Get-SmokeProcessImage $handle)),
                    $expectedImage, [StringComparison]::OrdinalIgnoreCase)
        } catch {
            if ($null -eq $handle -or $handle -eq [IntPtr]::Zero) {
                # A child may have disappeared between enumeration and OpenProcess.
                $filter = "ProcessId = $([int]$Record.ProcessId)"
                if (@(Get-CimInstance Win32_Process -Filter $filter -ErrorAction Stop).Count) { throw }
                return
            }
            # Metadata may disappear during teardown. Never kill this handle.
            # Only a signalled exit and an empty final readback can clear it.
            $keep = $true
            return @{ process = $process; terminate = $false }
        }
        if (!$sameIdentity) { throw 'Process identity changed before cleanup.' }
        $keep = $true
        return @{ process = $process; terminate = $true }
    } finally { if (!$keep) { $process.Dispose() } }
}

function Stop-SmokeProcesses {
    param([string[]]$InstallDir, [string[]]$StateDir)
    $stopping = [Collections.Generic.List[object]]::new()
    $failures = [Collections.Generic.List[string]]::new()
    try {
        foreach ($record in Get-SmokeProcesses -InstallDir $InstallDir -StateDir $StateDir) {
            try {
                $entry = Open-SmokeProcess $record
                if ($entry) { $stopping.Add($entry) }
            } catch { $failures.Add('identity') }
        }
        foreach ($entry in $stopping) {
            if (!$entry.terminate) { continue }
            # A terminating child can reject Kill before its handle is signalled.
            try { if (!$entry.process.HasExited) { $entry.process.Kill() } }
            catch { $entry.killFailed = $true }
        }
        # Termination is asynchronous. All processes share the shutdown budget.
        $remaining = [Diagnostics.Stopwatch]::StartNew()
        foreach ($entry in $stopping) {
            try {
                $wait = [int][Math]::Max(0L, 30000L - $remaining.ElapsedMilliseconds)
                if (!$entry.process.WaitForExit($wait)) {
                    if (!$entry.terminate) { $failures.Add('identity') }
                    elseif ($entry.killFailed) { $failures.Add('termination') }
                    else { $failures.Add('timeout') }
                }
            } catch { $failures.Add('wait') }
        }
    } finally {
        foreach ($entry in $stopping) {
            try { $entry.process.Dispose() } catch { $failures.Add('handle disposal') }
        }
    }
    # Detect a surviving or newly spawned child before reusing the state.
    if (@(Get-SmokeProcesses -InstallDir $InstallDir -StateDir $StateDir).Count) { $failures.Add('readback') }
    if ($failures.Count) { throw ('Incomplete process cleanup: ' + ($failures -join ', ')) }
}

function Get-SmokeUninstallEntries {
    foreach ($key in @('HKCU:\Software\Microsoft\Windows\CurrentVersion\Uninstall',
        'HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Uninstall',
        'HKLM:\SOFTWARE\WOW6432Node\Microsoft\Windows\CurrentVersion\Uninstall')) {
        if (!(Test-Path -LiteralPath $key)) { continue }
        Get-ChildItem -LiteralPath $key -ErrorAction Stop | Get-ItemProperty -ErrorAction Stop |
            Where-Object { $_.DisplayName -like '*Homelab*' }
    }
}

function Test-SmokeSetupPresent([string]$UserRoot, [string]$MachineRoot) {
    return (Test-Path -LiteralPath $UserRoot) -or (Test-Path -LiteralPath $MachineRoot) -or
        (Test-Path -LiteralPath 'HKLM:\Software\kombify\Homelab\Local') -or
        (Test-Path -LiteralPath 'HKCU:\Software\kombify\Homelab\Local') -or
        @(Get-SmokeUninstallEntries).Count -gt 0
}

function Test-StrictChildPath([string]$Path, [string]$Root) {
    $normalizedPath = Get-NormalizedPath $Path
    $normalizedRoot = Get-NormalizedPath $Root
    if ($normalizedPath.Equals($normalizedRoot, [StringComparison]::OrdinalIgnoreCase)) {
        return $false
    }
    $rootPrefix = $normalizedRoot + [IO.Path]::DirectorySeparatorChar
    return $normalizedPath.StartsWith($rootPrefix, [StringComparison]::OrdinalIgnoreCase)
}

function Assert-NoReparsePointInBoundary([string]$Path, [string]$Root) {
    $normalizedPath = Get-NormalizedPath $Path
    $normalizedRoot = Get-NormalizedPath $Root
    $current = $normalizedPath
    while ($true) {
        if (Test-Path -LiteralPath $current) {
            $item = Get-Item -Force -LiteralPath $current
            if (($item.Attributes -band [IO.FileAttributes]::ReparsePoint) -ne 0) {
                throw "Refusing a reparse-point path in the smoke boundary: $current"
            }
        }
        if ($current.Equals($normalizedRoot, [StringComparison]::OrdinalIgnoreCase)) {
            break
        }
        $parent = Get-NormalizedPath (Split-Path -Parent $current)
        $parentInsideBoundary = $parent.Equals($normalizedRoot, [StringComparison]::OrdinalIgnoreCase) -or
            (Test-StrictChildPath $parent $normalizedRoot)
        if ($parent.Equals($current, [StringComparison]::OrdinalIgnoreCase) -or !$parentInsideBoundary) {
            throw "Path escaped the smoke boundary while resolving ancestors: $Path"
        }
        $current = $parent
    }
}

function Get-StateScopedCredentialTarget {
    param(
        [string]$BaseTarget,
        [string]$StateDir
    )

    $defaultState = [IO.Path]::GetFullPath(
        (Join-Path $env:LOCALAPPDATA "kombify\techstack-client")
    ).TrimEnd("\", "/")
    $state = [IO.Path]::GetFullPath($StateDir).TrimEnd("\", "/")
    if ($state.Equals($defaultState, [StringComparison]::OrdinalIgnoreCase)) {
        return $BaseTarget
    }

    $sha = [Security.Cryptography.SHA256]::Create()
    try {
        $bytes = [Text.Encoding]::UTF8.GetBytes($state.ToUpperInvariant())
        $digest = $sha.ComputeHash($bytes)
        $hex = ($digest | ForEach-Object { $_.ToString("x2") }) -join ""
        return "$BaseTarget/state-$($hex.Substring(0, 16))"
    } finally {
        $sha.Dispose()
    }
}

function Initialize-SmokeCredentialReader {
    if (-not ("KombifyCredentialReader" -as [type])) {
        Add-Type -TypeDefinition @'
using System;
using System.ComponentModel;
using System.Runtime.InteropServices;
using System.Text;

public static class KombifyCredentialReader
{
    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    private struct Credential
    {
        public UInt32 Flags;
        public UInt32 Type;
        public string TargetName;
        public string Comment;
        public System.Runtime.InteropServices.ComTypes.FILETIME LastWritten;
        public UInt32 CredentialBlobSize;
        public IntPtr CredentialBlob;
        public UInt32 Persist;
        public UInt32 AttributeCount;
        public IntPtr Attributes;
        public string TargetAlias;
        public string UserName;
    }

    [DllImport("Advapi32.dll", EntryPoint = "CredReadW", CharSet = CharSet.Unicode, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool CredRead(string target, UInt32 type, UInt32 flags, out IntPtr credential);

    [DllImport("Advapi32.dll", EntryPoint = "CredFree")]
    private static extern void CredFree(IntPtr buffer);

    public static bool Exists(string target)
    {
        IntPtr pointer;
        if (!CredRead(target, 1, 0, out pointer)) {
            int error = Marshal.GetLastWin32Error();
            if (error == 1168) return false;
            throw new Win32Exception(error, "Credential existence check failed");
        }
        CredFree(pointer);
        return true;
    }

    public static string Read(string target)
    {
        IntPtr pointer;
        if (!CredRead(target, 1, 0, out pointer)) {
            throw new Win32Exception(Marshal.GetLastWin32Error(), "Credential not found: " + target);
        }
        byte[] bytes = null;
        try {
            var credential = Marshal.PtrToStructure<Credential>(pointer);
            bytes = new byte[credential.CredentialBlobSize];
            Marshal.Copy(credential.CredentialBlob, bytes, 0, bytes.Length);
            return Encoding.UTF8.GetString(bytes);
        } finally {
            if (bytes != null) Array.Clear(bytes, 0, bytes.Length);
            CredFree(pointer);
        }
    }
}
'@
    }

}

function Test-SmokeCredentialsAbsent([string]$StateDir) {
    Initialize-SmokeCredentialReader
    $remaining = @(@('cloud/stack/access-token', 'cloud/stack/refresh-token', 'local/runtime-session-secret',
        'local/device-session-token', 'local/worker-signing', 'local/runtime-encryption-key') | ForEach-Object {
        $target = Get-StateScopedCredentialTarget -BaseTarget "kombify/techstack/$_" -StateDir $StateDir
        if ([KombifyCredentialReader]::Exists($target)) { $target }
    })
    return $remaining.Count -eq 0
}
