package homesecret_test

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Azure/fiberd/pkg/core"
	"github.com/Azure/fiberd/pkg/grant"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
	"github.com/Azure/fiberd-k8s-controller/pkg/homesecret"
)

const (
	tenantNamespace = "team-a"
	homeNamespace   = "platform-system"
	secretName      = "shared-home-a-grants"
	nodeID          = "shared-home-a"
	grantUID        = "6b0f8e2a-1c3d-4e5f-9a8b-7c6d5e4f3a2b"
)

var now = time.Date(2026, time.October, 31, 12, 0, 0, 0, time.UTC)

func hostedGrant() *v1alpha1.CapacityGrant {
	return &v1alpha1.CapacityGrant{
		ObjectMeta: metav1.ObjectMeta{Namespace: tenantNamespace, Name: "web", UID: grantUID},
		Spec: v1alpha1.CapacityGrantSpec{Home: &v1alpha1.HomeSpec{
			NodeID:       nodeID,
			GrantsSecret: v1alpha1.HomeSecretReference{Namespace: homeNamespace, Name: secretName},
			PodSelector:  map[string]string{"app": nodeID},
			ServerName:   "shared-home-a.platform-system.svc",
		}},
	}
}

// grantsSecret is a Secret that opts in to allowed and holds data.
func grantsSecret(allowed string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   homeNamespace,
			Name:        secretName,
			Labels:      map[string]string{v1alpha1.LabelSharedHome: v1alpha1.LabelSharedHomeValue},
			Annotations: map[string]string{v1alpha1.AnnotationAllowedNamespaces: allowed, v1alpha1.AnnotationHomeNodeID: nodeID},
		},
		Data: data,
	}
}

func TestKey(t *testing.T) {
	if got, want := homesecret.Key(hostedGrant()), grantUID+".jwt"; got != want {
		t.Errorf("Key = %q, want %q", got, want)
	}
}

func TestAllowed(t *testing.T) {
	cases := []struct {
		name   string
		edit   func(*corev1.Secret)
		wantOK bool
	}{
		{name: "the namespace is listed", edit: func(s *corev1.Secret) {}, wantOK: true},
		{name: "a star allows every namespace", edit: func(s *corev1.Secret) { s.Annotations[v1alpha1.AnnotationAllowedNamespaces] = "*" }, wantOK: true},
		{name: "blanks around entries are ignored", edit: func(s *corev1.Secret) { s.Annotations[v1alpha1.AnnotationAllowedNamespaces] = "team-b , team-a" }, wantOK: true},
		{name: "another namespace", edit: func(s *corev1.Secret) { s.Annotations[v1alpha1.AnnotationAllowedNamespaces] = "team-b" }},
		{name: "a prefix of the namespace", edit: func(s *corev1.Secret) { s.Annotations[v1alpha1.AnnotationAllowedNamespaces] = "team" }},
		{name: "no allowed namespaces", edit: func(s *corev1.Secret) { delete(s.Annotations, v1alpha1.AnnotationAllowedNamespaces) }},
		{name: "no shared-home label", edit: func(s *corev1.Secret) { s.Labels = nil }},
		{name: "a shared-home label that is not true", edit: func(s *corev1.Secret) { s.Labels[v1alpha1.LabelSharedHome] = "yes" }},
		{name: "another node ID", edit: func(s *corev1.Secret) { s.Annotations[v1alpha1.AnnotationHomeNodeID] = "shared-home-b" }},
		{name: "no node ID", edit: func(s *corev1.Secret) { delete(s.Annotations, v1alpha1.AnnotationHomeNodeID) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := grantsSecret("team-a", nil)
			tc.edit(s)
			err := homesecret.Allowed(s, hostedGrant())
			if tc.wantOK != (err == nil) {
				t.Fatalf("Allowed = %v, want allowed %v", err, tc.wantOK)
			}
			if err != nil && !errors.Is(err, homesecret.ErrNotAllowed) {
				t.Errorf("Allowed = %v, want ErrNotAllowed", err)
			}
		})
	}
}

// newStore is a Store over a fake client that holds objs.
func newStore(funcs interceptor.Funcs, objs ...client.Object) (*homesecret.Store, client.Client) {
	c := fake.NewClientBuilder().WithObjects(objs...).WithInterceptorFuncs(funcs).Build()
	return &homesecret.Store{Reader: c, Writer: c}, c
}

func secretData(t *testing.T, c client.Client) map[string][]byte {
	t.Helper()
	s := &corev1.Secret{}
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: homeNamespace, Name: secretName}, s); err != nil {
		t.Fatal(err)
	}
	return s.Data
}

func TestPutWritesBesideOtherGrants(t *testing.T) {
	other := map[string][]byte{"other.jwt": []byte("other-token")}
	store, c := newStore(interceptor.Funcs{}, grantsSecret("team-a", other))
	cg := hostedGrant()
	if err := store.Put(t.Context(), cg, "token-1", now); err != nil {
		t.Fatalf("Put: %v", err)
	}
	data := secretData(t, c)
	if string(data[homesecret.Key(cg)]) != "token-1" || string(data["other.jwt"]) != "other-token" {
		t.Fatalf("Secret data = %q, want the grant beside the other one", data)
	}
	got, err := store.Get(t.Context(), cg)
	if err != nil || got != "token-1" {
		t.Fatalf("Get = %q, %v, want token-1", got, err)
	}
}

