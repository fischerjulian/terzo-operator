/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	databasev1alpha1 "github.com/fischerjulian/terzo-operator/api/v1alpha1"
)

const (
	deletionProtectionFinalizer             = "database.terzo.io/deletion-protection"
	defaultStuckCleanupWarningSeconds int32 = 600
	reasonDeletionProtected                 = "DeletionProtected"
	reasonRetainedPVCExists                 = "RetainedPVCExists"
	reasonRetainedPVCAdopted                = "RetainedPVCAdopted"
	reasonCleanupStuck                      = "CleanupStuck"
)

func isDeletionProtectionEnabled(instance *databasev1alpha1.Terzo) bool {
	return instance.Spec.DeletionProtection != nil && *instance.Spec.DeletionProtection
}

func effectiveStuckCleanupSeconds(override *int32) int32 {
	if override != nil && *override > 0 {
		return *override
	}
	return defaultStuckCleanupWarningSeconds
}

func evaluateStuckCleanup(deletionTS *metav1.Time, thresholdSeconds int32, now time.Time) (bool, time.Duration) {
	if deletionTS == nil || deletionTS.IsZero() {
		return false, 0
	}
	elapsed := max(now.Sub(deletionTS.Time), time.Duration(0))
	threshold := time.Duration(thresholdSeconds) * time.Second
	return elapsed >= threshold, elapsed
}

func setCleanupStuckCondition(conditions *[]metav1.Condition, stuck bool, elapsed time.Duration, thresholdSeconds int32, generation int64) {
	if stuck {
		apimeta.SetStatusCondition(conditions, metav1.Condition{
			Type:   databasev1alpha1.ConditionCleanupStuck,
			Status: metav1.ConditionTrue,
			Reason: reasonCleanupStuck,
			Message: fmt.Sprintf(
				"Deletion cleanup has remained incomplete for %s (threshold %ds); continuing retries without dropping finalizers",
				elapsed.Truncate(time.Second), thresholdSeconds,
			),
			ObservedGeneration: generation,
		})
		return
	}
	apimeta.SetStatusCondition(conditions, metav1.Condition{
		Type:               databasev1alpha1.ConditionCleanupStuck,
		Status:             metav1.ConditionFalse,
		Reason:             reasonAsExpected,
		Message:            "No stuck deletion cleanup detected",
		ObservedGeneration: generation,
	})
}

