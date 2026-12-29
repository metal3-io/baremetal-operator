package controllers

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/metal3-io/baremetal-operator/pkg/features"
	. "github.com/metal3-io/baremetal-operator/pkg/logging"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	retryCount = 3
)

// hostStateMachine is a finite state machine that manages transitions between
// the states of a BareMetalHost.
type hostStateMachine struct {
	Host        *metal3api.BareMetalHost
	NextState   metal3api.ProvisioningState
	Reconciler  *BareMetalHostReconciler
	Provisioner provisioner.Provisioner
	haveCreds   bool
}

func newHostStateMachine(host *metal3api.BareMetalHost,
	reconciler *BareMetalHostReconciler,
	provisioner provisioner.Provisioner,
	haveCreds bool) *hostStateMachine {
	currentState := host.Status.Provisioning.State
	r := hostStateMachine{
		Host:        host,
		NextState:   currentState, // Remain in current state by default
		Reconciler:  reconciler,
		Provisioner: provisioner,
		haveCreds:   haveCreds,
	}
	return &r
}

type stateHandler func(context.Context, *reconcileInfo) actionResult

func (hsm *hostStateMachine) handlers() map[metal3api.ProvisioningState]stateHandler {
	return map[metal3api.ProvisioningState]stateHandler{
		metal3api.StateNone:                    hsm.handleNone,
		metal3api.StateUnmanaged:               hsm.handleUnmanaged,
		metal3api.StateRegistering:             hsm.handleRegistering,
		metal3api.StateInspecting:              hsm.handleInspecting,
		metal3api.StateExternallyProvisioned:   hsm.handleExternallyProvisioned,
		metal3api.StateMatchProfile:            hsm.handleMatchProfile, // Backward compatibility, remove eventually
		metal3api.StatePreparing:               hsm.handlePreparing,
		metal3api.StateAvailable:               hsm.handleAvailable,
		metal3api.StateReady:                   hsm.handleAvailable,
		metal3api.StateProvisioning:            hsm.handleProvisioning,
		metal3api.StateProvisioned:             hsm.handleProvisioned,
		metal3api.StateDeprovisioning:          hsm.handleDeprovisioning,
		metal3api.StatePoweringOffBeforeDelete: hsm.handlePoweringOffBeforeDelete,
		metal3api.StateDeleting:                hsm.handleDeleting,
	}
}

func recordStateBegin(host *metal3api.BareMetalHost, state metal3api.ProvisioningState, time metav1.Time) {
	if nextMetric := host.OperationMetricForState(state); nextMetric != nil {
		if nextMetric.Start.IsZero() || !nextMetric.End.IsZero() {
			*nextMetric = metal3api.OperationMetric{
				Start: time,
			}
		}
	}
}

func recordStateEnd(info *reconcileInfo, host *metal3api.BareMetalHost, state metal3api.ProvisioningState, time metav1.Time) (changed bool) {
	if prevMetric := host.OperationMetricForState(state); prevMetric != nil {
		if !prevMetric.Start.IsZero() && prevMetric.End.IsZero() {
			prevMetric.End = time
			info.postSaveCallbacks = append(info.postSaveCallbacks, func() {
				observer := stateTime[state].With(hostMetricLabels(info.request))
				observer.Observe(prevMetric.Duration().Seconds())
			})
			changed = true
		}
	}
	return
}

func (hsm *hostStateMachine) ensureCapacity(ctx context.Context, info *reconcileInfo, state metal3api.ProvisioningState) actionResult {
	hasCapacity, err := hsm.Provisioner.HasCapacity(ctx)
	if err != nil {
		return actionError{fmt.Errorf("failed to determine current provisioner capacity: %w", err)}
	}

	if !hasCapacity {
		return recordActionDelayed(info, state, hsm.Provisioner.ProvisioningLimit())
	}

	return nil
}

