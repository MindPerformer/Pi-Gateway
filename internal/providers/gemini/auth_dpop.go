package gemini

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// authJWK's d is present only in private storage, not in the DPoP header.
// Google accepts the four public JWK members without key_ops or ext.
type authJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d,omitempty"`
}

type authProofClaims struct {
	JTI   string `json:"jti"`
	HTM   string `json:"htm"`
	HTU   string `json:"htu"`
	IAT   int64  `json:"iat"`
	Nonce string `json:"nonce,omitempty"`
}

func oauthRandom(size int) string {
	b := make([]byte, size)
	// Since Go 1.24 crypto/rand.Read always fills b or terminates on an
	// unrecoverable OS randomness failure. Never substitute a weaker source.
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newAuthKey() (*ecdsa.PrivateKey, error) { return ecdsa.GenerateKey(elliptic.P256(), rand.Reader) }

func authPublicJWK(key *ecdsa.PrivateKey) (authJWK, error) {
	pub, err := key.PublicKey.Bytes()
	if err != nil {
		return authJWK{}, err
	}
	return authJWK{Kty: "EC", Crv: "P-256", X: base64.RawURLEncoding.EncodeToString(pub[1:33]), Y: base64.RawURLEncoding.EncodeToString(pub[33:65])}, nil
}

func encodeAuthKey(key *ecdsa.PrivateKey) (string, error) {
	j, err := authPublicJWK(key)
	if err != nil {
		return "", err
	}
	d, err := key.Bytes()
	if err != nil {
		return "", err
	}
	j.D = base64.RawURLEncoding.EncodeToString(d)
	body, err := json.Marshal(j)
	return string(body), err
}

// Derive the public key from the stored scalar; reject corrupt or mismatched
// stored pairs instead of signing under a different identity after refresh.
func decodeAuthKey(value string) (*ecdsa.PrivateKey, error) {
	bad := errors.New("invalid stored Gemini DPoP key")
	var j authJWK
	if json.Unmarshal([]byte(value), &j) != nil || j.Kty != "EC" || j.Crv != "P-256" {
		return nil, bad
	}
	d, err := base64.RawURLEncoding.DecodeString(j.D)
	if err != nil {
		return nil, bad
	}
	key, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d)
	if err != nil {
		return nil, bad
	}
	pub, err := authPublicJWK(key)
	if err != nil || j.X != pub.X || j.Y != pub.Y {
		return nil, bad
	}
	return key, nil
}

func signAuthProof(key *ecdsa.PrivateKey, claims authProofClaims) (string, error) {
	pub, err := authPublicJWK(key)
	if err != nil {
		return "", err
	}
	header, err := json.Marshal(struct {
		Typ string  `json:"typ"`
		Alg string  `json:"alg"`
		JWK authJWK `json:"jwk"`
	}{"dpop+jwt", "ES256", pub})
	if err != nil {
		return "", err
	}
	claims.HTM, claims.HTU = "POST", authTokenURL
	if claims.IAT == 0 {
		claims.IAT = time.Now().Unix()
	}
	body, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	b64 := base64.RawURLEncoding
	input := b64.EncodeToString(header) + "." + b64.EncodeToString(body)
	digest := sha256.Sum256([]byte(input))
	r, s, err := ecdsa.Sign(rand.Reader, key, digest[:])
	if err != nil {
		return "", err
	}
	// ES256 in JWS is not an ASN.1 DER signature. R and S are separate
	// unsigned 32-byte big-endian components, including leading zeros.
	var sig [64]byte
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return input + "." + b64.EncodeToString(sig[:]), nil
}
