// Package homesecret writes the grants of CapacityGrants with spec.home into
// the grants Secret of the home that serves them.
//
// A home that the cluster operator runs mounts one Secret as its grants
// directory, and fiberd admits every *.jwt file there whose audience is its
// node ID. Several CapacityGrants, possibly of several namespaces, share that
// Secret, each under the key <CapacityGrant UID>.jwt. The controller writes
// only into a Secret that opts in, as Allowed decides.
package homesecret

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Azure/fiberd/pkg/grant"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
)

// The controller reads and updates a grants Secret, and nothing else here.
// make manifests puts this rule on ClusterRole fiberd-k8s-controller-home,
// which no ClusterRoleBinding grants. An operator binds it with a
// RoleBinding in each namespace that holds a home, as config/home does, so
// the controller can touch Secrets only there.
//
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;update

// ErrNotAllowed is a grants Secret that does not opt in to a CapacityGrant.
var ErrNotAllowed = errors.New("the grants Secret does not opt in to the CapacityGrant")

// ErrNotFound is a grants Secret that does not exist.
var ErrNotFound = errors.New("the grants Secret does not exist")

// Key is the data key of cg's grant in its home's grants Secret.
func Key(cg *v1alpha1.CapacityGrant) string {
	return string(cg.UID) + v1alpha1.HomeGrantKeySuffix
}

// Allowed reports whether secret opts in to holding the grant of cg. It must
// carry the label fiberd.io/shared-home: "true", the annotation
// fiberd.io/node-id equal to cg's spec.home.nodeID, and the annotation
// fiberd.io/allowed-namespaces naming cg's namespace or holding *. The
// error wraps ErrNotAllowed and says which one is missing.
//
// The node ID binds the Secret to one home, so a grant for another home
// never lands in a directory whose home would ignore it.
func Allowed(secret *corev1.Secret, cg *v1alpha1.CapacityGrant) error {
	key := client.ObjectKeyFromObject(secret)
	switch {
	case cg.Spec.Home == nil:
		return fmt.Errorf("%w: the CapacityGrant has no spec.home", ErrNotAllowed)
	case secret.Labels[v1alpha1.LabelSharedHome] != v1alpha1.LabelSharedHomeValue:
		return fmt.Errorf("%w: Secret %s lacks the label %s: %q", ErrNotAllowed, key, v1alpha1.LabelSharedHome, v1alpha1.LabelSharedHomeValue)
	case secret.Annotations[v1alpha1.AnnotationHomeNodeID] != cg.Spec.Home.NodeID:
		return fmt.Errorf("%w: Secret %s does not carry the annotation %s: %q", ErrNotAllowed, key, v1alpha1.AnnotationHomeNodeID, cg.Spec.Home.NodeID)
	case !namespaceAllowed(secret.Annotations[v1alpha1.AnnotationAllowedNamespaces], cg.Namespace):
		return fmt.Errorf("%w: the annotation %s of Secret %s does not name namespace %s", ErrNotAllowed, v1alpha1.AnnotationAllowedNamespaces, key, cg.Namespace)
	}
	return nil
}

// namespaceAllowed reports whether list, comma-separated namespaces or *,
// names namespace. Blanks around each entry are ignored.
func namespaceAllowed(list, namespace string) bool {
	return slices.ContainsFunc(strings.Split(list, ","), func(entry string) bool {
		entry = strings.TrimSpace(entry)
		return entry == "*" || entry == namespace
	})
}

// Store reads and writes grants Secrets. Reader should read from the API
// server, since the controller caches no Secret, and a cached read would
// make every update conflict until the cache caught up.
type Store struct {
	Reader client.Reader
	Writer client.Writer
}

// Get returns the grants Secret cg names once Allowed passes, and the token
// it holds for cg, empty when it holds none. A Secret that does not exist
// wraps ErrNotFound. Any other read error is returned unchanged in the
// chain, so the caller can tell Forbidden from the rest.
func (s *Store) Get(ctx context.Context, cg *v1alpha1.CapacityGrant) (string, error) {
	secret, err := s.get(ctx, cg)
	if err != nil {
		return "", err
	}
	if err := Allowed(secret, cg); err != nil {
		return "", err
	}
	return string(secret.Data[Key(cg)]), nil
}

// Put writes token as cg's grant into its grants Secret. Allowed is checked
// again on the Secret it updates, so an opt-in withdrawn a moment ago stops
// the write. Several CapacityGrants write the same Secret, so a conflict
// reads the Secret again and retries.
//
// The write also drops every grant that lapsed before now. A tenant can take
// the finalizer off its CapacityGrant and delete it, which leaves its key
// here, and such keys would otherwise fill the Secret for everyone.
func (s *Store) Put(ctx context.Context, cg *v1alpha1.CapacityGrant, token string, now time.Time) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := s.get(ctx, cg)
		if err != nil {
			return err
		}
		if err := Allowed(secret, cg); err != nil {
			return err
		}
		key := Key(cg)
		if string(secret.Data[key]) == token {
			return nil
		}
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		maps.DeleteFunc(secret.Data, func(k string, v []byte) bool { return lapsed(k, v, now) })
		secret.Data[key] = []byte(token)
		return s.Writer.Update(ctx, secret)
	})
}

// lapsed reports whether key holds a grant that expired before now. What is
// not a grant is never lapsed, so nothing else in the Secret is touched.
func lapsed(key string, token []byte, now time.Time) bool {
	if !strings.HasSuffix(key, v1alpha1.HomeGrantKeySuffix) {
		return false
	}
	expiry, err := grant.PeekExpiry(string(token))
	return err == nil && !expiry.IsZero() && expiry.Before(now)
}

// Remove deletes cg's grant from its grants Secret. A Secret that is gone,
// or that holds no grant for cg, needs nothing. It removes only cg's own key,
// whatever the Secret's opt-in says now, since a withdrawn opt-in must not
// keep a grant there.
func (s *Store) Remove(ctx context.Context, cg *v1alpha1.CapacityGrant) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := s.get(ctx, cg)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		key := Key(cg)
		if _, ok := secret.Data[key]; !ok {
			return nil
		}
		delete(secret.Data, key)
		return s.Writer.Update(ctx, secret)
	})
}

// get reads the grants Secret cg names.
func (s *Store) get(ctx context.Context, cg *v1alpha1.CapacityGrant) (*corev1.Secret, error) {
	if cg.Spec.Home == nil {
		return nil, fmt.Errorf("%w: the CapacityGrant has no spec.home", ErrNotAllowed)
	}
	ref := cg.Spec.Home.GrantsSecret
	key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
	secret := &corev1.Secret{}
	switch err := s.Reader.Get(ctx, key, secret); {
	case apierrors.IsNotFound(err):
		return nil, fmt.Errorf("%w: Secret %s", ErrNotFound, key)
	case err != nil:
		return nil, fmt.Errorf("get Secret %s: %w", key, err)
	}
	return secret, nil
}
