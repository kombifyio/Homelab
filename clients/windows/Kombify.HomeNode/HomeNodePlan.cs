namespace Kombify.HomeNode;

/// <summary>
/// The ordered, side-effect-free decision for one host. It is built only from
/// observed facts: the same facts always yield the same plan, and nothing here
/// starts a process or writes a file.
/// </summary>
public sealed record HomeNodePlan
{
    /// <summary>
    /// Windows 10 21H2 / Windows 11: the first releases whose inbox WSL installs
    /// a WSL2 kernel with <c>wsl --install</c>.
    /// </summary>
    public const int MinimumWindowsBuild = 19044;

    /// <summary>Same floor as the host preflight's "recommended" headroom (20 GB).</summary>
    public const long MinimumFreeDiskBytes = 20L * 1024 * 1024 * 1024;

    public required string ServerUrl { get; init; }
    public string BlockedReasonKey { get; init; } = "";
    public IReadOnlyList<HomeNodeStep> Steps { get; init; } = [];

    public bool Ready => BlockedReasonKey.Length == 0;

    /// <summary>Enabling WSL2 needs a Windows restart before the node can be imported.</summary>
    public bool RequiresRestart => Steps.Any(step => step.Kind == HomeNodeStepKind.EnableWsl);

    public string UptimeExpectationKey => HomeNodeMessages.UptimeExpectation;

    public string MigrationGuidanceKey => HomeNodeMessages.MigrationGuidance;

    public static HomeNodePlan Build(HomeNodeFacts facts, HomeNodePaths paths, string serverUrl)
    {
        ArgumentNullException.ThrowIfNull(facts);
        ArgumentNullException.ThrowIfNull(paths);
        paths.Validate();
        var normalized = HomeNodeTarget.NormalizeServerUrl(serverUrl);

        var blocked = BlockedReason(facts);
        if (blocked.Length > 0)
        {
            return new HomeNodePlan { ServerUrl = normalized, BlockedReasonKey = blocked };
        }

        var steps = new List<HomeNodeStep>();
        if (!facts.WslInstalled)
        {
            steps.Add(new HomeNodeStep(HomeNodeStepKind.EnableWsl, HomeNodeMessages.StepEnableWsl));
        }

        if (!facts.DistributionRegistered)
        {
            steps.Add(new HomeNodeStep(HomeNodeStepKind.ImportDistribution, HomeNodeMessages.StepImportDistribution));
        }

        steps.Add(new HomeNodeStep(HomeNodeStepKind.ConfigureSystemd, HomeNodeMessages.StepConfigureSystemd));
        steps.Add(new HomeNodeStep(HomeNodeStepKind.RestartDistribution, HomeNodeMessages.StepRestartDistribution));
        steps.Add(new HomeNodeStep(HomeNodeStepKind.VerifySystemd, HomeNodeMessages.StepVerifySystemd));
        steps.Add(new HomeNodeStep(HomeNodeStepKind.VerifyIsolation, HomeNodeMessages.StepVerifyIsolation));
        steps.Add(new HomeNodeStep(HomeNodeStepKind.BootstrapNode, HomeNodeMessages.StepInstallGuard));
        steps.Add(new HomeNodeStep(HomeNodeStepKind.VerifyNode, HomeNodeMessages.StepVerifyNode));
        steps.Add(new HomeNodeStep(HomeNodeStepKind.KeepAlive, HomeNodeMessages.StepKeepAlive));
        return new HomeNodePlan { ServerUrl = normalized, Steps = steps };
    }

    private static string BlockedReason(HomeNodeFacts facts)
    {
        if (!facts.IsWindows)
        {
            return HomeNodeMessages.BlockedNotWindows;
        }

        if (facts.WindowsBuild < MinimumWindowsBuild)
        {
            return HomeNodeMessages.BlockedWindowsTooOld;
        }

        if (facts.FreeDiskBytes < MinimumFreeDiskBytes)
        {
            return HomeNodeMessages.BlockedDiskLow;
        }

        if (!facts.RootfsPresent)
        {
            return HomeNodeMessages.BlockedRootfsMissing;
        }

        return "";
    }
}

public enum HomeNodeStepKind
{
    EnableWsl,
    ImportDistribution,
    ConfigureSystemd,
    RestartDistribution,
    VerifySystemd,
    VerifyIsolation,
    BootstrapNode,
    VerifyNode,
    KeepAlive,
}

public sealed record HomeNodeStep(HomeNodeStepKind Kind, string MessageKey);
