using System.Net.NetworkInformation;
using System.Security.Cryptography;
using Microsoft.Web.WebView2.Core;

namespace Kombify.Homelab.Client;

// The page the window shows instead of the browser's error page when the product cannot be loaded: what is wrong,
// "Try again", and it opens the product by itself once it answers again (platform-7rni.10.125).
//
// CoreWebView2.NavigationCompleted never reports a frame, and a navigation without a document of its own (cancelled,
// a download) leaves the page that is shown alone. A redirect away from the product is refused as ever; only when the
// window has nothing of the product to show does the page then say that the network may want a sign-in.
//
// The page and its one watch live together: the watch begins with the page and ends when another document takes its
// place, never because a try ended without one.
internal sealed partial class ClientWindow
{
    // The plain page Windows itself opens for a network that wants a sign-in. It is not encrypted on purpose: only
    // so can the network answer with its own page. The system browser opens it, never this window.
    private const string NetworkSignInUrl = "http://www.msftconnecttest.com/redirect";
    private const long OpeningLimitMs = 60_000;
    private const long NetworkChangeIntervalMs = 30_000;

    private static readonly System.Resources.ResourceManager ConnectionPageMessages = new(
        "Kombify.Homelab.Client.ConnectionPageMessages", typeof(ShellText).Assembly);

    /// <summary>The page now shown: where the person wanted to go, what is wrong and why.</summary>
    private sealed record ConnectionPage(string Target, ConnectionFinding Finding, NetworkState Network, string Code)
    {
        public bool MaybeSignIn => ConnectionProblems.MaybeSignIn(Finding.Problem, Network);
        public bool OffersBrowser => MaybeSignIn || Finding.Problem is ConnectionProblem.NetworkSignIn or ConnectionProblem.NotSecure;
    }

    private ulong _documentNavigation = ulong.MaxValue;
    private string _documentTarget = "";
    private bool _documentFromForm;
    private ulong _cancelledNavigation = ulong.MaxValue;
    private bool _cancelledLeadsAway;
    // The last navigation that brought a document, and whether that is the browser's own error page.
    private ulong _loadedNavigation = ulong.MaxValue;
    private bool _loadedErrorPage;
    // The navigation id WebView2 assigned to the shell's own NavigateToString document.
    private ulong _shellNavigation = ulong.MaxValue;
    // A page of the shell was asked for and has no navigation yet.
    private bool _shellPagePending;
    private ConnectionPage? _connectionPage;
    private CancellationTokenSource? _connectionWatch;
    private int _connectionAttempt;
    private long _networkChangeUsed = -NetworkChangeIntervalMs;
    // Since when a page is being opened while the connection page is still shown.
    private long? _openingSince;
    // Where the local runtime's next start opens, instead of its first page.
    private string? _resumeTarget;

    private bool OpeningProduct => _openingSince is { } since && Environment.TickCount64 - since < OpeningLimitMs;

    private void RegisterConnectionPage()
    {
        _webView.CoreWebView2.NavigationStarting += (_, args) =>
        {
            // The button keeps working for as long as its page is shown, however a try ends.
            ArmConnectionRetry();
            if (args.Cancel)
            {
                _cancelledNavigation = args.NavigationId;
                _cancelledLeadsAway = args.IsRedirected && args.NavigationId == _documentNavigation
                    && Uri.TryCreate(args.Uri, UriKind.Absolute, out var destination)
                    && ConnectionProblems.LeadsAway(destination, new Uri(ProductStart()));
                return;
            }
            var shellPage = args.NavigationId == _shellNavigation || args.Uri == "about:blank";
            // A redirect keeps its navigation id: the person wanted the address it began with.
            if (args.NavigationId != _documentNavigation)
            {
                _documentTarget = shellPage ? "about:blank" : args.Uri;
                // Chromium names the origin and the type of what it sends for a form, not for a plain visit.
                _documentFromForm = !shellPage && (args.RequestHeaders.Contains("Origin") || args.RequestHeaders.Contains("Content-Type"));
            }
            _documentNavigation = args.NavigationId;
            _openingSince = shellPage ? null : Environment.TickCount64;
            // Also when another page overtook the shell's own before it began.
            _shellPagePending = false;
        };
        _webView.CoreWebView2.ContentLoading += (_, args) =>
        {
            _loadedNavigation = args.NavigationId;
            _loadedErrorPage = args.IsErrorPage;
            if (_connectionPage is null || args.NavigationId != _documentNavigation
                || args.NavigationId == _shellNavigation || _documentTarget == "about:blank") return;
            CloseConnectionPage();
            _failureRetry = null;
        };
        _webView.CoreWebView2.NavigationCompleted += (_, args) => OnProductNavigationCompleted(args);
        FormClosed += (_, _) => CloseConnectionPage();
    }

