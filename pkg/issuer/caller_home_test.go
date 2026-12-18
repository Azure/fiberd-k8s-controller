package issuer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/Azure/fiberd/pkg/grant"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
	"github.com/Azure/fiberd-k8s-controller/pkg/homesecret"
)

const (
	homeNode       = "shared-home-a"
	homeNamespace  = "platform-system"
	homeServerName = "shared-home-a.platform-system.svc"
)

// homePod is a ready Pod of the home at ip.
func homePod(name, ip string, created time.Time) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: homeNamespace, Name: name, Labels: map[string]string{"app": homeNode}, CreationTimestamp: metav1.NewTime(created),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning, PodIP: ip,
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
		},
	}
}

// newHomeCallerEnv is newCallerEnv with the grant on a home that opted in
// and holds the grant. The lineage's own Pod still runs, and no answer may
// name it.
func newHomeCallerEnv(t *testing.T) (*callerEnv, *corev1.Secret) {
	t.Helper()
	e := newCallerEnv(t)
	gvisor(e.l.grant)
	e.l.grant.Spec.Home = &v1alpha1.HomeSpec{
		NodeID:       homeNode,
		GrantsSecret: v1alpha1.HomeSecretReference{Namespace: homeNamespace, Name: "grants"},
		PodSelector:  map[string]string{"app": homeNode},
		ServerName:   homeServerName,
	}
	return e, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: homeNamespace, Name: "grants",
			Labels: map[string]string{v1alpha1.LabelSharedHome: v1alpha1.LabelSharedHomeValue},
			Annotations: map[string]string{
				v1alpha1.AnnotationHomeNodeID:        homeNode,
				v1alpha1.AnnotationAllowedNamespaces: podNamespace,
			},
		},
		Data: map[string][]byte{homesecret.Key(e.l.grant): []byte("held")},
	}
}

func decodeHomeGrants(t *testing.T, w *httptest.ResponseRecorder) callerGrantsAnswer {
	t.Helper()
	var got callerGrantsAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || err != nil {
		t.Fatalf("answer %d %s, %v, want 200", w.Code, w.Body, err)
	}
	if got.ServerName != homeServerName || got.Grants == nil {
		t.Errorf("serverName %q grants %v, want %q and a list", got.ServerName, got.Grants, homeServerName)
	}
	return got
}

// TestServeCallerGrantsOfAHome serves one grant per ready Pod of the home,
// all under the CapacityGrant's UID and the home's node ID.
func TestServeCallerGrantsOfAHome(t *testing.T) {
	e, secret := newHomeCallerEnv(t)
	older := homePod("home-old", "10.2.0.1", testStart.Add(-time.Hour))
	newer := homePod("home-new", "10.2.0.2", testStart.Add(-time.Minute))
	notReady := homePod("home-starting", "10.2.0.3", testStart)
	notReady.Status.Conditions[0].Status = corev1.ConditionFalse
	terminating := homePod("home-term", "10.2.0.4", testStart)
	deleting(terminating)
	unlabelled := homePod("other-app", "10.2.0.5", testStart)
	unlabelled.Labels = map[string]string{"app": "other"}
	elsewhere := homePod("home-elsewhere", "10.2.0.6", testStart)
	elsewhere.Namespace = "team-b"
	e.extra = []client.Object{secret, older, newer, notReady, terminating, unlabelled, elsewhere}

	_, key, w := e.serve(t)
	got := decodeHomeGrants(t, w)
	if len(got.Grants) != 2 || got.Grants[0].Address != "10.2.0.2:8484" || got.Grants[1].Address != "10.2.0.1:8484" {
		t.Fatalf("grants = %+v, want the two ready Pods of the home, newest first", got.Grants)
	}
	pub := grant.PublicJWKS(key).Keys[0]
	for i, cg := range got.Grants {
		g, err := grant.Verify(cg.Token, &pub, grant.VerifyOptions{Audience: homeNode, Issuer: testIssuerURL})
		if err != nil {
			t.Fatalf("Verify grant %d: %v", i, err)
		}
		if cg.UID != grantUID || cg.Audience != homeNode || g.UID != grantUID || g.Tenant != podNamespace || g.CallerThumbprint != thumbprint(t, e.pki.caller) {
			t.Errorf("grant %d answers uid %q audience %q and signs uid %q tenant %q caller %q", i, cg.UID, cg.Audience, g.UID, g.Tenant, g.CallerThumbprint)
		}
	}
}

// TestServeCallerGrantsOfAHomeAudience filters on the node ID, which is the
// audience every Pod of the home shares.
func TestServeCallerGrantsOfAHomeAudience(t *testing.T) {
	for audience, want := range map[string]int{homeNode: 1, "home-a": 0} {
		e, secret := newHomeCallerEnv(t)
		e.extra = []client.Object{secret, homePod("home-a", "10.2.0.1", testStart)}
		e.body = `{"namespace":"` + podNamespace + `","name":"web","audience":"` + audience + `"}`
		_, _, w := e.serve(t)
		if got := decodeHomeGrants(t, w); len(got.Grants) != want {
			t.Errorf("audience %q: %d grants, want %d", audience, len(got.Grants), want)
		}
	}
}

// TestServeCallerGrantsOfAHomeWithoutOptIn signs nothing and names no Pod
// while the home has not agreed to the CapacityGrant or does not hold its
// grant. A tenant writes spec.home, so it proves nothing alone.
func TestServeCallerGrantsOfAHomeWithoutOptIn(t *testing.T) {
	for name, edit := range map[string]func(*corev1.Secret){
		"no label":              func(s *corev1.Secret) { s.Labels = nil },
		"namespace not allowed": func(s *corev1.Secret) { s.Annotations[v1alpha1.AnnotationAllowedNamespaces] = "team-b" },
		"another home's Secret": func(s *corev1.Secret) { s.Annotations[v1alpha1.AnnotationHomeNodeID] = "shared-home-b" },
		"grant not written yet": func(s *corev1.Secret) { s.Data = nil },
		"no such Secret":        func(s *corev1.Secret) { s.Name = "other" },
	} {
		t.Run(name, func(t *testing.T) {
			e, secret := newHomeCallerEnv(t)
			edit(secret)
			e.extra = []client.Object{secret, homePod("home-a", "10.2.0.1", testStart)}
			_, _, w := e.serve(t)
			if got := decodeHomeGrants(t, w); len(got.Grants) != 0 {
				t.Errorf("%d grants, want none", len(got.Grants))
			}
		})
	}
}

func TestServeCallerGrantsOfAHomeRefusals(t *testing.T) {
	e, secret := newHomeCallerEnv(t)
	e.extra = []client.Object{secret}
	e.l.grant.Spec.Home.PodSelector = nil
	if _, _, w := e.serve(t); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("no podSelector: status %d, want %d", w.Code, http.StatusUnprocessableEntity)
	}

	e, secret = newHomeCallerEnv(t)
	e.extra = []client.Object{secret}
	e.liveFuncs = &interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errAPIServer
	}}
	if _, _, w := e.serve(t); w.Code != http.StatusServiceUnavailable {
		t.Errorf("a failed read: status %d, want %d", w.Code, http.StatusServiceUnavailable)
	}
}
