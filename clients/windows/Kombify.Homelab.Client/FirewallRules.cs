using System.ComponentModel;
using System.Diagnostics;
using System.Runtime.InteropServices;
using System.Security.Principal;
using Microsoft.Win32;
using Microsoft.Win32.SafeHandles;

namespace Kombify.Homelab.Client;

// Removes computer-wide Windows entries left behind by this installation when a person removes Homelab Runtime
// (installer/wix/Homelab.wxs, RemoveComputerRules):
//
//   1. Inbound firewall rules Windows wrote for homelab.exe (Local edition; platform-7rni.10.118, platform-z61vfr).
//   2. Local home DNS NRPT rules ("StackKits <domain>") and root certificates ("kombify Homelab <domain>") that
//      HomeNames.cs installed, when no other Homelab Runtime edition remains on this computer (platform-7rni.10.126).
//
// Only an administrator can delete these entries. On per-user interactive removal, the client checks whether any entry
// exists first and asks Windows for administrator rights at most once by starting itself elevated. Quiet removal asks
// nothing, and per-machine (-Machine) MSI removal already runs elevated and invokes the elevated pass directly.
internal static class FirewallRules
{
    internal const string RemoveForUninstallSwitch = "--remove-firewall-rules";
    internal const string RemoveElevatedSwitch = "--remove-computer-rules-elevated";
    internal const string KeepHomeNamesSwitch = "--keep-home-names";

    private const string RulesKey = @"SYSTEM\CurrentControlSet\Services\SharedAccess\Parameters\FirewallPolicy\FirewallRules";

    internal static bool OtherEditionInstalled()
    {
        var keyPath = @"Software\kombify\Homelab\" + DesktopEdition.OtherRegistryEditionName;
        return HasStartMenuKey(Registry.CurrentUser, keyPath) || HasStartMenuKey(Registry.LocalMachine, keyPath);
    }

    private static bool HasStartMenuKey(RegistryKey root, string keyPath)
    {
        try
        {
            using var key = root.OpenSubKey(keyPath);
            return key?.GetValue("StartMenuInstalled") is not null;
        }
        catch (Exception error) when (error is System.Security.SecurityException or IOException or UnauthorizedAccessException)
        {
            return false;
        }
    }

    internal static void RemoveForUninstall(bool removeHomeNames)
    {
        try
        {
            var hasFirewall = HasRuntimeFirewallRules();
            var hasHomeNames = removeHomeNames && HomeNames.HasInstalledEntries();
            if (!hasFirewall && !hasHomeNames) return;

            if (IsProcessElevated())
            {
                RemoveElevated(removeHomeNames);
                return;
            }

            if (Environment.ProcessPath is not { Length: > 0 } executable) return;
            // The question belongs to the setup window; without an owner it would wait in the taskbar. Windows shows no
            // error window of its own: the removal would wait for the person to close it.
            var parameters = removeHomeNames
                ? RemoveElevatedSwitch
                : $"{RemoveElevatedSwitch} {KeepHomeNamesSwitch}";
            var elevated = new ShellExecuteInfo
            {
                Size = Marshal.SizeOf<ShellExecuteInfo>(),
                Mask = SeeMaskNoCloseProcess | SeeMaskNoAsync | SeeMaskFlagNoUi,
                Owner = GetForegroundWindow(),
                Verb = "runas",
                File = executable,
                Parameters = parameters,
            };
            if (!ShellExecuteEx(ref elevated)) return; // Declined or not allowed: the removal goes on and the rules stay.
            using var process = new SafeProcessHandle(elevated.Process, ownsHandle: true);
            _ = WaitForSingleObject(process, 60_000);
        }
        catch (Exception error) when (error is System.Security.SecurityException or IOException or UnauthorizedAccessException or Win32Exception)
        {
            // The rules cannot be read or cleaned here: the removal goes on.
        }
    }

    internal static void RemoveElevated(bool removeHomeNames)
    {
        RemoveRuntimeFirewallRulesElevated();
        if (removeHomeNames) HomeNames.RemoveAllElevated();
    }

    private static bool IsProcessElevated()
    {
        try
        {
            using var identity = WindowsIdentity.GetCurrent();
            return new WindowsPrincipal(identity).IsInRole(WindowsBuiltInRole.Administrator);
        }
        catch (Exception error) when (error is System.Security.SecurityException or UnauthorizedAccessException)
        {
            return false;
        }
    }

