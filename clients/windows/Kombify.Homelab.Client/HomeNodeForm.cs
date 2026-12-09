using Kombify.HomeNode;

namespace Kombify.Homelab.Client;

/// <summary>
/// One-click pairing of the Connected edition (platform-cq9chd): the Homelab server the node enrolls with and
/// the call that mints its pairing token for the signed-in person and this device. The token it returns lives
/// in memory only and goes straight to the provisioner.
/// </summary>
internal sealed record HomeNodeAutoPairing(string ServerUrl, Func<CancellationToken, Task<string>> MintAsync);

/// <summary>A one-click pairing that did not yield a token; the message is for the person (no token, no raw answer).</summary>
internal sealed class HomeNodePairingException(string message, bool pasteInstead) : Exception(message)
{
    /// <summary>A retry cannot change it: the dialog offers the pasted token instead.</summary>
    public bool PasteInstead { get; } = pasteInstead;
}

// "Set up Home Node…": one dialog over the Home Node engine. It says what the
// node is (and what a desktop PC cannot promise), takes the server and the
// pairing token the person copied from Homelab, and runs the plan. In the
// Connected edition with a product session and this device's sign-in record,
// there is no token to copy: "Set up" mints it for the signed-in person
// (HomeNodeAutoPairing). Either way the token lives in this dialog's run only:
// the engine writes it to the installer's standard input and the dialog clears
// the pasted one after a successful run and when it closes.
internal sealed class HomeNodeForm : Form
{
    private readonly HomeNodeProvisioner _provisioner = new(new WslProcessRunner());
    private readonly CancellationTokenSource _closed = new();
    private readonly TextBox _server = new() { Dock = DockStyle.Fill };
    private readonly TextBox _token = new() { Dock = DockStyle.Fill, UseSystemPasswordChar = true };
    private readonly TextBox _rootfs = new() { Dock = DockStyle.Fill };
    private readonly TextBox _log = new()
    {
        Dock = DockStyle.Fill,
        Multiline = true,
        ReadOnly = true,
        ScrollBars = ScrollBars.Vertical,
        WordWrap = true,
    };
    private readonly Button _check = new() { Text = "Check", AutoSize = true };
    private readonly Button _setup = new() { Text = "Set up", AutoSize = true };
    private readonly Button _close = new() { Text = "Close", AutoSize = true };
    private readonly Label _explanation;
    private readonly Label _tokenLabel;
    private HomeNodeAutoPairing? _autoPairing;
    private bool _running;

    public HomeNodeForm(HomeNodeAutoPairing? autoPairing = null)
    {
        Text = "Set up Home Node";
        MinimumSize = new Size(720, 560);
        Size = new Size(820, 640);
        StartPosition = FormStartPosition.CenterParent;

        var explanation = _explanation = new Label
        {
            Dock = DockStyle.Top,
            Height = 140,
            Padding = new Padding(8),
            Text = "A Home Node runs Homelab in an isolated Ubuntu Linux node in WSL2, with its own Guard and "
                + "native Docker Engine (Docker Desktop is not used). Nothing on Windows changes beyond enabling "
                + "and using WSL2.\n\n"
                + "The Home Node keeps running while this PC is on and you are signed in to Windows. "
                + "A desktop PC is not a 24/7 host: this homelab and its apps pause while the PC sleeps or is shut "
                + "down. Move to a dedicated server when it must stay online.\n\n"
                + PasteSentence,
        };

        var fields = new TableLayoutPanel
        {
            Dock = DockStyle.Top,
            AutoSize = true,
            ColumnCount = 2,
            Padding = new Padding(8),
        };
        fields.ColumnStyles.Add(new ColumnStyle(SizeType.AutoSize));
        fields.ColumnStyles.Add(new ColumnStyle(SizeType.Percent, 100));
        AddRow(fields, "Server", _server);
        _tokenLabel = AddRow(fields, "Pairing token", _token);
        AddRow(fields, "Ubuntu root file system", _rootfs);

        var buttons = new FlowLayoutPanel
        {
            Dock = DockStyle.Top,
            AutoSize = true,
            FlowDirection = FlowDirection.RightToLeft,
            Padding = new Padding(8),
        };
        buttons.Controls.AddRange([_close, _setup, _check]);

        Controls.Add(_log);
        Controls.Add(buttons);
        Controls.Add(fields);
        Controls.Add(explanation);

        _rootfs.Text = Path.Combine(AppContext.BaseDirectory, "home-node", "ubuntu-base-amd64.tar.gz");
        if (autoPairing is not null)
        {
            _autoPairing = autoPairing;
            _server.Text = autoPairing.ServerUrl;
            _server.ReadOnly = true;
            _tokenLabel.Visible = false;
            _token.Visible = false;
            _explanation.Text = _explanation.Text.Replace(PasteSentence, AutoSentence, StringComparison.Ordinal);
        }

        _check.Click += async (_, _) => await RunAsync(dryRun: true);
        _setup.Click += async (_, _) => await RunAsync(dryRun: false);
        _close.Click += (_, _) =>
        {
            if (_running)
            {
                _closed.Cancel();
            }
            else
            {
                Close();
            }
        };
        FormClosed += (_, _) =>
        {
            _closed.Cancel();
            _token.Text = "";
        };
    }