func (hsm *hostStateMachine) updateHostStateFrom(ctx context.Context, initialState metal3api.ProvisioningState,
	info *reconcileInfo) actionResult {
	if hsm.NextState != initialState {
		// Check if there is a free slot available when trying to
		// (de)provision an host - if not the action will be delayed.
		// The check is limited to only the (de)provisioning states to
		// avoid putting an excessive pressure on the provisioner
		switch hsm.NextState {
		case metal3api.StateInspecting, metal3api.StateProvisioning,
			metal3api.StateDeprovisioning:
			if actionRes := hsm.ensureCapacity(ctx, info, hsm.NextState); actionRes != nil {
				return actionRes
			}
		default:
		}

		info.log.Info("changing provisioning state",
			"old", initialState,
			"new", hsm.NextState)
		now := metav1.Now()
		recordStateEnd(info, hsm.Host, initialState, now)
		recordStateBegin(hsm.Host, hsm.NextState, now)
		info.postSaveCallbacks = append(info.postSaveCallbacks, func() {
			stateChanges.With(stateChangeMetricLabels(initialState, hsm.NextState)).Inc()
		})
		hsm.Host.Status.Provisioning.State = hsm.NextState
		// Here we assume that if we're being asked to change the
		// state, the return value of ReconcileState (our caller) is
		// set up to ensure the change in the host is written back to
		// the API. That means we can safely update any status fields
		// along with the state.
		switch hsm.NextState {
		case metal3api.StateRegistering,
			metal3api.StateInspecting,
			metal3api.StateProvisioning:
			// TODO: When the user-selectable profile field is
			// removed, move saveHostProvisioningSettings() from the
			// controller to this point. We can't move it yet because
			// it needs error handling logic that we can't support in
			// this function.
			if updateBootModeStatus(hsm.Host) {
				info.log.V(VerbosityLevelDebug).Info("saving boot mode",
					"newMode", hsm.Host.Status.Provisioning.BootMode)
			}
		default:
		}
	}

	return nil
}

func (hsm *hostStateMachine) checkDelayedHost(ctx context.Context, info *reconcileInfo) actionResult {
	// Cleanup does not need a provisioning slot, even if the host was delayed
	// before deletion was requested.
	switch info.host.Status.Provisioning.State {
	case metal3api.StatePoweringOffBeforeDelete, metal3api.StateDeleting:
		return nil
	default:
	}

	// Check if there's a free slot for hosts that have been previously delayed
	if info.host.Status.OperationalStatus == metal3api.OperationalStatusDelayed {
		if actionRes := hsm.ensureCapacity(ctx, info, info.host.Status.Provisioning.State); actionRes != nil {
			return actionRes
		}

		// A slot is available, let's cleanup the status and retry
		clearError(info.host)
		return actionUpdate{}
	}

	// Make sure the check is re-applied when provisioning an
	// host not yet tracked by the provisioner
	switch info.host.Status.Provisioning.State {
	case metal3api.StateInspecting, metal3api.StateProvisioning,
		metal3api.StateDeprovisioning:
		if actionRes := hsm.ensureCapacity(ctx, info, info.host.Status.Provisioning.State); actionRes != nil {
			return actionRes
		}
	default:
	}

	return nil
}

func (hsm *hostStateMachine) ReconcileState(ctx context.Context, info *reconcileInfo) (actionRes actionResult) {
	initialState := hsm.Host.Status.Provisioning.State

	defer func() {
		if overrideAction := hsm.updateHostStateFrom(ctx, initialState, info); overrideAction != nil {
			actionRes = overrideAction
		}
	}()

	deleteInitiated := hsm.checkInitiateDelete(info.log)
	// Persist removal of a stale capacity delay before running cleanup. Use
	// NextState so hosts entering cleanup are updated in the same reconcile.
	switch hsm.NextState {
	case metal3api.StatePoweringOffBeforeDelete, metal3api.StateDeleting:
		if hsm.Host.Status.OperationalStatus == metal3api.OperationalStatusDelayed {
			status := metal3api.OperationalStatusOK
			if hsm.Host.Status.ErrorType != "" {
				status = metal3api.OperationalStatusError
			}
			hsm.Host.SetOperationalStatus(status)
			return actionUpdate{}
		}
	default:
	}

	if deleteInitiated {
		info.log.V(VerbosityLevelDebug).Info("initiating host deletion")
		return actionComplete{}
	}

	if detachedResult := hsm.checkDetachedHost(ctx, info); detachedResult != nil {
		return detachedResult
	}

	if delayedResult := hsm.checkDelayedHost(ctx, info); delayedResult != nil {
		return delayedResult
	}

	if registerResult := hsm.ensureRegistered(ctx, info); registerResult != nil {
		hostRegistrationRequired.Inc()
		return registerResult
	}

	if stateHandler, found := hsm.handlers()[initialState]; found {
		return stateHandler(ctx, info)
	}

	info.log.Info("no handler found for state",
		LogFieldProvisioningState, initialState)
	return actionError{fmt.Errorf("no handler found for state \"%s\"", initialState)}
}

