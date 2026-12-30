package homeassistant

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kombifyio/homelab/pkg/guardidentity"
)

// The local read of the kombify integration (speechkit/homeassistant/custom_components/
// kombify/local_read.py): Homelab asks one Home Assistant whether the one automation its
// owner chose there works again, and learns yes or no. Offer, grant, request and answer
// are EdDSA JWTs. Homelab holds no Home Assistant token and names no entity and no value.
const (
	localReadPath     = "/api/kombify/local_read"
	localReadPurpose  = "automation-effect"
	localReadOffer    = "kombify-ha-read-offer+jwt"
	localReadGrant    = "kombify-ha-read-grant+jwt"
	localReadRequest  = "kombify-ha-read-request+jwt"
	localReadAnswer   = "kombify-ha-read+jwt"
	localReadLimit    = 4096
	localReadLeeway   = 30 * time.Second
	localReadLifetime = time.Minute
	// A person carries the offer to Home Assistant by hand.
	localReadOfferLifetime = time.Hour
)

var (
	// ErrLocalReadConfirm: the owner has to confirm the read in Home Assistant again,
	// as after a restored backup or where a copy has gone on.
	ErrLocalReadConfirm = errors.New("home Assistant local read needs a new confirmation")
	// ErrLocalReadLater: Home Assistant answers a later read, such as after its backup.
	ErrLocalReadLater = errors.New("home Assistant local read is paused")
	// ErrLocalReadUnproven: whoever answered is not the Home Assistant of this grant.
	ErrLocalReadUnproven = errors.New("home Assistant local read has no valid answer")
	errLocalReadCode     = errors.New("home Assistant local read code is not valid for this connection")
)

// LocalReadGrant is what the owner confirmed in Home Assistant. It holds nothing secret
// and Homelab cannot change it: another target is another grant.
type LocalReadGrant struct {
	Grant, Installation, Key                                   string
	TriggerEntityID, AutomationEntityID, DeviceEntityID, State string
	Amount                                                     *float64
}

// LocalReadMarks keeps the mark of one grant. Advance replaces it only while it is still
// from, and reports whether it did.
type LocalReadMarks interface {
	Mark(ctx context.Context) (string, error)
	Advance(ctx context.Context, from, to string) (bool, error)
}

type localReadClaims struct {
	jwt.RegisteredClaims
	Purpose    string   `json:"purpose,omitempty"`
	Key        string   `json:"key,omitempty"`
	Trigger    string   `json:"trigger,omitempty"`
	Automation string   `json:"automation,omitempty"`
	Device     string   `json:"device,omitempty"`
	State      string   `json:"state,omitempty"`
	Amount     *float64 `json:"amount,omitempty"`
	Check      string   `json:"check,omitempty"`
	Mark       string   `json:"mark,omitempty"`
	Shown      *bool    `json:"shown,omitempty"`
}

// NewLocalReadOffer creates the key of one new connection and the code the owner takes to
// Home Assistant. The code holds only the public key.
func NewLocalReadOffer(now time.Time) (ed25519.PrivateKey, string, error) {
	key, err := guardidentity.GenerateKey()
	if err != nil {
		return nil, "", err
	}
	code, err := signLocalRead(key, localReadOffer, "", localReadClaims{Purpose: localReadPurpose, RegisteredClaims: jwt.RegisteredClaims{
		Issuer: guardidentity.PublicJWK(key).X, IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(localReadOfferLifetime)),
	}})
	return key, code, err
}

// AcceptLocalReadGrant reads the code Home Assistant showed for the offer of this key. It
// proves only that the code is whole and meant for this connection; the first answer
// proves which Home Assistant is at the address.
func AcceptLocalReadGrant(code string, key ed25519.PrivateKey) (LocalReadGrant, error) {
	code = strings.Join(strings.Fields(code), "")
	var shown localReadClaims
	if len(code) > localReadLimit {
		return LocalReadGrant{}, errLocalReadCode
	}
	if _, _, err := jwt.NewParser().ParseUnverified(code, &shown); err != nil {
		return LocalReadGrant{}, errLocalReadCode
	}
	claims, err := verifyLocalRead(code, localReadGrant, shown.Key, jwt.WithAudience(guardidentity.PublicJWK(key).X))
	if err != nil || claims.Purpose != localReadPurpose || claims.ID == "" || !installationID.MatchString(claims.Issuer) ||
		claims.Trigger == "" || claims.Automation == "" || claims.Device == "" || claims.State == "" {
		return LocalReadGrant{}, errLocalReadCode
	}
	return LocalReadGrant{Grant: claims.ID, Installation: claims.Issuer, Key: claims.Key, TriggerEntityID: claims.Trigger,
		AutomationEntityID: claims.Automation, DeviceEntityID: claims.Device, State: claims.State, Amount: claims.Amount}, nil
}