    private void OnProductNavigationCompleted(CoreWebView2NavigationCompletedEventArgs args)
    {
        var navigation = args.NavigationId;
        if (navigation == _documentNavigation || navigation == _cancelledNavigation) _openingSince = null;
        if (IsDisposed || _shellPagePending) return;
        if (_loadedNavigation != navigation)
        {
            if (navigation != _cancelledNavigation || !_cancelledLeadsAway || _webView.CoreWebView2.Source != "about:blank") return;
            _cancelledLeadsAway = false;
            // The page that already says so stays, with its watch.
            if (_connectionPage is { Finding.Problem: ConnectionProblem.NetworkSignIn }) return;
            ShowConnectionPage(new ConnectionPage(WantedTarget(), new(ConnectionProblem.NetworkSignIn, "ReasonRedirect"),
                ConnectionProblems.Network(), ""));
            return;
        }
        if (navigation != _documentNavigation || navigation == _shellNavigation || _documentTarget == "about:blank") return;
        var network = ConnectionProblems.Network();
        var finding = ConnectionProblems.Read(_config.Mode, args.IsSuccess, _loadedErrorPage, args.HttpStatusCode, args.WebErrorStatus, network);
        if (finding is not null)
        {
            ShowConnectionPage(new ConnectionPage(WantedTarget(), finding, network,
                args.HttpStatusCode > 0 ? $"HTTP {args.HttpStatusCode}" : args.WebErrorStatus.ToString()));
        }
        else if (args.IsSuccess) _connectionAttempt = 0; // only a page that did load ends the growing waits
    }

    private string ProductStart() => _boundServerProfile?.BaseUrl ?? _config.InitialUrl();

    private string WantedTarget() => ConnectionProblems.Target(_documentTarget, _documentFromForm, ProductStart());

    private void ShowConnectionPage(ConnectionPage page)
    {
        NavigateHtml(RenderConnectionPage(page));
        _connectionPage = page;
        ArmConnectionRetry();
        _connectionWatch = new CancellationTokenSource();
        _ = WatchConnectionAsync(_connectionWatch);
    }

    // Another document takes the page's place (NavigateHtml, ContentLoading), or the window closes.
    private void CloseConnectionPage()
    {
        _connectionPage = null;
        _openingSince = null;
        var watch = _connectionWatch;
        _connectionWatch = null;
        watch?.Cancel(); // the watch disposes its own source
    }

    private void ArmConnectionRetry()
    {
        if (_connectionPage is { } page) _failureRetry = () => ResumeProduct(page.Target);
    }

    // Asks the product's own origin whether it answers again and opens the page the person wanted. The waits grow, so
    // a service that comes back is not met by every client at once, and go on growing over tries whose page fails again.
    private async Task WatchConnectionAsync(CancellationTokenSource watch)
    {
        using var source = watch;
        var token = source.Token;
        var reported = false;
        try
        {
            while (!token.IsCancellationRequested)
            {
                try
                {
                    await WaitForConnectionAsync(token);
                    await TryConnectionAsync(token);
                }
                catch (Exception error) when (error is not OutOfMemoryException && !token.IsCancellationRequested)
                {
                    // Nothing unexpected ends the promise of the page: it is noted once and the next try follows.
                    if (!reported) LogConnectionWatch(error);
                    reported = true;
                    await Task.Delay(ConnectionProblems.Wait(0), token);
                }
            }
        }
        catch (OperationCanceledException) { /* the page is gone */ }
        finally { if (ReferenceEquals(_connectionWatch, watch)) _connectionWatch = null; }
    }