func updateBootModeStatus(host *metal3api.BareMetalHost) bool {
	// Make sure we have saved the current boot mode value.
	bootMode := host.BootMode()
	if bootMode == host.Status.Provisioning.BootMode {
		return false
	}
	host.Status.Provisioning.BootMode = bootMode
	return true
}

func (hsm *hostStateMachine) checkInitiateDelete(log logr.Logger) bool {
	if hsm.Host.DeletionTimestamp.IsZero() {
		// Delete not requested
		return false
	}

	// A host is treated as detached for deletion purposes as soon as the
	// detached annotation is present, not only once the operational status has
	// caught up. Otherwise a delete requested in the window before the status
	// flips falls through to deprovisioning, which talks to the provisioner the
	// detach was meant to avoid and stalls the delete behind the 10-minute
	// detached slow poll (issue #3213).
	if hsm.NextState != metal3api.StateDeleting &&
		(hsm.Host.OperationalStatus() == metal3api.OperationalStatusDetached || hasDetachedAnnotation(hsm.Host)) {
		if delayDeleteForDetachedHost(hsm.Host) {
			log.Info("delaying detached host deletion")
			deleteDelayedForDetached.Inc()
			return false
		}
		log.Info("requested deletion of a detached host, skipping power off and deprovisioning", "currentState", hsm.NextState)
		hsm.NextState = metal3api.StateDeleting
		return true
	}

	switch hsm.NextState {
	default:
		hsm.NextState = metal3api.StatePoweringOffBeforeDelete
	case metal3api.StateRegistering, metal3api.StateUnmanaged, metal3api.StateNone:
		// Skip the power off before delete
		hsm.NextState = metal3api.StateDeleting
	case metal3api.StateProvisioning, metal3api.StateProvisioned:
		hsm.NextState = metal3api.StateDeprovisioning
	case metal3api.StateDeprovisioning:
		if hsm.Host.Status.ErrorType == metal3api.RegistrationError && hsm.Host.Status.ErrorCount > 3 {
			hsm.NextState = metal3api.StateDeleting
			return true
		}
		// Allow state machine to run to continue deprovisioning.
		return false
	case metal3api.StateDeleting:
		// Already in deleting state. Allow state machine to run.
		return false
	case metal3api.StatePoweringOffBeforeDelete:
		if hsm.Host.Status.ErrorType == metal3api.RegistrationError && hsm.Host.Status.ErrorCount > 3 {
			hsm.NextState = metal3api.StateDeleting
			return true
		}
		// Already in powering off state. Allow state machine to run.
		return false
	}
	return true
}

// skipReconcileSubresource checks if the applied annotations and status
// prevent a subresource (HFS/HFC) from being reconciled.
func skipReconcileSubresource(host *metal3api.BareMetalHost, logger logr.Logger) bool {
	switch host.Status.Provisioning.State {
	case "", metal3api.StateUnmanaged:
		logger.Info("host is unmanaged or not yet enrolled, skipping reconcile")
		return true
	default:
	}

	if host.Status.OperationalStatus == metal3api.OperationalStatusDetached || hasDetachedAnnotation(host) {
		logger.Info("host is currently detached, skipping reconcile")
		return true
	}

	if _, ok := host.Annotations[metal3api.PausedAnnotation]; ok {
		logger.Info("host is currently paused, skipping reconcile")
		return true
	}

	return false
}

