package issuer_test

import (
	"errors"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"

	"github.com/Azure/fiberd/pkg/core"
	"github.com/Azure/fiberd/pkg/grant"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
	"github.com/Azure/fiberd-k8s-controller/pkg/issuer"
)

const (
	testGrantUID = "6b0f8e2a-1c3d-4e5f-9a8b-7c6d5e4f3a2b"
	testNodeID   = "shared-home-a"
)

// hostedGrant is validGrant served by the home testNodeID.
func hostedGrant() *v1alpha1.CapacityGrant {
	cg := validGrant()
	cg.UID = testGrantUID
	cg.Spec.Home = &v1alpha1.HomeSpec{
		NodeID:       testNodeID,
		GrantsSecret: v1alpha1.HomeSecretReference{Namespace: "platform-system", Name: "shared-home-a-grants"},
		PodSelector:  map[string]string{"app": testNodeID},
		ServerName:   "shared-home-a.platform-system.svc",
	}
	return cg
}

// newTestIssuer is an issuer with one fresh EdDSA key whose clock is *now.
func newTestIssuer(t *testing.T, now *time.Time) *grant.Issuer {
	t.Helper()
	ring, err := grant.NewKeyRing(jose.EdDSA)
	if err != nil {
		t.Fatalf("NewKeyRing: %v", err)
	}
	return &grant.Issuer{Ring: ring, URL: testIssuerURL, Now: func() time.Time { return *now }}
}

// verifyHome verifies token as the home testNodeID would.
func verifyHome(t *testing.T, iss *grant.Issuer, token string) core.Grant {
	t.Helper()
	set := iss.JWKS()
	g, err := grant.Verify(token, &set.Keys[0], grant.VerifyOptions{Audience: testNodeID, Issuer: testIssuerURL})
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	return g
}

func TestMintHomeGrantClaims(t *testing.T) {
	now := testNow
	iss := newTestIssuer(t, &now)
	got, err := issuer.MintHomeGrant(iss, hostedGrant(), false, now, time.Hour, "")
	if err != nil {
		t.Fatalf("MintHomeGrant: %v", err)
	}
	if !got.Minted || got.Expiry != now.Add(time.Hour) {
		t.Fatalf("MintHomeGrant = minted %v expiry %s, want a new grant expiring %s", got.Minted, got.Expiry, now.Add(time.Hour))
	}
	g := verifyHome(t, iss, got.Token)
	if g.UID != testGrantUID || g.Audience != testNodeID || g.Tenant != testNamespace {
		t.Errorf("grant uid %q audience %q tenant %q, want %q %q %q", g.UID, g.Audience, g.Tenant, testGrantUID, testNodeID, testNamespace)
	}
	if g.CallerThumbprint != testThumbprint || g.FiberMax != 8 || g.TemplateDigest != testDigest {
		t.Errorf("grant caller %q max %d digest %q, want the spec's", g.CallerThumbprint, g.FiberMax, g.TemplateDigest)
	}
	if !g.Policy.Isolation.Untrusted() {
		t.Errorf("a gvisor grant signed %s, want UNTRUSTED", g.Policy.Isolation)
	}
}

func TestMintHomeGrantKeepsACurrentToken(t *testing.T) {
	start := testNow
	now := start
	iss := newTestIssuer(t, &now)
	cg := hostedGrant()
	first, err := issuer.MintHomeGrant(iss, cg, false, now, time.Hour, "")
	if err != nil {
		t.Fatalf("MintHomeGrant: %v", err)
	}

	cases := []struct {
		name       string
		at         time.Time
		mutate     func(*v1alpha1.CapacityGrant)
		exception  bool
		held       string
		wantMinted bool
	}{
		{name: "nothing held", at: start, held: "", wantMinted: true},
		{name: "a fresh token is kept", at: start.Add(10 * time.Minute), held: first.Token},
		{name: "a token at half its lease is minted again", at: start.Add(30 * time.Minute), held: first.Token, wantMinted: true},
		{name: "an expired token is minted again", at: start.Add(2 * time.Hour), held: first.Token, wantMinted: true},
		{name: "garbage is minted again", at: start, held: "not-a-token", wantMinted: true},
		{
			name:       "a new caller is minted again",
			at:         start,
			mutate:     func(cg *v1alpha1.CapacityGrant) { cg.Spec.CallerThumbprint = "R" + testThumbprint[1:] },
			held:       first.Token,
			wantMinted: true,
		},
		{
			name:       "a trust change is minted again",
			at:         start,
			mutate:     func(cg *v1alpha1.CapacityGrant) { cg.Spec.Runtime = v1alpha1.RuntimeProc },
			exception:  true,
			held:       first.Token,
			wantMinted: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now = tc.at
			c := cg.DeepCopy()
			if tc.mutate != nil {
				tc.mutate(c)
			}
			got, err := issuer.MintHomeGrant(iss, c, tc.exception, tc.at, time.Hour, tc.held)
			if err != nil {
				t.Fatalf("MintHomeGrant: %v", err)
			}
			if got.Minted != tc.wantMinted {
				t.Fatalf("Minted = %v, want %v", got.Minted, tc.wantMinted)
			}
			if !got.Minted {
				if got.Token != tc.held || got.Expiry != first.Expiry {
					t.Errorf("kept token %v expiry %s, want the held token expiring %s", got.Token == tc.held, got.Expiry, first.Expiry)
				}
				return
			}
			if got.Expiry != tc.at.Add(time.Hour) {
				t.Errorf("expiry %s, want %s", got.Expiry, tc.at.Add(time.Hour))
			}
			verifyHome(t, iss, got.Token)
		})
	}
}

func TestMintHomeGrantOfAnotherIssuer(t *testing.T) {
	now := testNow
	other := newTestIssuer(t, &now)
	held, err := issuer.MintHomeGrant(other, hostedGrant(), false, now, time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	iss := newTestIssuer(t, &now)
	got, err := issuer.MintHomeGrant(iss, hostedGrant(), false, now, time.Hour, held.Token)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Minted {
		t.Fatal("a token signed by a key the issuer does not publish was kept")
	}
}

func TestMintHomeGrantRefusals(t *testing.T) {
	now := testNow
	iss := newTestIssuer(t, &now)
	if _, err := issuer.MintHomeGrant(iss, validGrant(), false, now, time.Hour, ""); !errors.Is(err, issuer.ErrNoHome) {
		t.Errorf("no home: error %v, want ErrNoHome", err)
	}
	cg := hostedGrant()
	cg.Spec.Fibers.Max = 0
	var specErr *issuer.SpecError
	if _, err := issuer.MintHomeGrant(iss, cg, false, now, time.Hour, ""); !errors.As(err, &specErr) {
		t.Errorf("bad spec: error %v, want a SpecError", err)
	}
}
