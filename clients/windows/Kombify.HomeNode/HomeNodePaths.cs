namespace Kombify.HomeNode;

/// <summary>
/// Where the isolated node lives. Its distribution directory is inside the
/// client's own state directory, so the node is never one of the person's other
/// WSL distributions and removing the client state is the only removal.
/// </summary>
public sealed record HomeNodePaths
{
    /// <summary>The dedicated WSL distribution; never the person's own Ubuntu.</summary>
    public const string DistributionName = "kombify-home-node";

    public required string StateDirectory { get; init; }

    /// <summary>The Ubuntu base root filesystem the dedicated distribution is imported from.</summary>
    public required string RootfsPath { get; init; }

    public string DistributionDirectory => Path.Combine(
        Path.GetFullPath(StateDirectory), "home-node", "wsl", DistributionName);

    public string BootstrapScriptPath => "/tmp/kombify-home-node/bootstrap.sh";

    public void Validate()
    {
        if (string.IsNullOrWhiteSpace(StateDirectory) || !Path.IsPathFullyQualified(StateDirectory))
        {
            throw new ArgumentException("The Home Node state directory must be an absolute path.", nameof(StateDirectory));
        }

        if (string.IsNullOrWhiteSpace(RootfsPath) || !Path.IsPathFullyQualified(RootfsPath))
        {
            throw new ArgumentException("The Home Node root filesystem must be an absolute path.", nameof(RootfsPath));
        }
    }
}
