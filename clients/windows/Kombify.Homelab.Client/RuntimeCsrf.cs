using System.Net;

namespace Kombify.Homelab.Client;

// Native cookie-authenticated POSTs use the Runtime's double-submit token,
// just as its WebView document does. The HttpClient must not follow redirects.
internal static class RuntimeCsrf
{
    // Callers send the session pair, with the CSRF cookie absent or empty, so
    // the endpoint must issue a new matching cookie/header pair.
    internal static async Task<string> FetchAsync(HttpClient http, Uri authority, string cookieHeader,
        CancellationToken cancellationToken)
    {
        using var request = new HttpRequestMessage(HttpMethod.Get, new Uri(authority, "/api/v1/csrf"));
        request.Headers.TryAddWithoutValidation("Cookie", cookieHeader);
        using var response = await http.SendAsync(request, HttpCompletionOption.ResponseHeadersRead, cancellationToken);
        var cookies = response.Headers.TryGetValues("Set-Cookie", out var lines)
            ? lines.Select(value => value.Split(';')[0]).Where(value => value.StartsWith("csrf_token=", StringComparison.Ordinal)).ToArray() : [];
        var headers = response.Headers.TryGetValues("X-CSRF-Token", out var tokens) ? tokens.ToArray() : [];
        // Middleware and the endpoint can both issue a cookie; the endpoint's
        // final value must match the one header, rather than the earlier cookie.
        if (response.StatusCode != HttpStatusCode.OK || headers.Length != 1 || headers[0].Length != 64
            || !headers[0].All(c => c is >= '0' and <= '9' or >= 'a' and <= 'f')
            || cookies.LastOrDefault() != "csrf_token=" + headers[0])
            throw new InvalidOperationException("csrf_token_invalid");
        return headers[0];
    }
}