func (hsm *hostStateMachine) checkDetachedHost(ctx context.Context, info *reconcileInfo) (result actionResult) {
	// If the detached annotation is set we remove any host from the
	// provisioner and take no further action
	// Note this doesn't change the current state, only the OperationalStatus
	if hasDetachedAnnotation(hsm.Host) {
		// Only allow detaching hosts in Provisioned/ExternallyProvisioned/Ready/Available states unless forced
		switch info.host.Status.Provisioning.State {
		case metal3api.StateProvisioned, metal3api.StateExternallyProvisioned, metal3api.StateReady, metal3api.StateAvailable:
			return hsm.Reconciler.detachHost(ctx, hsm.Provisioner, info, false)
		case metal3api.StateDeleting:
			// No point in detaching a host that is being deleted already
		default:
			annotation, err := getDetachedAnnotation(hsm.Host)
			if err != nil {
				// FIXME(dtantsur): ignoring errors is not great and can cause a lot of confusion.
				// However, we even document (in https://book.metal3.io/bmo/detached_annotation.html)
				// that the value can be anything, so starting failing is a breaking change.
				info.log.Error(err, "ignoring detached annotation value")
			}
			if annotation != nil && annotation.Force {
				info.log.Info("forcing detach of host", LogFieldProvisioningState, info.host.Status.Provisioning.State)
				return hsm.Reconciler.detachHost(ctx, hsm.Provisioner, info, true)
			}
			info.log.V(VerbosityLevelDebug).Info("host cannot be detached yet, waiting for the current operation to finish",
				LogFieldProvisioningState, info.host.Status.Provisioning.State)
		}
	}
	if info.host.Status.ErrorType == metal3api.DetachError {
		clearError(info.host)
		hsm.Host.Status.ErrorCount = 0
		info.log.V(VerbosityLevelDebug).Info("removed detach error")
		return actionUpdate{}
	}
	if info.host.OperationalStatus() == metal3api.OperationalStatusDetached {
		newStatus := metal3api.OperationalStatusOK
		if info.host.Status.ErrorType != "" {
			newStatus = metal3api.OperationalStatusError
		}
		info.host.SetOperationalStatus(newStatus)
		info.log.V(VerbosityLevelDebug).Info("removed detached status")
		return actionUpdate{}
	}
	return nil
}

func (hsm *hostStateMachine) ensureRegistered(ctx context.Context, info *reconcileInfo) (result actionResult) {
	if !hsm.haveCreds {
		// If we are in the process of deletion (which may start with
		// deprovisioning) and we have been unable to obtain any credentials,
		// don't attempt to re-register the Host as this will always fail.
		return nil
	}

	switch hsm.NextState {
	case metal3api.StateNone, metal3api.StateUnmanaged:
		// We haven't yet reached the Registration state, so don't attempt
		// to register the Host.
		return result
	case metal3api.StateMatchProfile:
		// Backward compatibility, remove eventually
		return result
	case metal3api.StateDeleting:
		// In the deleting state the whole idea is to de-register the host
		return result
	case metal3api.StateRegistering:
	default:
		if hsm.Host.Status.ErrorType == metal3api.RegistrationError ||
			!hsm.Host.Status.GoodCredentials.Match(*info.bmcCredsSecret) {
			info.log.Info("retrying registration",
				"lastError", hsm.Host.Status.ErrorMessage)
			recordStateBegin(hsm.Host, metal3api.StateRegistering, metav1.Now())
		}
	}

	result = hsm.Reconciler.registerHost(ctx, hsm.Provisioner, info)
	_, complete := result.(actionComplete)
	if (result == nil || complete) &&
		hsm.NextState != metal3api.StateRegistering {
		if recordStateEnd(info, hsm.Host, metal3api.StateRegistering, metav1.Now()) {
			result = actionUpdate{}
		}
	}
	if complete {
		result = actionUpdate{}
	}
	return result
}

func (hsm *hostStateMachine) handleNone(_ context.Context, info *reconcileInfo) actionResult {
	// No state is set, so immediately move to either Registering or Unmanaged
	if hsm.Host.HasBMCDetails() {
		hsm.NextState = metal3api.StateRegistering
	} else {
		info.publishEvent("Discovered", "Discovered host with no BMC details")
		hsm.Host.SetOperationalStatus(metal3api.OperationalStatusDiscovered)
		hsm.NextState = metal3api.StateUnmanaged
		hostUnmanaged.Inc()
	}
	return actionComplete{}
}

func (hsm *hostStateMachine) handleUnmanaged(ctx context.Context, info *reconcileInfo) actionResult {
	actResult := hsm.Reconciler.actionUnmanaged(ctx, hsm.Provisioner, info)
	if _, complete := actResult.(actionComplete); complete {
		hsm.NextState = metal3api.StateRegistering
	}
	return actResult
}

