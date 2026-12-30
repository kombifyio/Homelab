using System.Diagnostics;
using System.Text.Json;
using System.Text.Json.Serialization;
using Microsoft.Web.WebView2.Core;

namespace Kombify.Homelab.Client;

// What the shell itself offers a person (concept "when something does not work", DESKTOP-FOUNDATION-STANDARD
// §5.7). Two kinds of documents talk to it:
//
//   the shell's own failure page (about:blank, drawn by RenderFailure) and connection page
//   (ClientWindow.Connection.cs)
//     retry          "Try again": runs again what failed (start, server connection, sign-in, a blocked recovery)
//     help           "Get help": the public support page in the system browser, no account needed
//     network-sign-in  connection page only: a fixed plain address in the system browser, where a network that wants
//                    a sign-in shows its own page
//
//   the product's own document (gated like the device-context read: its revision and token)
//     update         the update state now, and again under the same request id at every change:
//                    "ready" (a verified update is staged: the page shows "Restart to update"),
//                    "updated" (this start applied one: the page shows a short note, once) or "none"
//     check-update   checks the update feed once now (also while an update is ready) and answers under its own
//                    request id with operation "check-update": status "ok" with state "ready" (the newest
//                    version, which replaces an older offer) or "none"; "busy" while a check or the restart
//                    runs; "error". A check never installs anything.
//     restart        closes the client and starts it again, so the staged update applies before anything runs
//     open-account   "With my kombify account" on the first start: kombify's own Homelab sign-in in the browser
//     open-home      teaches this computer a home that is used only at home: its names and its root certificate,
//                    checked in HomeNames.cs. Windows asks the person for permission. Answers with operation
//                    "open-home": status "ok", "declined" (the person refused) or "error".
//
// No URL, path or version of another program comes from a page; the shell answers with fixed values.
internal sealed partial class ClientWindow
{
    private const string ShellPrefix = "kombify.homelab.shell.";
    private const string ShellResult = ShellPrefix + "result.v1";
    private const string SupportUrl = "https://kombify.io/support";
    private const string AccountSignInUrl = "https://homelab.kombify.io/login?client=windows";
    private static readonly TimeSpan UpdateCheckInterval = TimeSpan.FromHours(6);

    private sealed record ShellRequest(string Type, string RequestId, long DocumentRevision, string DocumentToken);

    private sealed record OpenHomeRequest(string Type, string RequestId, long DocumentRevision, string DocumentToken,
        string Domain, string Address, string SignInHost, [property: JsonPropertyName("ca_sha256")] string CaSha256);

    private static readonly JsonSerializerOptions ShellJson = new()
    {
        PropertyNamingPolicy = JsonNamingPolicy.SnakeCaseLower,
        UnmappedMemberHandling = JsonUnmappedMemberHandling.Disallow,
        RespectRequiredConstructorParameters = true,
        RespectNullableAnnotations = true
    };

    // What "Try again" on the failure page now shown runs; null while no failure page is shown.
    private Action? _failureRetry;
    private string? _updateReady;
    private bool _updateNoteDelivered;
    private bool _restarting;
    private CompanionDocument? _updateDocument;
    private readonly SemaphoreSlim _updateCheckGate = new(1, 1);

    private void RegisterShellBridge()
    {
        _webView.CoreWebView2.NavigationStarting += (_, args) =>
        {
            if (args.Cancel) return;
            _updateDocument = null;
            if (args.NavigationId != _shellNavigation && args.Uri != "about:blank") _failureRetry = null;
        };
        _webView.CoreWebView2.WebMessageReceived += OnShellRequested;
    }

    private void ShowFailure(string title, string technicalDetail, string technicalHtml, Action retry)
    {
        if (InvokeRequired)
        {
            BeginInvoke(new Action(() => ShowFailure(title, technicalDetail, technicalHtml, retry)));
            return;
        }
        if (IsDisposed) return;
        NavigateHtml(RenderFailure(title, technicalDetail, technicalHtml));
        _failureRetry = retry;
    }

    private void RetryOpenProduct() => _ = OpenProductAsync();

