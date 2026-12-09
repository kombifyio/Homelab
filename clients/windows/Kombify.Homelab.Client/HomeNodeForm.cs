using Kombify.HomeNode;

namespace Kombify.Homelab.Client;

// "Set up Home Node…": one dialog over the Home Node engine. It says what the
// node is (and what a desktop PC cannot promise), takes the server and the
// pairing token the person copied from Homelab, and runs the plan. The token
// lives in this dialog only: the engine writes it to the installer's standard
// input and the dialog clears it after a successful run and when it closes.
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
    private bool _running;

    public HomeNodeForm()
    {
        Text = "Set up Home Node";
        MinimumSize = new Size(720, 560);
        Size = new Size(820, 640);
        StartPosition = FormStartPosition.CenterParent;

        var explanation = new Label
        {
            Dock = DockStyle.Top,
            Height = 118,
            Padding = new Padding(8),
            Text = "A Home Node runs Homelab in an isolated Ubuntu Linux node in WSL2, with its own Guard and "
                + "native Docker Engine (Docker Desktop is not used). Nothing on Windows changes beyond enabling "
                + "and using WSL2.\n\n"
                + "A desktop PC is not a 24/7 host: this homelab and its apps pause while the PC sleeps or is shut "
                + "down. Move to a dedicated server when it must stay online.\n\n"
                + "The pairing token comes from Homelab (Add a device). It is used once and is not saved.",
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
        AddRow(fields, "Pairing token", _token);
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

    private static void AddRow(TableLayoutPanel panel, string label, Control control)
    {
        var row = panel.RowCount++;
        panel.RowStyles.Add(new RowStyle(SizeType.AutoSize));
        panel.Controls.Add(
            new Label { Text = label, AutoSize = true, Anchor = AnchorStyles.Left, Padding = new Padding(0, 6, 8, 6) },
            0, row);
        control.Anchor = AnchorStyles.Left | AnchorStyles.Right;
        panel.Controls.Add(control, 1, row);
    }

    private async Task RunAsync(bool dryRun)
    {
        if (_running)
        {
            return;
        }

        if (!dryRun && _token.Text.Trim().Length == 0)
        {
            Append("A pairing token is required. Copy it from Homelab (Add a device).");
            return;
        }

        _running = true;
        SetButtons();
        _log.Clear();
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
                PairingToken = dryRun ? null : _ => Task.FromResult(token),
            };
            var result = await _provisioner.RunAsync(request, Report, _closed.Token);
            Describe(result, dryRun);
            if (result.Succeeded && !dryRun)
            {
                _token.Text = "";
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
            Append(dryRun ? "Plan checked; nothing was changed." : "Home Node is ready.");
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
        HomeNodeMessages.StepInstallGuard => "Install Docker Engine and pair the Guard",
        HomeNodeMessages.StepVerifyNode => "Check the node",
        HomeNodeMessages.BlockedNotWindows => "Home Node runs on Windows only.",
        HomeNodeMessages.BlockedWindowsTooOld => "Windows 10 21H2 or Windows 11 is required for WSL2.",
        HomeNodeMessages.BlockedDiskLow => "At least 20 GB of free disk space is required.",
        HomeNodeMessages.BlockedRootfsMissing =>
            "The Ubuntu root file system is missing from this installation; repair or reinstall the client.",
        HomeNodeMessages.ErrorCommandFailed => "A step failed; the details above name it.",
        HomeNodeMessages.ErrorPairingTokenUnavailable => "A pairing token is required. Copy it from Homelab (Add a device).",
        HomeNodeMessages.ErrorSystemdUnavailable => "systemd could not be enabled in the node.",
        _ => key,
    };
}
