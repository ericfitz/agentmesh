package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/ericfitz/agentmesh/internal/bus"
	"github.com/ericfitz/agentmesh/internal/client"
	"github.com/ericfitz/agentmesh/internal/profile"
)

type opSigningKeyOut struct {
	Thumbprint       string `json:"thumbprint"`
	Serial           string `json:"serial"`
	IssuerThumbprint string `json:"issuer_thumbprint"`
	NotBefore        int64  `json:"not_before"`
	NotAfter         int64  `json:"not_after"`
	State            string `json:"state"`
}

type opSigningKeyListOut struct {
	Keys        []opSigningKeyOut `json:"keys"`
	TrustNumber int64             `json:"trust_number"`
}

type opRevokedLeafOut struct {
	Thumbprint    string `json:"thumbprint"`
	HumanMessages int64  `json:"human_messages"`
}

type opSigningKeyRotationOut struct {
	Current     opSigningKeyOut    `json:"current"`
	Revoked     []opRevokedLeafOut `json:"revoked"`
	TrustNumber int64              `json:"trust_number"`
}

func opSigningKey(k bus.SigningKey) opSigningKeyOut {
	return opSigningKeyOut{Thumbprint: k.Thumbprint, Serial: k.Serial, IssuerThumbprint: k.IssuerThumbprint,
		NotBefore: k.NotBefore, NotAfter: k.NotAfter, State: k.State}
}

// RunSigningKeys implements `agentmesh signing-keys list|rotate`
// (administrator only), the client form of the server's signing leaves; rotate
// always revokes every other unexpired leaf and, on a server profile, signs in
// as a human (the profile's oidc; -identity is refused). Where the server has
// no signing keys (a local profile) every action is unavailable (not
// retryable).
func RunSigningKeys(ctx context.Context, args []string, environ []string, stdin io.Reader, stdout, stderr io.Writer) int {
	return opDispatch(ctx, "signing-keys", map[string]opRunFunc{
		"list":   runSigningKeysList,
		"rotate": runSigningKeysRotate,
	}, args, environ, stdin, stdout, stderr)
}

func runSigningKeysList(ctx context.Context, args []string, environ []string, _ io.Reader, stdout, stderr io.Writer) int {
	c := newOpCmd("signing-keys list", stderr)
	if _, code, ok := c.parse(args, 0, 0); !ok {
		return code
	}
	conn, code := c.connect(ctx, environ)
	if conn == nil {
		return code
	}
	defer func() { _ = conn.Close() }()
	l, err := conn.Bus.ListSigningKeys(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	out := opSigningKeyListOut{Keys: make([]opSigningKeyOut, 0, len(l.Keys)), TrustNumber: l.TrustNumber}
	for _, k := range l.Keys {
		out.Keys = append(out.Keys, opSigningKey(k))
	}
	return opPrint(stdout, stderr, out)
}

func runSigningKeysRotate(ctx context.Context, args []string, environ []string, _ io.Reader, stdout, stderr io.Writer) int {
	c := newOpCmd("signing-keys rotate", stderr)
	idem := c.fs.String("key", "", "idempotency key: a retry with the same key returns the first result")
	c.note = "On a server profile the rotation signs in as a human through the profile's oidc setting (a cached session, else the browser); -identity is refused."
	if _, code, ok := c.parse(args, 0, 0); !ok {
		return code
	}
	// Decision 28: on a server profile a forced renewal signs in as a human
	// (the cached session, else the browser), as the TUI does. A local profile
	// is unchanged: it answers unavailable and signs in nowhere.
	c.o.Environ = environ
	sel, err := client.SelectProfile(c.o)
	if err != nil {
		fail(stderr, err)
		return 2
	}
	if sel.Profile.Mode == profile.ModeServer {
		if c.o.Identity != "" {
			return c.usageErr("-identity does not apply: a forced renewal signs in as a human")
		}
		if sel.Profile.OIDC == nil {
			return c.usageErr("profile %q has no oidc setting: a forced renewal signs in as a human through the corporate provider", sel.Profile.Name)
		}
		c.o.HumanSignIn = true
		c.o.HumanIdentity = true
		c.o.HumanOpenBrowser = testOpenBrowser
		c.o.HumanAnnounce = func(u string) { _, _ = fmt.Fprintf(stderr, "agentmesh signing-keys rotate: sign in at %s\n", u) }
	}
	conn, code := c.connect(ctx, environ)
	if conn == nil {
		return code
	}
	defer func() { _ = conn.Close() }()
	res, err := conn.Bus.RotateSigningKey(ctx, bus.RotateSigningKeyInput{IdempotencyKey: *idem})
	if err != nil {
		return fail(stderr, err)
	}
	out := opSigningKeyRotationOut{Current: opSigningKey(res.Current), Revoked: make([]opRevokedLeafOut, 0, len(res.Revoked)), TrustNumber: res.TrustNumber}
	for _, r := range res.Revoked {
		out.Revoked = append(out.Revoked, opRevokedLeafOut{Thumbprint: r.Thumbprint, HumanMessages: r.HumanMessages})
	}
	return opPrint(stdout, stderr, out)
}
