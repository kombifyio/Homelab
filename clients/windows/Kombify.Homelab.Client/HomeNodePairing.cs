#if CLOUD_DESKTOP
using System.Net;
using System.Text.Json;
using System.Text.RegularExpressions;
using Kombify.Client.Shell;
using Kombify.HomeNode;

namespace Kombify.Homelab.Client;

// One-click Home Node pairing (platform-cq9chd). When the window holds the product session and this device's
// sign-in record names the same account, the Home Node dialog asks Homelab Runtime for the pairing token and
// verified Guard binary pins (POST /api/v2/home-node/pairing) with the session cookie pair and a fresh DPoP
// proof of the device key; the server forwards the proof to the Gateway exactly as the device sign-in does.
// Both the token and pins are held in memory only, never written to disk, registry, log or the dialog, and go
// straight to the provisioner.
internal sealed partial class ClientWindow
{
    private static readonly TimeSpan HomeNodePairingLimit = TimeSpan.FromSeconds(60);
    private static readonly Regex PairingTokenShape = new(@"^kpt1\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+$", RegexOptions.CultureInvariant);

    /// <summary>
    /// The one-click pairing of this window, or null when the person pastes a token: no product session, no
    /// device sign-in record for the session's account, or no device key. Never asks anything.
    /// </summary>
    private async Task<HomeNodeAutoPairing?> HomeNodeAutoPairingAsync()
    {
        try
        {
            using var limit = new CancellationTokenSource(TimeSpan.FromSeconds(15));
            var identity = await CurrentConnectIdentityAsync(limit.Token);
            var state = await Task.Run(DeviceSignIn.Read, limit.Token);
            // The shared state names the account by its subject hash (desktop-device-sign-in.v1 §1), whoami by the raw subject.
            if (state.Kind != DeviceSignInKind.SignedIn
                || state.Subject != DeviceSignIn.SubjectHash(DeviceSignIn.KombifyIssuer, identity.Subject)
                || state.DeviceId.Length == 0)
                return null;
            using (var key = await Task.Run(DeviceKey.Open, limit.Token))
            {
                if (key is null) return null;
            }
            var subject = identity.Subject;
            return new HomeNodeAutoPairing(ProductOrigin.GetLeftPart(UriPartial.Authority),
                cancellationToken => MintHomeNodePairingAsync(subject, cancellationToken));
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            // Busy key store, signed out, no answer: the paste field, as before.
            return null;
        }
    }

    /// <summary>
    /// Mints the Home Node's pairing token and server-verified per-architecture Linux Guard pins from
    /// <c>POST /api/v2/home-node/pairing</c> for <paramref name="expectedSubject"/> and this device.
    /// Nonce challenges, clock skew and transient answers are retried for at most 60 s; every refusal or
    /// missing/invalid <c>binary_pins</c> field fails closed as a <see cref="HomeNodePairingException"/>.
    /// </summary>
    private async Task<HomeNodePairingMaterial> MintHomeNodePairingAsync(string expectedSubject, CancellationToken cancellationToken)
    {
        using var attempt = CancellationTokenSource.CreateLinkedTokenSource(cancellationToken);
        attempt.CancelAfter(HomeNodePairingLimit);
        var token = attempt.Token;
        try
        {
            // The WebView's cookie store answers on the UI thread only.
            var session = InvokeRequired
                ? await (Task<VerifiedProductSession>)Invoke(new Func<Task<VerifiedProductSession>>(
                    () => VerifiedProductSessionAsync(token)))
                : await VerifiedProductSessionAsync(token);
            if (session.Identity.Subject != expectedSubject)
                throw new HomeNodePairingException(HomeNodeFormText.Get("PairingAccountChanged"), false);
            var state = await Task.Run(DeviceSignIn.Read, token);
            if (state.Kind != DeviceSignInKind.SignedIn
                || state.Subject != DeviceSignIn.SubjectHash(DeviceSignIn.KombifyIssuer, expectedSubject)
                || state.DeviceId.Length == 0)
                throw new HomeNodePairingException(HomeNodeFormText.Get("PairingDeviceSignedOut"), true);
            using var key = await Task.Run(DeviceKey.Open, token)
                ?? throw new HomeNodePairingException(HomeNodeFormText.Get("PairingDeviceKeyMissing"), true);

            var answer = await DeviceSignInExchange.ProveAsync(_cloudProductHttpClient,
                new Uri(ProductOrigin, "/api/v2/home-node/pairing"), state.DeviceId, key, session.CookieHeader,
                HttpStatusCode.Created, token);
            using var document = JsonDocument.Parse(answer.Body);
            var pairing = document.RootElement.TryGetProperty("token", out var value) && value.ValueKind == JsonValueKind.String
                ? value.GetString() ?? "" : "";
            if (!PairingTokenShape.IsMatch(pairing))
                throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
            var rawPins = document.RootElement.TryGetProperty("binary_pins", out var pinsValue) && pinsValue.ValueKind == JsonValueKind.String
                ? pinsValue.GetString() : null;
            var guardPins = HomeNodeTarget.NormalizeGuardBinaryPins(rawPins);
            return new HomeNodePairingMaterial(pairing, guardPins);
        }
        catch (DeviceSignInRefusedException refused)
        {
            throw new HomeNodePairingException(PairingRefusalText(refused.Refusal), PasteInstead(refused.Refusal));
        }
        catch (ConnectAccountException)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingSessionEnded"), false);
        }
        catch (DeviceKeyException)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingKeyStoreBusy"), false);
        }
        catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
        }
        catch (Exception error) when (error is HttpRequestException or JsonException or ArgumentException or FormatException or InvalidOperationException)
        {
            throw new HomeNodePairingException(HomeNodeFormText.Get("PairingUnavailable"), false);
        }
    }

    /// <summary>The person's reason for a refusal; it names no token and no server answer.</summary>
    private static string PairingRefusalText(DeviceSignInRefusal refusal) => refusal.Code switch
    {
        "session_required" => HomeNodeFormText.Get("PairingSessionEnded"),
        "membership_required" => HomeNodeFormText.Get("PairingMembershipRequired"),
        "device_account_mismatch" => HomeNodeFormText.Get("PairingAccountMismatch"),
        "device_unknown" or "device_revoked" or "access_denied" => HomeNodeFormText.Get("PairingDeviceInvalid"),
        _ when refusal.Class == "transient" => HomeNodeFormText.Get("PairingUnavailable"),
        _ => HomeNodeFormText.Get("PairingDeviceUnconfirmed"),
    };

    /// <summary>A refusal no retry or new sign-in changes here: the pasted token is the way left.</summary>
    private static bool PasteInstead(DeviceSignInRefusal refusal) =>
        refusal.Class != "transient" && refusal.Code is not ("session_required" or "device_account_mismatch");
}
#endif
