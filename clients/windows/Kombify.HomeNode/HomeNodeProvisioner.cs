namespace Kombify.HomeNode;

/// <summary>
/// Runs the Home Node plan. Only enabling the WSL2 feature touches the Windows
/// host (and needs its restart); everything else happens inside the dedicated
/// distribution. The pairing token is read from custody at the moment it is
/// used, written only to the child's standard input, and never stored, logged or
/// put on a command line.
/// </summary>
public sealed class HomeNodeProvisioner
{
    private const string WslExecutable = "wsl.exe";

    private readonly IHomeNodeRunner _runner;
    private readonly IHomeNodeHostProbe _hostProbe;

    public HomeNodeProvisioner(IHomeNodeRunner runner, IHomeNodeHostProbe? hostProbe = null)
    {
        _runner = runner ?? throw new ArgumentNullException(nameof(runner));
        _hostProbe = hostProbe ?? new WslHomeNodeHostProbe(runner);
    }

    /// <summary>Reads the host and returns the plan; it changes nothing.</summary>
    public async Task<HomeNodePlan> PlanAsync(HomeNodeRequest request, CancellationToken cancellationToken)
    {
        ArgumentNullException.ThrowIfNull(request);
        request.Paths.Validate();
        var facts = await _hostProbe.ProbeAsync(request.Paths, cancellationToken);
        return HomeNodePlan.Build(facts, request.Paths, request.ServerUrl);
    }

    public async Task<HomeNodeProvisionResult> RunAsync(
        HomeNodeRequest request, Action<HomeNodeProgress>? progress, CancellationToken cancellationToken)
    {
        ArgumentNullException.ThrowIfNull(request);
        var plan = await PlanAsync(request, cancellationToken);
        if (!plan.Ready)
        {
            return HomeNodeProvisionResult.Blocked(plan);
        }

        if (request.DryRun)
        {
            foreach (var step in plan.Steps)
            {
                progress?.Invoke(new HomeNodeProgress(
                    step.Kind, step.MessageKey, HomeNodeProgress.Planned, PlannedCommand(step, request)));
            }

            return HomeNodeProvisionResult.Planned(plan);
        }

        foreach (var step in plan.Steps)
        {
            cancellationToken.ThrowIfCancellationRequested();
            progress?.Invoke(new HomeNodeProgress(step.Kind, step.MessageKey, HomeNodeProgress.Started));
            var (succeeded, messageKey) = await ExecuteAsync(step, request, cancellationToken);
            if (!succeeded)
            {
                progress?.Invoke(new HomeNodeProgress(step.Kind, step.MessageKey, HomeNodeProgress.Failed));
                return HomeNodeProvisionResult.Failed(plan, step.Kind, messageKey);
            }

            progress?.Invoke(new HomeNodeProgress(step.Kind, step.MessageKey, HomeNodeProgress.Succeeded));
            if (step.Kind == HomeNodeStepKind.EnableWsl)
            {
                // WSL2 cannot be used before Windows restarts; the plan resumes after it.
                return HomeNodeProvisionResult.Restart(plan);
            }
        }

        return HomeNodeProvisionResult.Completed(plan);
    }

    private async Task<(bool Succeeded, string MessageKey)> ExecuteAsync(
        HomeNodeStep step, HomeNodeRequest request, CancellationToken cancellationToken)
    {
        var name = HomeNodePaths.DistributionName;
        switch (step.Kind)
        {
            case HomeNodeStepKind.EnableWsl:
                return Outcome(await _runner.RunAsync(
                    new HomeNodeInvocation { FileName = WslExecutable, Arguments = ["--install", "--no-distribution"], Elevated = true },
                    cancellationToken));
            case HomeNodeStepKind.ImportDistribution:
                Directory.CreateDirectory(request.Paths.DistributionDirectory);
                return Outcome(await _runner.RunAsync(Wsl(
                    ["--import", name, request.Paths.DistributionDirectory, request.Paths.RootfsPath, "--version", "2"]),
                    cancellationToken));
            case HomeNodeStepKind.ConfigureSystemd:
                return await ConfigureSystemdAsync(cancellationToken);
            case HomeNodeStepKind.RestartDistribution:
                return Outcome(await _runner.RunAsync(Wsl(["--terminate", name]), cancellationToken));
            case HomeNodeStepKind.VerifySystemd:
                return Outcome(await _runner.RunAsync(
                    InDistribution(name, ["test", "-d", "/run/systemd/system"]), cancellationToken));
            case HomeNodeStepKind.BootstrapNode:
                return await BootstrapNodeAsync(request, cancellationToken);
            case HomeNodeStepKind.VerifyNode:
                return Outcome(await _runner.RunAsync(
                    InDistribution(name, ["bash", request.Paths.BootstrapScriptPath, "--check"]), cancellationToken));
            default:
                return (false, HomeNodeMessages.ErrorCommandFailed);
        }
    }

