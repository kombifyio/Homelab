using System.Buffers.Binary;
using System.Diagnostics;
using System.Security.AccessControl;
using System.Text.Json;

namespace Kombify.Homelab.Client;

// The runtime adopts a copy. Until readiness is observed, disposal or the next
// launch restores the original directory, including its operator intent.
internal sealed class LegacyStoreTakeover : IDisposable
{
    private readonly string _store;
    private readonly string _marker;
    private readonly string _backupPrefix;
    private readonly Action<string> _log;
    private readonly Action _stopRuntime;
    private string? _backup;

    private LegacyStoreTakeover(string dataDir, Action<string> log, Action stopRuntime)
    {
        var root = Path.TrimEndingDirectorySeparator(Path.GetFullPath(dataDir));
        _store = Path.Combine(root, "postgres");
        _marker = root + ".postgres-takeover.json";
        _backupPrefix = root + ".postgres-before-takeover-";
        _log = log;
        _stopRuntime = stopRuntime;
    }

    public static async Task<LegacyStoreTakeover> PrepareAsync(string dataDir,
        Func<ProcessStartInfo> adoptionStart, Action<string> log, Action stopRuntime)
    {
        var takeover = new LegacyStoreTakeover(dataDir, log, stopRuntime);
        try
        {
            var identity = await Task.Run(takeover.PrepareCopy);
            if (identity is not null)
            {
                var start = adoptionStart();
                foreach (var argument in new[] { "local-database", "adopt", "--identity", identity })
                    start.ArgumentList.Add(argument);
                using var process = Process.Start(start) ?? throw new IOException("Local database adoption did not start.");
                var stdout = process.StandardOutput.ReadToEndAsync();
                var stderr = process.StandardError.ReadToEndAsync();
                using var timeout = new CancellationTokenSource(TimeSpan.FromMinutes(5));
                try
                {
                    await process.WaitForExitAsync(timeout.Token);
                }
                catch (OperationCanceledException)
                {
                    process.Kill(entireProcessTree: true);
                    await process.WaitForExitAsync();
                    throw new IOException("Local database adoption timed out; the original store is retained.");
                }
                log(await stdout);
                log(await stderr);
                if (process.ExitCode != 0)
                    throw new IOException("Local database adoption failed; the original store is retained.");
            }
            return takeover;
        }
        catch
        {
            takeover.Dispose();
            throw;
        }
    }

    private string? PrepareCopy()
    {
        if (File.Exists(_marker))
        {
            var backup = JsonSerializer.Deserialize<string>(File.ReadAllText(_marker));
            if (backup is null || !backup.StartsWith(_backupPrefix, StringComparison.OrdinalIgnoreCase)
                || !Guid.TryParseExact(backup[_backupPrefix.Length..], "N", out _))
                throw new IOException("Local store takeover marker is invalid; no data was moved.");
            _backup = backup;
            Restore();
        }

        var data = Path.Combine(_store, "data");
        if (!File.Exists(Path.Combine(data, "PG_VERSION"))) return null;
        string? identity = null;
        var record = Path.Combine(_store, "operator", "operator.json");
        if (File.Exists(record))
        {
            using var json = JsonDocument.Parse(File.ReadAllText(record));
            var state = json.RootElement.GetProperty("state").GetString();
            identity = json.RootElement.GetProperty("physical_identity").GetString();
            if (state != "legacy-pending" && !(identity?.StartsWith("techstack@", StringComparison.Ordinal) ?? false))
                return null;
        }
        StopPostgres();
        if (File.ReadAllText(Path.Combine(data, "PG_VERSION")).Trim() != "16")
            throw new IOException("Existing local data requires PostgreSQL 16; the store was not changed.");
        var control = File.ReadAllBytes(Path.Combine(data, "global", "pg_control"));
        if (control.Length < 8) throw new IOException("Existing local data has no readable physical identity.");
        var system = BinaryPrimitives.ReadUInt64LittleEndian(control).ToString(System.Globalization.CultureInfo.InvariantCulture);
        // A pre-custody installation was Techstack. A persisted pending pin is
        // retained exactly; the runtime independently authenticates it.
        identity ??= "techstack@" + system;
        if (identity != "techstack@" + system && identity != "homelab@" + system)
            throw new IOException("Existing local data differs from its private physical identity.");

        _backup = _backupPrefix + Guid.NewGuid().ToString("N");
        var temporary = _marker + ".tmp";
        File.WriteAllText(temporary, JsonSerializer.Serialize(_backup));
        File.Move(temporary, _marker, overwrite: false);
        Directory.Move(_store, _backup);
        CopyDirectory(_backup, _store);
        _log($"Taking over pinned local store {identity}; untouched backup: {_backup}");
        return identity;
    }

