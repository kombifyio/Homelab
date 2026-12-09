using System.Diagnostics;
using System.Runtime.InteropServices;
using System.Security;
using System.Text;

namespace Kombify.HomeNode;

/// <summary>
/// WSL stops a distribution 15-20 s after its last <c>wsl.exe</c> client process exits, and the Guard
/// (homelab-agent.service) goes offline with it. The node therefore needs one hidden client process to stay
/// up while the PC is on and the person is signed in to Windows. No global <c>.wslconfig</c> change, no
/// machine-wide service and no elevation: the keep-alive is a child of the running client plus one per-user
/// logon task. The keep-alive runs no token and reads nothing from standard input.
/// </summary>
public static class HomeNodeKeepAlive
{
    /// <summary>
    /// The task name carries a short hash of the current Windows user's SID: WSL registrations are per user,
    /// while Task Scheduler names are machine-wide, so one user's setup or removal never replaces or deletes
    /// another user's task.
    /// </summary>
    public static string TaskName { get; } = "kombify Home Node keep-alive " + UserTag(CurrentUserId());

    /// <summary>The current Windows user as Task Scheduler resolves it on every account kind: the SID.</summary>
    public static string CurrentUserId() => OperatingSystem.IsWindows()
        ? System.Security.Principal.WindowsIdentity.GetCurrent().User?.Value
          ?? System.Security.Principal.WindowsIdentity.GetCurrent().Name
        : Environment.UserName;

    private static string UserTag(string userId) =>
        Convert.ToHexString(System.Security.Cryptography.SHA256.HashData(Encoding.UTF8.GetBytes(userId)))[..8].ToLowerInvariant();

    private const string SchtasksExecutable = "schtasks.exe";

    /// <summary>The hidden client process that holds the node open: <c>wsl.exe -d kombify-home-node --exec /bin/sleep infinity</c>.</summary>
    public static IReadOnlyList<string> WslArguments { get; } =
        ["-d", HomeNodePaths.DistributionName, "--exec", "/bin/sleep", "infinity"];

    /// <summary>Where the task definition is written for <c>schtasks /Create /XML</c>, then removed.</summary>
    public static string TaskDefinitionPath(HomeNodePaths paths) =>
        Path.Combine(Path.GetFullPath(paths.StateDirectory), "home-node", "keep-alive-task.xml");

    /// <summary>Creates or replaces the one per-user logon task (<c>/F</c> overwrites a task of the same name).</summary>
    public static HomeNodeInvocation CreateTask(string definitionPath) => new()
    {
        FileName = SchtasksExecutable,
        Arguments = ["/Create", "/TN", TaskName, "/XML", definitionPath, "/F"],
    };

    /// <summary>Starts the task now, so the node is held open before the next logon.</summary>
    public static HomeNodeInvocation RunTask() => new()
    {
        FileName = SchtasksExecutable,
        Arguments = ["/Run", "/TN", TaskName],
    };

    /// <summary>Removes the task. It must not outlive the node it keeps alive; a missing task is not an error.</summary>
    public static HomeNodeInvocation DeleteTask() => new()
    {
        FileName = SchtasksExecutable,
        Arguments = ["/Delete", "/TN", TaskName, "/F"],
    };

    /// <summary>
    /// Ends the task's own process. Measured on Windows 11 26300 / WSL 3.0.5: this ends only the headless
    /// conhost, and its wsl.exe children keep the node running until they exit. Removal is only called once the
    /// distribution is gone (its wsl.exe processes end with it), so it is used there to release the task.
    /// </summary>
    public static HomeNodeInvocation EndTask() => new()
    {
        FileName = SchtasksExecutable,
        Arguments = ["/End", "/TN", TaskName],
    };

