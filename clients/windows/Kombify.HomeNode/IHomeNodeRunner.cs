namespace Kombify.HomeNode;

public sealed record HomeNodeProcessResult(int ExitCode, string StandardOutput, string StandardError)
{
    public bool Succeeded => ExitCode == 0;

    public string CombinedOutput => string.Join("\n", new[] { StandardOutput.Trim(), StandardError.Trim() }
        .Where(part => part.Length > 0));
}

/// <summary>
/// Starts one <see cref="HomeNodeInvocation"/>. The production runner starts
/// wsl.exe; a dry run or a contract check supplies its own.
/// </summary>
public interface IHomeNodeRunner
{
    Task<HomeNodeProcessResult> RunAsync(HomeNodeInvocation invocation, CancellationToken cancellationToken);
}
