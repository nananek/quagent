package hub

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/fxamacker/cbor/v2"
)

// testAuthenticator はテスト用のソフトウェア認証器。ES256 の鍵を作り、
// 登録とログインの応答 JSON を組み立てる。秘密鍵はテストのプロセスだけが持つ。
type testAuthenticator struct {
	credID    []byte
	priv      *ecdsa.PrivateKey
	signCount uint32
}

const (
	testFlagUP = 0x01
	testFlagUV = 0x04
	testFlagAT = 0x40
)

func newTestAuthenticator(t *testing.T) *testAuthenticator {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 32)
	if _, err := rand.Read(id); err != nil {
		t.Fatal(err)
	}
	return &testAuthenticator{credID: id, priv: priv}
}

func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// authData は認証データ (rpIdHash + flags + signCount) を作る。
func (a *testAuthenticator) authData(rpID string, flags byte, count uint32) []byte {
	h := sha256.Sum256([]byte(rpID))
	out := make([]byte, 0, len(h)+5)
	out = append(out, h[:]...)
	out = append(out, flags)
	out = binary.BigEndian.AppendUint32(out, count)
	return out
}

// creationResponse は navigator.credentials.create() が返す形の応答を作る。
func (a *testAuthenticator) creationResponse(t *testing.T, rpID, origin, challenge string) []byte {
	t.Helper()
	clientJSON, err := json.Marshal(map[string]any{
		"type":        "webauthn.create",
		"challenge":   challenge,
		"origin":      origin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ad := a.authData(rpID, testFlagUP|testFlagUV|testFlagAT, 0)
	ad = append(ad, make([]byte, 16)...) // AAGUID
	ad = binary.BigEndian.AppendUint16(ad, uint16(len(a.credID)))
	ad = append(ad, a.credID...)
	x := a.priv.PublicKey.X.FillBytes(make([]byte, 32))
	y := a.priv.PublicKey.Y.FillBytes(make([]byte, 32))
	coseKey, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: x, -3: y})
	if err != nil {
		t.Fatal(err)
	}
	ad = append(ad, coseKey...)
	attObj, err := cbor.Marshal(map[string]any{
		"fmt":      "none",
		"attStmt":  map[string]any{},
		"authData": ad,
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := json.Marshal(map[string]any{
		"id":    b64url(a.credID),
		"rawId": b64url(a.credID),
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64url(clientJSON),
			"attestationObject": b64url(attObj),
			"transports":        []string{"internal"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// assertionResponse は navigator.credentials.get() が返す形の応答を作る。
// signCount は呼ぶたびに進む。
func (a *testAuthenticator) assertionResponse(t *testing.T, rpID, origin, challenge string) []byte {
	t.Helper()
	a.signCount++
	clientJSON, err := json.Marshal(map[string]any{
		"type":        "webauthn.get",
		"challenge":   challenge,
		"origin":      origin,
		"crossOrigin": false,
	})
	if err != nil {
		t.Fatal(err)
	}
	ad := a.authData(rpID, testFlagUP|testFlagUV, a.signCount)
	clientHash := sha256.Sum256(clientJSON)
	signed := append(append([]byte{}, ad...), clientHash[:]...)
	digest := sha256.Sum256(signed)
	sig, err := ecdsa.SignASN1(rand.Reader, a.priv, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	resp, err := json.Marshal(map[string]any{
		"id":    b64url(a.credID),
		"rawId": b64url(a.credID),
		"type":  "public-key",
		"response": map[string]any{
			"clientDataJSON":    b64url(clientJSON),
			"authenticatorData": b64url(ad),
			"signature":         b64url(sig),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

// testRegistrationGrants はテスト用の登録グラント。本番の発行経路は未定なので、
// 発行できる実装はテストにだけ置く。
type testRegistrationGrants struct {
	mu     sync.Mutex
	tokens map[string]bool
}

func newTestRegistrationGrants() *testRegistrationGrants {
	return &testRegistrationGrants{tokens: map[string]bool{}}
}

func (g *testRegistrationGrants) IssueRegistrationGrant() (string, error) {
	tok, err := newSecret()
	if err != nil {
		return "", err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tokens[tok] = true
	return tok, nil
}

func (g *testRegistrationGrants) RedeemRegistrationGrant(tok string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.tokens[tok] {
		return errors.New("登録グラントが無効")
	}
	delete(g.tokens, tok)
	return nil
}