    /// <summary>
    /// The Task Scheduler definition. The logon trigger is scoped to <paramref name="userId"/>, the principal
    /// is that user with an interactive token and least privilege (no elevation), and the task is hidden with
    /// no time limit. The action is <c>conhost.exe --headless wsl.exe ...</c>: a task started by the scheduler
    /// runs <c>wsl.exe</c> (a console program) in a new console, which would flash a window at every logon;
    /// <c>--headless</c> gives it a console host with no window (Windows 10 1809 and later, so every build the
    /// plan admits), where a launcher script through <c>powershell -WindowStyle Hidden</c> still flashes and is
    /// one more thing to sign and quote. Argv only: no shell parses the action.
    /// </summary>
    public static string TaskDefinition(string userId)
    {
        ArgumentException.ThrowIfNullOrWhiteSpace(userId);
        var user = SecurityElement.Escape(userId);
        // A task registered from an elevated client is otherwise writable only by Administrators, and the
        // ordinary client can then neither replace (/Create /F) nor delete it (measured: access denied). The
        // user (by SID), Administrators and SYSTEM get full access; without a SID the scheduler default stays.
        var access = userId.StartsWith("S-1-", StringComparison.Ordinal)
            ? "\n                <SecurityDescriptor>" + SecurityElement.Escape($"D:(A;;FA;;;{userId})(A;;FA;;;BA)(A;;FA;;;SY)") + "</SecurityDescriptor>"
            : "";
        var arguments = SecurityElement.Escape("--headless %SystemRoot%\\System32\\wsl.exe " + string.Join(' ', WslArguments));
        return $$"""
            <?xml version="1.0" encoding="UTF-16"?>
            <Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
              <RegistrationInfo>{{access}}
                <Description>Keeps the kombify Home Node running while this PC is on and you are signed in to Windows.</Description>
              </RegistrationInfo>
              <Triggers>
                <LogonTrigger>
                  <Enabled>true</Enabled>
                  <UserId>{{user}}</UserId>
                </LogonTrigger>
              </Triggers>
              <Principals>
                <Principal id="Author">
                  <UserId>{{user}}</UserId>
                  <LogonType>InteractiveToken</LogonType>
                  <RunLevel>LeastPrivilege</RunLevel>
                </Principal>
              </Principals>
              <Settings>
                <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
                <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
                <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
                <AllowHardTerminate>true</AllowHardTerminate>
                <StartWhenAvailable>true</StartWhenAvailable>
                <AllowStartOnDemand>true</AllowStartOnDemand>
                <Enabled>true</Enabled>
                <Hidden>true</Hidden>
                <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
                <Priority>7</Priority>
              </Settings>
              <Actions Context="Author">
                <Exec>
                  <Command>%SystemRoot%\System32\conhost.exe</Command>
                  <Arguments>{{arguments}}</Arguments>
                </Exec>
              </Actions>
            </Task>
            """;
    }

    /// <summary>Writes the definition (UTF-16, as schtasks expects) for the current Windows user.</summary>
    public static async Task WriteTaskDefinitionAsync(HomeNodePaths paths, CancellationToken cancellationToken)
    {
        var path = TaskDefinitionPath(paths);
        Directory.CreateDirectory(Path.GetDirectoryName(path)!);
        // The SID, not DOMAIN\user: Microsoft-account and Entra users do not resolve by name.
        await File.WriteAllTextAsync(path, TaskDefinition(CurrentUserId()), Encoding.Unicode, cancellationToken);
    }

    public static void DeleteTaskDefinition(HomeNodePaths paths)
    {
        try
        {
            File.Delete(TaskDefinitionPath(paths));
        }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException)
        {
        }
    }

    /// <summary>Removes the logon task through the runner; the result is ignored (no task is the goal).</summary>
    public static async Task RemoveTaskAsync(IHomeNodeRunner runner, CancellationToken cancellationToken)
    {
        ArgumentNullException.ThrowIfNull(runner);
        await runner.RunAsync(EndTask(), cancellationToken);
        await runner.RunAsync(DeleteTask(), cancellationToken);
    }
}

/// <summary>
/// The client's own keep-alive: at most one hidden <c>wsl.exe ... /bin/sleep infinity</c> child, assigned to a
/// Windows job object with KILL_ON_JOB_CLOSE so it dies with the client (also on a crash, because the OS closes
/// the job handle). Standard input of the child is closed at once: it can never inherit or drain a parent's.
/// </summary>
public sealed class HomeNodeKeepAliveHost
{
    /// <summary>The one keep-alive of this client process.</summary>
    public static HomeNodeKeepAliveHost Shared { get; } = new();

    private readonly object _gate = new();
    private Process? _process;
    private IntPtr _job;

