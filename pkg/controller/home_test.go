package controller

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Azure/fiberd/pkg/core"
	"github.com/Azure/fiberd/pkg/grant"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
	"github.com/Azure/fiberd-k8s-controller/pkg/homesecret"
	"github.com/Azure/fiberd-k8s-controller/pkg/workload/deployment"
)

const (
	homeNodeID     = "shared-home-a"
	homeNamespace  = "platform-system"
	homeSecretName = "shared-home-a-grants"
)

// hosted puts cg on the home homeNodeID.
func hosted(cg *v1alpha1.CapacityGrant) {
	cg.Spec.Runtime = v1alpha1.RuntimeGvisor
	cg.Spec.PodTemplate = corev1.PodTemplateSpec{}
	cg.Spec.Home = &v1alpha1.HomeSpec{
		NodeID:       homeNodeID,
		GrantsSecret: v1alpha1.HomeSecretReference{Namespace: homeNamespace, Name: homeSecretName},
		PodSelector:  map[string]string{"app": homeNodeID},
		ServerName:   "shared-home-a.platform-system.svc",
	}
}

// homeSecret is the home's grants Secret, opted in to allowed, beside
// another CapacityGrant's grant.
func homeSecret(allowed string) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:   homeNamespace,
			Name:        homeSecretName,
			Labels:      map[string]string{v1alpha1.LabelSharedHome: v1alpha1.LabelSharedHomeValue},
			Annotations: map[string]string{v1alpha1.AnnotationAllowedNamespaces: allowed, v1alpha1.AnnotationHomeNodeID: homeNodeID},
		},
		Data: map[string][]byte{"other.jwt": []byte("other")},
	}
}

// homeEnv is a testEnv whose reconciler serves homes over the real
// Deployment workload, so a Deployment it creates is seen.
func homeEnv(t *testing.T, objs ...client.Object) *testEnv {
	t.Helper()
	env := newTestEnv(t, objs, failures{})
	ring, err := grant.NewKeyRing(jose.EdDSA)
	if err != nil {
		t.Fatal(err)
	}
	env.r.Workload = deployment.New(env.r.Client, env.r.Client)
	env.r.Home = &HomeGrants{
		Issuer: &grant.Issuer{Ring: ring, URL: testOptions.IssuerURL, Now: env.clock.Now},
		Store:  &homesecret.Store{Reader: env.r.Client, Writer: env.r.Client},
		Live:   env.r.Client,
	}
	return env
}

// heldGrant returns the verified grant the Secret holds for testGrant's UID,
// and whether it holds one.
func (e *testEnv) heldGrant(t *testing.T) (core.Grant, bool) {
	t.Helper()
	s := &corev1.Secret{}
	if err := e.base.Get(t.Context(), client.ObjectKey{Namespace: homeNamespace, Name: homeSecretName}, s); err != nil {
		t.Fatal(err)
	}
	if string(s.Data["other.jwt"]) != "other" {
		t.Errorf("another grant's key was changed to %q", s.Data["other.jwt"])
	}
	token, ok := s.Data[homesecret.Key(testGrant())]
	if !ok {
		return core.Grant{}, false
	}
	set := e.r.Home.Issuer.JWKS()
	g, err := grant.Verify(string(token), &set.Keys[0], grant.VerifyOptions{Audience: homeNodeID, Issuer: testOptions.IssuerURL})
	if err != nil {
		t.Fatalf("verify the stored grant: %v", err)
	}
	return g, true
}

func (e *testEnv) wantReady(t *testing.T, status metav1.ConditionStatus, reason string) {
	t.Helper()
	c := meta.FindStatusCondition(e.stored(t).Status.Conditions, v1alpha1.ConditionReady)
	if c == nil || c.Status != status || c.Reason != reason {
		t.Errorf("Ready = %+v, want %s %s", c, status, reason)
	}
}