func (hsm *hostStateMachine) handleRegistering(_ context.Context, _ *reconcileInfo) actionResult {
	// Getting to the state handler at all means we have successfully
	// registered using the current BMC credentials, so we can move to the
	// next state. We will not return to the Registering state, even
	// if the credentials change and the Host must be re-registered.
	if hsm.Host.Spec.ExternallyProvisioned {
		hsm.NextState = metal3api.StateExternallyProvisioned
	} else if hsm.Host.InspectionDisabled() {
		hsm.NextState = metal3api.StatePreparing
	} else {
		hsm.NextState = metal3api.StateInspecting
	}
	hsm.Host.Status.ErrorCount = 0
	return actionComplete{}
}

func (hsm *hostStateMachine) handleInspecting(ctx context.Context, info *reconcileInfo) actionResult {
	actResult := hsm.Reconciler.actionInspecting(ctx, hsm.Provisioner, info)
	if _, complete := actResult.(actionComplete); complete {
		hsm.NextState = metal3api.StatePreparing
		hsm.Host.Status.ErrorCount = 0
	}
	return actResult
}

func (hsm *hostStateMachine) handleMatchProfile(_ context.Context, _ *reconcileInfo) actionResult {
	// Backward compatibility, remove eventually
	hsm.NextState = metal3api.StatePreparing
	hsm.Host.Status.ErrorCount = 0
	return actionComplete{}
}

func (hsm *hostStateMachine) handleExternallyProvisioned(ctx context.Context, info *reconcileInfo) actionResult {
	if hsm.Host.Spec.ExternallyProvisioned {
		// ErrorCount is cleared when appropriate inside actionManageSteadyState
		return hsm.Reconciler.actionManageSteadyState(ctx, hsm.Provisioner, info)
	}

	// The host is exiting externally provisioned at this point.
	// Set image and customDeploy in status to prevent unconditional deprovisioning.
	if hsm.Host.Spec.Image != nil {
		hsm.Host.Status.Provisioning.Image = *hsm.Host.Spec.Image
	}
	if hsm.Host.Spec.CustomDeploy != nil {
		hsm.Host.Status.Provisioning.CustomDeploy = hsm.Host.Spec.CustomDeploy.DeepCopy()
	}

	// Move to Provisioned. If image and customDeploy are not set, deprovisioning will start on the next reconciliation.
	hsm.NextState = metal3api.StateProvisioned
	return actionComplete{}
}

func (hsm *hostStateMachine) handlePreparing(ctx context.Context, info *reconcileInfo) actionResult {
	actResult := hsm.Reconciler.actionPreparing(ctx, hsm.Provisioner, info)
	if _, complete := actResult.(actionComplete); complete {
		hsm.Host.Status.ErrorCount = 0
		hsm.NextState = metal3api.StateAvailable
	}
	return actResult
}