    private const string PasteSentence =
        "The pairing token comes from Homelab (Add a device). It is used once and is not saved.";
    private const string AutoSentence =
        "Homelab pairs this node with the account signed in here; there is no token to copy.";

    private static Label AddRow(TableLayoutPanel panel, string label, Control control)
    {
        var row = panel.RowCount++;
        panel.RowStyles.Add(new RowStyle(SizeType.AutoSize));
        var caption = new Label { Text = label, AutoSize = true, Anchor = AnchorStyles.Left, Padding = new Padding(0, 6, 8, 6) };
        panel.Controls.Add(caption, 0, row);
        control.Anchor = AnchorStyles.Left | AnchorStyles.Right;
        panel.Controls.Add(control, 1, row);
        return caption;
    }

    /// <summary>A one-click pairing a retry cannot change: back to the pasted token, the server editable again.</summary>
    private void OfferPastedToken()
    {
        _autoPairing = null;
        _server.ReadOnly = false;
        _tokenLabel.Visible = true;
        _token.Visible = true;
        _explanation.Text = _explanation.Text.Replace(AutoSentence, PasteSentence, StringComparison.Ordinal);
    }

    private async Task RunAsync(bool dryRun)
    {
        if (_running)
        {
            return;
        }

        var autoPairing = _autoPairing;
        if (!dryRun && autoPairing is null && _token.Text.Trim().Length == 0)
        {
            Append("A pairing token is required. Copy it from Homelab (Add a device).");
            return;
        }

        _running = true;
        SetButtons();
        _log.Clear();
        HomeNodePairingException? pairingRefusal = null;
        try
        {
            var token = _token.Text.Trim();
            var request = new HomeNodeRequest
            {
                Paths = new HomeNodePaths
                {
                    StateDirectory = ClientConfig.StateDirectory(),
                    RootfsPath = _rootfs.Text.Trim(),
                },
                ServerUrl = _server.Text.Trim(),
                DryRun = dryRun,
                PairingToken = dryRun ? null
                    : autoPairing is null ? _ => Task.FromResult(token)
                    : async cancellationToken =>
                    {
                        // The engine maps any failure here to "no pairing token"; keep the person's reason.
                        try
                        {
                            return await autoPairing.MintAsync(cancellationToken);
                        }
                        catch (HomeNodePairingException refusal)
                        {
                            pairingRefusal = refusal;
                            throw;
                        }
                    },
            };
            var result = await _provisioner.RunAsync(request, Report, _closed.Token);
            if (pairingRefusal is not null && result.FailureMessageKey == HomeNodeMessages.ErrorPairingTokenUnavailable)
            {
                Append("Setup stopped before pairing: " + pairingRefusal.Message);
                if (pairingRefusal.PasteInstead)
                {
                    OfferPastedToken();
                    Append("Paste a pairing token from Homelab (Add a device) and choose Set up again.");
                }
                return;
            }

            Describe(result, dryRun);
            if (!dryRun && (result.Succeeded || result.FailedStep == HomeNodeStepKind.KeepAlive))
            {
                _token.Text = "";
                // The node exists and is paired (a failed logon task is the only step after VerifyNode):
                // hold it open for as long as this client runs.
                await HomeNodeKeepAliveHost.Shared.EnsureAsync(new WslProcessRunner(), CancellationToken.None);
            }
        }
        catch (OperationCanceledException)
        {
            Append("Cancelled.");
        }
        catch (Exception error) when (error is ArgumentException or IOException or UnauthorizedAccessException
            or InvalidOperationException or System.ComponentModel.Win32Exception)
        {
            Append("Failed: " + error.Message);
        }
        finally
        {
            if (!IsDisposed)
            {
                _running = false;
                SetButtons();
            }
        }
    }