func TestReconcileHomeWritesTheGrant(t *testing.T) {
	env := homeEnv(t, testGrant(hosted), homeSecret("team-b,"+testNamespace))
	res, err := env.reconcile(later)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	g, ok := env.heldGrant(t)
	if !ok {
		t.Fatal("no grant was written")
	}
	if g.UID != string(testGrant().UID) || g.Audience != homeNodeID || g.Tenant != testNamespace || g.CallerThumbprint != testGrant().Spec.CallerThumbprint {
		t.Errorf("grant uid %q audience %q tenant %q caller %q", g.UID, g.Audience, g.Tenant, g.CallerThumbprint)
	}
	if res.RequeueAfter != testOptions.Lease/2 {
		t.Errorf("RequeueAfter = %s, want half the lease %s", res.RequeueAfter, testOptions.Lease/2)
	}
	cg := env.stored(t)
	if len(cg.Finalizers) != 1 || cg.Finalizers[0] != v1alpha1.Finalizer {
		t.Errorf("finalizers = %q, want %q", cg.Finalizers, v1alpha1.Finalizer)
	}
	env.wantReady(t, metav1.ConditionTrue, v1alpha1.ReasonHomeGrantWritten)

	var ds appsv1.DeploymentList
	var svcs corev1.ServiceList
	if err := env.base.List(t.Context(), &ds); err != nil {
		t.Fatal(err)
	}
	if err := env.base.List(t.Context(), &svcs); err != nil {
		t.Fatal(err)
	}
	if len(ds.Items) != 0 || len(svcs.Items) != 0 {
		t.Errorf("%d Deployments and %d Services, want none", len(ds.Items), len(svcs.Items))
	}
}

func TestReconcileHomeRenewsAtHalfLease(t *testing.T) {
	env := homeEnv(t, testGrant(hosted), homeSecret("*"))
	if _, err := env.reconcile(later); err != nil {
		t.Fatal(err)
	}
	first, _ := env.heldGrant(t)

	// A tenant takes the finalizer off, and the next pass puts it back.
	cg := env.stored(t)
	cg.Finalizers = nil
	if err := env.base.Update(t.Context(), cg); err != nil {
		t.Fatal(err)
	}
	res, err := env.reconcile(later.Add(2 * time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if kept, _ := env.heldGrant(t); !kept.LeaseExpiry.Equal(first.LeaseExpiry) {
		t.Errorf("a grant with most of its lease left was renewed to %s", kept.LeaseExpiry)
	}
	if f := env.stored(t).Finalizers; len(f) != 1 {
		t.Errorf("finalizers = %q after a pass that wrote no grant, want one", f)
	}
	if want := testOptions.Lease/2 - 2*time.Minute; res.RequeueAfter != want {
		t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, want)
	}

	half := later.Add(testOptions.Lease / 2)
	if _, err := env.reconcile(half); err != nil {
		t.Fatal(err)
	}
	if renewed, _ := env.heldGrant(t); !renewed.LeaseExpiry.Equal(half.Add(testOptions.Lease)) {
		t.Errorf("at half lease the grant expires %s, want %s", renewed.LeaseExpiry, half.Add(testOptions.Lease))
	}
}

func TestReconcileHomeBlocked(t *testing.T) {
	cases := []struct {
		name        string
		secret      *corev1.Secret
		mod         func(*v1alpha1.CapacityGrant)
		wantReason  string
		wantMessage string
		wantRequeue time.Duration
		wantEvent   bool
	}{
		{
			name:        "the namespace is not allowed",
			secret:      homeSecret("team-b"),
			wantReason:  v1alpha1.ReasonHomeNotAllowed,
			wantMessage: "does not name namespace team-a",
			wantRequeue: blockedRequeue,
			wantEvent:   true,
		},
		{
			name: "the Secret lacks the label",
			secret: func() *corev1.Secret {
				s := homeSecret("*")
				s.Labels = nil
				return s
			}(),
			wantReason:  v1alpha1.ReasonHomeNotAllowed,
			wantMessage: "lacks the label fiberd.io/shared-home",
			wantRequeue: blockedRequeue,
			wantEvent:   true,
		},
		{
			name:        "the Secret belongs to another home",
			secret:      homeSecret("*"),
			mod:         func(cg *v1alpha1.CapacityGrant) { cg.Spec.Home.NodeID = "shared-home-b" },
			wantReason:  v1alpha1.ReasonHomeNotAllowed,
			wantMessage: "fiberd.io/node-id",
			wantRequeue: blockedRequeue,
			wantEvent:   true,
		},
		{
			name:        "the spec maps to no grant",
			secret:      homeSecret("*"),
			mod:         func(cg *v1alpha1.CapacityGrant) { cg.Spec.CallerThumbprint = "" },
			wantReason:  v1alpha1.ReasonInvalidSpec,
			wantMessage: "callerThumbprint",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mods := []func(*v1alpha1.CapacityGrant){hosted}
			if tc.mod != nil {
				mods = append(mods, tc.mod)
			}
			env := homeEnv(t, testGrant(mods...), tc.secret)
			res, err := env.reconcile(later)
			if err != nil {
				t.Fatalf("reconcile: %v", err)
			}
			if _, ok := env.heldGrant(t); ok {
				t.Error("a grant was written")
			}
			env.wantReady(t, metav1.ConditionFalse, tc.wantReason)
			checkReadyMessage(t, env.stored(t), tc.wantMessage)
			if f := env.stored(t).Finalizers; len(f) != 0 {
				t.Errorf("finalizers = %q, want none, nothing was written", f)
			}
			if res.RequeueAfter != tc.wantRequeue {
				t.Errorf("RequeueAfter = %s, want %s", res.RequeueAfter, tc.wantRequeue)
			}
			if got := env.events(); (len(got) == 1) != tc.wantEvent {
				t.Errorf("events = %q, want one: %v", got, tc.wantEvent)
			}
		})
	}
}