func TestPutDropsLapsedGrants(t *testing.T) {
	ring, err := grant.NewKeyRing(jose.EdDSA)
	if err != nil {
		t.Fatal(err)
	}
	expiring := func(at time.Time) []byte {
		key, err := ring.Signing()
		if err != nil {
			t.Fatal(err)
		}
		token, err := grant.Sign(core.Grant{UID: "orphan", Issuer: "https://issuer.test", Audience: nodeID, LeaseExpiry: at}, key, now.Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return []byte(token)
	}
	store, c := newStore(interceptor.Funcs{}, grantsSecret("team-a", map[string][]byte{
		"lapsed.jwt":  expiring(now.Add(-time.Second)),
		"current.jwt": expiring(now.Add(time.Second)),
		"garbage.jwt": []byte("not a token"),
		"lapsed.txt":  expiring(now.Add(-time.Second)),
	}))
	cg := hostedGrant()
	if err := store.Put(t.Context(), cg, "token-1", now); err != nil {
		t.Fatal(err)
	}
	got := slices.Sorted(maps.Keys(secretData(t, c)))
	want := []string{homesecret.Key(cg), "current.jwt", "garbage.jwt", "lapsed.txt"}
	if !slices.Equal(got, want) {
		t.Errorf("keys = %q, want %q", got, want)
	}
}

func TestPutRetriesOnConflict(t *testing.T) {
	conflicts := 2
	funcs := interceptor.Funcs{Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if conflicts > 0 {
			conflicts--
			// Another reconcile wrote the Secret in between.
			s := &corev1.Secret{}
			if err := c.Get(ctx, client.ObjectKeyFromObject(obj), s); err != nil {
				return err
			}
			if s.Data == nil {
				s.Data = map[string][]byte{}
			}
			s.Data["other.jwt"] = []byte("other-token")
			if err := c.Update(ctx, s); err != nil {
				return err
			}
			return apierrors.NewConflict(schema.GroupResource{Resource: "secrets"}, obj.GetName(), errors.New("modified"))
		}
		return c.Update(ctx, obj, opts...)
	}}
	store, c := newStore(funcs, grantsSecret("team-a", map[string][]byte{}))
	cg := hostedGrant()
	if err := store.Put(t.Context(), cg, "token-1", now); err != nil {
		t.Fatalf("Put: %v", err)
	}
	data := secretData(t, c)
	if string(data[homesecret.Key(cg)]) != "token-1" || string(data["other.jwt"]) != "other-token" {
		t.Fatalf("Secret data = %q, want both grants", data)
	}
}

func TestPutRefusesASecretThatDoesNotOptIn(t *testing.T) {
	store, c := newStore(interceptor.Funcs{}, grantsSecret("team-b", nil))
	cg := hostedGrant()
	if err := store.Put(t.Context(), cg, "token-1", now); !errors.Is(err, homesecret.ErrNotAllowed) {
		t.Fatalf("Put = %v, want ErrNotAllowed", err)
	}
	if _, err := store.Get(t.Context(), cg); !errors.Is(err, homesecret.ErrNotAllowed) {
		t.Fatalf("Get = %v, want ErrNotAllowed", err)
	}
	if data := secretData(t, c); len(data) != 0 {
		t.Fatalf("Secret data = %q, want nothing written", data)
	}
}

func TestMissingSecret(t *testing.T) {
	store, _ := newStore(interceptor.Funcs{})
	cg := hostedGrant()
	if err := store.Put(t.Context(), cg, "token-1", now); !errors.Is(err, homesecret.ErrNotFound) {
		t.Errorf("Put = %v, want ErrNotFound", err)
	}
	if _, err := store.Get(t.Context(), cg); !errors.Is(err, homesecret.ErrNotFound) {
		t.Errorf("Get = %v, want ErrNotFound", err)
	}
	if err := store.Remove(t.Context(), cg); err != nil {
		t.Errorf("Remove = %v, want nil", err)
	}
}

func TestRemove(t *testing.T) {
	cg := hostedGrant()
	// The opt-in was withdrawn after the grant was written, and the grant
	// still goes.
	store, c := newStore(interceptor.Funcs{}, grantsSecret("team-b", map[string][]byte{
		homesecret.Key(cg): []byte("token-1"),
		"other.jwt":        []byte("other-token"),
	}))
	if err := store.Remove(t.Context(), cg); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	data := secretData(t, c)
	if _, ok := data[homesecret.Key(cg)]; ok || string(data["other.jwt"]) != "other-token" {
		t.Fatalf("Secret data = %q, want only the other grant", data)
	}
	if err := store.Remove(t.Context(), cg); err != nil {
		t.Fatalf("a second Remove: %v", err)
	}
}

func TestForbiddenIsReturned(t *testing.T) {
	forbidden := apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, secretName, errors.New("no RoleBinding"))
	store, _ := newStore(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return forbidden
	}})
	if _, err := store.Get(t.Context(), hostedGrant()); !apierrors.IsForbidden(err) {
		t.Fatalf("Get = %v, want Forbidden in the chain", err)
	}
}
