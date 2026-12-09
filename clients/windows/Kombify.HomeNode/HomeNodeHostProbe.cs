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

/// <summary>The real host: wsl.exe for feature state and the Windows version and disk for the rest.</summary>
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
        return new HomeNodeFacts
        {
            IsWindows = true,
            WindowsBuild = Environment.OSVersion.Version.Build,
            WslInstalled = status.Succeeded,
            RegisteredDistributions = ParseDistributions(list),
            FreeDiskBytes = FreeDiskBytes(paths.StateDirectory),
            RootfsPresent = File.Exists(paths.RootfsPath),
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