// reconcileDeletionProtection enforces DS-24 Entry 1 (off by default, operator-overridable,
// recorded on instance) and DS-24 Entry 8 (stuck-cleanup warning after threshold without
// ever dropping finalizers because time elapsed).
// Returns (handled, result, err) where handled=true stops further reconciliation.
func (r *TerzoReconciler) reconcileDeletionProtection(
	ctx context.Context,
	key types.NamespacedName,
	instance *databasev1alpha1.Terzo,
	now time.Time,
) (bool, ctrl.Result, error) {
	protected := isDeletionProtectionEnabled(instance)
	hasFin := controllerutil.ContainsFinalizer(instance, deletionProtectionFinalizer)

	if !instance.DeletionTimestamp.IsZero() {
		if !hasFin {
			return true, ctrl.Result{}, nil
		}
		if !protected {
			controllerutil.RemoveFinalizer(instance, deletionProtectionFinalizer)
			if err := r.Update(ctx, instance); err != nil {
				return true, ctrl.Result{}, fmt.Errorf("remove deletion protection finalizer: %w", err)
			}
			return true, ctrl.Result{}, nil
		}

		threshold := effectiveStuckCleanupSeconds(instance.Spec.StuckCleanupWarningSeconds)
		stuck, elapsed := evaluateStuckCleanup(instance.DeletionTimestamp, threshold, now)
		msg := fmt.Sprintf("deletion of Terzo %s is blocked because spec.deletionProtection is true; set spec.deletionProtection=false to allow deletion", instance.Name)
		logf.FromContext(ctx).WithValues("terzo", key).Info("instance deletion blocked by deletionProtection", "elapsed", elapsed.Truncate(time.Second))
		if !hasDegradedReasonAndMessage(instance.Status.Conditions, reasonDeletionProtected, msg) {
			r.event(instance, corev1.EventTypeWarning, reasonDeletionProtected, msg)
		}
		if stuck {
			prevStuck := apimeta.FindStatusCondition(instance.Status.Conditions, databasev1alpha1.ConditionCleanupStuck)
			if prevStuck == nil || prevStuck.Status != metav1.ConditionTrue {
				r.event(instance, corev1.EventTypeWarning, reasonCleanupStuck,
					fmt.Sprintf("Deletion of Terzo %s has been blocked for %s (>= %ds) by deletionProtection; finalizer retained",
						instance.Name, elapsed.Truncate(time.Second), threshold))
			}
		}
		if err := r.updateStatus(ctx, key, func(status *databasev1alpha1.TerzoStatus) {
			status.ObservedGeneration = instance.Generation
			status.DeletionProtection = true
			status.EffectiveRetentionPolicy = retentionPolicy(instance)
			status.EffectiveStuckCleanupWarningSeconds = threshold
			apimeta.SetStatusCondition(&status.Conditions, metav1.Condition{
				Type: databasev1alpha1.ConditionDegraded, Status: metav1.ConditionTrue,
				Reason: reasonDeletionProtected, Message: msg, ObservedGeneration: instance.Generation,
			})
			setCleanupStuckCondition(&status.Conditions, stuck, elapsed, threshold, instance.Generation)
		}); err != nil {
			return true, ctrl.Result{}, err
		}
		return true, ctrl.Result{RequeueAfter: requeuePrerequisiteDelay}, nil
	}

	if protected && !hasFin {
		controllerutil.AddFinalizer(instance, deletionProtectionFinalizer)
		if err := r.Update(ctx, instance); err != nil {
			return true, ctrl.Result{}, fmt.Errorf("add deletion protection finalizer: %w", err)
		}
	} else if !protected && hasFin {
		controllerutil.RemoveFinalizer(instance, deletionProtectionFinalizer)
		if err := r.Update(ctx, instance); err != nil {
			return true, ctrl.Result{}, fmt.Errorf("remove disabled deletion protection finalizer: %w", err)
		}
	}
	return false, ctrl.Result{}, nil
}

// checkRetainedPVCGuard enforces DS-24 Entry 3: creating a new same-name Terzo
// instance while a retained data-<name>-0 PVC already exists in the namespace
// is visibly refused unless spec.storage.adoptExistingPVC is explicitly true.
func (r *TerzoReconciler) checkRetainedPVCGuard(
	ctx context.Context,
	key types.NamespacedName,
	instance *databasev1alpha1.Terzo,
) (*ctrl.Result, error) {
	existingSts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, key, existingSts); err == nil {
		// StatefulSet already exists; PVC belongs to this active instance.
		return nil, nil
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("check existing StatefulSet before retained PVC guard: %w", err)
	}

	pvcName := dataPVCName(instance.Name)
	pvc := &corev1.PersistentVolumeClaim{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: instance.Namespace, Name: pvcName}, pvc); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("check retained PVC %s: %w", pvcName, err)
	}

	if !instance.Spec.Storage.AdoptExistingPVC {
		msg := fmt.Sprintf(
			"retained PersistentVolumeClaim %s already exists for new Terzo instance %s; delete the PVC or set spec.storage.adoptExistingPVC=true to explicitly adopt it (DS-24 Entry 3)",
			pvcName, instance.Name,
		)
		return r.blockPrerequisiteWithReason(ctx, key, instance, reasonRetainedPVCExists, msg)
	}

	r.event(instance, corev1.EventTypeNormal, reasonRetainedPVCAdopted,
		fmt.Sprintf("Explicitly adopting retained PersistentVolumeClaim %s per spec.storage.adoptExistingPVC=true", pvcName))
	return nil, nil
}
