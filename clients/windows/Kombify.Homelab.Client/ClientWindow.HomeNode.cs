using System.Runtime.InteropServices;

namespace Kombify.Homelab.Client;

// The window's system menu (Alt+Space / title-bar menu) is the settings entry point:
// "kombify Connect…" in the Connected edition and "Set up Home Node…" in both.
internal sealed partial class ClientWindow
{
    private const int WmSysCommand = 0x0112;
    private const int HomeNodeMenuCommand = 0x4B50; // low four bits must be zero for WM_SYSCOMMAND ids: 0x4B41 & 0xFFF0 collided with Connect (0x4B40)
    private bool _homeNodeOpening;

    [DllImport("user32.dll")]
    private static extern IntPtr GetSystemMenu(IntPtr hWnd, bool bRevert);

    [DllImport("user32.dll", CharSet = CharSet.Unicode)]
    private static extern bool AppendMenu(IntPtr hMenu, uint uFlags, uint uIDNewItem, string lpNewItem);

    protected override void OnHandleCreated(EventArgs e)
    {
        base.OnHandleCreated(e);
        var menu = GetSystemMenu(Handle, false);
        AppendMenu(menu, 0x800 /* MF_SEPARATOR */, 0, "");
#if CLOUD_DESKTOP
        AppendMenu(menu, 0 /* MF_STRING */, ConnectMenuCommand, "kombify Connect…");
#endif
        AppendMenu(menu, 0 /* MF_STRING */, HomeNodeMenuCommand, "Set up Home Node…");
    }

    protected override void WndProc(ref Message m)
    {
        if (m.Msg == WmSysCommand)
        {
            var command = m.WParam.ToInt64() & 0xFFF0;
#if CLOUD_DESKTOP
            if (command == ConnectMenuCommand)
            {
                _ = OpenConnectSettingsAsync();
                return;
            }
#endif
            if (command == HomeNodeMenuCommand)
            {
                _ = OpenHomeNodeSetupAsync();
                return;
            }
        }

        base.WndProc(ref m);
    }

    private async Task OpenHomeNodeSetupAsync()
    {
        if (_homeNodeOpening)
        {
            return;
        }

        _homeNodeOpening = true;
        try
        {
            // Connected edition with a product session and this device's sign-in record: one-click pairing.
            // Otherwise (and always in the Local edition) the person pastes the token from Homelab.
            var autoPairing = await HomeNodeAutoPairingAsync();
            if (IsDisposed)
            {
                return;
            }

            using var form = new HomeNodeForm(autoPairing);
            form.ShowDialog(this);
        }
        finally
        {
            _homeNodeOpening = false;
        }
    }

#if !CLOUD_DESKTOP
    private Task<HomeNodeAutoPairing?> HomeNodeAutoPairingAsync() => Task.FromResult<HomeNodeAutoPairing?>(null);
#endif
}