    private async Task TryConnectionAsync(CancellationToken token)
    {
        if (_connectionPage is not { } page || OpeningProduct) return;
        var answers = await ProductAnswersAsync(page.Target, token);
        token.ThrowIfCancellationRequested();
        if (OpeningProduct) return; // the person was faster
        if (answers)
        {
            _openingSince = Environment.TickCount64;
            _webView.CoreWebView2.Navigate(page.Target);
            return;
        }
        // The router can be back while kombify is not, and the other way round: the page says what is true now.
        var network = ConnectionProblems.Network();
        if (ConnectionProblems.Follow(page.Finding.Problem, page.Finding.Reason, network) is { } now)
            ShowConnectionPage(page with { Finding = now, Network = network, Code = "" });
    }

    // Counts a wait only once it is over: one that ends with its page does not lengthen the next page's.
    private async Task WaitForConnectionAsync(CancellationToken token)
    {
        var wait = ConnectionProblems.Wait(_connectionAttempt) * (0.8 + 0.4 * Random.Shared.NextDouble());
        // A changed network is worth an early try and short waits again, but an adapter that comes and goes is not
        // allowed to turn the growing waits into a fast loop.
        if (Environment.TickCount64 - _networkChangeUsed < NetworkChangeIntervalMs) await Task.Delay(wait, token);
        else if (await NetworkChangedWithinAsync(wait, token))
        {
            _networkChangeUsed = Environment.TickCount64;
            _connectionAttempt = 0;
            // The new network needs a moment for its names and addresses.
            await Task.Delay(TimeSpan.FromSeconds(1), token);
        }
        _connectionAttempt++;
    }

    private static async Task<bool> NetworkChangedWithinAsync(TimeSpan wait, CancellationToken token)
    {
        var changed = new TaskCompletionSource(TaskCreationOptions.RunContinuationsAsynchronously);
        void OnChanged(object? sender, EventArgs args) => changed.TrySetResult();
        try { NetworkChange.NetworkAddressChanged += OnChanged; }
        catch (NetworkInformationException) { /* Windows reports no changes here: the wait alone decides */ }
        try
        {
            var finished = await Task.WhenAny(changed.Task, Task.Delay(wait, token));
            token.ThrowIfCancellationRequested();
            return finished == changed.Task;
        }
        finally { NetworkChange.NetworkAddressChanged -= OnChanged; }
    }