// NewLocalReadClient addresses a Home Assistant without any token. The address policy is
// that of every local client: HTTP only inside the home, a valid certificate with HTTPS,
// no redirects.
func NewLocalReadClient(ctx context.Context, endpoint string) (*Client, error) {
	validated, err := ValidateLocalEndpoint(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	return newPinnedClient(validated, ""), nil
}

// ReadEffect asks once whether the granted automation has shown its effect since the check
// began. The first read of a check begins it and never shows the effect.
func (c *Client) ReadEffect(ctx context.Context, grant LocalReadGrant, key ed25519.PrivateKey, marks LocalReadMarks, check string) (bool, error) {
	mark, err := marks.Mark(ctx)
	if err != nil {
		return false, err
	}
	answer, err := c.localRead(ctx, grant, key, check, mark)
	if errors.Is(err, ErrLocalReadConfirm) {
		// Another read of this Homelab can have moved the mark meanwhile.
		current, markErr := marks.Mark(ctx)
		if markErr != nil {
			return false, markErr
		}
		if current == mark {
			return false, err
		}
		mark = current
		answer, err = c.localRead(ctx, grant, key, check, mark)
	}
	if err != nil {
		return false, err
	}
	// Without the new mark the answer counts for nothing: the next read repeats this one.
	if advanced, advanceErr := marks.Advance(ctx, mark, answer.Mark); advanceErr != nil {
		return false, advanceErr
	} else if !advanced {
		return false, ErrLocalReadUnproven
	}
	return *answer.Shown, nil
}

func (c *Client) localRead(ctx context.Context, grant LocalReadGrant, key ed25519.PrivateKey, check, mark string) (localReadClaims, error) {
	now, own := time.Now(), guardidentity.PublicJWK(key).X
	id := rand.Text()
	token, err := signLocalRead(key, localReadRequest, grant.Grant, localReadClaims{Check: check, Mark: mark, RegisteredClaims: jwt.RegisteredClaims{
		Issuer: own, Audience: jwt.ClaimStrings{grant.Installation}, ID: id, IssuedAt: jwt.NewNumericDate(now), ExpiresAt: jwt.NewNumericDate(now.Add(localReadLifetime)),
	}})
	if err != nil {
		return localReadClaims{}, err
	}
	req, err := c.newRequest(ctx, http.MethodGet, localReadPath, nil)
	if err != nil {
		return localReadClaims{}, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.http.Do(req)
	if err != nil {
		return localReadClaims{}, ErrUnavailable
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, localReadLimit+1))
	if err != nil || len(body) > localReadLimit {
		return localReadClaims{}, ErrLocalReadUnproven
	}
	if resp.StatusCode != http.StatusOK {
		return localReadClaims{}, localReadRefusal(resp.StatusCode, body)
	}
	answer, err := verifyLocalRead(string(bytes.TrimSpace(body)), localReadAnswer, grant.Key, jwt.WithIssuer(grant.Installation), jwt.WithAudience(own), jwt.WithExpirationRequired())
	if err != nil || answer.ID != id || answer.Check != check || answer.Mark == "" || answer.Shown == nil {
		return localReadClaims{}, ErrLocalReadUnproven
	}
	return answer, nil
}

// localReadRefusal reads an unsigned word. Anyone in the way can send it, so it only ever
// withholds the answer and never ends the connection.
func localReadRefusal(status int, body []byte) error {
	var refusal struct {
		Error string `json:"error"`
	}
	if status != http.StatusForbidden || json.Unmarshal(body, &refusal) != nil {
		return ErrLocalReadUnproven
	}
	switch refusal.Error {
	case "confirm_again":
		return ErrLocalReadConfirm
	case "busy", "wait":
		return ErrLocalReadLater
	default:
		return ErrLocalReadUnproven
	}
}

func signLocalRead(key ed25519.PrivateKey, kind, grant string, claims localReadClaims) (string, error) {
	token := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	token.Header["typ"] = kind
	if grant != "" {
		token.Header["kid"] = grant
	}
	return token.SignedString(key)
}

func verifyLocalRead(raw, kind, key string, options ...jwt.ParserOption) (localReadClaims, error) {
	var claims localReadClaims
	options = append(options, jwt.WithValidMethods([]string{jwt.SigningMethodEdDSA.Alg()}), jwt.WithLeeway(localReadLeeway), jwt.WithIssuedAt())
	_, err := jwt.ParseWithClaims(raw, &claims, func(token *jwt.Token) (any, error) {
		if token.Header["typ"] != kind {
			return nil, ErrLocalReadUnproven
		}
		return guardidentity.JWK{Kty: "OKP", Crv: "Ed25519", X: key}.PublicKey()
	}, options...)
	return claims, err
}