    // Ends this client and starts it again: a staged update or a pending recovery runs before the runtime starts.
    private void RestartClient()
    {
        if (_restarting) return;
        _restarting = true;
        NavigateHtml(RenderProgress(ShellText.Get("RestartingTitle")));
        _ = Task.Run(StopStartedLocalRuntime).ContinueWith(_ => BeginInvoke(new Action(() =>
        {
            try { Program.StartAgainAfterExit(); }
            catch (Exception error) when (error is InvalidOperationException or System.ComponentModel.Win32Exception)
            {
                _restarting = false;
                ShowFailure(ShellText.Get("StartFailedTitle"), error.Message, "", RestartClient);
                return;
            }
            Close();
        })), TaskScheduler.Default);
    }

    private void OnShellRequested(object? sender, CoreWebView2WebMessageReceivedEventArgs args)
    {
        string type;
        try
        {
            var json = args.WebMessageAsJson;
            if (json.Length > 1024) return;
            using var peek = JsonDocument.Parse(json);
            if (peek.RootElement.ValueKind != JsonValueKind.Object
                || !peek.RootElement.TryGetProperty("type", out var typeElement)
                || typeElement.ValueKind != JsonValueKind.String
                || typeElement.GetString() is not { } named || !named.StartsWith(ShellPrefix, StringComparison.Ordinal)) return;
            type = named;

            // The failure page is the shell's own document; it is the one about:blank this window shows.
            if (type is ShellPrefix + "retry.v1" or ShellPrefix + "help.v1" or ShellPrefix + "network-sign-in.v1")
            {
                if (args.Source != "about:blank" || _webView.CoreWebView2.Source != "about:blank" || _failureRetry is null) return;
                if (type == ShellPrefix + "help.v1") OpenExternal(SupportUrl);
                else if (type == ShellPrefix + "network-sign-in.v1")
                {
                    if (_connectionPage is { OffersBrowser: true }) OpenExternal(NetworkSignInUrl);
                }
                else
                {
                    var retry = _failureRetry;
                    _failureRetry = null;
                    retry();
                }
                return;
            }

            var source = args.Source;
            var revision = _deviceContextDocumentRevision;
            var token = _deviceContextDocumentToken;
            if (!IsCurrentDeviceContextDocument(source, revision, token)) return;
            if (type == ShellPrefix + "open-home.v1")
            {
                var wanted = JsonSerializer.Deserialize<OpenHomeRequest>(json, ShellJson);
                if (wanted is not null && Bound(wanted.RequestId, wanted.DocumentRevision, wanted.DocumentToken, source, revision, token) is { } page)
                    _ = OpenHomeAsync(page, new HomeNames(wanted.Domain, wanted.Address, wanted.SignInHost, wanted.CaSha256));
                return;
            }
            var request = JsonSerializer.Deserialize<ShellRequest>(json, ShellJson);
            if (request is null) return;
            var document = Bound(request.RequestId, request.DocumentRevision, request.DocumentToken, source, revision, token);
            if (document is null) return;
            switch (type)
            {
                case ShellPrefix + "update.v1":
                    _updateDocument = document;
                    ReplyUpdateState();
                    break;
                case ShellPrefix + "check-update.v1":
                    _ = CheckForUpdateOnRequestAsync(document);
                    break;
                case ShellPrefix + "restart.v1":
                    if (_updateReady is not null) RestartClient();
                    break;
                case ShellPrefix + "open-account.v1":
                    OpenExternal(AccountSignInUrl);
                    break;
            }
        }
        catch (Exception error) when (error is JsonException or ArgumentException or InvalidOperationException) { }
    }

    // Checks the signed update feed at start and every few hours while the window is open, also after an
    // update is ready: a newer release replaces the offer and the older staged package is dropped. A verified
    // staged update is offered as "Restart to update"; it also applies by itself at the next start.
    private async Task CheckForUpdateAsync()
    {
        while (!IsDisposed)
        {
            await _updateCheckGate.WaitAsync();
            string? ready;
            try { (_, ready) = await StageNewestUpdateAsync(); }
            finally { _updateCheckGate.Release(); }
            if (IsDisposed) return;
            if (ready is not null && ready != _updateReady && !_restarting)
            {
                BeginInvoke(new Action(() =>
                {
                    _updateReady = ready;
                    ReplyUpdateState();
                }));
            }
            await Task.Delay(UpdateCheckInterval);
        }
    }

