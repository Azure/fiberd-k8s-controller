//go:build envtest

package envtest_test

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"sync"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
	"github.com/Azure/fiberd-k8s-controller/pkg/homesecret"
	"github.com/Azure/fiberd-k8s-controller/pkg/testutil"
)

const (
	homeNodeID     = "shared-home-a"
	homeSecretName = "shared-home-a-grants"
)

// plainNamespace creates a namespace the controller holds no RoleBinding in.
func plainNamespace(t *testing.T) string { return tenantNamespace(t, false) }

// homeNamespaceFor creates a namespace for a home and its grants Secret,
// which opts in to allowed. With bound, it holds config/home's RoleBinding.
func homeNamespaceFor(t *testing.T, bound bool, allowed string) string {
	t.Helper()
	ns := plainNamespace(t)
	if bound {
		objs, err := testutil.ReadObjects(filepath.Join(repoRoot, "config", "home", "controller_role_binding.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, obj := range objs {
			obj.SetNamespace(ns)
			if err := admin.Create(t.Context(), obj); err != nil {
				t.Fatalf("create %s in %s: %v", obj.GetName(), ns, err)
			}
		}
		testutil.Eventually(t, "the home RoleBinding to take effect", func(ctx context.Context) (bool, error) {
			return allowedSecrets(ctx, ns)
		})
	}
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: ns, Name: homeSecretName,
		Labels: map[string]string{v1alpha1.LabelSharedHome: v1alpha1.LabelSharedHomeValue},
		Annotations: map[string]string{
			v1alpha1.AnnotationHomeNodeID:        homeNodeID,
			v1alpha1.AnnotationAllowedNamespaces: allowed,
		},
	}}
	if err := admin.Create(t.Context(), s); err != nil {
		t.Fatalf("create the grants Secret: %v", err)
	}
	return ns
}

// allowedSecrets reports whether the controller may update Secrets in ns.
func allowedSecrets(ctx context.Context, ns string) (bool, error) {
	return allowed(ctx, &authorizationv1.ResourceAttributes{Namespace: ns, Verb: "update", Resource: "secrets"})
}

// newHostedGrant is a CapacityGrant on the home in homeNS.
func newHostedGrant(ns, name, homeNS string) *v1alpha1.CapacityGrant {
	cg := newGrant(ns, name)
	cg.Spec.Runtime = v1alpha1.RuntimeGvisor
	cg.Spec.PodTemplate = corev1.PodTemplateSpec{}
	cg.Spec.Home = &v1alpha1.HomeSpec{
		NodeID:       homeNodeID,
		GrantsSecret: v1alpha1.HomeSecretReference{Namespace: homeNS, Name: homeSecretName},
		PodSelector:  map[string]string{"app": homeNodeID},
		ServerName:   homeNodeID + "." + homeNS + ".svc",
	}
	return cg
}

// createAndWait creates cg and waits for its Ready condition to read status
// and reason.
func createAndWait(t *testing.T, cg *v1alpha1.CapacityGrant, status metav1.ConditionStatus, reason string) {
	t.Helper()
	if err := admin.Create(t.Context(), cg); err != nil {
		t.Fatalf("create CapacityGrant: %v", err)
	}
	waitForReady(t, cg, status, reason)
}

func waitForReady(t *testing.T, cg *v1alpha1.CapacityGrant, status metav1.ConditionStatus, reason string) {
	t.Helper()
	testutil.Eventually(t, fmt.Sprintf("%s to be Ready=%s %s", cg.Name, status, reason), func(ctx context.Context) (bool, error) {
		if err := admin.Get(ctx, client.ObjectKeyFromObject(cg), cg); err != nil {
			return false, err
		}
		c := meta.FindStatusCondition(cg.Status.Conditions, v1alpha1.ConditionReady)
		if c == nil || c.Status != status || c.Reason != reason {
			return false, testutil.NotYet(fmt.Errorf("Ready is %+v", c))
		}
		return true, nil
	})
}

// homeSecretData reads the grants Secret of the home in ns.
func homeSecretData(t *testing.T, ns string) map[string][]byte {
	t.Helper()
	s := &corev1.Secret{}
	if err := admin.Get(t.Context(), client.ObjectKey{Namespace: ns, Name: homeSecretName}, s); err != nil {
		t.Fatal(err)
	}
	return s.Data
}

