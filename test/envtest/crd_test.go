//go:build envtest

package envtest_test

import (
	"path/filepath"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Azure/fiberd-k8s-controller/pkg/testutil"
)

// loadSample returns config/samples' CapacityGrant in the default
// namespace.
func loadSample(t *testing.T) *unstructured.Unstructured {
	t.Helper()
	u := testutil.ReadSample(t, filepath.Join(repoRoot, "config", "samples", "fiberd_v1alpha1_capacitygrant.yaml"))
	u.SetNamespace("default")
	return u
}

// setSpecField sets spec.name of u to value.
func setSpecField(t *testing.T, u *unstructured.Unstructured, name, value string) {
	t.Helper()
	if err := unstructured.SetNestedField(u.Object, value, "spec", name); err != nil {
		t.Fatal(err)
	}
}

// longestHelperImage is a helper image reference of the most characters a
// registry accepts: a 255-character repository, a 128-character tag and a
// sha256 digest.
var longestHelperImage = "ghcr.io/" + strings.Repeat("a", 247) + ":" + strings.Repeat("t", 128) + "@sha256:" + strings.Repeat("0", 64)

// TestCRDValidation creates each object with a server-side dry run, so
// the API server's schema and CEL rules decide and nothing is stored for
// the manager to see.
func TestCRDValidation(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(t *testing.T, u *unstructured.Unstructured)
		wantErr string
	}{
		{
			name:   "the sample is accepted",
			mutate: func(*testing.T, *unstructured.Unstructured) {},
		},
		{
			name: "more warm fibers than max",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				if err := unstructured.SetNestedField(u.Object, int64(33), "spec", "fibers", "warm"); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "fibers.warm must not exceed fibers.max",
		},
		{
			name: "no pod spec",
			mutate: func(_ *testing.T, u *unstructured.Unstructured) {
				unstructured.RemoveNestedField(u.Object, testutil.PodSpecPath...)
			},
			wantErr: "podTemplate.spec is required",
		},
		{
			name: "a second container",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.EditContainers(t, u, func(cs []any) []any {
					return append(cs, map[string]any{"name": "sidecar", "image": "registry.k8s.io/pause:3.10"})
				})
			},
			wantErr: "must hold exactly one container named fiberd",
		},
		{
			name: "a container command",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "command", []any{"/bin/sh"})
			},
			wantErr: "the fiberd container's command is the image entrypoint",
		},
		{
			name: "a container workingDir",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "workingDir", "/srv")
			},
			wantErr: "podTemplate.spec.containers[0].workingDir is not allowed",
		},
		{
			name: "a privileged container",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "securityContext", map[string]any{"privileged": true})
			},
			wantErr: "podTemplate.spec.containers[0].securityContext.privileged is not allowed",
		},
		{
			name: "privileged false is accepted",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "securityContext", map[string]any{"privileged": false})
			},
		},
		{
			name: "an init container",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetPodField(t, u, "initContainers", []any{map[string]any{"name": "init", "image": "registry.k8s.io/pause:3.10"}})
			},
			wantErr: "initContainers and ephemeralContainers are not allowed",
		},
		{
			name: "a service account name",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetPodField(t, u, "serviceAccountName", "default")
			},
			wantErr: "serviceAccountName is set by the controller",
		},
		{
			name:    "a node name",
			mutate:  func(t *testing.T, u *unstructured.Unstructured) { testutil.SetPodField(t, u, "nodeName", "node-a") },
			wantErr: "nodeName is not allowed",
		},
		{
			name: "a restart policy other than Always",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetPodField(t, u, "restartPolicy", "Never")
			},
			wantErr: "restartPolicy must be Always",
		},
		{
			name:    "the host network",
			mutate:  func(t *testing.T, u *unstructured.Unstructured) { testutil.SetPodField(t, u, "hostNetwork", true) },
			wantErr: "hostPID, hostNetwork, hostIPC, shareProcessNamespace and hostUsers are set by the controller",
		},
		{
			name: "a host port in a later entry",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "ports", []any{
					map[string]any{"containerPort": int64(9000)},
					map[string]any{"containerPort": int64(9001), "hostPort": int64(9001)},
				})
			},
			wantErr: "container ports must not set a nonzero hostPort or nonempty hostIP",
		},
		{
			name: "a host IP without a host port",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "ports", []any{
					map[string]any{"containerPort": int64(9000), "hostIP": "192.0.2.1"},
				})
			},
			wantErr: "container ports must not set a nonzero hostPort or nonempty hostIP",
		},
		{
			name: "ordinary container ports are accepted",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "ports", []any{
					map[string]any{"containerPort": int64(9000)},
					map[string]any{"containerPort": int64(9001), "hostPort": int64(0), "hostIP": ""},
				})
			},
		},
		{
			name: "no memory limit",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.EditContainers(t, u, func(cs []any) []any {
					unstructured.RemoveNestedField(cs[0].(map[string]any), "resources", "limits", "memory")
					return cs
				})
			},
			wantErr: "must set resources.limits.memory",
		},
		{
			name: "a startup probe",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "startupProbe", map[string]any{"tcpSocket": map[string]any{"port": int64(1)}})
			},
			wantErr: "startupProbe, readinessProbe and livenessProbe are set by the controller",
		},
		{
			name: "Pod-level resources",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetPodField(t, u, "resources", map[string]any{"limits": map[string]any{"memory": "1Gi"}})
			},
			wantErr: "podTemplate.spec.resources is not allowed",
		},
		{
			name: "a postStart hook",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "lifecycle", map[string]any{
					"postStart": map[string]any{"exec": map[string]any{"command": []any{"/bin/sh"}}},
				})
			},
			wantErr: "lifecycle is not allowed",
		},
		{
			name: "host aliases",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetPodField(t, u, "hostAliases", []any{map[string]any{"ip": "10.0.0.9", "hostnames": []any{"issuer.example"}}})
			},
			wantErr: "hostAliases, dnsConfig and runtimeClassName are not allowed",
		},
		{
			name: "a DNS config",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetPodField(t, u, "dnsConfig", map[string]any{"nameservers": []any{"10.0.0.9"}})
			},
			wantErr: "hostAliases, dnsConfig and runtimeClassName are not allowed",
		},
		{
			name: "a runtime class",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetPodField(t, u, "runtimeClassName", "kata")
			},
			wantErr: "hostAliases, dnsConfig and runtimeClassName are not allowed",
		},
		{
			name: "an envFrom source",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "envFrom", []any{map[string]any{"configMapRef": map[string]any{"name": "trust"}}})
			},
			wantErr: "envFrom is not allowed",
		},
		{
			name: "container SELinux options",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetContainerField(t, u, "securityContext", map[string]any{"seLinuxOptions": map[string]any{"type": "spc_t"}})
			},
			wantErr: "seLinuxOptions and windowsOptions are not allowed",
		},
		{
			name: "Pod SELinux options",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				testutil.SetPodField(t, u, "securityContext", map[string]any{"seLinuxOptions": map[string]any{"type": "spc_t"}})
			},
			wantErr: "seLinuxOptions and windowsOptions are not allowed",
		},
		{
			name: "no runtime",
			mutate: func(_ *testing.T, u *unstructured.Unstructured) {
				unstructured.RemoveNestedField(u.Object, "spec", "runtime")
			},
			wantErr: "spec.runtime: Required value",
		},
		{
			name: "a helper image on runtime proc",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "helperImage", "ghcr.io/azure/fiberd-helper@sha256:"+strings.Repeat("0", 64))
			},
			wantErr: "helperImage is allowed only for runtime hyperlight",
		},
		{
			name:    "runtime hyperlight without a helper image",
			mutate:  func(t *testing.T, u *unstructured.Unstructured) { setSpecField(t, u, "runtime", "hyperlight") },
			wantErr: "runtime hyperlight needs helperImage",
		},
		{
			name: "runtime hyperlight with an empty helper image",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "runtime", "hyperlight")
				setSpecField(t, u, "helperImage", "")
			},
			wantErr: "spec.helperImage",
		},
		{
			name: "runtime hyperlight with a helper image",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "runtime", "hyperlight")
				setSpecField(t, u, "helperImage", "ghcr.io/azure/fiberd-helper@sha256:"+strings.Repeat("0", 64))
			},
		},
		{
			name: "runtime hyperlight with the longest helper image reference",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "runtime", "hyperlight")
				setSpecField(t, u, "helperImage", longestHelperImage)
			},
		},
		{
			name: "runtime hyperlight with a helper image over the longest reference",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "runtime", "hyperlight")
				setSpecField(t, u, "helperImage", "x"+longestHelperImage)
			},
			wantErr: "spec.helperImage: Too long",
		},
		{
			name:   "a registry zygote with a seal key is accepted",
			mutate: setZygote(map[string]any{"registry": "ghcr.io/team-a/zygotes", "sealKeySecretName": "team-a-seal"}),
		},
		{
			name: "a registry zygote on runtime runc is accepted",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "runtime", "runc")
				setZygote(map[string]any{"registry": "ghcr.io/team-a/zygotes"})(t, u)
			},
		},
		{
			name: "a registry zygote with a seal key on runtime hyperlight is accepted",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "runtime", "hyperlight")
				setSpecField(t, u, "helperImage", "ghcr.io/azure/fiberd-helper@sha256:"+strings.Repeat("0", 64))
				setZygote(map[string]any{"registry": "ghcr.io/team-a/zygotes", "sealKeySecretName": "team-a-seal"})(t, u)
			},
		},
		{
			name: "a registry zygote without a seal key on runtime hyperlight",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "runtime", "hyperlight")
				setSpecField(t, u, "helperImage", "ghcr.io/azure/fiberd-helper@sha256:"+strings.Repeat("0", 64))
				setZygote(map[string]any{"registry": "ghcr.io/team-a/zygotes"})(t, u)
			},
			wantErr: "spec.zygote.sealKeySecretName: Required value: runtime hyperlight with zygote.registry needs zygote.sealKeySecretName",
		},
		{
			name:    "a zygote with a command and a registry",
			mutate:  setZygote(map[string]any{"command": []any{"/z"}, "registry": "ghcr.io/team-a/zygotes"}),
			wantErr: "exactly one of zygote.command and zygote.registry must be set",
		},
		{
			name:    "a zygote with neither a command nor a registry",
			mutate:  setZygote(map[string]any{}),
			wantErr: "exactly one of zygote.command and zygote.registry must be set",
		},
		{
			name:   "a command zygote with a seal key is accepted",
			mutate: setZygote(map[string]any{"command": []any{"/z"}, "sealKeySecretName": "team-a-seal"}),
		},
		{
			name:    "a registry with a tag",
			mutate:  setZygote(map[string]any{"registry": "ghcr.io/team-a/zygotes:latest"}),
			wantErr: "spec.zygote.registry",
		},
		{
			name:    "a registry with an https scheme",
			mutate:  setZygote(map[string]any{"registry": "https://ghcr.io/team-a/zygotes"}),
			wantErr: "spec.zygote.registry",
		},
		{
			name: "no caller thumbprint",
			mutate: func(_ *testing.T, u *unstructured.Unstructured) {
				unstructured.RemoveNestedField(u.Object, "spec", "callerThumbprint")
			},
			wantErr: "spec.callerThumbprint: Required value",
		},
		{
			// RFC 7638 thumbprints are base64url without padding.
			name: "a padded caller thumbprint",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "callerThumbprint", "NzbLsXh8uDCcd-6MNwXF4W_7noWXFZAfHkxZsRGC9Xs=")
			},
			wantErr: "spec.callerThumbprint",
		},
		{
			name:   "a home is accepted",
			mutate: setHome(testHomeMap()),
		},
		{
			name: "no podTemplate and no home",
			mutate: func(_ *testing.T, u *unstructured.Unstructured) {
				unstructured.RemoveNestedField(u.Object, "spec", "podTemplate")
			},
			wantErr: "podTemplate is required without spec.home",
		},
		{
			name: "a home with a podTemplate",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				if err := unstructured.SetNestedMap(u.Object, testHomeMap(), "spec", "home"); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "podTemplate is not allowed with spec.home",
		},
		{
			name: "a hyperlight home needs no helperImage",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setHome(testHomeMap())(t, u)
				setSpecField(t, u, "runtime", "hyperlight")
			},
		},
		{
			name: "a hyperlight home with a helperImage",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setHome(testHomeMap())(t, u)
				setSpecField(t, u, "runtime", "hyperlight")
				setSpecField(t, u, "helperImage", "ghcr.io/azure/fiberd-helper@sha256:"+strings.Repeat("0", 64))
			},
			wantErr: "helperImage is not allowed with spec.home",
		},
		{
			name: "a home with no podSelector",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				h := testHomeMap()
				delete(h, "podSelector")
				setHome(h)(t, u)
			},
			wantErr: "spec.home.podSelector: Required value",
		},
		{
			name: "a home whose node ID is not a DNS subdomain",
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				h := testHomeMap()
				h["nodeID"] = "Shared_Home"
				setHome(h)(t, u)
			},
			wantErr: "spec.home.nodeID",
		},
		{
			name:    "a name longer than 56 characters",
			mutate:  func(_ *testing.T, u *unstructured.Unstructured) { u.SetName(strings.Repeat("a", 57)) },
			wantErr: "the name is at most 56 characters",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := loadSample(t)
			tc.mutate(t, u)
			err := admin.Create(t.Context(), u, client.DryRunAll)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("create: %v", err)
				}
				return
			}
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("create error = %v, want Invalid naming %q", err, tc.wantErr)
			}
		})
	}
}