    public void Complete()
    {
        if (_backup is null) return;
        File.Delete(_marker);
        _log($"Local store takeover complete; untouched backup retained at {_backup}");
        _backup = null;
    }

    public void Dispose()
    {
        if (_backup is null) return;
        _stopRuntime();
        Restore();
    }

    private void Restore()
    {
        if (_backup is null) return;
        if (Directory.Exists(_backup))
        {
            StopPostgres();
            // Renames preserve both copies if restoration itself is interrupted.
            // Never delete the only copy in order to restore it.
            if (Directory.Exists(_store))
                Directory.Move(_store, _backup + ".failed-" + Guid.NewGuid().ToString("N"));
            Directory.Move(_backup, _store);
            _log("Original local store restored; failed working copy retained beside its backup.");
        }
        else if (!Directory.Exists(_store))
        {
            throw new IOException("Original local store is unavailable; takeover marker retained for recovery.");
        }
        File.Delete(_marker);
        _backup = null;
    }

    private void StopPostgres()
    {
        var data = Path.Combine(_store, "data");
        if (!File.Exists(Path.Combine(data, "postmaster.pid"))) return;
        var pgCtl = Path.Combine(_store, "runtime", "bin", "pg_ctl.exe");
        if (!File.Exists(pgCtl)) throw new IOException("Cannot stop the existing local database before copying it.");
        var start = new ProcessStartInfo(pgCtl) { UseShellExecute = false, CreateNoWindow = true,
            RedirectStandardOutput = true, RedirectStandardError = true };
        foreach (var argument in new[] { "stop", "-D", data, "-m", "fast", "-w", "-t", "30" })
            start.ArgumentList.Add(argument);
        using var process = Process.Start(start) ?? throw new IOException("Could not stop the local database.");
        var stdout = process.StandardOutput.ReadToEndAsync();
        var stderr = process.StandardError.ReadToEndAsync();
        if (!process.WaitForExit(45_000))
        {
            process.Kill();
            throw new IOException("Local database shutdown timed out; no data was moved.");
        }
        if (File.Exists(Path.Combine(data, "postmaster.pid")))
            throw new IOException("Local database is still running; no data was moved.");
        Task.WaitAll(stdout, stderr);
    }

    private static void CopyDirectory(string source, string destination)
    {
        if ((File.GetAttributes(source) & FileAttributes.ReparsePoint) != 0)
            throw new IOException("A local store with linked files requires explicit migration; the original is retained.");
        Directory.CreateDirectory(destination);
        new DirectoryInfo(destination).SetAccessControl(new DirectoryInfo(source).GetAccessControl(AccessControlSections.Access));
        foreach (var path in Directory.EnumerateFileSystemEntries(source))
        {
            var attributes = File.GetAttributes(path);
            if ((attributes & FileAttributes.ReparsePoint) != 0)
                throw new IOException("A local store with linked files requires explicit migration; the original is retained.");
            var target = Path.Combine(destination, Path.GetFileName(path));
            if ((attributes & FileAttributes.Directory) != 0) CopyDirectory(path, target);
            else
            {
                File.Copy(path, target);
                new FileInfo(target).SetAccessControl(new FileInfo(path).GetAccessControl(AccessControlSections.Access));
            }
        }
    }
}
