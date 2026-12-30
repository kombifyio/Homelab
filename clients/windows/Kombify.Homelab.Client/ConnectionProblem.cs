using System.Runtime.InteropServices;
using Microsoft.Web.WebView2.Core;

namespace Kombify.Homelab.Client;

/// <summary>What the window says when its page could not be loaded; the names are the message keys.</summary>
internal enum ConnectionProblem
{
    /// <summary>This computer has no internet.</summary>
    NoInternet,
    /// <summary>kombify does not answer.</summary>
    NoAnswer,
    /// <summary>The person's own server does not answer.</summary>
    ServerNoAnswer,
    /// <summary>The runtime on this computer does not answer.</summary>
    LocalNoAnswer,
    /// <summary>The network probably wants a sign-in first (a hotel's page, a proxy).</summary>
    NetworkSignIn,
    /// <summary>The certificate of kombify's address was refused: somebody can be in between.</summary>
    NotSecure,
    /// <summary>The same for the person's own server.</summary>
    ServerNotSecure,
}

/// <summary>What Windows says about the network; the values are those of NL_NETWORK_CONNECTIVITY_LEVEL_HINT.</summary>
internal enum NetworkState
{
    Unknown = 0,
    None = 1,
    /// <summary>Only the local network. A network that wants a sign-in is often reported like this.</summary>
    Local = 2,
    Online = 3,
    /// <summary>A sign-in page of the network answers instead of the internet.</summary>
    Limited = 4,
}

/// <summary>What is wrong, and the message key of the reason a helper reads.</summary>
internal sealed record ConnectionFinding(ConnectionProblem Problem, string Reason);

/// <summary>Reads a failed navigation. Nothing here touches the window.</summary>
internal static class ConnectionProblems
{
    /// <summary>
    /// An answer of something in front of the product that nothing behind it is there. The product itself never
    /// answers a page with these.
    /// </summary>
    internal static bool IsGateway(int httpStatus) => httpStatus is 502 or 503 or 504 or (>= 520 and <= 530);

    /// <summary>The network's own demand for a sign-in: a proxy (407) or RFC 6585 (511).</summary>
    private static bool IsNetworkSignIn(int httpStatus) => httpStatus is 407 or 511;

    /// <summary>True for an HTTP answer that comes from the product's own address and not from something before it.</summary>
    internal static bool IsAnswer(int httpStatus) => httpStatus > 0 && !IsGateway(httpStatus) && !IsNetworkSignIn(httpStatus);

    /// <summary>
    /// What the document that a navigation brought means, or null when it stays: a page of the product, and a
    /// browser error page whose reason is not one of these (a wrong claim would be worse). WebView2 reports
    /// 502/503 with IsErrorPage=false and HttpStatusCode set, so gateway/proxy HTTP codes are read by status
    /// code alone; network failures without an HTTP response (including ERR_CONNECTION_REFUSED and
    /// ERR_NETWORK_ACCESS_DENIED, which WebView2 surfaces as IsErrorPage=true, HttpStatusCode=0,
    /// WebErrorStatus=Unknown) are read from the browser's own error page.
    /// </summary>
    internal static ConnectionFinding? Read(string mode, bool succeeded, bool browserErrorPage, int httpStatus,
        CoreWebView2WebErrorStatus status, NetworkState network)
    {
        if (IsNetworkSignIn(httpStatus)) return new(ConnectionProblem.NetworkSignIn, "ReasonProxy");
        if (IsGateway(httpStatus)) return new(Silent(mode), "ReasonHttp");
        if (succeeded || httpStatus > 0 || !browserErrorPage) return null;
        var server = mode.Equals("server", StringComparison.OrdinalIgnoreCase);
        var reason = status switch
        {
            CoreWebView2WebErrorStatus.CertificateCommonNameIsIncorrect => "ReasonCertName",
            CoreWebView2WebErrorStatus.CertificateExpired => "ReasonCertDate",
            CoreWebView2WebErrorStatus.CertificateRevoked => "ReasonCertRevoked",
            CoreWebView2WebErrorStatus.CertificateIsInvalid
                or CoreWebView2WebErrorStatus.ClientCertificateContainsErrors => "ReasonCertInvalid",
            CoreWebView2WebErrorStatus.ValidProxyAuthenticationRequired => "ReasonProxy",
            CoreWebView2WebErrorStatus.Disconnected => "ReasonDisconnected",
            CoreWebView2WebErrorStatus.HostNameNotResolved => "ReasonName",
            CoreWebView2WebErrorStatus.Timeout => "ReasonNoReply",
            CoreWebView2WebErrorStatus.ServerUnreachable or CoreWebView2WebErrorStatus.CannotConnect
                or CoreWebView2WebErrorStatus.ConnectionAborted or CoreWebView2WebErrorStatus.ConnectionReset
                or CoreWebView2WebErrorStatus.ErrorHttpInvalidServerResponse
                or CoreWebView2WebErrorStatus.Unknown => "ReasonBroken",
            _ => null,
        };
        if (reason is null) return null;
        if (reason.StartsWith("ReasonCert", StringComparison.Ordinal))
            return new(server ? ConnectionProblem.ServerNotSecure : ConnectionProblem.NotSecure, reason);
        if (reason == "ReasonProxy") return new(ConnectionProblem.NetworkSignIn, reason);
        // The person's own server and the runtime here need no internet, so it says nothing about them.
        if (Silent(mode) is var silent && silent != ConnectionProblem.NoAnswer) return new(silent, reason);
        if (status == CoreWebView2WebErrorStatus.Disconnected) return new(ConnectionProblem.NoInternet, reason);
        return network switch
        {
            NetworkState.Limited => new(ConnectionProblem.NetworkSignIn, "ReasonPortal"),
            NetworkState.None or NetworkState.Local => new(ConnectionProblem.NoInternet, reason),
            _ => new(ConnectionProblem.NoAnswer, reason),
        };
    }

