namespace Kombify.HomeNode;

/// <summary>One step's state, for a surface that draws the provisioning.</summary>
public sealed record HomeNodeProgress(HomeNodeStepKind Kind, string MessageKey, string State, string CommandLine = "")
{
    public const string Planned = "planned";
    public const string Started = "started";
    public const string Succeeded = "succeeded";
    public const string Failed = "failed";
}

/// <summary>What one run asks for. The pairing token is read from custody when it is used.</summary>
public sealed record HomeNodeRequest
{
    public required HomeNodePaths Paths { get; init; }

    /// <summary>The Homelab control plane this node enrolls with.</summary>
    public required string ServerUrl { get; init; }

    /// <summary>
    /// Supplies the pairing token at the moment the Guard step runs. The
    /// provisioner never stores it; a caller reads it from the custody that minted it.
    /// </summary>
    public Func<CancellationToken, Task<string>>? PairingToken { get; init; }

    /// <summary>
    /// Supplies the server's verified per-architecture Linux Guard SHA-256 pin list
    /// (<c>amd64=&lt;64-hex&gt;,arm64=&lt;64-hex&gt;</c>) from <c>GET /api/v1/workers/install-pins</c>
    /// so <c>install.sh</c> enforces <c>HOMELAB_BINARY_SHA256</c> identically to normal enrollment.
    /// </summary>
    public Func<CancellationToken, Task<string>>? GuardBinaryPins { get; init; }

    /// <summary>The pin of a private-LAN control plane, when its install command carried one.</summary>
    public string? PrivateLanPin { get; init; }

    /// <summary>Reads the host, prints the plan and changes nothing.</summary>
    public bool DryRun { get; init; }
}

/// <summary>The outcome of one run; a failure names its canonical key, never host prose.</summary>
public sealed record HomeNodeProvisionResult
{
    public required HomeNodePlan Plan { get; init; }
    public bool Succeeded { get; init; }
    public bool RestartRequired { get; init; }
    public HomeNodeStepKind? FailedStep { get; init; }
    public string FailureMessageKey { get; init; } = "";

    public static HomeNodeProvisionResult Blocked(HomeNodePlan plan) =>
        new() { Plan = plan, FailureMessageKey = plan.BlockedReasonKey };

    public static HomeNodeProvisionResult Planned(HomeNodePlan plan) => new() { Plan = plan, Succeeded = true };

    public static HomeNodeProvisionResult Restart(HomeNodePlan plan) =>
        new() { Plan = plan, RestartRequired = true };

    public static HomeNodeProvisionResult Failed(HomeNodePlan plan, HomeNodeStepKind step, string messageKey) =>
        new() { Plan = plan, FailedStep = step, FailureMessageKey = messageKey };

    public static HomeNodeProvisionResult Completed(HomeNodePlan plan) => new() { Plan = plan, Succeeded = true };
}
