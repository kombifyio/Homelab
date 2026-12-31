package guardidentity

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	// ConnectorProofType is the JOSE typ of a Guard's word for its server's
	// connector key (Gateway docs/connect/guard-host-profile.md, section 7). No
	// verifier of a host proof accepts it, and the other way round.
	ConnectorProofType = "kombify-guard-connector+jwt"
	// AudienceGateway is the kombify Gateway origin, exact.
	AudienceGateway = "https://api.kombify.io"
)

// ConnectorProofInput names the server, its worker, the tenant the Gateway
// lists it in, and the one key the Guard vouches for.
type ConnectorProofInput struct {
	Issuer, Subject, TenantID string
	// ConnectorKey is the Ed25519 public key as unpadded base64url.
	ConnectorKey string
	Now          time.Time
}

// SignConnectorProof states for five minutes at most that ConnectorKey belongs
// to this server. The Gateway takes it only together with that key's own
// signature, and it pairs nothing before the owner approved the server.
func SignConnectorProof(key ed25519.PrivateKey, in ConnectorProofInput) (string, error) {
	if len(key) != ed25519.PrivateKeySize {
		return "", errors.New("guard identity key is not available")
	}
	if !hostProofIDPattern.MatchString(in.Issuer) || !hostProofIDPattern.MatchString(in.Subject) ||
		strings.TrimSpace(in.TenantID) == "" || len(in.TenantID) > 255 {
		return "", errors.New("connector proof needs a worker, a server and a tenant")
	}
	public, err := base64.RawURLEncoding.Strict().DecodeString(in.ConnectorKey)
	if err != nil || len(public) != ed25519.PublicKeySize || len(in.ConnectorKey) != 43 {
		return "", errors.New("connector proof needs an Ed25519 public key")
	}
	header, err := json.Marshal(hostProofHeader{Alg: ProofAlgorithm, Typ: ConnectorProofType, JWK: PublicJWK(key)})
	if err != nil {
		return "", err
	}
	claims, err := json.Marshal(struct {
		Iss string `json:"iss"`
		Sub string `json:"sub"`
		TID string `json:"tid"`
		Aud string `json:"aud"`
		Iat int64  `json:"iat"`
		Exp int64  `json:"exp"`
		CPK string `json:"cpk"`
	}{in.Issuer, in.Subject, in.TenantID, AudienceGateway, in.Now.Unix(), in.Now.Add(HostProofDefaultLifetime).Unix(), in.ConnectorKey})
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(claims)
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, []byte(signingInput))), nil
}
