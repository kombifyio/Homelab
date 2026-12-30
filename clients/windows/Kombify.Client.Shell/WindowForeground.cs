using System.Runtime.InteropServices;

namespace Kombify.Client.Shell;

/// <summary>
/// Brings a client's window back in front after something its person did in another program, for example the
/// sign-in in the browser. Windows decides: it lets a program take the front only in the cases it lists for
/// <c>SetForegroundWindow</c>, and nothing here works around that. Where Windows refuses, the taskbar button asks
/// for attention until the person opens the window. Call it only for the end of a step the person started, never
/// for background work such as a token renewal.
/// </summary>
public static class WindowForeground
{
    /// <summary>True when a window of this process is in front afterwards; false when only the taskbar button asks.</summary>
    public static bool Request(IntPtr window)
    {
        if (window == IntPtr.Zero) return false;
        if (IsOwnInFront()) return true;
        if (SetForegroundWindow(window) && IsOwnInFront())
        {
            // Only now: a minimized window that Windows keeps back stays minimized and its button asks.
            // SW_RESTORE returns it to the state it had (maximized stays maximized).
            if (IsIconic(window)) _ = ShowWindow(window, 9);
            return true;
        }
        var flash = new FlashInfo
        {
            Size = (uint)Marshal.SizeOf<FlashInfo>(),
            Window = window,
            Flags = 0x2 | 0xC, // FLASHW_TRAY | FLASHW_TIMERNOFG: the taskbar button only, until the window is in front
            Count = 3,
        };
        _ = FlashWindowEx(ref flash);
        return false;
    }

    // Any window of this process counts: a dialog of the client that is in front stays in front.
    private static bool IsOwnInFront()
    {
        var front = GetForegroundWindow();
        if (front == IntPtr.Zero) return false;
        _ = GetWindowThreadProcessId(front, out var process);
        return process == (uint)Environment.ProcessId;
    }

    [StructLayout(LayoutKind.Sequential)]
    private struct FlashInfo
    {
        public uint Size;
        public IntPtr Window;
        public uint Flags;
        public uint Count;
        public uint Timeout;
    }

    [DllImport("user32.dll")]
    private static extern IntPtr GetForegroundWindow();

    [DllImport("user32.dll")]
    private static extern uint GetWindowThreadProcessId(IntPtr window, out uint process);

    [DllImport("user32.dll")]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool IsIconic(IntPtr window);

    [DllImport("user32.dll")]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool ShowWindow(IntPtr window, int command);

    [DllImport("user32.dll")]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool SetForegroundWindow(IntPtr window);

    [DllImport("user32.dll")]
    [return: MarshalAs(UnmanagedType.Bool)]
    private static extern bool FlashWindowEx(ref FlashInfo info);
}