func (hsm *hostStateMachine) handleAvailable(ctx context.Context, info *reconcileInfo) actionResult {
	if hsm.Host.Spec.ExternallyProvisioned {
		hsm.NextState = metal3api.StateExternallyProvisioned
		clearHostProvisioningSettings(info.host)
		return actionComplete{}
	}

	if inspectionRefreshRequested(hsm.Host) {
		hsm.NextState = metal3api.StateInspecting
		return actionComplete{}
	}

	if dirty, _, err := getHostProvisioningSettings(info.host, info); err != nil {
		return actionError{err}
	} else if dirty {
		hsm.NextState = metal3api.StatePreparing
		return actionComplete{}
	}

	// Check if hostFirmwareSettings have changed
	if dirty, _, err := hsm.Reconciler.getHostFirmwareSettings(ctx, info); err != nil {
		return actionError{err}
	} else if dirty {
		hsm.NextState = metal3api.StatePreparing
		return actionComplete{}
	}

	// Check if hostFirmwareComponents have changed
	if dirty, _, err := hsm.Reconciler.getHostFirmwareComponents(ctx, info); err != nil {
		return actionError{err}
	} else if dirty {
		hsm.NextState = metal3api.StatePreparing
		return actionComplete{}
	}

	if info.host.Spec.Image == nil || info.host.Spec.Image.URL == "" {
		if info.host.Status.ProvisioningFailCount > 0 {
			info.log.Info("host is available with no image requested, resetting provisioning fail count")
			info.host.Status.ProvisioningFailCount = 0
			info.host.Status.LastAttemptedImage = nil
		}
	}

	// ErrorCount is cleared when appropriate inside actionManageAvailable
	actResult := hsm.Reconciler.actionManageAvailable(ctx, hsm.Provisioner, info)
	if _, complete := actResult.(actionComplete); complete {
		// Block provisioning if network interfaces are not valid for the current BMH generation.
		if features.CurrentFeatureGate.Enabled(features.FeatureIronicNetworking) && len(hsm.Host.Spec.NetworkInterfaces) > 0 {
			cond := meta.FindStatusCondition(hsm.Host.Status.Conditions, metal3api.NetworkInterfacesValidCondition)
			if cond == nil || cond.Status != metav1.ConditionTrue || cond.ObservedGeneration != hsm.Host.Generation {
				reason, message := "Pending", "validation has not run yet"
				if cond != nil {
					reason, message = cond.Reason, cond.Message
				}
				info.log.Info("waiting for network interfaces to become valid before provisioning",
					"reason", reason, "message", message)
				return actionContinue{hostErrorRetryDelay}
			}
		}
		hsm.NextState = metal3api.StateProvisioning
	}
	return actResult
}

func (hsm *hostStateMachine) provisioningCancelled() bool {
	if hsm.Host.Spec.CustomDeploy != nil && hsm.Host.Spec.CustomDeploy.Method != "" {
		if hsm.Host.Status.Provisioning.CustomDeploy != nil && hsm.Host.Status.Provisioning.CustomDeploy.Method != "" &&
			hsm.Host.Spec.CustomDeploy.Method != hsm.Host.Status.Provisioning.CustomDeploy.Method {
			return true
		}
		// At this point spec.CustomDeploy value didn't change (and it's not empty). Only a discrepancy in the Image
		// could require a deprovisioning, but if it isn't set or empty then is fine
		if hsm.Host.Status.Provisioning.Image.URL != "" &&
			(hsm.Host.Spec.Image == nil ||
				hsm.Host.Spec.Image.URL != hsm.Host.Status.Provisioning.Image.URL) {
			return true
		}

		return false
	} else if hsm.Host.Status.Provisioning.CustomDeploy != nil && hsm.Host.Status.Provisioning.CustomDeploy.Method != "" {
		return true
	}

	return hsm.imageProvisioningCancelled()
}

func (hsm *hostStateMachine) imageProvisioningCancelled() bool {
	if hsm.Host.Spec.Image == nil {
		return true
	}
	if hsm.Host.Spec.Image.URL == "" {
		return true
	}
	if hsm.Host.Status.Provisioning.Image.URL == "" {
		return false
	}
	if hsm.Host.Spec.Image.URL != hsm.Host.Status.Provisioning.Image.URL {
		return true
	}
	return false
}

func (hsm *hostStateMachine) handleProvisioning(ctx context.Context, info *reconcileInfo) actionResult {
	// Any recorded provisioning error normally aborts into deprovisioning.
	// SecretAccessError waits for the Secret and stays in provisioning, so it
	// does not count as a provisioning failure. A cancelled provision no
	// longer needs that Secret: clear the retryable status before counting
	// so it is not carried into deprovisioning. Fatal errors are left alone.
	if hsm.fatalProvisioningError() || hsm.provisioningCancelled() {
		// actionComplete is always dirty, so a cleared status is saved.
		clearRetryableSecretAccessStatus(hsm.Host)
		if hsm.Host.Status.ErrorType != "" {
			hsm.Host.Status.ProvisioningFailCount++
			info.log.Info("provisioning failed, incrementing fail count",
				"provisioningFailCount", hsm.Host.Status.ProvisioningFailCount)
		}
		hsm.NextState = metal3api.StateDeprovisioning
		return actionComplete{}
	}

	// Snapshot the image spec before invoking the provisioner so that
	// LastAttemptedImage reflects what was actually attempted, not what
	// the spec contains when a prior error is processed on a later reconcile.
	if hsm.Host.Spec.Image != nil {
		hsm.Host.Status.LastAttemptedImage = hsm.Host.Spec.Image.DeepCopy()
	}

	actResult := hsm.Reconciler.actionProvisioning(ctx, hsm.Provisioner, info)
	if _, complete := actResult.(actionComplete); complete {
		hsm.NextState = metal3api.StateProvisioned
		hsm.Host.Status.ErrorCount = 0
		hsm.Host.Status.ProvisioningFailCount = 0
	}
	return actResult
}

