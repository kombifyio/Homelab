using System.Net;
using System.Net.Http;
using System.Runtime.InteropServices;
using System.Text.Json;
using Kombify.HomeNode;
#if !CLOUD_DESKTOP
using Microsoft.Web.WebView2.Core;
#endif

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
        AppendMenu(menu, 0 /* MF_STRING */, HomeNodeMenuCommand, HomeNodeFormText.Get("MenuSetUpHomeNode"));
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

            using var form = new HomeNodeForm(autoPairing, FetchHomeNodeGuardPinsAsync, BoundHomeNodeAuthority());
            form.ShowDialog(this);
        }
        finally
        {
            _homeNodeOpening = false;
        }
    }

    /// <summary>
    /// Reads verified per-architecture Linux Guard pins from the typed server-owned
    /// <c>GET /api/v1/workers/install-pins</c> endpoint ONLY on this window's own bound
    /// and authenticated authority. Refuses any cross-origin, unbound, or unauthenticated
    /// target without reading or forwarding WebView cookies.
    /// </summary>
    private async Task<string> FetchHomeNodeGuardPinsAsync(
        string serverUrl, string? privateLanPin, CancellationToken cancellationToken)
    {
        var normalizedServer = HomeNodeTarget.NormalizeServerUrl(serverUrl);
        var targetOrigin = new Uri(normalizedServer + "/");
        var boundAuthority = BoundHomeNodeAuthority();
        if (boundAuthority is null || !ClientAuthority.SameOrigin(targetOrigin, boundAuthority))
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
        }

#if CLOUD_DESKTOP
        HomeNodeTarget.ValidateServerAndPrivateLanPin(normalizedServer, privateLanPin);
        try
        {
            var session = InvokeRequired
                ? await (Task<VerifiedProductSession>)Invoke(new Func<Task<VerifiedProductSession>>(
                    () => VerifiedProductSessionAsync(cancellationToken)))
                : await VerifiedProductSessionAsync(cancellationToken);

            using var request = new HttpRequestMessage(HttpMethod.Get, new Uri(ProductOrigin, "/api/v1/workers/install-pins"));
            request.Headers.TryAddWithoutValidation("Cookie", session.CookieHeader);
            request.Headers.TryAddWithoutValidation("Accept", "application/json");
            using var response = await _cloudProductHttpClient.SendAsync(request, cancellationToken);
            if (response.StatusCode == HttpStatusCode.Unauthorized)
            {
                throw new HomeNodePairingException(HomeNodeFormText.Get("PairingSessionEnded"), false);
            }

            if (response.StatusCode != HttpStatusCode.OK || response.Headers.Location is not null)
            {
                throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
            }

            return HomeNodeTarget.ParseGuardInstallPinsJson(await response.Content.ReadAsStringAsync(cancellationToken));
        }
        catch (ConnectAccountException)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingSessionEnded"), false);
        }
        catch (HomeNodePairingException)
        {
            throw;
        }
        catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
        }
        catch (Exception error) when (error is HttpRequestException or JsonException or FormatException or InvalidOperationException)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
        }
#else
        var normalizedPin = HomeNodeTarget.ValidateServerAndPrivateLanPin(normalizedServer, privateLanPin);
        var cookieHeader = InvokeRequired
            ? await (Task<string?>)Invoke(new Func<Task<string?>>(
                () => ReadBoundAuthoritySessionCookieHeaderAsync(boundAuthority)))
            : await ReadBoundAuthoritySessionCookieHeaderAsync(boundAuthority);
        if (string.IsNullOrEmpty(cookieHeader))
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingSessionEnded"), false);
        }

        using var handler = normalizedPin is not null
            ? HomeNodeTarget.CreatePinnedLanHttpHandler(normalizedServer, normalizedPin)
            : new HttpClientHandler
            {
                AllowAutoRedirect = false,
                UseCookies = false,
                UseProxy = !boundAuthority.IsLoopback,
            };
        using var http = new HttpClient(handler) { Timeout = TimeSpan.FromSeconds(15) };
        using var request = new HttpRequestMessage(HttpMethod.Get, new Uri(boundAuthority, "/api/v1/workers/install-pins"));
        request.Headers.TryAddWithoutValidation("Accept", "application/json");
        request.Headers.TryAddWithoutValidation("Cookie", cookieHeader);

        try
        {
            using var response = await http.SendAsync(request, cancellationToken);
            if (response.StatusCode == HttpStatusCode.Unauthorized)
            {
                throw new HomeNodePairingException(HomeNodeFormText.Get("PairingSessionEnded"), false);
            }

            if (response.StatusCode != HttpStatusCode.OK || response.Headers.Location is not null)
            {
                throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
            }

            return HomeNodeTarget.ParseGuardInstallPinsJson(await response.Content.ReadAsStringAsync(cancellationToken));
        }
        catch (HomeNodePairingException)
        {
            throw;
        }
        catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
        }
        catch (Exception error) when (error is HttpRequestException or JsonException or FormatException or InvalidOperationException)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
        }
#endif
    }

    private Uri? BoundHomeNodeAuthority()
    {
#if CLOUD_DESKTOP
        return ProductOrigin;
#else
        if (IsLocalMode())
        {
            return _config.LocalUiUri();
        }

        if (IsServerMode() && Uri.TryCreate(_boundServerProfile?.BaseUrl, UriKind.Absolute, out var serverAuthority))
        {
            return serverAuthority;
        }

        return null;
#endif
    }

#if !CLOUD_DESKTOP
    private bool IsBoundAuthorityDocumentActive(Uri boundAuthority)
    {
        if (IsDisposed
            || _webView.CoreWebView2 is null
            || _loadedErrorPage
            || _connectionPage is not null
            || !Uri.TryCreate(_webView.CoreWebView2.Source, UriKind.Absolute, out var current)
            || !ClientAuthority.SameOrigin(current, boundAuthority))
        {
            return false;
        }

        return !IsLocalMode()
            || (_boundServerProfile is null
                && _runtimeProcess is not { HasExited: true }
                && boundAuthority is { IsLoopback: true, Scheme: "http" });
    }

    private async Task<string?> ReadBoundAuthoritySessionCookieHeaderAsync(Uri boundAuthority)
    {
        if (_webView.CoreWebView2 is not { } coreWebView || !IsBoundAuthorityDocumentActive(boundAuthority))
        {
            return null;
        }

        var isHttps = boundAuthority.Scheme == Uri.UriSchemeHttps;
        var cookies = await coreWebView.CookieManager.GetCookiesAsync(boundAuthority.ToString());
        if (!IsBoundAuthorityDocumentActive(boundAuthority))
        {
            return null;
        }

        var pair = cookies.Where(c => c.Name is "homelab_session" or "homelab_session_origin").ToArray();
        if (pair.Length != 2
            || pair.Select(c => c.Name).Distinct(StringComparer.Ordinal).Count() != 2
            || pair.Any(c => !string.Equals(c.Domain, boundAuthority.Host, StringComparison.OrdinalIgnoreCase)
                || c.Path != "/"
                || c.IsSecure != isHttps
                || !c.IsHttpOnly
                || c.SameSite != CoreWebView2CookieSameSiteKind.Lax
                || (!c.IsSession && c.Expires <= DateTime.Now)
                || string.IsNullOrEmpty(c.Value)))
        {
            return null;
        }

        return string.Join("; ", pair.Select(c => c.Name + "=" + c.Value));
    }

    private Task<HomeNodeAutoPairing?> HomeNodeAutoPairingAsync() => Task.FromResult<HomeNodeAutoPairing?>(null);
#endif
}