func TestReconcileHomeSecretMissing(t *testing.T) {
	env := homeEnv(t, testGrant(hosted))
	if _, err := env.reconcile(later); err != nil {
		t.Fatal(err)
	}
	env.wantReady(t, metav1.ConditionFalse, v1alpha1.ReasonHomeNotFound)
}

func TestHomeBlockage(t *testing.T) {
	blk, err := homeBlockage(testGrant(hosted), forbiddenFor("Secret"))
	if err != nil || blk == nil || blk.reason != v1alpha1.ReasonForbidden || !strings.Contains(blk.message, "ClusterRole fiberd-k8s-controller-home in namespace platform-system") {
		t.Errorf("homeBlockage = %+v, %v", blk, err)
	}
	invalid := apierrors.NewInvalid(schema.GroupKind{Kind: "Secret"}, homeSecretName, nil)
	if blk, err := homeBlockage(testGrant(hosted), invalid); err != nil || blk == nil || blk.reason != v1alpha1.ReasonHomeNotWritable {
		t.Errorf("homeBlockage of an Invalid write = %+v, %v", blk, err)
	}
	if _, err := homeBlockage(testGrant(hosted), errBoom); !errors.Is(err, errBoom) {
		t.Errorf("homeBlockage hides an error: %v", err)
	}
}

func TestReconcileHomeDeletion(t *testing.T) {
	env := homeEnv(t, testGrant(hosted), homeSecret("*"))
	if _, err := env.reconcile(later); err != nil {
		t.Fatal(err)
	}
	if _, ok := env.heldGrant(t); !ok {
		t.Fatal("no grant was written")
	}
	if err := env.base.Delete(t.Context(), env.stored(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.reconcile(later.Add(time.Minute)); err != nil {
		t.Fatalf("reconcile the deletion: %v", err)
	}
	if _, ok := env.heldGrant(t); ok {
		t.Error("the grant outlives its CapacityGrant")
	}
	err := env.base.Get(t.Context(), testKey, &v1alpha1.CapacityGrant{})
	if !apierrors.IsNotFound(err) {
		t.Errorf("get the CapacityGrant = %v, want it gone", err)
	}
}

// TestReconcileHomeDeletionForbidden takes the controller's right to the
// Secret away before the deletion. The CapacityGrant waits for its grant to
// lapse and then goes.
func TestReconcileHomeDeletionForbidden(t *testing.T) {
	env := homeEnv(t, testGrant(hosted), homeSecret("*"))
	if _, err := env.reconcile(later); err != nil {
		t.Fatal(err)
	}
	if err := env.base.Delete(t.Context(), env.stored(t)); err != nil {
		t.Fatal(err)
	}
	env.r.Home.Store.Reader = interceptor.NewClient(env.base.(client.WithWatch), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return forbiddenFor("Secret")
		},
	})
	deleted := env.stored(t).DeletionTimestamp.Time
	if _, err := env.reconcile(deleted.Add(testOptions.Lease - time.Second)); !apierrors.IsForbidden(err) {
		t.Fatalf("within the lease: %v, want Forbidden", err)
	}
	if _, err := env.reconcile(deleted.Add(testOptions.Lease)); err != nil {
		t.Fatalf("after the lease: %v", err)
	}
	if err := env.base.Get(t.Context(), testKey, &v1alpha1.CapacityGrant{}); !apierrors.IsNotFound(err) {
		t.Errorf("get the CapacityGrant = %v, want it gone", err)
	}
}

func TestReconcileWithoutHomeAddsNoFinalizer(t *testing.T) {
	env := homeEnv(t, testGrant())
	if _, err := env.reconcile(later); err != nil {
		t.Fatal(err)
	}
	if f := env.stored(t).Finalizers; len(f) != 0 {
		t.Errorf("finalizers = %q, want none", f)
	}
	var ds appsv1.DeploymentList
	if err := env.base.List(t.Context(), &ds); err != nil {
		t.Fatal(err)
	}
	if len(ds.Items) != 1 {
		t.Errorf("%d Deployments, want 1", len(ds.Items))
	}
}
