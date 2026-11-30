package token

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

func TestMintEmail(t *testing.T) {
	i := newIssuer(t)
	ctx := context.Background()
	if _, _, err := i.Mint(ctx, MintInput{Identity: "dana@example.com", Kind: KindHuman}); err == nil {
		t.Error("a human mint without an email succeeded")
	}
	if _, _, err := i.Mint(ctx, MintInput{Identity: "pat", Kind: KindAgent, Email: "pat@example.com"}); err == nil {
		t.Error("an agent mint with an email succeeded")
	}
	raw, _, err := i.Mint(ctx, MintInput{Identity: "dana@example.com", Kind: KindHuman, Email: "dana@example.com"})
	if err != nil {
		t.Fatal(err)
	}
	_, c := decodeJWT(t, raw)
	if c[EmailClaim] != "dana@example.com" {
		t.Errorf("payload %s = %v", EmailClaim, c[EmailClaim])
	}
	araw, _, err := i.Mint(ctx, MintInput{Identity: "pat", Kind: KindAgent})
	if err != nil {
		t.Fatal(err)
	}
	if _, ac := decodeJWT(t, araw); ac[EmailClaim] != nil {
		t.Errorf("agent payload has %s", EmailClaim)
	}
}

func TestVerifyClaims(t *testing.T) {
	i := newIssuer(t)
	ctx := context.Background()
	raw, _, _ := i.Mint(ctx, MintInput{Identity: "dana@example.com", Kind: KindHuman, Email: "dana@example.com"})
	got, err := i.Verify(ctx, raw, t0)
	if want := (Claims{"dana@example.com", "human", "dana@example.com"}); err != nil || got != want {
		t.Errorf("human: %+v, %v", got, err)
	}
	raw, _, _ = i.Mint(ctx, MintInput{Identity: "pat", Kind: KindAgent})
	got, err = i.Verify(ctx, raw, t0)
	if want := (Claims{"pat", "agent", ""}); err != nil || got != want {
		t.Errorf("agent: %+v, %v", got, err)
	}
}

// leafSigned signs claims with the test leaf, typ at+jwt unless typ is set.
func leafSigned(t *testing.T, i *Issuer, c certKey, typ string, extra map[string]any) string {
	t.Helper()
	if typ == "" {
		typ = "at+jwt"
	}
	s, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.EdDSA, Key: c.signer},
		(&jose.SignerOptions{}).WithType(jose.ContentType(typ)).WithHeader("kid", i.KID()))
	if err != nil {
		t.Fatal(err)
	}
	base := jwt.Claims{
		Issuer: issURL, Subject: "dana@example.com", Audience: jwt.Audience{issURL}, ID: "j",
		IssuedAt: jwt.NewNumericDate(t0), Expiry: jwt.NewNumericDate(t0.Add(3600e9)),
	}
	raw, err := jwt.Signed(s).Claims(base).Claims(extra).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestVerifyRefusesHumanWithoutEmail(t *testing.T) {
	c := longCertKey(t)
	i := newIssuerWith(t, c)
	_, err := i.Verify(context.Background(), leafSigned(t, i, c, "", map[string]any{KindClaim: KindHuman}), t0)
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("human without email: %v", err)
	}
}

func TestVerifyRefusesUnknownKind(t *testing.T) {
	c := longCertKey(t)
	i := newIssuerWith(t, c)
	for name, extra := range map[string]map[string]any{
		"robot":   {KindClaim: "robot"},
		"no kind": {"client_id": "x"},
	} {
		if _, err := i.Verify(context.Background(), leafSigned(t, i, c, "", extra), t0); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestVerifyRefusesMessageType(t *testing.T) {
	c := longCertKey(t)
	i := newIssuerWith(t, c)
	_, err := i.Verify(context.Background(), leafSigned(t, i, c, "agentmesh-msg+jws", map[string]any{KindClaim: KindAgent}), t0)
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "typ must be at+jwt") {
		t.Errorf("message type: %v", err)
	}
}
