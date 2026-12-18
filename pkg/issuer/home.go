package issuer

import (
	"errors"
	"time"

	"github.com/Azure/fiberd/pkg/core"
	"github.com/Azure/fiberd/pkg/grant"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
)

// ErrNoHome is a CapacityGrant without spec.home asked for a home grant.
var ErrNoHome = errors.New("issuer: the CapacityGrant has no spec.home")

// HomeIdentity names the grant of a CapacityGrant served by the home that
// spec.home names. The grant UID is the CapacityGrant UID, which no other
// grant on that home carries, and the audience is the home's node ID, the
// only audience the home admits. ok is false without spec.home.
func HomeIdentity(cg *v1alpha1.CapacityGrant) (PodIdentity, bool) {
	if cg == nil || cg.Spec.Home == nil {
		return PodIdentity{}, false
	}
	return PodIdentity{UID: string(cg.UID), Name: cg.Spec.Home.NodeID}, true
}

// HomeToken is the grant of a CapacityGrant with spec.home, as the home's
// grants Secret should hold it.
type HomeToken struct {
	// Token is the signed grant.
	Token string
	// Expiry is the lease expiry of Token.
	Expiry time.Time
	// Minted reports whether Token is new. When it is false, Token is the
	// held token, which is still current.
	Minted bool
}

// MintHomeGrant returns the grant of cg for the home that spec.home names.
// It maps cg with GrantFromSpec, so the claims, the trust decision and the
// checks are those of a grant Pod's own grant, with HomeIdentity in place of
// a Pod. exception is what HoldsException said of cg. now and lease are as
// for GrantFromSpec.
//
// held is the token the grants Secret holds now, or empty. It is kept when
// iss can still verify it, its claims other than the lease are those cg maps
// to now, and more than half its lease is left. That mirrors a grant Pod,
// which renews at half lease, and it leaves the Secret alone on most passes.
// Anything else is minted again, with a fresh lease.
//
// An error from GrantFromSpec means the spec cannot be served. Any other
// error is a failure to sign.
func MintHomeGrant(iss *grant.Issuer, cg *v1alpha1.CapacityGrant, exception bool, now time.Time, lease time.Duration, held string) (HomeToken, error) {
	id, ok := HomeIdentity(cg)
	if !ok {
		return HomeToken{}, ErrNoHome
	}
	g, err := GrantFromSpec(cg, id, exception, now, lease)
	if err != nil {
		return HomeToken{}, &SpecError{Err: err}
	}
	if expiry, ok := current(iss, g, held, now, lease); ok {
		return HomeToken{Token: held, Expiry: expiry}, nil
	}
	token, err := iss.Mint(g)
	if err != nil {
		return HomeToken{}, err
	}
	return HomeToken{Token: token, Expiry: g.LeaseExpiry, Minted: true}, nil
}

// current reports whether held is a grant iss signed with a key it still
// publishes, whose claims other than the lease are want's, and which has
// more than half of lease left at now. It returns the lease expiry of held.
func current(iss *grant.Issuer, want core.Grant, held string, now time.Time, lease time.Duration) (time.Time, bool) {
	if held == "" {
		return time.Time{}, false
	}
	got, ok := verifyHeld(iss, want.Audience, held)
	if !ok || got.LeaseExpiry.Sub(now) <= lease/2 {
		return time.Time{}, false
	}
	expiry := got.LeaseExpiry
	got.LeaseExpiry = want.LeaseExpiry
	got.Issuer = want.Issuer
	got.Token = want.Token
	return expiry, got == want
}

// verifyHeld verifies held against the key set of iss for audience.
func verifyHeld(iss *grant.Issuer, audience, held string) (core.Grant, bool) {
	for _, key := range iss.JWKS().Keys {
		g, err := grant.Verify(held, &key, grant.VerifyOptions{Audience: audience, Issuer: iss.URL})
		if err == nil {
			return g, true
		}
	}
	return core.Grant{}, false
}

// SpecError is a CapacityGrant whose spec cannot be mapped to a grant.
type SpecError struct {
	Err error
}

func (e *SpecError) Error() string { return e.Err.Error() }

func (e *SpecError) Unwrap() error { return e.Err }