    private void Report(HomeNodeProgress progress)
    {
        if (IsDisposed)
        {
            return;
        }

        if (InvokeRequired)
        {
            BeginInvoke(new Action(() => Report(progress)));
            return;
        }

        var line = progress.State.PadRight(9) + " " + MessageText(progress.MessageKey);
        if (progress.CommandLine.Length > 0)
        {
            line += "\n            " + progress.CommandLine;
        }

        Append(line);
    }

    private void Describe(HomeNodeProvisionResult result, bool dryRun)
    {
        if (!result.Plan.Ready)
        {
            Append("This PC cannot be a Home Node yet: " + MessageText(result.Plan.BlockedReasonKey));
            return;
        }

        if (result.RestartRequired)
        {
            Append("Windows must restart to finish enabling WSL2. Start the client again after the restart.");
            return;
        }

        if (result.Succeeded)
        {
            Append(dryRun ? "Plan checked; nothing was changed." : "Home Node is ready. It keeps running while this PC is on and you are signed in to Windows.");
            return;
        }

        Append("Setup stopped at " + (result.FailedStep?.ToString() ?? "an unknown step") + ": "
            + MessageText(result.FailureMessageKey));
    }

    private void SetButtons()
    {
        _check.Enabled = !_running;
        _setup.Enabled = !_running;
        _close.Text = _running ? "Cancel" : "Close";
        UseWaitCursor = _running;
    }

    private void Append(string line)
    {
        if (IsDisposed)
        {
            return;
        }

        if (InvokeRequired)
        {
            BeginInvoke(new Action(() => Append(line)));
            return;
        }

        _log.AppendText(line + Environment.NewLine);
    }

    private static string MessageText(string key) => key switch
    {
        HomeNodeMessages.StepEnableWsl => "Enable WSL2 (Windows asks for permission once)",
        HomeNodeMessages.StepImportDistribution => "Create the isolated Ubuntu node",
        HomeNodeMessages.StepConfigureSystemd => "Turn on systemd in the node",
        HomeNodeMessages.StepRestartDistribution => "Restart the node",
        HomeNodeMessages.StepVerifySystemd => "Check systemd",
        HomeNodeMessages.StepVerifyIsolation => "Check the node cannot reach Windows",
        HomeNodeMessages.StepInstallGuard => "Install Docker Engine and pair the Guard",
        HomeNodeMessages.StepVerifyNode => "Check the node",
        HomeNodeMessages.StepKeepAlive => "Keep the node running while you are signed in",
        HomeNodeMessages.BlockedNotWindows => "Home Node runs on Windows only.",
        HomeNodeMessages.BlockedWindowsTooOld => "Windows 10 21H2 or Windows 11 is required for WSL2.",
        HomeNodeMessages.BlockedDiskLow => "At least 20 GB of free disk space is required.",
        HomeNodeMessages.BlockedRootfsMissing =>
            "The Ubuntu root file system is missing from this installation; repair or reinstall the client.",
        HomeNodeMessages.ErrorCommandFailed => "A step failed; the details above name it.",
        HomeNodeMessages.ErrorPairingTokenUnavailable => "A pairing token is required. Copy it from Homelab (Add a device).",
        HomeNodeMessages.ErrorKeepAliveUnavailable => "The Home Node is set up and paired and runs while this window is open, but the sign-in task that keeps it running without the window could not be created; choose Set up again to retry.",
        HomeNodeMessages.ErrorSystemdUnavailable => "systemd could not be enabled in the node.",
        HomeNodeMessages.ErrorIsolationUnavailable => "The node could not be isolated from Windows (interop and drive mounts stay on).",
        HomeNodeMessages.ErrorIsolationNotProven => "The node can still reach Windows (a drive is mounted or interop is on), so setup stopped.",
        _ => key,
    };
}