// fatalProvisioningError reports whether the current status error should abort
// provisioning. Empty means there is nothing to abort on. SecretAccessError is
// retried in place.
func (hsm *hostStateMachine) fatalProvisioningError() bool {
	if hsm.Host.Status.ErrorType == "" || hsm.Host.Status.ErrorType == metal3api.SecretAccessError {
		return false
	}
	return true
}

func (hsm *hostStateMachine) handleProvisioned(ctx context.Context, info *reconcileInfo) actionResult {
	if hsm.provisioningCancelled() {
		hsm.NextState = metal3api.StateDeprovisioning
		return actionComplete{}
	}

	// ErrorCount is cleared when appropriate inside actionManageSteadyState
	return hsm.Reconciler.actionManageSteadyState(ctx, hsm.Provisioner, info)
}

func (hsm *hostStateMachine) handleDeprovisioning(ctx context.Context, info *reconcileInfo) actionResult {
	actResult := hsm.Reconciler.actionDeprovisioning(ctx, hsm.Provisioner, info)

	if hsm.Host.DeletionTimestamp.IsZero() {
		if _, complete := actResult.(actionComplete); complete {
			hsm.NextState = metal3api.StateAvailable
			hsm.Host.Status.ErrorCount = 0
		}
	} else {
		switch r := actResult.(type) {
		case actionComplete:
			hsm.NextState = metal3api.StatePoweringOffBeforeDelete
			hsm.Host.Status.ErrorCount = 0
		case actionFailed:
			// If the provisioner gives up deprovisioning and
			// deletion has been requested, continue to delete.
			if hsm.Host.Status.ErrorCount > retryCount {
				info.log.Info("giving up on host clean up after 3 attempts, the host may still be operational and cause issues in your clusters - clean it up manually")
				hsm.NextState = metal3api.StatePoweringOffBeforeDelete
				info.postSaveCallbacks = append(info.postSaveCallbacks, deleteWithoutDeprov.Inc)
				return actionComplete{}
			}
		case actionError:
			if r.NeedsRegistration() && !hsm.haveCreds {
				// If the host is not registered as a node in Ironic and we
				// lack the credentials to deprovision it, just continue to
				// delete.
				hsm.NextState = metal3api.StateDeleting
				info.postSaveCallbacks = append(info.postSaveCallbacks, deleteWithoutPowerOff.Inc)
				return actionComplete{}
			}
		}
	}
	return actResult
}

func (hsm *hostStateMachine) handlePoweringOffBeforeDelete(ctx context.Context, info *reconcileInfo) actionResult {
	actResult := hsm.Reconciler.actionPowerOffBeforeDeleting(ctx, hsm.Provisioner, info)
	skipToDelete := func() actionResult {
		hsm.NextState = metal3api.StateDeleting
		info.postSaveCallbacks = append(info.postSaveCallbacks, deleteWithoutPowerOff.Inc)
		return actionComplete{}
	}

	switch r := actResult.(type) {
	case actionComplete:
		hsm.NextState = metal3api.StateDeleting
		hsm.Host.Status.ErrorCount = 0
		hsm.Host.Status.PoweredOn = false
	case actionFailed:
		// If the provisioner gives up deprovisioning and
		// deletion has been requested, continue to delete.
		if hsm.Host.Status.ErrorCount > retryCount {
			info.log.Info("giving up on host power off after 3 attempts")
			return skipToDelete()
		}
	case actionError:
		if r.NeedsRegistration() && !hsm.haveCreds {
			// If the host is not registered as a node in Ironic and we
			// lack the credentials to power it off, just continue to
			// delete.
			return skipToDelete()
		}
	}
	return actResult
}

func (hsm *hostStateMachine) handleDeleting(ctx context.Context, info *reconcileInfo) actionResult {
	return hsm.Reconciler.actionDeleting(ctx, hsm.Provisioner, info)
}
