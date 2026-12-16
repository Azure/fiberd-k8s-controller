package podtemplate

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
)

// AnnotationGrantHash holds Hash of the grant on the Pod template, so the
// controller can tell whether a running Deployment matches the grant.
const AnnotationGrantHash = "fiberd.io/grant-hash"

// hashLen is how many hex characters of the digest Hash keeps. 64 bits is
// far more than change detection between two versions of one grant needs.
const hashLen = 16

// hashInput is everything Hash covers, in a fixed order. Like the
// Deployment controller's pod-template-hash, it includes the tenant's
// template, so any change a tenant makes to the Pod rolls it. Unlike that
// hash, it serializes with encoding/json rather than a struct printer.
// encoding/json sorts map keys and skips unset omitempty fields, so a
// newer k8s.io/api that adds fields does not change the hash of a template
// that leaves them unset.
//
// WriteBudget is the grant's own pointer. Quantity.String caches its
// result inside the Quantity, which would write to the informer's cached
// grant. Quantity.MarshalJSON has a value receiver and writes nothing
// back. An unset budget serializes as null.
//
// HelperImage, EndpointMode and HandoffKeySecretName are omitted while
// empty, and EndpointModeDirect normalizes to empty, so the hash of an
// existing direct grant is unchanged.
type hashInput struct {
	Namespace            string                 `json:"namespace"`
	Zygote               v1alpha1.ZygoteSpec    `json:"zygote"`
	Fibers               v1alpha1.FiberBudget   `json:"fibers"`
	WriteBudget          *resource.Quantity     `json:"writeBudget"`
	CallerThumbprint     string                 `json:"callerThumbprint"`
	Runtime              v1alpha1.Runtime       `json:"runtime"`
	Image                string                 `json:"image"`
	HelperImage          string                 `json:"helperImage,omitempty"`
	EndpointMode         v1alpha1.EndpointMode  `json:"endpointMode,omitempty"`
	HandoffKeySecretName string                 `json:"handoffKeySecretName,omitempty"`
	PodTemplate          corev1.PodTemplateSpec `json:"podTemplate"`
}

func endpointModeForHash(m v1alpha1.EndpointMode) v1alpha1.EndpointMode {
	if m == v1alpha1.EndpointModeDirect {
		return ""
	}
	return m
}

// Hash is a stable hash over the fields that change the grant or the Pod,
// used for the fiberd.io/grant-hash annotation. Same inputs, same hash,
// across controller restarts. It never changes cg. A nil grant, or one that
// cannot be serialized, is an error.
func Hash(cg *v1alpha1.CapacityGrant, image string) (string, error) {
	if cg == nil {
		return "", errors.New("podtemplate: nil CapacityGrant")
	}
	in := hashInput{
		Namespace:            cg.Namespace,
		Zygote:               cg.Spec.Zygote,
		Fibers:               cg.Spec.Fibers,
		WriteBudget:          cg.Spec.WriteBudget,
		CallerThumbprint:     cg.Spec.CallerThumbprint,
		Runtime:              cg.Spec.Runtime,
		Image:                image,
		HelperImage:          cg.Spec.HelperImage,
		EndpointMode:         endpointModeForHash(cg.Spec.EndpointMode),
		HandoffKeySecretName: cg.Spec.HandoffKeySecretName,
		PodTemplate:          cg.Spec.PodTemplate,
	}
	raw, err := json.Marshal(in)
	if err != nil {
		return "", fmt.Errorf("podtemplate: serialize grant %s/%s for its hash: %w", cg.Namespace, cg.Name, err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:hashLen], nil
}

// ImageOf returns the image the tenant set on the fiberd container of cg,
// or an empty string when there is none. The reconciler and the grant
// endpoint both call it, so the hash a Pod carries and the hash the endpoint
// compares it with come from the same image.
func ImageOf(cg *v1alpha1.CapacityGrant) string {
	for _, c := range cg.Spec.PodTemplate.Spec.Containers {
		if c.Name == ContainerName {
			return c.Image
		}
	}
	return ""
}
