using System.Globalization;
using Kombify.HomeNode;

namespace Kombify.Homelab.Client;

/// <summary>
/// One-click pairing payload: the single-use pairing token plus the server's verified
/// per-architecture Linux Guard binary SHA-256 pins (<c>HOMELAB_BINARY_SHA256</c>).
/// </summary>
internal sealed record HomeNodePairingMaterial(string PairingToken, string GuardBinaryPins);

/// <summary>
/// One-click pairing of the Connected edition (platform-cq9chd): the Homelab server the node enrolls with and
/// the call that fetches verified Guard pins and mints its pairing token for the signed-in person and this
/// device. The token it returns lives in memory only and goes straight to the provisioner.
/// </summary>
internal sealed record HomeNodeAutoPairing(string ServerUrl, Func<CancellationToken, Task<HomeNodePairingMaterial>> MintAsync);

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
    private readonly CancellationTokenSource _formClosed = new();
    private CancellationTokenSource? _runCancellation;
    private bool _disposed;
    private readonly TextBox _server = new()
    {
        Dock = DockStyle.Fill,
        Margin = new Padding(0, 3, 0, 3),
        RightToLeft = RightToLeft.No,
    };
    private readonly TextBox _token = new()
    {
        Dock = DockStyle.Fill,
        Margin = new Padding(0, 3, 0, 3),
        UseSystemPasswordChar = true,
        RightToLeft = RightToLeft.No,
    };
    private readonly TextBox _rootfs = new()
    {
        Dock = DockStyle.Fill,
        Margin = new Padding(0, 3, 0, 3),
        RightToLeft = RightToLeft.No,
    };
    private readonly TextBox _log = new()
    {
        Dock = DockStyle.Fill,
        Multiline = true,
        ReadOnly = true,
        ScrollBars = ScrollBars.Vertical,
        WordWrap = true,
        TabStop = true,
    };
    private readonly Button _check = new()
    {
        AutoSize = true,
        AutoSizeMode = AutoSizeMode.GrowAndShrink,
        MinimumSize = new Size(92, 30),
        Padding = new Padding(10, 2, 10, 2),
        Margin = new Padding(6, 2, 0, 2),
    };
    private readonly Button _setup = new()
    {
        AutoSize = true,
        AutoSizeMode = AutoSizeMode.GrowAndShrink,
        MinimumSize = new Size(92, 30),
        Padding = new Padding(10, 2, 10, 2),
        Margin = new Padding(6, 2, 0, 2),
    };
    private readonly Button _close = new()
    {
        AutoSize = true,
        AutoSizeMode = AutoSizeMode.GrowAndShrink,
        MinimumSize = new Size(92, 30),
        Padding = new Padding(10, 2, 10, 2),
        Margin = new Padding(6, 2, 0, 2),
    };
    private readonly Label _explanation;
    private readonly Label _status;
    private readonly Label _tokenLabel;
    private readonly Func<string, string?, CancellationToken, Task<string>>? _fetchGuardBinaryPins;
    private readonly Uri? _trustedOrigin;
    private HomeNodeAutoPairing? _autoPairing;
    private bool _running;

    public HomeNodeForm(
        HomeNodeAutoPairing? autoPairing = null,
        Func<string, string?, CancellationToken, Task<string>>? fetchGuardBinaryPins = null,
        Uri? trustedOrigin = null)
    {
        _fetchGuardBinaryPins = fetchGuardBinaryPins;
        _trustedOrigin = trustedOrigin;
        var isRtl = CultureInfo.CurrentUICulture.TextInfo.IsRightToLeft;
        if (isRtl)
        {
            RightToLeft = RightToLeft.Yes;
            RightToLeftLayout = true;
        }

        Text = HomeNodeFormText.Get("DialogTitle");
        MinimumSize = new Size(720, 580);
        Size = new Size(840, 680);
        StartPosition = FormStartPosition.CenterParent;

        _check.Text = HomeNodeFormText.Get("CheckButton");
        _check.AccessibleName = _check.Text;
        _check.AccessibleDescription = HomeNodeFormText.Get("CheckButtonAccessibleDescription");
        _check.TabIndex = 0;

        _setup.Text = HomeNodeFormText.Get("SetupButton");
        _setup.AccessibleName = _setup.Text;
        _setup.AccessibleDescription = HomeNodeFormText.Get("SetupButtonAccessibleDescription");
        _setup.TabIndex = 1;

        _close.Text = HomeNodeFormText.Get("CloseButton");
        _close.AccessibleName = _close.Text;
        _close.AccessibleDescription = HomeNodeFormText.Get("CloseButtonAccessibleDescription");
        _close.TabIndex = 2;

        _log.AccessibleName = HomeNodeFormText.Get("LogAccessibleName");
        _log.AccessibleDescription = HomeNodeFormText.Get("LogAccessibleDescription");
        _log.TabIndex = 2;

        _explanation = new Label
        {
            Dock = DockStyle.Top,
            AutoSize = true,
            Padding = new Padding(12, 12, 12, 6),
            AccessibleName = HomeNodeFormText.Get("OverviewAccessibleName"),
            AccessibleRole = AccessibleRole.StaticText,
        };

        var fields = new TableLayoutPanel
        {
            Dock = DockStyle.Top,
            AutoSize = true,
            AutoSizeMode = AutoSizeMode.GrowAndShrink,
            ColumnCount = 2,
            Padding = new Padding(12, 4, 12, 4),
            TabIndex = 0,
        };
        fields.ColumnStyles.Add(new ColumnStyle(SizeType.AutoSize));
        fields.ColumnStyles.Add(new ColumnStyle(SizeType.Percent, 100));
        AddRow(fields, HomeNodeFormText.Get("ServerLabel"), _server,
            HomeNodeFormText.Get("ServerAccessibleDescription"), isRtl);
        _tokenLabel = AddRow(fields, HomeNodeFormText.Get("PairingTokenLabel"), _token,
            HomeNodeFormText.Get("PairingTokenAccessibleDescription"), isRtl);
        AddRow(fields, HomeNodeFormText.Get("RootfsLabel"), _rootfs,
            HomeNodeFormText.Get("RootfsAccessibleDescription"), isRtl);

        var buttons = new FlowLayoutPanel
        {
            Dock = DockStyle.Top,
            AutoSize = true,
            AutoSizeMode = AutoSizeMode.GrowAndShrink,
            WrapContents = true,
            FlowDirection = FlowDirection.RightToLeft,
            Padding = new Padding(12, 6, 12, 6),
            TabIndex = 1,
        };
        buttons.Controls.AddRange([_close, _setup, _check]);

        _status = new Label
        {
            Dock = DockStyle.Top,
            AutoSize = true,
            Padding = new Padding(12, 4, 12, 6),
            AccessibleName = HomeNodeFormText.Get("StatusAccessibleName"),
            AccessibleDescription = HomeNodeFormText.Get("StatusAccessibleDescription"),
            AccessibleRole = AccessibleRole.StaticText,
            Text = HomeNodeFormText.Get("StatusReady"),
        };

        Controls.Add(_log);
        Controls.Add(_status);
        Controls.Add(buttons);
        Controls.Add(fields);
        Controls.Add(_explanation);

        AcceptButton = _setup;
        CancelButton = _close;
        // Assigning CancelButton sets DialogResult.Cancel; keep None so pressing Esc or clicking
        // Cancel during a run cancels the provisioner instead of dismissing the modal dialog early.
        _close.DialogResult = DialogResult.None;

        _rootfs.Text = Path.Combine(AppContext.BaseDirectory, "home-node", "ubuntu-base-amd64.tar.gz");
        if (autoPairing is not null)
        {
            _autoPairing = autoPairing;
            _server.Text = autoPairing.ServerUrl;
            _server.ReadOnly = true;
            _tokenLabel.Visible = false;
            _token.Visible = false;
        }
        else if (trustedOrigin is not null)
        {
            _server.Text = trustedOrigin.GetLeftPart(UriPartial.Authority);
            _server.ReadOnly = true;
        }
        UpdateExplanation();
        UpdateWrapWidths();

        ClientSizeChanged += (_, _) => UpdateWrapWidths();
        _check.Click += async (_, _) => await RunAsync(dryRun: true);
        _setup.Click += async (_, _) => await RunAsync(dryRun: false);
        _close.Click += (_, _) =>
        {
            if (_running)
            {
                _runCancellation?.Cancel();
            }
            else
            {
                Close();
            }
        };
        FormClosed += (_, _) =>
        {
            if (!_disposed)
            {
                _formClosed.Cancel();
            }

            _token.Text = "";
        };
    }

    protected override void Dispose(bool disposing)
    {
        if (disposing && !_disposed)
        {
            _disposed = true;
            _formClosed.Cancel();
            _formClosed.Dispose();
        }

        base.Dispose(disposing);
    }

    private void UpdateExplanation()
    {
        var pairingNote = HomeNodeFormText.Get(_autoPairing is not null
            ? "ExplanationAutoPairing"
            : "ExplanationPasteToken");
        _explanation.Text = HomeNodeFormText.Get("ExplanationIntro")
            + "\n\n"
            + HomeNodeFormText.Get("ExplanationUptime")
            + "\n\n"
            + pairingNote;
    }

    private void UpdateWrapWidths()
    {
        var maxWidth = Math.Max(200, ClientSize.Width);
        _explanation.MaximumSize = new Size(maxWidth, 0);
        _status.MaximumSize = new Size(maxWidth, 0);
    }

    private static Label AddRow(TableLayoutPanel panel, string label, Control control,
        string accessibleDescription, bool isRtl)
    {
        var row = panel.RowCount++;
        panel.RowStyles.Add(new RowStyle(SizeType.AutoSize));
        var caption = new Label
        {
            Text = label,
            AutoSize = true,
            Dock = DockStyle.Fill,
            TextAlign = ContentAlignment.MiddleLeft,
            Padding = isRtl ? new Padding(8, 6, 0, 6) : new Padding(0, 6, 8, 6),
        };
        control.AccessibleName = label;
        control.AccessibleDescription = accessibleDescription;
        panel.Controls.Add(caption, 0, row);
        panel.Controls.Add(control, 1, row);
        return caption;
    }

    /// <summary>A one-click pairing a retry cannot change: back to the pasted token, keeping the trusted origin locked.</summary>
    private void OfferPastedToken()
    {
        _autoPairing = null;
        if (_trustedOrigin is not null)
        {
            _server.Text = _trustedOrigin.GetLeftPart(UriPartial.Authority);
            _server.ReadOnly = true;
        }
        _tokenLabel.Visible = true;
        _token.Visible = true;
        UpdateExplanation();
    }

    private async Task RunAsync(bool dryRun)
    {
        if (_running || _disposed)
        {
            return;
        }

        _log.Clear();

        string normalizedServerUrl;
        try
        {
            normalizedServerUrl = HomeNodeTarget.NormalizeServerUrl(_server.Text);
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            var message = error is ArgumentException
                ? HomeNodeFormText.Get("ErrorInvalidServerUrl")
                : ErrorText(error);
            SetStatus(message);
            Append(message);
            return;
        }

        if (_trustedOrigin is null)
        {
            var unavailable = HomeNodeFormText.Get("PairingUnavailable");
            SetStatus(unavailable);
            Append(unavailable);
            return;
        }

        if (!ClientAuthority.SameOrigin(new Uri(normalizedServerUrl + "/"), _trustedOrigin))
        {
            var invalidServer = HomeNodeFormText.Get("ErrorInvalidServerUrl");
            SetStatus(invalidServer);
            Append(invalidServer);
            return;
        }

        string? privateLanPin = null;
        if (HomeNodeTarget.IsPrivateLanOrigin(normalizedServerUrl))
        {
            try
            {
                privateLanPin = HomeNodeTarget.ValidateServerAndPrivateLanPin(
                    normalizedServerUrl, Environment.GetEnvironmentVariable("KOMBI_PRIVATE_LAN_PIN"));
            }
            catch (ArgumentException)
            {
                var invalidPin = HomeNodeFormText.Get("ErrorInvalidInput");
                SetStatus(invalidPin);
                Append(invalidPin);
                return;
            }
        }

        string stateDirectory;
        try
        {
            stateDirectory = ClientConfig.StateDirectory();
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            var message = error is ArgumentException
                ? HomeNodeFormText.Get("ErrorInvalidStateDirectory")
                : ErrorText(error);
            SetStatus(message);
            Append(message);
            return;
        }

        HomeNodePaths paths;
        try
        {
            paths = new HomeNodePaths
            {
                StateDirectory = stateDirectory,
                RootfsPath = _rootfs.Text.Trim(),
            };
            paths.Validate();
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            var message = ErrorText(error);
            SetStatus(message);
            Append(message);
            return;
        }

        var autoPairing = _autoPairing;
        var token = _token.Text.Trim();
        if (!dryRun && autoPairing is null && (token.Length == 0 || token.Any(char.IsWhiteSpace)))
        {
            var required = HomeNodeFormText.Get(token.Length == 0 ? "PairingTokenRequired" : "ErrorInvalidInput");
            SetStatus(required);
            Append(required);
            return;
        }

        _running = true;
        SetButtons();
        SetStatus(HomeNodeFormText.Get(dryRun ? "StatusChecking" : "StatusSettingUp"));
        var runCancellation = CancellationTokenSource.CreateLinkedTokenSource(_formClosed.Token);
        _runCancellation = runCancellation;
        HomeNodePairingException? pairingRefusal = null;
        HomeNodePairingMaterial? mintedMaterial = null;
        try
        {
            var request = new HomeNodeRequest
            {
                Paths = paths,
                ServerUrl = normalizedServerUrl,
                PrivateLanPin = privateLanPin,
                DryRun = dryRun,
                GuardBinaryPins = dryRun ? null
                    : autoPairing is not null
                        ? async cancellationToken =>
                        {
                            try
                            {
                                mintedMaterial = await autoPairing.MintAsync(cancellationToken);
                                return mintedMaterial.GuardBinaryPins;
                            }
                            catch (HomeNodePairingException refusal)
                            {
                                pairingRefusal = refusal;
                                throw;
                            }
                        }
                    : _fetchGuardBinaryPins is null ? null
                    : async cancellationToken =>
                    {
                        try
                        {
                            return await _fetchGuardBinaryPins(normalizedServerUrl, privateLanPin, cancellationToken);
                        }
                        catch (HomeNodePairingException refusal)
                        {
                            pairingRefusal = refusal;
                            throw;
                        }
                    },
                PairingToken = dryRun ? null
                    : autoPairing is null ? _ => Task.FromResult(token)
                    : _ =>
                    {
                        if (mintedMaterial is not { } material)
                        {
                            throw new InvalidOperationException("Pairing material was not prepared.");
                        }

                        mintedMaterial = null;
                        return Task.FromResult(material.PairingToken);
                    },
            };
            var result = await _provisioner.RunAsync(request, Report, runCancellation.Token);
            if (pairingRefusal is not null && (result.FailureMessageKey == HomeNodeMessages.ErrorPairingTokenUnavailable
                || result.FailureMessageKey == HomeNodeMessages.ErrorGuardPinsUnavailable))
            {
                SetStatus(HomeNodeFormText.Get("StatusFailed"));
                Append(HomeNodeFormText.Format("StoppedBeforePairing", pairingRefusal.Message));
                if (pairingRefusal.PasteInstead)
                {
                    OfferPastedToken();
                    Append(HomeNodeFormText.Get("PasteTokenRetry"));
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
            SetStatus(HomeNodeFormText.Get("StatusCancelled"));
            Append(HomeNodeFormText.Get("Cancelled"));
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            SetStatus(HomeNodeFormText.Get("StatusFailed"));
            Append(ErrorText(error));
        }
        finally
        {
            mintedMaterial = null;
            if (ReferenceEquals(_runCancellation, runCancellation))
            {
                _runCancellation = null;
            }

            runCancellation.Dispose();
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

        var line = $"{StateText(progress.State)}: {MessageText(progress.MessageKey)}";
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
            SetStatus(HomeNodeFormText.Get("StatusBlocked"));
            Append(HomeNodeFormText.Format("BlockedPrefix", MessageText(result.Plan.BlockedReasonKey)));
            return;
        }

        if (result.RestartRequired)
        {
            SetStatus(HomeNodeFormText.Get("StatusRestartRequired"));
            Append(HomeNodeFormText.Get("RestartRequired"));
            return;
        }

        if (result.Succeeded)
        {
            SetStatus(HomeNodeFormText.Get(dryRun ? "StatusCheckSucceeded" : "StatusSetupSucceeded"));
            Append(HomeNodeFormText.Get(dryRun ? "PlanChecked" : "SetupReady"));
            return;
        }

        SetStatus(HomeNodeFormText.Get("StatusFailed"));
        Append(HomeNodeFormText.Format("StoppedAtStep", StepKindText(result.FailedStep),
            MessageText(result.FailureMessageKey)));
    }

    private void SetButtons()
    {
        _check.Enabled = !_running;
        _setup.Enabled = !_running;
        var closeText = HomeNodeFormText.Get(_running ? "CancelButton" : "CloseButton");
        _close.Text = closeText;
        _close.AccessibleName = closeText;
        UseWaitCursor = _running;
    }

    private void SetStatus(string status)
    {
        if (IsDisposed)
        {
            return;
        }

        if (InvokeRequired)
        {
            BeginInvoke(new Action(() => SetStatus(status)));
            return;
        }

        _status.Text = status;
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

    private static string MapArgumentError(ArgumentException error) => error.ParamName switch
    {
        nameof(HomeNodePaths.StateDirectory) => HomeNodeFormText.Get("ErrorInvalidStateDirectory"),
        nameof(HomeNodePaths.RootfsPath) => HomeNodeFormText.Get("ErrorInvalidRootfsPath"),
        "value" => HomeNodeFormText.Get("ErrorInvalidServerUrl"),
        _ => HomeNodeFormText.Get("ErrorInvalidInput"),
    };

    private static string ErrorText(Exception error) => error switch
    {
        ArgumentException argument => MapArgumentError(argument),
        UnauthorizedAccessException => HomeNodeFormText.Get("ErrorPermissionDenied"),
        IOException => HomeNodeFormText.Get("ErrorFileSystem"),
        System.ComponentModel.Win32Exception => HomeNodeFormText.Get("ErrorProcessStartFailed"),
        _ => HomeNodeFormText.Get("ErrorUnexpectedFailure"),
    };

    private static string StateText(string state) => state switch
    {
        HomeNodeProgress.Planned => HomeNodeFormText.Get("StatePlanned"),
        HomeNodeProgress.Started => HomeNodeFormText.Get("StateStarted"),
        HomeNodeProgress.Succeeded => HomeNodeFormText.Get("StateSucceeded"),
        HomeNodeProgress.Failed => HomeNodeFormText.Get("StateFailed"),
        _ => state,
    };

    private static string StepKindText(HomeNodeStepKind? step) => step switch
    {
        HomeNodeStepKind.EnableWsl => HomeNodeFormText.Get("StepEnableWsl"),
        HomeNodeStepKind.ImportDistribution => HomeNodeFormText.Get("StepImportDistribution"),
        HomeNodeStepKind.ConfigureSystemd => HomeNodeFormText.Get("StepConfigureSystemd"),
        HomeNodeStepKind.RestartDistribution => HomeNodeFormText.Get("StepRestartDistribution"),
        HomeNodeStepKind.VerifySystemd => HomeNodeFormText.Get("StepVerifySystemd"),
        HomeNodeStepKind.VerifyIsolation => HomeNodeFormText.Get("StepVerifyIsolation"),
        HomeNodeStepKind.BootstrapNode => HomeNodeFormText.Get("StepInstallGuard"),
        HomeNodeStepKind.VerifyNode => HomeNodeFormText.Get("StepVerifyNode"),
        HomeNodeStepKind.KeepAlive => HomeNodeFormText.Get("StepKeepAlive"),
        _ => HomeNodeFormText.Get("UnknownStep"),
    };

    private static string MessageText(string key) => key switch
    {
        HomeNodeMessages.StepEnableWsl => HomeNodeFormText.Get("StepEnableWsl"),
        HomeNodeMessages.StepImportDistribution => HomeNodeFormText.Get("StepImportDistribution"),
        HomeNodeMessages.StepConfigureSystemd => HomeNodeFormText.Get("StepConfigureSystemd"),
        HomeNodeMessages.StepRestartDistribution => HomeNodeFormText.Get("StepRestartDistribution"),
        HomeNodeMessages.StepVerifySystemd => HomeNodeFormText.Get("StepVerifySystemd"),
        HomeNodeMessages.StepVerifyIsolation => HomeNodeFormText.Get("StepVerifyIsolation"),
        HomeNodeMessages.StepInstallGuard => HomeNodeFormText.Get("StepInstallGuard"),
        HomeNodeMessages.StepVerifyNode => HomeNodeFormText.Get("StepVerifyNode"),
        HomeNodeMessages.StepKeepAlive => HomeNodeFormText.Get("StepKeepAlive"),
        HomeNodeMessages.BlockedNotWindows => HomeNodeFormText.Get("BlockedNotWindows"),
        HomeNodeMessages.BlockedWindowsTooOld => HomeNodeFormText.Get("BlockedWindowsTooOld"),
        HomeNodeMessages.BlockedDiskLow => HomeNodeFormText.Get("BlockedDiskLow"),
        HomeNodeMessages.BlockedRootfsMissing => HomeNodeFormText.Get("BlockedRootfsMissing"),
        HomeNodeMessages.ErrorCommandFailed => HomeNodeFormText.Get("ErrorCommandFailed"),
        HomeNodeMessages.ErrorPairingTokenUnavailable => HomeNodeFormText.Get("ErrorPairingTokenUnavailable"),
        HomeNodeMessages.ErrorGuardPinsUnavailable => HomeNodeFormText.Get("PairingUnavailable"),
        HomeNodeMessages.ErrorKeepAliveUnavailable => HomeNodeFormText.Get("ErrorKeepAliveUnavailable"),
        HomeNodeMessages.ErrorSystemdUnavailable => HomeNodeFormText.Get("ErrorSystemdUnavailable"),
        HomeNodeMessages.ErrorIsolationUnavailable => HomeNodeFormText.Get("ErrorIsolationUnavailable"),
        HomeNodeMessages.ErrorIsolationNotProven => HomeNodeFormText.Get("ErrorIsolationNotProven"),
        _ => key,
    };
}
