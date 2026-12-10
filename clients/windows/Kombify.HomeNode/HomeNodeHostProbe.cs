namespace Kombify.HomeNode;

/// <summary>
/// Reads the Windows host before provisioning. The production probe asks wsl.exe; a dry-run
/// helper on another host supplies its facts so the plan and command composition can be
/// checked without Windows.
/// </summary>
public interface IHomeNodeHostProbe
{
    Task<HomeNodeFacts> ProbeAsync(HomeNodePaths paths, CancellationToken cancellationToken);
}

/// <summary>
/// The real host: wsl.exe and the Virtual Machine Platform feature for WSL2 readiness, and the
/// Windows version and disk for the rest. Every read runs without elevation; only enabling the
/// features (the plan's EnableWsl step) asks Windows for an administrator.
/// </summary>
public sealed class WslHomeNodeHostProbe : IHomeNodeHostProbe
{
    private readonly IHomeNodeRunner _runner;

    public WslHomeNodeHostProbe(IHomeNodeRunner runner) =>
        _runner = runner ?? throw new ArgumentNullException(nameof(runner));

    public async Task<HomeNodeFacts> ProbeAsync(HomeNodePaths paths, CancellationToken cancellationToken)
    {
        ArgumentNullException.ThrowIfNull(paths);
        paths.Validate();
        if (!OperatingSystem.IsWindows())
        {
            return new HomeNodeFacts { IsWindows = false };
        }

        var status = await _runner.RunAsync(
            new HomeNodeInvocation { FileName = "wsl.exe", Arguments = ["--status"] }, cancellationToken);
        var list = await _runner.RunAsync(
            new HomeNodeInvocation { FileName = "wsl.exe", Arguments = ["--list", "--quiet"] }, cancellationToken);
        // wsl.exe --status also succeeds when WSL is installed but Virtual Machine Platform, which
        // WSL2 needs, is off; the import would then fail. A standard user can read the feature state.
        var platform = await _runner.RunAsync(VirtualMachinePlatformQuery, cancellationToken);
        return new HomeNodeFacts
        {
            IsWindows = true,
            WindowsBuild = Environment.OSVersion.Version.Build,
            WslInstalled = status.Succeeded && ParseVirtualMachinePlatform(platform) != false,
            RegisteredDistributions = ParseDistributions(list),
            FreeDiskBytes = FreeDiskBytes(paths.StateDirectory),
            RootfsPresent = File.Exists(paths.RootfsPath),
        };
    }

    /// <summary>
    /// <c>Win32_OptionalFeature.InstallState</c> of VirtualMachinePlatform, read through CIM, which
    /// needs no administrator (DISM and Get-WindowsOptionalFeature do).
    /// </summary>
    internal static HomeNodeInvocation VirtualMachinePlatformQuery { get; } = new()
    {
        FileName = "powershell.exe",
        Arguments =
        [
            "-NoProfile", "-NonInteractive", "-Command",
            "(Get-CimInstance -ClassName Win32_OptionalFeature -Filter \"Name='VirtualMachinePlatform'\").InstallState",
        ],
    };

    /// <summary>
    /// True when enabled (1), false when disabled or absent (2, 3), null when unknown: an unreadable state
    /// never causes an elevation prompt by itself, wsl.exe --status then decides alone.
    /// </summary>
    internal static bool? ParseVirtualMachinePlatform(HomeNodeProcessResult result)
    {
        if (!result.Succeeded)
        {
            return null;
        }

        return result.StandardOutput.Trim() switch
        {
            "1" => true,
            "2" or "3" => false,
            _ => null,
        };
    }

    internal static IReadOnlyList<string> ParseDistributions(HomeNodeProcessResult result)
    {
        if (!result.Succeeded)
        {
            return [];
        }

        return result.StandardOutput
            .Split('\n', StringSplitOptions.RemoveEmptyEntries | StringSplitOptions.TrimEntries)
            .Where(line => line.Length > 0 && !line.Contains('\0'))
            .ToArray();
    }

    private static long FreeDiskBytes(string stateDirectory)
    {
        try
        {
            var root = Path.GetPathRoot(Path.GetFullPath(stateDirectory));
            if (string.IsNullOrEmpty(root))
            {
                return 0;
            }

            var drive = new DriveInfo(root);
            return drive.IsReady ? drive.AvailableFreeSpace : 0;
        }
        catch (Exception error) when (error is ArgumentException or IOException or UnauthorizedAccessException)
        {
            return 0;
        }
    }
}
