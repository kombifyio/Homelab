using System.ComponentModel;
using System.Diagnostics;
using System.Text;

namespace Kombify.HomeNode;

/// <summary>
/// The production runner: starts wsl.exe (or the elevated WSL feature command)
/// without a shell. Output is read as bytes because wsl.exe mixes UTF-16LE and the
/// Linux child's UTF-8 on the same pipe.
/// </summary>
public sealed class WslProcessRunner : IHomeNodeRunner
{
    public async Task<HomeNodeProcessResult> RunAsync(HomeNodeInvocation invocation, CancellationToken cancellationToken)
    {
        ArgumentNullException.ThrowIfNull(invocation);
        var start = new ProcessStartInfo(invocation.FileName)
        {
            UseShellExecute = invocation.Elevated,
            CreateNoWindow = !invocation.Elevated,
        };
        if (invocation.Elevated)
        {
            start.Verb = "runas";
        }
        else
        {
            start.RedirectStandardOutput = true;
            start.RedirectStandardError = true;
            // Always redirected: a child the runner writes nothing to gets a closed stdin, never the
            // parent's (a child that inherits it can drain it).
            start.RedirectStandardInput = true;
        }

        foreach (var argument in invocation.Arguments)
        {
            start.ArgumentList.Add(argument);
        }

        Process process;
        try
        {
            process = Process.Start(start) ?? throw new InvalidOperationException("The process did not start.");
        }
        catch (Win32Exception error)
        {
            // Includes a declined UAC prompt (1223): a refusal, not a crash.
            return new HomeNodeProcessResult(error.NativeErrorCode, "", error.Message);
        }

        using (process)
        {
            if (invocation.Elevated)
            {
                await process.WaitForExitAsync(cancellationToken);
                return new HomeNodeProcessResult(process.ExitCode, "", "");
            }

            var stdout = ReadAllAsync(process.StandardOutput.BaseStream);
            var stderr = ReadAllAsync(process.StandardError.BaseStream);
            if (invocation.StandardInput is null)
            {
                process.StandardInput.Close();
            }
            else if (invocation.StandardInput is { } input)
            {
                try
                {
                    await using var writer = new StreamWriter(process.StandardInput.BaseStream, new UTF8Encoding(false));
                    await writer.WriteAsync(input.Content.AsMemory(), cancellationToken);
                    await writer.FlushAsync(cancellationToken);
                }
                catch (IOException)
                {
                    // The child exited before reading all of its input; its exit code tells why.
                }
            }

            try
            {
                await process.WaitForExitAsync(cancellationToken);
            }
            catch (OperationCanceledException)
            {
                try
                {
                    if (!process.HasExited)
                    {
                        process.Kill(entireProcessTree: true);
                    }
                }
                catch (Exception error) when (error is InvalidOperationException or Win32Exception or NotSupportedException)
                {
                }

                throw;
            }

            return new HomeNodeProcessResult(
                process.ExitCode,
                HomeNodeConsoleText.Decode(await stdout),
                HomeNodeConsoleText.Decode(await stderr));
        }
    }

    private static async Task<byte[]> ReadAllAsync(Stream stream)
    {
        using var buffer = new MemoryStream();
        await stream.CopyToAsync(buffer);
        return buffer.ToArray();
    }
}
