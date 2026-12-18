package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/Azure/fiberd/pkg/grant"

	"github.com/Azure/fiberd-k8s-controller/api/v1alpha1"
	"github.com/Azure/fiberd-k8s-controller/pkg/homesecret"
	"github.com/Azure/fiberd-k8s-controller/pkg/issuer"
)

// homeClusterRole is the ClusterRole that a RoleBinding in each namespace
// holding a home grants the controller, so it may write grants Secrets
// there.
const homeClusterRole = "fiberd-k8s-controller-home"

// actionDeliver is the Event action of a pass that writes a grant to a home.
const actionDeliver = "Deliver"

// minHomeRequeue is the shortest wait before a pass renews a home's grant.
const minHomeRequeue = time.Second

// The condition messages of a grant a home serves.
const (
	msgHomeGrantWritten = "The grant is in the home's grants Secret. Whether the home has admitted it is not reported yet."
	msgHomeNoRollout    = "Nothing rolls out, a home the operator runs serves the grant."
)

// HomeGrants is what the reconciler needs to serve CapacityGrants with
// spec.home.
type HomeGrants struct {
	// Issuer signs the grants. It is the issuer the grant routes use, so a
	// home verifies them against the same key set.
	Issuer *grant.Issuer

	// Store reads and writes the homes' grants Secrets.
	Store *homesecret.Store

	// Live reads a Namespace and the GrantPolicy from the API server, to
	// decide trust.
	Live client.Reader
}

// reconcileHome writes the grant of cg into the Secret of the home that
// spec.home names, and renews it before half its lease is gone. It creates
// no Deployment and no Service.
func (r *CapacityGrantReconciler) reconcileHome(ctx context.Context, cg *v1alpha1.CapacityGrant) (ctrl.Result, error) {
	now := r.Clock.Now()
	expiry, blk, err := r.deliver(ctx, cg, now)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("deliver the grant of CapacityGrant %s: %w", client.ObjectKeyFromObject(cg), err)
	}

	var result ctrl.Result
	if blk != nil {
		log.FromContext(ctx).V(2).Info("Blocked reconcile", "reason", blk.reason, "action", blk.action)
		if blk.reason != v1alpha1.ReasonInvalidSpec {
			r.Recorder.Eventf(cg, nil, corev1.EventTypeWarning, blk.reason, blk.action, "%s", blk.message)
			result.RequeueAfter = blockedRequeue
		}
	} else {
		result.RequeueAfter = max(expiry.Add(-r.Template.Lease/2).Sub(now), minHomeRequeue)
	}

	ready, progressing := homeConditions(cg, blk)
	status := withConditions(cg.Generation, now, cg.Status, ready, progressing)
	if equality.Semantic.DeepEqual(status, cg.Status) {
		return result, nil
	}
	before := cg.DeepCopy()
	cg.Status = status
	if err := r.Client.Status().Patch(ctx, cg, client.MergeFrom(before)); err != nil {
		return ctrl.Result{}, fmt.Errorf("patch the status of CapacityGrant %s: %w", client.ObjectKeyFromObject(cg), err)
	}
	return result, nil
}

// deliver makes sure the grants Secret of cg's home holds a current grant of
// cg, and returns when that grant expires. A blockage means nothing was
// written, and any grant from an earlier pass keeps serving until its lease
// ends, as a grant Pod's does when its renewal is refused.
func (r *CapacityGrantReconciler) deliver(ctx context.Context, cg *v1alpha1.CapacityGrant, now time.Time) (time.Time, *blockage, error) {
	if err := issuer.ValidateSpec(cg, now, r.Template.Lease); err != nil {
		return time.Time{}, &blockage{reason: v1alpha1.ReasonInvalidSpec, message: joinFaults(err).Error()}, nil
	}
	held, err := r.Home.Store.Get(ctx, cg)
	if err != nil {
		blk, err := homeBlockage(cg, err)
		return time.Time{}, blk, err
	}
	// The finalizer goes on before a grant is written, so a deletion never
	// leaves one behind, and only once the Secret has opted in, so a
	// CapacityGrant that never reached a home deletes freely. Every pass puts
	// it back, since a tenant may take it off.
	if err := r.ensureFinalizer(ctx, cg); err != nil {
		return time.Time{}, nil, err
	}
	exception, err := issuer.HoldsException(ctx, r.Home.Live, cg)
	if err != nil {
		return time.Time{}, nil, fmt.Errorf("decide the trust of its runtime: %w", err)
	}
	token, err := issuer.MintHomeGrant(r.Home.Issuer, cg, exception, now, r.Template.Lease, held)
	var specErr *issuer.SpecError
	switch {
	case errors.As(err, &specErr):
		return time.Time{}, &blockage{reason: v1alpha1.ReasonInvalidSpec, message: joinFaults(specErr.Err).Error()}, nil
	case err != nil:
		return time.Time{}, nil, fmt.Errorf("sign the grant: %w", err)
	}
	if token.Minted {
		if err := r.Home.Store.Put(ctx, cg, token.Token, now); err != nil {
			blk, err := homeBlockage(cg, err)
			return time.Time{}, blk, err
		}
		log.FromContext(ctx).V(2).Info("Wrote a grant to a home", "node", cg.Spec.Home.NodeID, "expiry", token.Expiry)
	}
	return token.Expiry, nil, nil
}

