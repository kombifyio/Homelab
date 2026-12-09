#if CLOUD_DESKTOP
using System.Net;
using System.Text.Json;
using System.Text.RegularExpressions;
using Kombify.Client.Shell;

namespace Kombify.Homelab.Client;

// One-click Home Node pairing (platform-cq9chd). When the window holds the product session and this device's
// sign-in record names the same account, the Home Node dialog asks Homelab Runtime for the pairing token
// (POST /api/v2/home-node/pairing) with the session cookie pair and a fresh DPoP proof of the device key; the
// server forwards the proof to the Gateway exactly as the device sign-in does. The token is held in memory
// only, never written to disk, registry, log or the dialog, and goes straight to the provisioner.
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
                cancellationToken => MintHomeNodePairingTokenAsync(subject, cancellationToken));
        }
        catch (Exception error) when (error is not OutOfMemoryException)
        {
            // Busy key store, signed out, no answer: the paste field, as before.
            return null;
        }
    }

    /// <summary>
    /// Mints the Home Node's pairing token for <paramref name="expectedSubject"/> and this device. Nonce
    /// challenges, clock skew and transient answers are retried for at most 60 s; every refusal becomes a
    /// <see cref="HomeNodePairingException"/> with a message for the person.
    /// </summary>
    private async Task<string> MintHomeNodePairingTokenAsync(string expectedSubject, CancellationToken cancellationToken)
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
                throw new HomeNodePairingException(
                    "This window is now signed in to another account. Close this dialog and open it again.", false);
            var state = await Task.Run(DeviceSignIn.Read, token);
            if (state.Kind != DeviceSignInKind.SignedIn
                || state.Subject != DeviceSignIn.SubjectHash(DeviceSignIn.KombifyIssuer, expectedSubject)
                || state.DeviceId.Length == 0)
                throw new HomeNodePairingException("This device is no longer signed in to this account.", true);
            using var key = await Task.Run(DeviceKey.Open, token)
                ?? throw new HomeNodePairingException("This device has no device key any more.", true);
            var answer = await DeviceSignInExchange.ProveAsync(_cloudProductHttpClient,
                new Uri(ProductOrigin, "/api/v2/home-node/pairing"), state.DeviceId, key, session.CookieHeader,
                HttpStatusCode.Created, token);
            using var document = JsonDocument.Parse(answer.Body);
            var pairing = document.RootElement.TryGetProperty("token", out var value) && value.ValueKind == JsonValueKind.String
                ? value.GetString() ?? "" : "";
            if (!PairingTokenShape.IsMatch(pairing))
                throw new HomeNodePairingException(Unavailable, false);
            return pairing;
        }
        catch (DeviceSignInRefusedException refused)
        {
            throw new HomeNodePairingException(PairingRefusalText(refused.Refusal), PasteInstead(refused.Refusal));
        }
        catch (ConnectAccountException)
        {
            throw new HomeNodePairingException(
                "The Homelab sign-in in this window has ended. Sign in again, then set up the Home Node.", false);
        }
        catch (DeviceKeyException)
        {
            throw new HomeNodePairingException("The device key store is busy. Try again in a minute.", false);
        }
        catch (OperationCanceledException) when (!cancellationToken.IsCancellationRequested)
        {
            throw new HomeNodePairingException(Unavailable, false);
        }
        catch (Exception error) when (error is HttpRequestException or JsonException or InvalidOperationException)
        {
            throw new HomeNodePairingException(Unavailable, false);
        }
    }

    private const string Unavailable = "Homelab could not create the pairing token right now. Try again in a minute.";

    /// <summary>The person's reason for a refusal; it names no token and no server answer.</summary>
    private static string PairingRefusalText(DeviceSignInRefusal refusal) => refusal.Code switch
    {
        "session_required" => "The Homelab sign-in in this window has ended. Sign in again, then set up the Home Node.",
        "membership_required" => "This account is not an active member of its homelab.",
        "device_account_mismatch" => "This device is signed in to another account than this window.",
        "device_unknown" or "device_revoked" or "access_denied" =>
            "This device's sign-in is no longer valid. Sign in again in this window.",
        _ when refusal.Class == "transient" => Unavailable,
        _ => "Homelab could not confirm this device.",
    };

    /// <summary>A refusal no retry or new sign-in changes here: the pasted token is the way left.</summary>
    private static bool PasteInstead(DeviceSignInRefusal refusal) =>
        refusal.Class != "transient" && refusal.Code is not ("session_required" or "device_account_mismatch");
}
#endif