// setZygote replaces spec.zygote with fields and the sample's digest.
func setZygote(fields map[string]any) func(*testing.T, *unstructured.Unstructured) {
	return func(t *testing.T, u *unstructured.Unstructured) {
		digest, _, err := unstructured.NestedString(u.Object, "spec", "zygote", "digest")
		if err != nil {
			t.Fatal(err)
		}
		z := map[string]any{"digest": digest}
		for k, v := range fields {
			z[k] = v
		}
		if err := unstructured.SetNestedMap(u.Object, z, "spec", "zygote"); err != nil {
			t.Fatal(err)
		}
	}
}

// testHomeMap is a valid spec.home.
func testHomeMap() map[string]any {
	return map[string]any{
		"nodeID":       "shared-home-a",
		"grantsSecret": map[string]any{"namespace": "platform-system", "name": "shared-home-a-grants"},
		"podSelector":  map[string]any{"app": "shared-home-a"},
		"serverName":   "shared-home-a.platform-system.svc",
	}
}

// setHome sets spec.home to home and drops podTemplate, which goes with it.
func setHome(home map[string]any) func(*testing.T, *unstructured.Unstructured) {
	return func(t *testing.T, u *unstructured.Unstructured) {
		unstructured.RemoveNestedField(u.Object, "spec", "podTemplate")
		if err := unstructured.SetNestedMap(u.Object, home, "spec", "home"); err != nil {
			t.Fatal(err)
		}
	}
}