    private async Task<(bool Checked, string? Ready)> StageNewestUpdateAsync()
    {
        var checkedFeed = await ClientUpdater.CheckAndStageAsync(_config, ResolveRuntimeExecutablePath());
        ClientUpdater.DropSupersededStages(_config);
        return (checkedFeed, ClientUpdater.ReadyUpdateVersion(_config));
    }

    // The person's own "check for updates": one check now. It never installs and never runs during the restart.
    private async Task CheckForUpdateOnRequestAsync(CompanionDocument document)
    {
        if (_restarting || !await _updateCheckGate.WaitAsync(0))
        {
            if (!IsDisposed) BeginInvoke(new Action(() => ReplyCheckUpdate(document, "busy", "none", "")));
            return;
        }
        bool checkedFeed;
        string? ready;
        try { (checkedFeed, ready) = await StageNewestUpdateAsync(); }
        catch (Exception error) when (error is IOException or UnauthorizedAccessException or InvalidOperationException)
        {
            checkedFeed = false;
            ready = null;
        }
        finally { _updateCheckGate.Release(); }
        if (IsDisposed) return;
        BeginInvoke(new Action(() =>
        {
            if (_restarting) { ReplyCheckUpdate(document, "busy", "none", ""); return; }
            // A failed feed check never reads as "up to date"; an update already offered stays offered.
            if (!checkedFeed) { ReplyCheckUpdate(document, "error", "none", ""); return; }
            if (ready is not null && ready != _updateReady)
            {
                _updateReady = ready;
                ReplyUpdateState();
            }
            ReplyCheckUpdate(document, "ok", _updateReady is null ? "none" : "ready", _updateReady ?? "");
        }));
    }

    private bool _openingHome;

    private async Task OpenHomeAsync(CompanionDocument document, HomeNames home)
    {
        if (_openingHome) return;
        _openingHome = true;
        string status;
        try { status = await Task.Run(() => home.OpenAsync()); }
        finally { _openingHome = false; }
        if (IsDisposed) return;
        BeginInvoke(new Action(() => ReplyShell(document, "open-home", status, "", "")));
    }

    private void ReplyCheckUpdate(CompanionDocument document, string status, string state, string version) =>
        ReplyShell(document, "check-update", status, state, version);

    private void ReplyShell(CompanionDocument document, string operation, string status, string state, string version)
    {
        if (!CompanionStillShown(document)) return;
        var message = new Dictionary<string, object?>
        {
            ["type"] = ShellResult,
            ["request_id"] = document.RequestId,
            ["document_revision"] = document.Revision,
            ["operation"] = operation,
            ["status"] = status,
            ["state"] = state,
            ["version"] = version,
        };
        try { _webView.CoreWebView2.PostWebMessageAsJson(JsonSerializer.Serialize(message)); }
        catch (Exception error) when (error is InvalidOperationException or ArgumentException
            or System.Runtime.InteropServices.COMException or ObjectDisposedException) { /* the document is gone */ }
    }

    private void ReplyUpdateState()
    {
        if (_updateDocument is not { } document || !CompanionStillShown(document)) return;
        var state = "none";
        var version = "";
        if (_updateReady is not null)
        {
            state = "ready";
            version = _updateReady;
        }
        else if (!_updateNoteDelivered && ClientUpdater.AppliedVersion is { } applied)
        {
            state = "updated";
            version = applied;
            _updateNoteDelivered = true;
        }
        var message = new Dictionary<string, object?>
        {
            ["type"] = ShellResult,
            ["request_id"] = document.RequestId,
            ["document_revision"] = document.Revision,
            ["operation"] = "update",
            ["status"] = "ok",
            ["state"] = state,
            ["version"] = version,
        };
        try { _webView.CoreWebView2.PostWebMessageAsJson(JsonSerializer.Serialize(message)); }
        catch (Exception error) when (error is InvalidOperationException or ArgumentException
            or System.Runtime.InteropServices.COMException or ObjectDisposedException) { /* the document is gone */ }
    }

    private static void OpenExternal(string url)
    {
        try
        {
            using var _ = Process.Start(new ProcessStartInfo { FileName = url, UseShellExecute = true });
        }
        catch (Exception error) when (error is InvalidOperationException or System.ComponentModel.Win32Exception) { }
    }
}