    private async Task<(bool Succeeded, string MessageKey)> ConfigureSystemdAsync(CancellationToken cancellationToken)
    {
        var name = HomeNodePaths.DistributionName;
        var read = await _runner.RunAsync(
            InDistribution(name, ["bash", "-c", WslConfDocument.ReadCommand("/etc/wsl.conf")]), cancellationToken);
        if (!read.Succeeded)
        {
            return (false, HomeNodeMessages.ErrorCommandFailed);
        }

        var merged = WslConfDocument.Merge(read.StandardOutput);
        if (!WslConfDocument.HasSystemdEnabled(merged))
        {
            return (false, HomeNodeMessages.ErrorSystemdUnavailable);
        }

        var write = await _runner.RunAsync(
            new HomeNodeInvocation
            {
                FileName = WslExecutable,
                Arguments = ["-d", name, "--user", "root", "--exec", "bash", "-c", WslConfDocument.WriteCommand("/etc/wsl.conf")],
                StandardInput = HomeNodeStandardInput.Text(merged),
            },
            cancellationToken);
        return Outcome(write);
    }

    private async Task<(bool Succeeded, string MessageKey)> BootstrapNodeAsync(
        HomeNodeRequest request, CancellationToken cancellationToken)
    {
        var name = HomeNodePaths.DistributionName;
        var push = await _runner.RunAsync(
            new HomeNodeInvocation
            {
                FileName = WslExecutable,
                Arguments =
                [
                    "-d", name, "--user", "root", "--exec", "bash", "-c",
                    "set -e; install -d -m 0700 /tmp/kombify-home-node; " +
                    "cat > /tmp/kombify-home-node/bootstrap.sh; chmod 0700 /tmp/kombify-home-node/bootstrap.sh",
                ],
                StandardInput = HomeNodeStandardInput.Text(HomeNodeBootstrap.Script()),
            },
            cancellationToken);
        if (!push.Succeeded)
        {
            return (false, HomeNodeMessages.ErrorCommandFailed);
        }

        if (request.PairingToken is null)
        {
            return (false, HomeNodeMessages.ErrorPairingTokenUnavailable);
        }

        var arguments = new List<string>
        {
            "-d", name, "--user", "root", "--exec", "bash", request.Paths.BootstrapScriptPath, "--server", request.ServerUrl,
        };
        var pin = HomeNodeTarget.NormalizePrivateLanPin(request.PrivateLanPin);
        if (pin is not null)
        {
            arguments.Add("--lan-pin");
            arguments.Add(pin);
        }

        string token;
        try
        {
            token = (await request.PairingToken(cancellationToken)).Trim();
        }
        catch (Exception error) when (error is not OperationCanceledException)
        {
            return (false, HomeNodeMessages.ErrorPairingTokenUnavailable);
        }

        // One line reaches the bootstrap; anything else could break the stdin protocol.
        if (token.Length == 0 || token.Any(char.IsWhiteSpace))
        {
            return (false, HomeNodeMessages.ErrorPairingTokenUnavailable);
        }

        try
        {
            var run = await _runner.RunAsync(
                new HomeNodeInvocation
                {
                    FileName = WslExecutable,
                    Arguments = arguments,
                    StandardInput = HomeNodeStandardInput.Secret(token + "\n"),
                },
                cancellationToken);
            return Outcome(run);
        }
        finally
        {
            token = "";
        }
    }

    private static (bool Succeeded, string MessageKey) Outcome(HomeNodeProcessResult result) =>
        result.Succeeded ? (true, "") : (false, HomeNodeMessages.ErrorCommandFailed);

    private static HomeNodeInvocation Wsl(IReadOnlyList<string> arguments) =>
        new() { FileName = WslExecutable, Arguments = arguments };

    private static HomeNodeInvocation InDistribution(string name, IReadOnlyList<string> command)
    {
        var arguments = new List<string> { "-d", name, "--user", "root", "--exec" };
        arguments.AddRange(command);
        return Wsl(arguments);
    }

    private static string PlannedCommand(HomeNodeStep step, HomeNodeRequest request)
    {
        var name = HomeNodePaths.DistributionName;
        return step.Kind switch
        {
            HomeNodeStepKind.EnableWsl =>
                Wsl(["--install", "--no-distribution"]).Display + " (elevated)",
            HomeNodeStepKind.ImportDistribution =>
                Wsl(["--import", name, request.Paths.DistributionDirectory, request.Paths.RootfsPath, "--version", "2"]).Display,
            HomeNodeStepKind.ConfigureSystemd =>
                InDistribution(name, ["bash", "-c", WslConfDocument.ReadCommand("/etc/wsl.conf")]).Display
                + " -> " + WslConfDocument.WriteCommand("/etc/wsl.conf"),
            HomeNodeStepKind.RestartDistribution =>
                Wsl(["--terminate", name]).Display,
            HomeNodeStepKind.VerifySystemd =>
                InDistribution(name, ["test", "-d", "/run/systemd/system"]).Display,
            HomeNodeStepKind.BootstrapNode =>
                InDistribution(name, ["bash", request.Paths.BootstrapScriptPath, "--server", request.ServerUrl]).Display
                + " <pairing token>",
            HomeNodeStepKind.VerifyNode =>
                InDistribution(name, ["bash", request.Paths.BootstrapScriptPath, "--check"]).Display,
            _ => "",
        };
    }
}
