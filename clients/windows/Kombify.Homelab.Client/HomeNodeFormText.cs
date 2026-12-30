using System.Globalization;
using System.Resources;

namespace Kombify.Homelab.Client;

internal static class HomeNodeFormText
{
    private static readonly ResourceManager Resources = new(
        "Kombify.Homelab.Client.HomeNodeFormMessages", typeof(HomeNodeFormText).Assembly);

    internal static string Get(string key) => Resources.GetString(key, CultureInfo.CurrentUICulture)
        ?? throw new InvalidOperationException("Missing Home Node message: " + key);

    internal static string Format(string key, params object[] args) =>
        string.Format(CultureInfo.CurrentCulture, Get(key), args);
}