    // Any HTTP answer of the product's own address counts, also a refusal or a redirect of an older server or of a
    // proxy before it (no redirect is followed). A refused certificate is no answer here either. The shell's own HTTP
    // client asks: it holds none of the window's cookies.
    private async Task<bool> ProductAnswersAsync(string target, CancellationToken token)
    {
        try
        {
            using var request = new HttpRequestMessage(HttpMethod.Get, new Uri(new Uri(target), "/api/v1/auth/mode"));
            using var response = await _httpClient.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, token);
            return ConnectionProblems.IsAnswer((int)response.StatusCode);
        }
        catch (Exception error) when (error is HttpRequestException || (error is OperationCanceledException && !token.IsCancellationRequested))
        {
            return false;
        }
    }

    private static void LogConnectionWatch(Exception error)
    {
        try
        {
            var logs = Path.Combine(ClientConfig.StateDirectory(), "logs");
            Directory.CreateDirectory(logs);
            AppendRuntimeLog(Path.Combine(logs, "connection.log"), $"[{DateTimeOffset.Now:u}] connection watch: {error.GetType().Name}");
        }
        catch (Exception failed) when (failed is IOException or UnauthorizedAccessException or InvalidOperationException) { }
    }

    // "Try again". It loads the page itself and asks nothing first, so it also works where only the browser gets
    // through (a proxy that wants a sign-in). The address passes the same navigation check as every other.
    private void ResumeProduct(string target)
    {
        _openingSince = Environment.TickCount64;
        if (IsLocalMode()) _ = ResumeLocalAsync(target);
        else _webView.CoreWebView2.Navigate(target);
    }

    // The runtime on this computer is started again when it no longer answers.
    private async Task ResumeLocalAsync(string target)
    {
        if (!await LocalRuntimeReadyAsync(TimeSpan.FromSeconds(2))) await Task.Run(StopStartedLocalRuntime);
        if (IsDisposed) return;
        _resumeTarget = target;
        await OpenProductAsync();
    }

    private static string ConnectionText(string key) =>
        ConnectionPageMessages.GetString(key, System.Globalization.CultureInfo.CurrentUICulture)
        ?? throw new InvalidOperationException("Missing connection page message: " + key);

    // For whoever helps the person: the product's address without anything of the page or a name in it, and the code.
    private static string ConnectionCode(ConnectionPage page) =>
        new Uri(page.Target).GetComponents(UriComponents.SchemeAndServer, UriFormat.UriEscaped)
        + (page.Code.Length > 0 ? " · " + page.Code : "");

    // The page loads nothing and runs only its own script; every word in it is the client's own or encoded.
    private static string RenderConnectionPage(ConnectionPage page)
    {
        var nonce = Convert.ToHexString(RandomNumberGenerator.GetBytes(16));
        var policy = $"""<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src data:; style-src 'unsafe-inline'; script-src 'nonce-{nonce}'; base-uri 'none'; form-action 'none'">""";
        var signIn = page.Finding.Problem == ConnectionProblem.NetworkSignIn;
        var retry = ConnectionButton("retry", "TryAgain", primary: !signIn);
        var browser = page.OffersBrowser ? ConnectionButton("network-sign-in", "OpenBrowser", primary: signIn) : "";
        return RenderShell(ConnectionText(page.Finding.Problem + "Title"), spinner: false,
            RenderConnectionBody(nonce, ConnectionText(page.Finding.Problem + "Text"),
                page.MaybeSignIn ? $"<p>{Html(ConnectionText("MaybeSignIn"))}</p>" : "",
                (signIn ? browser + retry : retry + browser) + ConnectionButton("help", "GetHelp", primary: false),
                ConnectionText(page.Finding.Reason), ConnectionCode(page)), failed: true, policy);
    }

    private static string ConnectionButton(string action, string key, bool primary) =>
        $"""<button type="button" data-action="{action}"{(primary ? " class=\"primary\"" : "")}>{Html(ConnectionText(key))}</button>""";

    private static string RenderConnectionBody(string nonce, string text, string hintHtml, string buttonsHtml, string reason, string code) => $$"""
<p>{{Html(text)}}</p>{{hintHtml}}
<div class="actions">{{buttonsHtml}}</div>
<details><summary>{{Html(ConnectionText("WhatHappened"))}}</summary><p>{{Html(reason)}}</p><p class="path" dir="ltr">{{Html(code)}}</p></details>
<script nonce="{{nonce}}" data-busy="{{Html(ConnectionText("Trying"))}}">(function(){
var busy=document.currentScript.dataset.busy,again=document.querySelector("[data-action=retry]"),words=again.textContent;
function send(action){try{chrome.webview.postMessage({type:"kombify.homelab.shell."+action+".v1"});}catch(e){ } }
function retry(){if(again.disabled)return;again.disabled=true;again.textContent=busy;
setTimeout(function(){again.disabled=false;again.textContent=words;},10000);send("retry");}
document.querySelectorAll("[data-action]").forEach(function(button){
button.addEventListener("click",function(){if(button===again)retry();else send(button.dataset.action);});});
addEventListener("keydown",function(e){if(e.key==="F5"||(e.ctrlKey&&e.key.toLowerCase()==="r")){e.preventDefault();retry();} });
})();</script>
""";
}