    /// <summary>
    /// What is true while the page waits and the product still does not answer, or null when the page is right as
    /// it is. A refused certificate, a proxy's or a redirect's sign-in and a person's own server are not Windows' to judge.
    /// </summary>
    internal static ConnectionFinding? Follow(ConnectionProblem shown, string shownReason, NetworkState network)
    {
        if (shown is not (ConnectionProblem.NoInternet or ConnectionProblem.NoAnswer)
            && !(shown == ConnectionProblem.NetworkSignIn && shownReason == "ReasonPortal")) return null;
        ConnectionFinding? now = network switch
        {
            NetworkState.Limited => new(ConnectionProblem.NetworkSignIn, "ReasonPortal"),
            NetworkState.None or NetworkState.Local => new(ConnectionProblem.NoInternet, "ReasonNoInternet"),
            NetworkState.Online => new(ConnectionProblem.NoAnswer, "ReasonNoReply"),
            _ => null,
        };
        return now?.Problem == shown ? null : now;
    }

    /// <summary>Windows cannot tell whether this network wants a sign-in: the page names it as a possibility.</summary>
    internal static bool MaybeSignIn(ConnectionProblem problem, NetworkState network) =>
        problem is ConnectionProblem.NoInternet or ConnectionProblem.NoAnswer && network is NetworkState.Unknown or NetworkState.Local;

    /// <summary>
    /// A redirect that leads the window away from the product and from kombify: usually the sign-in page of a
    /// network or a company in front of it.
    /// </summary>
    internal static bool LeadsAway(Uri destination, Uri product) =>
        !ClientAuthority.SameOrigin(destination, product)
        && !destination.Host.Equals("kombify.io", StringComparison.OrdinalIgnoreCase)
        && !destination.Host.EndsWith(".kombify.io", StringComparison.OrdinalIgnoreCase);

    /// <summary>
    /// The address the page goes back to. What a form sent, a sign-out and the one-time steps of a sign-in are
    /// never sent again: from there the way on is the first page.
    /// </summary>
    internal static string Target(string wanted, bool sentByForm, string start) =>
        !sentByForm && Uri.TryCreate(wanted, UriKind.Absolute, out var uri)
        && ClientAuthority.SameOrigin(uri, new Uri(start))
        && !uri.AbsolutePath.StartsWith("/api/", StringComparison.OrdinalIgnoreCase)
        && !uri.AbsolutePath.StartsWith("/auth/", StringComparison.OrdinalIgnoreCase)
            ? wanted : start;

    /// <summary>How long the window waits before it asks again whether the connection is back.</summary>
    internal static TimeSpan Wait(int attempt) => TimeSpan.FromSeconds(attempt switch
    {
        <= 0 => 2,
        1 => 4,
        2 => 8,
        3 => 15,
        4 => 30,
        _ => 60,
    });

    private static ConnectionProblem Silent(string mode) =>
        mode.Equals("local", StringComparison.OrdinalIgnoreCase) ? ConnectionProblem.LocalNoAnswer
        : mode.Equals("server", StringComparison.OrdinalIgnoreCase) ? ConnectionProblem.ServerNoAnswer
        : ConnectionProblem.NoAnswer;

    /// <summary>Windows' own word on the network. Unknown before Windows 10 version 2004, which has no such call.</summary>
    internal static NetworkState Network()
    {
        try
        {
            return GetNetworkConnectivityHint(out var hint) == 0 && Enum.IsDefined((NetworkState)hint.Level)
                ? (NetworkState)hint.Level : NetworkState.Unknown;
        }
        catch (Exception error) when (error is EntryPointNotFoundException or DllNotFoundException)
        {
            return NetworkState.Unknown;
        }
    }

    // NL_NETWORK_CONNECTIVITY_HINT (nldef.h).
    [StructLayout(LayoutKind.Sequential)]
    private struct ConnectivityHint
    {
        public int Level;
        public int Cost;
        public byte ApproachingDataLimit;
        public byte OverDataLimit;
        public byte Roaming;
    }

    [DllImport("iphlpapi.dll")]
    private static extern uint GetNetworkConnectivityHint(out ConnectivityHint hint);
}