    private static bool HasRuntimeFirewallRules()
    {
#if CLOUD_DESKTOP
        return false;
#else
        var runtime = NormalizePath(Path.Combine(AppContext.BaseDirectory, "homelab.exe"));
        return runtime is not null && MatchingProgramValues(runtime).Count > 0;
#endif
    }

    private static void RemoveRuntimeFirewallRulesElevated()
    {
#if !CLOUD_DESKTOP
        var runtime = NormalizePath(Path.Combine(AppContext.BaseDirectory, "homelab.exe"));
        if (runtime is null) return;
        var targets = new HashSet<string>(StringComparer.OrdinalIgnoreCase) { runtime };
        foreach (var rawApp in MatchingProgramValues(runtime))
            targets.Add(rawApp);

        var netshPath = Path.Combine(Environment.SystemDirectory, "netsh.exe");
        foreach (var target in targets)
        {
            try
            {
                var start = new ProcessStartInfo(netshPath)
                {
                    UseShellExecute = false,
                    CreateNoWindow = true,
                    WorkingDirectory = Environment.SystemDirectory,
                };
                start.ArgumentList.Add("advfirewall");
                start.ArgumentList.Add("firewall");
                start.ArgumentList.Add("delete");
                start.ArgumentList.Add("rule");
                start.ArgumentList.Add("name=all");
                start.ArgumentList.Add($"program={target}");
                using var process = Process.Start(start);
                if (process is null) continue;
                if (!process.WaitForExit(30_000))
                    process.Kill(entireProcessTree: true);
            }
            catch (Exception error) when (error is Win32Exception or InvalidOperationException or IOException or UnauthorizedAccessException) { }
        }
#endif
    }

#if !CLOUD_DESKTOP
    private static List<string> MatchingProgramValues(string normalizedProgram)
    {
        var matches = new List<string>();
        try
        {
            using var rules = Registry.LocalMachine.OpenSubKey(RulesKey);
            if (rules is null) return matches;
            foreach (var name in rules.GetValueNames())
            {
                if (rules.GetValue(name) is not string rule) continue;
                foreach (var part in rule.Split('|'))
                {
                    if (!part.StartsWith("App=", StringComparison.OrdinalIgnoreCase)) continue;
                    var raw = part[4..].Trim();
                    var expanded = NormalizePath(Environment.ExpandEnvironmentVariables(raw));
                    if (expanded is not null && expanded.Equals(normalizedProgram, StringComparison.OrdinalIgnoreCase))
                        matches.Add(raw);
                }
            }
        }
        catch (Exception error) when (error is System.Security.SecurityException or IOException or UnauthorizedAccessException) { }
        return matches;
    }

    private static string? NormalizePath(string path)
    {
        try
        {
            return string.IsNullOrWhiteSpace(path) ? null : Path.GetFullPath(path.Trim('"'));
        }
        catch (Exception error) when (error is ArgumentException or NotSupportedException or PathTooLongException)
        {
            return null;
        }
    }
#endif

    private const uint SeeMaskNoCloseProcess = 0x40;
    private const uint SeeMaskNoAsync = 0x100;
    private const uint SeeMaskFlagNoUi = 0x400;

    [StructLayout(LayoutKind.Sequential, CharSet = CharSet.Unicode)]
    private struct ShellExecuteInfo
    {
        public int Size;
        public uint Mask;
        public nint Owner;
        public string Verb;
        public string File;
        public string Parameters;
        public string? Directory;
        public int Show;
        public nint Instance;
        public nint IdList;
        public string? Class;
        public nint ClassKey;
        public uint HotKey;
        public nint IconOrMonitor;
        public nint Process;
    }

    [DllImport("shell32.dll", EntryPoint = "ShellExecuteExW", CharSet = CharSet.Unicode, SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool ShellExecuteEx(ref ShellExecuteInfo info);

    [DllImport("kernel32.dll")]
    private static extern uint WaitForSingleObject(SafeProcessHandle process, uint milliseconds);

    [DllImport("user32.dll")]
    private static extern nint GetForegroundWindow();
}
