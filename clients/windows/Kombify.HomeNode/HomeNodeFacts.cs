namespace Kombify.HomeNode;

/// <summary>
/// What the Windows host reports before anything is provisioned. Every value is
/// an observation: a missing number stays unknown instead of being guessed.
/// </summary>
public sealed record HomeNodeFacts
{
    public bool IsWindows { get; init; } = true;
    public int WindowsBuild { get; init; }
    public bool WslInstalled { get; init; }
    public IReadOnlyList<string> RegisteredDistributions { get; init; } = [];
    public long FreeDiskBytes { get; init; }
    public bool RootfsPresent { get; init; }

    public bool DistributionRegistered => RegisteredDistributions.Any(name =>
        name.Equals(HomeNodePaths.DistributionName, StringComparison.OrdinalIgnoreCase));
}