// noWorkload fails the test if ns holds a Deployment or a Service.
func noWorkload(t *testing.T, ns string) {
	t.Helper()
	ds, svcs := &appsv1.DeploymentList{}, &corev1.ServiceList{}
	if err := admin.List(t.Context(), ds, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	if err := admin.List(t.Context(), svcs, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	if len(ds.Items)+len(svcs.Items) != 0 {
		t.Errorf("%d Deployments and %d Services in %s, want none", len(ds.Items), len(svcs.Items), ns)
	}
}

// TestHome serves the grants of two namespaces from one home, through the
// manager's own client and roles, and takes one away.
func TestHome(t *testing.T) {
	waitForProbe(t, "/readyz")
	homeNS := homeNamespaceFor(t, true, "*")
	caller := fiberdCA.Client(t, "caller")

	grants := make([]*v1alpha1.CapacityGrant, 2)
	var wg sync.WaitGroup
	for i := range grants {
		// No tenant RoleBinding, since a hosted grant applies nothing there.
		grants[i] = newHostedGrant(plainNamespace(t), "hosted", homeNS)
		grants[i].Spec.CallerThumbprint = caller.Thumbprint(t)
		wg.Go(func() {
			if err := admin.Create(t.Context(), grants[i]); err != nil {
				t.Errorf("create CapacityGrant: %v", err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		return
	}
	for _, cg := range grants {
		waitForReady(t, cg, metav1.ConditionTrue, v1alpha1.ReasonHomeGrantWritten)
	}
	data := homeSecretData(t, homeNS)
	if len(data) != 2 {
		t.Errorf("the grants Secret holds %d keys, want 2", len(data))
	}
	for _, cg := range grants {
		g := verifyGrant(t, string(data[string(cg.UID)+".jwt"]), homeNodeID)
		if g.UID != string(cg.UID) || g.Tenant != cg.Namespace || g.CallerThumbprint != cg.Spec.CallerThumbprint {
			t.Errorf("grant uid %q tenant %q caller %q, want %q %q %q", g.UID, g.Tenant, g.CallerThumbprint, cg.UID, cg.Namespace, cg.Spec.CallerThumbprint)
		}
		noWorkload(t, cg.Namespace)
	}

	t.Run("a caller gets the home's Pod", func(t *testing.T) {
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: homeNS, Name: "home-0", Labels: map[string]string{"app": homeNodeID}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "fiberd", Image: testImage}}},
		}
		if err := admin.Create(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
		pod.Status = corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: "10.244.0.30", PodIPs: []corev1.PodIP{{IP: "10.244.0.30"}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		}
		if err := admin.Status().Update(t.Context(), pod); err != nil {
			t.Fatal(err)
		}
		for _, cg := range grants {
			status, got := postCaller(t, &caller, fmt.Sprintf(`{"namespace":%q,"name":%q}`, cg.Namespace, cg.Name))
			if status != http.StatusOK || len(got.Grants) != 1 {
				t.Fatalf("answer %d %q with %d grants, want 200 with 1", status, got.Error, len(got.Grants))
			}
			a := got.Grants[0]
			if a.UID != string(cg.UID) || a.Audience != homeNodeID || a.Address != "10.244.0.30:8484" || got.ServerName != cg.Spec.Home.ServerName {
				t.Errorf("uid %q audience %q address %q serverName %q", a.UID, a.Audience, a.Address, got.ServerName)
			}
			if g := verifyGrant(t, a.Token, homeNodeID); g.UID != string(cg.UID) {
				t.Errorf("the token's uid is %q, want %q", g.UID, cg.UID)
			}
		}
	})

	if err := admin.Delete(t.Context(), grants[0]); err != nil {
		t.Fatal(err)
	}
	testutil.Eventually(t, "the deleted CapacityGrant to go", func(ctx context.Context) (bool, error) {
		err := admin.Get(ctx, client.ObjectKeyFromObject(grants[0]), &v1alpha1.CapacityGrant{})
		if apierrors.IsNotFound(err) {
			return true, nil
		}
		return false, err
	})
	data = homeSecretData(t, homeNS)
	if _, ok := data[homesecret.Key(grants[0])]; ok || len(data[homesecret.Key(grants[1])]) == 0 {
		t.Errorf("after the delete the Secret holds %d keys, want only the other grant's", len(data))
	}
}

// TestHomeRefusals writes nothing where the home did not agree.
func TestHomeRefusals(t *testing.T) {
	waitForProbe(t, "/readyz")
	cases := []struct {
		name    string
		bound   bool
		allowed string
		edit    func(*corev1.Secret)
		reason  string
	}{
		{name: "another namespace is allowed", bound: true, allowed: "team-b", reason: v1alpha1.ReasonHomeNotAllowed},
		{name: "no label", bound: true, allowed: "*", edit: func(s *corev1.Secret) { s.Labels = nil }, reason: v1alpha1.ReasonHomeNotAllowed},
		{name: "no annotations", bound: true, allowed: "*", edit: func(s *corev1.Secret) { s.Annotations = nil }, reason: v1alpha1.ReasonHomeNotAllowed},
		{name: "no RoleBinding", allowed: "*", reason: v1alpha1.ReasonForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			homeNS := homeNamespaceFor(t, tc.bound, tc.allowed)
			if tc.edit != nil {
				s := &corev1.Secret{}
				if err := admin.Get(t.Context(), client.ObjectKey{Namespace: homeNS, Name: homeSecretName}, s); err != nil {
					t.Fatal(err)
				}
				tc.edit(s)
				if err := admin.Update(t.Context(), s); err != nil {
					t.Fatal(err)
				}
			}
			cg := newHostedGrant(plainNamespace(t), "hosted", homeNS)
			createAndWait(t, cg, metav1.ConditionFalse, tc.reason)
			if data := homeSecretData(t, homeNS); len(data) != 0 {
				t.Errorf("the grants Secret holds %d keys, want none", len(data))
			}
			noWorkload(t, cg.Namespace)
		})
	}
}