    /// <summary>
    /// Starts the keep-alive when the Home Node distribution exists and none of this client runs yet. When the
    /// distribution is gone, the logon task is removed too (the node was removed outside the client).
    /// </summary>
    public async Task EnsureAsync(IHomeNodeRunner runner, CancellationToken cancellationToken)
    {
        ArgumentNullException.ThrowIfNull(runner);
        if (!OperatingSystem.IsWindows())
        {
            return;
        }

        var list = await runner.RunAsync(
            new HomeNodeInvocation { FileName = "wsl.exe", Arguments = ["--list", "--quiet"] }, cancellationToken);
        var facts = new HomeNodeFacts { RegisteredDistributions = WslHomeNodeHostProbe.ParseDistributions(list) };
        if (!list.Succeeded)
        {
            // WSL not usable right now: neither start nor delete on an unreadable answer.
            return;
        }

        if (!facts.DistributionRegistered)
        {
            await HomeNodeKeepAlive.RemoveTaskAsync(runner, cancellationToken);
            return;
        }

        Start();
    }

    private void Start()
    {
        lock (_gate)
        {
            if (_process is { HasExited: false })
            {
                return;
            }

            _process?.Dispose();
            _process = null;
            var start = new ProcessStartInfo("wsl.exe")
            {
                UseShellExecute = false,
                CreateNoWindow = true,
                RedirectStandardInput = true,
            };
            foreach (var argument in HomeNodeKeepAlive.WslArguments)
            {
                start.ArgumentList.Add(argument);
            }

            try
            {
                var job = EnsureJob();
                if (job == IntPtr.Zero)
                {
                    return;
                }

                var process = Process.Start(start);
                if (process is null)
                {
                    return;
                }

                process.StandardInput.Close();
                if (!AssignProcessToJobObject(job, process.Handle))
                {
                    // Not in the job means it would outlive the client: do not keep it.
                    process.Kill();
                    process.Dispose();
                    return;
                }

                _process = process;
            }
            catch (Exception error) when (error is System.ComponentModel.Win32Exception or InvalidOperationException)
            {
                // The node is simply not held open; the next start of the client tries again.
            }
        }
    }

    private IntPtr EnsureJob()
    {
        if (_job != IntPtr.Zero)
        {
            return _job;
        }

        var job = CreateJobObject(IntPtr.Zero, null);
        if (job == IntPtr.Zero)
        {
            return IntPtr.Zero;
        }

        var info = new JobObjectExtendedLimitInformation
        {
            BasicLimitInformation = new JobObjectBasicLimitInformation { LimitFlags = JobObjectLimitKillOnJobClose },
        };
        var length = Marshal.SizeOf<JobObjectExtendedLimitInformation>();
        var pointer = Marshal.AllocHGlobal(length);
        try
        {
            Marshal.StructureToPtr(info, pointer, false);
            if (!SetInformationJobObject(job, JobObjectExtendedLimitInformationClass, pointer, (uint)length))
            {
                CloseHandle(job);
                return IntPtr.Zero;
            }
        }
        finally
        {
            Marshal.FreeHGlobal(pointer);
        }

        _job = job;
        return job;
    }

    private const uint JobObjectLimitKillOnJobClose = 0x2000;
    private const int JobObjectExtendedLimitInformationClass = 9;

    [StructLayout(LayoutKind.Sequential)]
    private struct JobObjectBasicLimitInformation
    {
        public long PerProcessUserTimeLimit;
        public long PerJobUserTimeLimit;
        public uint LimitFlags;
        public UIntPtr MinimumWorkingSetSize;
        public UIntPtr MaximumWorkingSetSize;
        public uint ActiveProcessLimit;
        public UIntPtr Affinity;
        public uint PriorityClass;
        public uint SchedulingClass;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct IoCounters
    {
        public ulong ReadOperationCount;
        public ulong WriteOperationCount;
        public ulong OtherOperationCount;
        public ulong ReadTransferCount;
        public ulong WriteTransferCount;
        public ulong OtherTransferCount;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct JobObjectExtendedLimitInformation
    {
        public JobObjectBasicLimitInformation BasicLimitInformation;
        public IoCounters IoInfo;
        public UIntPtr ProcessMemoryLimit;
        public UIntPtr JobMemoryLimit;
        public UIntPtr PeakProcessMemoryUsed;
        public UIntPtr PeakJobMemoryUsed;
    }

    [DllImport("kernel32.dll", CharSet = CharSet.Unicode, SetLastError = true)]
    private static extern IntPtr CreateJobObject(IntPtr attributes, string? name);

    [DllImport("kernel32.dll", SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool SetInformationJobObject(IntPtr job, int informationClass, IntPtr information, uint length);

    [DllImport("kernel32.dll", SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool AssignProcessToJobObject(IntPtr job, IntPtr process);

    [DllImport("kernel32.dll", SetLastError = true)]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool CloseHandle(IntPtr handle);
}
