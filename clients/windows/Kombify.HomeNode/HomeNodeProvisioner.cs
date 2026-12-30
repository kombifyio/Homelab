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

    /// <summary>
    /// Runs in a login shell of the node and succeeds only when interop is off
    /// (<c>WSL_INTEROP</c> is unset; the VM-global binfmt entry is not used because
    /// it does not tell this distribution's setting) and no Windows drive is mounted
    /// (9p with <c>aname=drvfs</c>, <c>drvfs</c> or <c>virtiofs</c>). WSL's own shares
    /// (<c>/usr/lib/wsl</c> drivers and libraries, <c>/init</c>, <c>/mnt/wsl</c>,
    /// <c>/mnt/wslg</c>) are 9p or virtiofs on current WSL2 even with automount off and
    /// do not count. An unreadable mount table fails the check. Same rule as
    /// <c>check_isolation</c> in the bootstrap script; keep both in step.
    /// Residual: WSL_INTEROP proves this distribution's interop setting; a WSLInterop
    /// binfmt handler registered VM-wide by another distribution is outside this check.
    /// </summary>
    internal const string IsolationCheck =
        "test -z \"${WSL_INTEROP-}\" || exit 12; " +
        "awk '$2 ~ /^\\/(usr\\/lib\\/wsl|init|mnt\\/wsl|mnt\\/wslg)($|\\/)/ { next } " +
        "$3 == \"drvfs\" || $3 == \"virtiofs\" || ($3 == \"9p\" && $4 ~ /aname=drvfs/) { found = 1 } " +
        "END { exit found ? 13 : 0 }' /proc/self/mounts";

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
        var serverUrl = HomeNodeTarget.NormalizeServerUrl(request.ServerUrl);
        HomeNodeTarget.ValidateServerAndPrivateLanPin(serverUrl, request.PrivateLanPin);
        // A build without its installer stops here, before anything changes.
        HomeNodeBootstrap.InstallerSha256();
        var facts = await _hostProbe.ProbeAsync(request.Paths, cancellationToken);
        return HomeNodePlan.Build(facts, request.Paths, serverUrl);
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
                // A node that is being created or replaced starts without a task of an earlier node.
                await HomeNodeKeepAlive.RemoveTaskAsync(_runner, cancellationToken);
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
            case HomeNodeStepKind.VerifyIsolation:
                // Fail closed before the pairing token can reach a node that still sees Windows.
                return await _runner.RunAsync(
                    InDistribution(name, ["bash", "-lc", IsolationCheck]), cancellationToken) is { Succeeded: true }
                    ? (true, "")
                    : (false, HomeNodeMessages.ErrorIsolationNotProven);
            case HomeNodeStepKind.BootstrapNode:
                return await BootstrapNodeAsync(request, cancellationToken);
            case HomeNodeStepKind.VerifyNode:
                return Outcome(await _runner.RunAsync(
                    InDistribution(name, ["bash", request.Paths.BootstrapScriptPath, "--check"]), cancellationToken));
            case HomeNodeStepKind.KeepAlive:
                return await RegisterKeepAliveAsync(request.Paths, cancellationToken);
            default:
                return (false, HomeNodeMessages.ErrorCommandFailed);
        }
    }

    /// <summary>
    /// One per-user logon task (replaced when it exists), started once now. The node is held open by the
    /// client while it runs; the task holds it across logons without the client.
    /// </summary>
    private async Task<(bool Succeeded, string MessageKey)> RegisterKeepAliveAsync(
        HomeNodePaths paths, CancellationToken cancellationToken)
    {
        try
        {
            await HomeNodeKeepAlive.WriteTaskDefinitionAsync(paths, cancellationToken);
            var create = await _runner.RunAsync(
                HomeNodeKeepAlive.CreateTask(HomeNodeKeepAlive.TaskDefinitionPath(paths)), cancellationToken);
            if (!create.Succeeded)
            {
                return (false, HomeNodeMessages.ErrorKeepAliveUnavailable);
            }

            // Started once now; a task that is already running (IgnoreNew) is not a failure.
            await _runner.RunAsync(HomeNodeKeepAlive.RunTask(), cancellationToken);
            return (true, "");
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException)
        {
            return (false, HomeNodeMessages.ErrorKeepAliveUnavailable);
        }
        finally
        {
            HomeNodeKeepAlive.DeleteTaskDefinition(paths);
        }
    }

    /// <summary>Removes the node's logon task; call wherever the node is removed.</summary>
    public Task RemoveKeepAliveAsync(CancellationToken cancellationToken) =>
        HomeNodeKeepAlive.RemoveTaskAsync(_runner, cancellationToken);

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

        if (!WslConfDocument.HasIsolation(merged))
        {
            return (false, HomeNodeMessages.ErrorIsolationUnavailable);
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
                    "set -e; umask 077; " +
                    $"install -d -m 0700 -o root -g root {HomeNodePaths.BootstrapDirectory}; " +
                    $"cat > {request.Paths.BootstrapScriptPath}",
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

        if (request.GuardBinaryPins is null)
        {
            return (false, HomeNodeMessages.ErrorGuardPinsUnavailable);
        }

        var serverUrl = HomeNodeTarget.NormalizeServerUrl(request.ServerUrl);
        var pin = HomeNodeTarget.ValidateServerAndPrivateLanPin(serverUrl, request.PrivateLanPin);

        string guardPins;
        try
        {
            guardPins = HomeNodeTarget.NormalizeGuardBinaryPins(await request.GuardBinaryPins(cancellationToken));
        }
        catch (Exception error) when (error is not OperationCanceledException)
        {
            return (false, HomeNodeMessages.ErrorGuardPinsUnavailable);
        }

        var arguments = BootstrapArguments(request.Paths.BootstrapScriptPath, serverUrl, guardPins, pin);

        string token;
        try
        {
            token = (await request.PairingToken(cancellationToken)).Trim();
        }
        catch (Exception error) when (error is not OperationCanceledException)
        {
            return (false, HomeNodeMessages.ErrorPairingTokenUnavailable);
        }

        // The bootstrap reads the token as one line and everything after it as the installer.
        if (token.Length == 0 || token.Any(char.IsWhiteSpace))
        {
            return (false, HomeNodeMessages.ErrorPairingTokenUnavailable);
        }

        try
        {
            var run = await _runner.RunAsync(
                InDistribution(name, arguments) with
                {
                    StandardInput = HomeNodeStandardInput.Secret(token + "\n" + HomeNodeBootstrap.InstallerScript())
                },
                cancellationToken);
            return Outcome(run);
        }
        finally
        {
            token = "";
        }
    }

    private static IReadOnlyList<string> BootstrapArguments(
        string scriptPath, string serverUrl, string guardPins, string? privateLanPin)
    {
        var arguments = new List<string>
        {
            "bash", scriptPath,
            "--server", serverUrl,
            "--installer-sha256", HomeNodeBootstrap.InstallerSha256(),
            "--guard-pins", guardPins,
        };
        if (privateLanPin is not null)
        {
            arguments.Add("--lan-pin");
            arguments.Add(privateLanPin);
        }

        return arguments;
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
            HomeNodeStepKind.VerifyIsolation =>
                InDistribution(name, ["bash", "-lc", IsolationCheck]).Display,
            HomeNodeStepKind.BootstrapNode =>
                InDistribution(name, BootstrapArguments(
                    request.Paths.BootstrapScriptPath,
                    HomeNodeTarget.NormalizeServerUrl(request.ServerUrl),
                    "<guard pins>",
                    HomeNodeTarget.ValidateServerAndPrivateLanPin(
                        HomeNodeTarget.NormalizeServerUrl(request.ServerUrl), request.PrivateLanPin))).Display
                + " <pairing token and carried installer>",
            HomeNodeStepKind.VerifyNode =>
                InDistribution(name, ["bash", request.Paths.BootstrapScriptPath, "--check"]).Display,
            HomeNodeStepKind.KeepAlive =>
                HomeNodeKeepAlive.CreateTask(HomeNodeKeepAlive.TaskDefinitionPath(request.Paths)).Display
                + " ; " + HomeNodeKeepAlive.RunTask().Display,
            _ => "",
        };
    }
}