// homeBlockage turns an error of the grants Secret into what blocks the
// pass. An error that is none of them is returned.
func homeBlockage(cg *v1alpha1.CapacityGrant, err error) (*blockage, error) {
	blk := &blockage{action: actionDeliver, message: sentence(err.Error())}
	switch {
	case errors.Is(err, homesecret.ErrNotFound):
		blk.reason = v1alpha1.ReasonHomeNotFound
	case errors.Is(err, homesecret.ErrNotAllowed):
		blk.reason = v1alpha1.ReasonHomeNotAllowed
	case apierrors.IsForbidden(err):
		blk.reason = v1alpha1.ReasonForbidden
		blk.message = fmt.Sprintf("The controller may lack the RoleBinding for ClusterRole %s in namespace %s. The write failed with %s",
			homeClusterRole, cg.Spec.Home.GrantsSecret.Namespace, sentence(err.Error()))
	case apierrors.IsInvalid(err), apierrors.IsRequestEntityTooLargeError(err):
		// The API error is left out, since it is about a Secret that holds
		// other tenants' grants.
		blk.reason = v1alpha1.ReasonHomeNotWritable
		blk.message = "The API server refused to write the grant into the home's grants Secret, which is full or immutable."
	default:
		return nil, err
	}
	return blk, nil
}

// homeConditions decides the conditions of a grant a home serves. blk is
// what blocked the pass, nil when the grant is written.
func homeConditions(cg *v1alpha1.CapacityGrant, blk *blockage) (ready, progressing metav1.Condition) {
	if blk != nil {
		return condition(v1alpha1.ConditionReady, metav1.ConditionFalse, blk.reason, blk.message),
			condition(v1alpha1.ConditionProgressing, metav1.ConditionUnknown, blk.reason, blk.message)
	}
	return homeReadiness(cg),
		condition(v1alpha1.ConditionProgressing, metav1.ConditionFalse, v1alpha1.ReasonHomeGrantWritten, msgHomeNoRollout)
}

// homeReadiness is the Ready condition of a grant whose token is in the
// home's grants Secret. Today it reports only that the token is there. The
// home does not publish which of its grants are warm yet. Once it does, this
// is where Ready reads it, so a grant the home refused or has not warmed
// stops reading as Ready.
func homeReadiness(_ *v1alpha1.CapacityGrant) metav1.Condition {
	return condition(v1alpha1.ConditionReady, metav1.ConditionTrue, v1alpha1.ReasonHomeGrantWritten, msgHomeGrantWritten)
}

// finalize removes the grant of a deleted CapacityGrant from its home and
// lets the CapacityGrant go. A grant without spec.home has nothing to clean
// up, since garbage collection removes its Deployment and Service.
//
// The removal can fail for good, such as when the operator took the
// controller's RoleBinding away or made the Secret immutable. Nothing has
// renewed the grant since the deletion, so one lease later it has lapsed and
// the CapacityGrant goes without the removal. Holding it longer would block
// its namespace's deletion forever.
func (r *CapacityGrantReconciler) finalize(ctx context.Context, cg *v1alpha1.CapacityGrant) error {
	if cg.Spec.Home == nil || !controllerutil.ContainsFinalizer(cg, v1alpha1.Finalizer) {
		return nil
	}
	err := r.Home.Store.Remove(ctx, cg)
	lapsed := !r.Clock.Now().Before(cg.DeletionTimestamp.Add(r.Template.Lease))
	if err != nil && lapsed {
		log.FromContext(ctx).Info("Left a lapsed grant in a home's grants Secret", "cause", err)
	} else if err != nil {
		return fmt.Errorf("remove the grant of CapacityGrant %s from its home: %w", client.ObjectKeyFromObject(cg), err)
	}
	before := cg.DeepCopy()
	controllerutil.RemoveFinalizer(cg, v1alpha1.Finalizer)
	err = r.Client.Patch(ctx, cg, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("remove the finalizer of CapacityGrant %s: %w", client.ObjectKeyFromObject(cg), err)
	}
	return nil
}

// ensureFinalizer puts the finalizer on cg, under an optimistic lock, since
// a merge patch replaces the whole finalizer list.
func (r *CapacityGrantReconciler) ensureFinalizer(ctx context.Context, cg *v1alpha1.CapacityGrant) error {
	if controllerutil.ContainsFinalizer(cg, v1alpha1.Finalizer) {
		return nil
	}
	before := cg.DeepCopy()
	controllerutil.AddFinalizer(cg, v1alpha1.Finalizer)
	if err := r.Client.Patch(ctx, cg, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("add the finalizer to CapacityGrant %s: %w", client.ObjectKeyFromObject(cg), err)
	}
	return nil
}