// TestCRDHomeTransitions stores a grant with and one without spec.home, then
// checks with server-side dry runs which updates the transition rules let
// through. Nothing is opted in to, so the manager writes no grant for them.
func TestCRDHomeTransitions(t *testing.T) {
	ns := tenantNamespace(t, false)
	create := func(t *testing.T, name string, home bool) *unstructured.Unstructured {
		t.Helper()
		u := loadSample(t)
		u.SetNamespace(ns)
		u.SetName(name)
		if home {
			setHome(testHomeMap())(t, u)
		}
		if err := admin.Create(t.Context(), u); err != nil {
			t.Fatalf("create: %v", err)
		}
		return u
	}
	hosted := create(t, "hosted", true)
	plain := create(t, "plain", false)

	cases := []struct {
		name    string
		obj     *unstructured.Unstructured
		mutate  func(t *testing.T, u *unstructured.Unstructured)
		wantErr string
	}{
		{
			name: "a hosted grant may change its caller",
			obj:  hosted,
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				setSpecField(t, u, "callerThumbprint", strings.Repeat("A", 43))
			},
		},
		{
			name: "a hosted grant may change its home's podSelector and serverName",
			obj:  hosted,
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				h := testHomeMap()
				h["podSelector"] = map[string]any{"app": "other"}
				h["serverName"] = "other.platform-system.svc"
				setHome(h)(t, u)
			},
		},
		{
			name: "a hosted grant may not change its fibers",
			obj:  hosted,
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				if err := unstructured.SetNestedField(u.Object, int64(64), "spec", "fibers", "max"); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "a grant with spec.home keeps its UID for life",
		},
		{
			name: "a hosted grant may not change its zygote digest",
			obj:  hosted,
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				if err := unstructured.SetNestedField(u.Object, "sha256:"+strings.Repeat("f", 64), "spec", "zygote", "digest"); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "a grant with spec.home keeps its UID for life",
		},
		{
			name: "a hosted grant may not change its write budget",
			obj:  hosted,
			mutate: func(_ *testing.T, u *unstructured.Unstructured) {
				unstructured.RemoveNestedField(u.Object, "spec", "writeBudget")
			},
			wantErr: "a grant with spec.home keeps its UID for life",
		},
		{
			name: "a hosted grant may not move to another node ID",
			obj:  hosted,
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				h := testHomeMap()
				h["nodeID"] = "shared-home-b"
				setHome(h)(t, u)
			},
			wantErr: "a grant with spec.home keeps its UID for life",
		},
		{
			name: "a hosted grant may not move to another Secret",
			obj:  hosted,
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				h := testHomeMap()
				h["grantsSecret"] = map[string]any{"namespace": "platform-system", "name": "other"}
				setHome(h)(t, u)
			},
			wantErr: "a grant with spec.home keeps its UID for life",
		},
		{
			name: "a hosted grant may not drop its home",
			obj:  hosted,
			mutate: func(_ *testing.T, u *unstructured.Unstructured) {
				unstructured.RemoveNestedField(u.Object, "spec", "home")
			},
			wantErr: "spec.home cannot be added or removed",
		},
		{
			name:    "a grant without a home may not gain one",
			obj:     plain,
			mutate:  setHome(testHomeMap()),
			wantErr: "spec.home cannot be added or removed",
		},
		{
			name: "a grant without a home may still change its fibers",
			obj:  plain,
			mutate: func(t *testing.T, u *unstructured.Unstructured) {
				if err := unstructured.SetNestedField(u.Object, int64(64), "spec", "fibers", "max"); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The manager writes status and finalizers, so each case starts
			// from the stored object and tries again when it lost a race.
			err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
				u := &unstructured.Unstructured{}
				u.SetGroupVersionKind(tc.obj.GroupVersionKind())
				if err := admin.Get(t.Context(), client.ObjectKeyFromObject(tc.obj), u); err != nil {
					return err
				}
				tc.mutate(t, u)
				return admin.Update(t.Context(), u, client.DryRunAll)
			})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("update: %v", err)
				}
				return
			}
			if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("update error = %v, want Invalid naming %q", err, tc.wantErr)
			}
		})
	}
}
