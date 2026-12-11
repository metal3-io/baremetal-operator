/*
Copyright 2025 The Metal3 Authors.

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

package hostclaim

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/metal3-io/baremetal-operator/pkg/logging"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"
	"k8s.io/apimachinery/pkg/types"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"sigs.k8s.io/cluster-api/util/conditions"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

type Manager struct {
	client    client.Client
	HostClaim *metal3api.HostClaim
	Log       logr.Logger
	APIReader client.Reader
}

const (
	// PausedAnnotationValue is the value used to mark a BareMetalHost as paused by
	// a HostClaim.
	PausedAnnotationValue = "metal3.io/hostclaim"
	// Requeueing after 0 is in fact not requeuing.
	TerminalRequeueDelay time.Duration = 0
	// Standard delay when waiting for other to settle.
	HostClaimRequeueDelay = time.Second * 30
	// Small delay for an internal action.
	SmallRequeueDelay = time.Second
	// Small delay on conflict error.
	ConflictRequeueDelay = time.Millisecond * 100
	// Factor up to which the conflict requeue delay may be randomly increased.
	ConflictJitterFactor = 9.0
	// FailureDomainLabelName is a label name for FailureDomains.
	FailureDomainLabelName = "infrastructure.cluster.x-k8s.io/failure-domain"
	// HostClaimKind is the name of the kind.
	HostClaimKind = "HostClaim"
)

var (
	// An error used when there is no BMH satisfying the constraints.
	ErrNoAvailableBMH = errors.New("no available BareMetalHost")
	// ErrNoBMH is returned when no BareMetalHost is found.
	ErrNoBMH = errors.New("no BareMetalHost found")
)

type ManagerInterface interface {
	SetFinalizer()
	UnsetFinalizer()
	IsProvisioned() bool
	IsAssociated() bool
	SetConditionHostToFalse(string, string, string)
	SetConditionHostToTrue(string, string)
	Associate(context.Context) error
	Delete(context.Context) error
	Update(context.Context) error
}

// NewManager returns a new helper for managing a hostclaim.
func NewManager(client client.Client, log logr.Logger, claim *metal3api.HostClaim, apireader client.Reader) ManagerInterface {
	return &Manager{
		client:    client,
		HostClaim: claim,
		Log:       log,
		APIReader: apireader,
	}
}

// SetFinalizer sets finalizer on the hostClaim.
func (m *Manager) SetFinalizer() {
	if !controllerutil.ContainsFinalizer(m.HostClaim, metal3api.HostClaimFinalizer) {
		controllerutil.AddFinalizer(m.HostClaim, metal3api.HostClaimFinalizer)
	}
}

// UnsetFinalizer unsets finalizer on the hostClaim.
func (m *Manager) UnsetFinalizer() {
	controllerutil.RemoveFinalizer(m.HostClaim, metal3api.HostClaimFinalizer)
}

// IsProvisioned checks if the baremetalhost associated to the hostclaim is provisioned.
// This is visible in the Ready field of the status.
func (m *Manager) IsProvisioned() bool {
	return conditions.IsTrue(m.HostClaim, metal3api.ProvisionedCondition)
}

// IsAssociated checks that the host is marked as associated to a BMH.
func (m *Manager) IsAssociated() bool {
	return m.HostClaim.Status.BareMetalHost != nil
}

// SetConditionHostToFalse sets Host condition status to False.
func (m *Manager) SetConditionHostToFalse(
	t string,
	reason string,
	message string,
) {
	conditions.Set(m.HostClaim, metav1.Condition{Type: t, Status: metav1.ConditionFalse, Reason: reason, Message: message})
}

// SetConditionHostToFalse sets Host condition status to False.
func (m *Manager) SetConditionHostToTrue(
	t string,
	reason string,
) {
	conditions.Set(m.HostClaim, metav1.Condition{Type: t, Status: metav1.ConditionTrue, Reason: reason, Message: ""})
}

// Associate associates a BareMetalHost to the HostClaim. It chooses a BareMetalHost in a namespace that accepts
// the current claim (through HostDeployPolicy) and that fulfills the constraints set in the claim.
// If no suitable host was found, returns a requeueAfterDelay error so that the controller can request a requeue
// after a delay.
// If a suitable host is found, update its consumer ref, to ensure it is booked. If an error
// prevents the update of the status of the claim at the end of the reconciliation logic, the choice logic will
// ensure that the BareMetalHost already marked is chosen.
func (m *Manager) Associate(ctx context.Context) error {
	m.Log.Info("Associating host")

	// load and validate the config
	if m.HostClaim == nil {
		// Should have been picked earlier. Do not requeue
		m.Log.Info("No hostclaim in Associate")
		return nil
	}

	if m.isDisassociationBlocked() {
		m.Log.Info("HostClaim is marked as disassociated; waiting for manual review before reassociating")
		// markDisassociated already set a more informative condition (naming the lost
		// BareMetalHost) when the label was first applied; don't stomp it with a generic one on
		// every subsequent reconcile. Only set a fallback message if the condition isn't already
		// in that state, e.g. the label was set by hand on a HostClaim that was never associated.
		if existing := conditions.Get(m.HostClaim, metal3api.AssociatedCondition); existing == nil ||
			existing.Reason != metal3api.UnexpectedDisassociationReason {
			m.SetConditionHostToFalse(
				metal3api.AssociatedCondition, metal3api.UnexpectedDisassociationReason,
				fmt.Sprintf("Manual intervention required: remove the %s label to allow reassociation",
					metal3api.DisassociatedLabel))
		}
		// HostClaim reconciliation will not proceed further unless the label is removed.
		return RequeueAfterError{RequeueAfter: TerminalRequeueDelay}
	}

	bmh, err := m.chooseBMH(ctx)
	if err != nil {
		if ok, _ := IsRequeueAfterError(err); !ok {
			m.SetConditionHostToFalse(
				metal3api.AssociatedCondition, metal3api.NoBareMetalHostReason,
				"Failed to pick a BaremetalHost for the Host")
		}
		if errors.Is(err, ErrNoAvailableBMH) {
			m.Log.Info("No available host found. Requeuing.")
			m.SetConditionHostToFalse(
				metal3api.AssociatedCondition, metal3api.NoBareMetalHostReason,
				"No available host found: requeuing.")
			return RequeueAfterError{RequeueAfter: HostClaimRequeueDelay}
		}
		return err
	}
	m.Log.Info("Associating hostClaim with host", LogFieldHostName, bmh.Name, LogFieldHostNamespace, bmh.Namespace)

	// First we record the association in the BMH. If we fail, we must redo the
	// whole selection process.
	bmh.Spec.ConsumerRef = &corev1.ObjectReference{
		Kind:       HostClaimKind,
		Name:       m.HostClaim.Name,
		Namespace:  m.HostClaim.Namespace,
		APIVersion: metal3api.GroupVersion.Identifier(),
	}

	if err = m.client.Update(ctx, bmh); err != nil {
		m.Log.Error(err, "Error while updating the consumerRef on BMH")
		m.SetConditionHostToFalse(
			metal3api.AssociatedCondition, metal3api.BareMetalHostNotSynchronizedReason,
			"Failed to set consumer Reference on BareMetalHost")
		return hideConflictError(err)
	}

	// Then we record the commitment to this given BMH.
	m.HostClaim.Status.BareMetalHost = &metal3api.ObjectReference{
		Namespace: bmh.Namespace,
		Name:      bmh.Name,
	}

	// From here the hostClaim is definitely associated
	m.SetConditionHostToTrue(metal3api.AssociatedCondition, metal3api.BareMetalHostAssociatedReason)

	return nil
}

// Delete removes the link between the HostClaim and the associated BareMetalHost.
func (m *Manager) Delete(ctx context.Context) error {
	bmh, err := m.getAssociatedBMH(ctx)
	if err != nil {
		if errors.Is(err, ErrNoBMH) {
			m.Log.Info("BareMetalHost not found for host - finished deleting HostClaim")
			return nil
		}
		m.Log.Error(err, "Error while fetching BareMetalHost during HostClaim deletion")
		return err
	}

	log := m.Log.WithValues(LogFieldHostName, bmh.Name, LogFieldHostNamespace, bmh.Namespace)
	// getAssociatedBMH checked that ConsumerRef is non-nil and points back to the claim.
	// We don't re-check here.
	bmhUpdated := false

	if bmh.Spec.Image != nil {
		bmh.Spec.Image = nil
		bmhUpdated = true
	}

	if bmh.Spec.CustomDeploy != nil {
		bmh.Spec.CustomDeploy = nil
		bmhUpdated = true
	}

	if bmh.Spec.Online {
		bmh.Spec.Online = false
		bmhUpdated = true
	}

	if bmhUpdated {
		if err = m.client.Update(ctx, bmh); err != nil {
			return hideConflictError(err)
		}

		log.Info("Deprovisioning BaremetalHost, requeuing")
		return RequeueAfterError{RequeueAfter: SmallRequeueDelay}
	}

	waiting := true
	switch bmh.Status.Provisioning.State {
	case metal3api.StateRegistering,
		metal3api.StateMatchProfile, metal3api.StateInspecting,
		metal3api.StateReady, metal3api.StateAvailable, metal3api.StateNone,
		metal3api.StateUnmanaged, metal3api.StatePreparing:
		// Host is not provisioned.
		waiting = false
	case metal3api.StateExternallyProvisioned:
		// We have no control over provisioning, so just wait until the
		// host is powered off.
		waiting = bmh.Status.PoweredOn
	case metal3api.StateProvisioning, metal3api.StateProvisioned,
		metal3api.StateDeprovisioning, metal3api.StatePoweringOffBeforeDelete, metal3api.StateDeleting:
	}
	if waiting {
		log.Info("Deprovisioning BaremetalHost, requeuing until available",
			LogFieldProvisioningState, bmh.Status.Provisioning.State,
			LogFieldPoweredOn, bmh.Status.PoweredOn)
		return RequeueAfterError{RequeueAfter: HostClaimRequeueDelay}
	}

	// getAssociatedBMH checked that bmh.Spec.ConsumerRef points to this hostClaim.
	bmh.Spec.ConsumerRef = nil
	if err := m.client.Update(ctx, bmh); err != nil {
		log.Error(err, "Error during removal of BareMetalHost consumerRef")
		return hideConflictError(err)
	}

	log.Info("finished deleting HostClaim")
	return nil
}

// Update updates a hostclaim and is invoked by the HostClaim Controller.
func (m *Manager) Update(ctx context.Context) error {
	m.Log.V(VerbosityLevelDebug).Info("Updating HostClaim")

	bmh, err := m.getAssociatedBMH(ctx)
	if err != nil {
		if errors.Is(err, ErrNoBMH) {
			lostRef := m.HostClaim.Status.BareMetalHost
			m.clearDisassociatedHostClaim()
			if lostRef != nil && !m.autoRecoverDisassociation() {
				m.markDisassociated(lostRef.Namespace, lostRef.Name)
			} else {
				m.SetConditionHostToFalse(
					metal3api.AssociatedCondition, metal3api.MissingBareMetalHostReason,
					"Associated BareMetalHost no longer exists")
			}
			return nil
		}
		return err
	}

	// ensure that the BMH specs are correctly set.
	updated := m.setBmhSpec(bmh)

	if updated {
		m.Log.Info("Updating the BareMetalHost spec: changes detected.")
		err = m.client.Update(ctx, bmh)
	}

	if err != nil {
		sanitizedErr := hideConflictError(err)
		if !errors.As(sanitizedErr, &RequeueAfterError{}) {
			m.SetConditionHostToFalse(
				metal3api.SynchronizedCondition, metal3api.BareMetalHostNotSynchronizedReason,
				"Failed to update BareMetalHost")
		}
		m.Log.Error(err, "Error while updating the BareMetalHost")
		return sanitizedErr
	}

	m.SetConditionHostToTrue(metal3api.SynchronizedCondition, metal3api.ConfigurationSyncedReason)

	m.updateHostClaimStatus(bmh)

	m.Log.V(VerbosityLevelDebug).Info("Finished updating HostClaim")
	return nil
}

// clearDisassociatedHostClaim resets the status of the HostClaim (references and
// mirrored-from-host conditions) when the associated BareMetalHost is gone. The AssociatedCondition
// is left to the caller so that both the manual (UnexpectedDisassociation) and auto-recover
// (MissingBareMetalHost) paths can write it exactly once with the right reason.
func (m *Manager) clearDisassociatedHostClaim() {
	hostClaim := m.HostClaim
	hostClaim.Status.BareMetalHost = nil
	hostClaim.Status.HardwareData = nil
	hostClaim.Status.PoweredOn = false
	m.SetConditionHostToFalse(
		metal3api.SynchronizedCondition, metal3api.BareMetalHostNotSynchronizedReason,
		"Associated BareMetalHost no longer exists")
	for _, cond := range []string{metal3api.ProvisionedCondition, metal3api.AvailableForProvisioningCondition, metal3api.HostReadyCondition} {
		conditions.Set(hostClaim, metav1.Condition{
			Type:   cond,
			Status: metav1.ConditionUnknown,
			Reason: metal3api.MissingBareMetalHostReason,
		})
	}
	now := metav1.Now()
	hostClaim.Status.LastUpdated = &now
}

// autoRecoverDisassociation reports whether this HostClaim opted out of manual-review fencing .
func (m *Manager) autoRecoverDisassociation() bool {
	return m.HostClaim.Spec.DisassociationPolicy == metal3api.DisassociationPolicyAutoRecover
}

// isDisassociationBlocked reports whether this HostClaim is currently held pending manual review.
func (m *Manager) isDisassociationBlocked() bool {
	_, ok := m.HostClaim.Labels[metal3api.DisassociatedLabel]
	return ok
}

// markDisassociated records that the HostClaim unexpectedly lost its association with the given
// BareMetalHost, by setting DisassociatedLabel and the AssociatedCondition accordingly, so that
// Associate() refuses to pick a new BareMetalHost until a human reviews and clears the label.
func (m *Manager) markDisassociated(lostNamespace, lostName string) {
	hostClaim := m.HostClaim
	if hostClaim.Labels == nil {
		hostClaim.Labels = map[string]string{}
	}
	// Presence-based: isDisassociationBlocked only checks the label is present (any value also
	// blocks). We write an empty value to match the convention used by the paused annotation.
	hostClaim.Labels[metal3api.DisassociatedLabel] = ""
	m.SetConditionHostToFalse(
		metal3api.AssociatedCondition, metal3api.UnexpectedDisassociationReason,
		fmt.Sprintf(
			"Lost association with BareMetalHost %s/%s. Manual intervention required: remove the %s "+
				"label once reviewed to allow reassociation.",
			lostNamespace, lostName, metal3api.DisassociatedLabel))
}

// getAssociatedBMH gets the associated BareMetalHost by looking for the status of the HostClaim.
// Returns ErrNoBMH if the BareMetalHost is not found.
func (m *Manager) getAssociatedBMH(ctx context.Context) (*metal3api.BareMetalHost, error) {
	hostClaim := m.HostClaim
	bmhRef := hostClaim.Status.BareMetalHost
	if bmhRef == nil {
		return nil, ErrNoBMH
	}
	log := m.Log.WithValues(LogFieldHostName, bmhRef.Name, LogFieldHostNamespace, bmhRef.Namespace)
	bmh := metal3api.BareMetalHost{}
	key := types.NamespacedName{
		Name:      bmhRef.Name,
		Namespace: bmhRef.Namespace,
	}
	err := m.client.Get(ctx, key, &bmh)
	if k8serrors.IsNotFound(err) {
		log.Info("Linked host not found")
		return nil, ErrNoBMH
	} else if err != nil {
		return nil, err
	}
	if !consumerRefMatches(bmh.Spec.ConsumerRef, hostClaim) {
		// To avoid spurious disassociation due to cache lag. Goes through
		// the APIReader.
		if bmh.Spec.ConsumerRef == nil && m.APIReader != nil {
			log.Info("Cached BareMetalHost has no consumerRef: confirm with APIReader")
			directBMH := metal3api.BareMetalHost{}
			if err := m.APIReader.Get(ctx, key, &directBMH); err != nil {
				if k8serrors.IsNotFound(err) {
					log.Info("Linked host not found (APIReader)")
					return nil, ErrNoBMH
				}
				return nil, err // transient error
			}
			if consumerRefMatches(directBMH.Spec.ConsumerRef, hostClaim) {
				return &directBMH, nil
			}
		}
		log.Info("The consumer ref does not point to the hostClaim", LogFieldConsumerRef, bmh.Spec.ConsumerRef)
		return nil, ErrNoBMH
	}
	return &bmh, nil
}

// hideConflictError transforms a conflict error (either a bare one, or wrapped into an aggregate)
// into a RequeueAfter error.
func hideConflictError(err error) error {
	if k8serrors.IsConflict(err) {
		return RequeueAfterError{RequeueAfter: wait.Jitter(ConflictRequeueDelay, ConflictJitterFactor)}
	}
	var aggr kerrors.Aggregate
	if ok := errors.As(err, &aggr); ok {
		if slices.ContainsFunc(aggr.Errors(), k8serrors.IsConflict) {
			return RequeueAfterError{RequeueAfter: wait.Jitter(ConflictRequeueDelay, ConflictJitterFactor)}
		}
	}
	return err
}

// setBmhSpec will ensure the host's Spec is set according to the hostclaim's
// details. It returns updated=true if any field of bmh.Spec was changed.
// An image change is always propagated directly.
func (m *Manager) setBmhSpec(bmh *metal3api.BareMetalHost) (updated bool) {
	if m.HostClaim.Spec.Image == nil {
		if bmh.Spec.Image != nil {
			updated = true
			bmh.Spec.Image = nil
		}
	} else {
		normalizedImage := m.HostClaim.Spec.Image.DeepCopy()
		// Reset the OCI credentials secret name to nil. BMH will access it as other
		// hostclaim's secrets directly.
		normalizedImage.OCIAuthSecretName = nil
		if bmh.Spec.Image == nil || !equality.Semantic.DeepEqual(bmh.Spec.Image, normalizedImage) {
			updated = true
			bmh.Spec.Image = normalizedImage
		}
	}

	// Propagate custom deploy.
	if m.HostClaim.Spec.CustomDeploy == nil {
		if bmh.Spec.CustomDeploy != nil {
			updated = true
			bmh.Spec.CustomDeploy = nil
		}
	} else {
		if bmh.Spec.CustomDeploy == nil {
			updated = true
			bmh.Spec.CustomDeploy = &metal3api.CustomDeploy{Method: m.HostClaim.Spec.CustomDeploy.Method}
		} else if bmh.Spec.CustomDeploy.Method != m.HostClaim.Spec.CustomDeploy.Method {
			updated = true
			bmh.Spec.CustomDeploy.Method = m.HostClaim.Spec.CustomDeploy.Method
		}
	}

	if bmh.Spec.Online != m.HostClaim.Spec.PoweredOn {
		updated = true
		bmh.Spec.Online = m.HostClaim.Spec.PoweredOn
	}

	return updated
}

// consumerRefMatches returns a boolean based on whether the consumer
// reference and bareMetalHost metadata match.
func consumerRefMatches(consumer *corev1.ObjectReference, claim *metal3api.HostClaim) bool {
	if consumer == nil || claim == nil {
		return false
	}
	if consumer.Name != claim.Name {
		return false
	}
	if consumer.Namespace != claim.Namespace {
		return false
	}
	if consumer.Kind != HostClaimKind {
		return false
	}
	if consumer.GroupVersionKind().Group != metal3api.GroupVersion.Group {
		return false
	}
	return true
}

func (m *Manager) selectBMH(
	availableHosts []*metal3api.BareMetalHost,
) (*metal3api.BareMetalHost, error) {
	// choose a host.
	var err error
	var chosenHost *metal3api.BareMetalHost

	// If there are hosts with nodeReuseLabelName:
	chosenHost, err = m.pickHost(availableHosts)
	if err != nil {
		m.Log.Error(err, "Failed to choose host, not choosing host")
		return nil, err
	}

	return chosenHost, nil
}

// Picks host from list of available hosts, if failureDomain is set, tries to choose from hosts in failureDomain.
// When none available in failureDomain it chooses from all available hosts.
func (m *Manager) pickHost(availableHosts []*metal3api.BareMetalHost) (*metal3api.BareMetalHost, error) {
	var chosenHost *metal3api.BareMetalHost
	var availableHostsInFailureDomain []*metal3api.BareMetalHost

	// When failureDomain is set, create a list from available hosts in failureDomain
	if m.HostClaim.Spec.FailureDomain != "" {
		labelSelector := labels.NewSelector()
		var reqs labels.Requirements
		var r *labels.Requirement
		r, err := labels.NewRequirement(FailureDomainLabelName, selection.Equals, []string{m.HostClaim.Spec.FailureDomain})

		if err != nil {
			m.Log.Error(err, "Failed to create FailureDomain MatchLabel requirement, not choosing host")
			return nil, err
		}
		reqs = append(reqs, *r)
		labelSelector = labelSelector.Add(reqs...)

		for _, host := range availableHosts {
			if labelSelector.Matches(labels.Set(host.ObjectMeta.Labels)) {
				availableHostsInFailureDomain = append(availableHostsInFailureDomain, host)
			}
		}
		if len(availableHostsInFailureDomain) == 0 {
			m.Log.Info("No available hosts in FailureDomain choosing from other available hosts", LogFieldFailureDomain, m.HostClaim.Spec.FailureDomain)
		}
	}

	if len(availableHostsInFailureDomain) > 0 {
		rHost, _ := rand.Int(rand.Reader, big.NewInt(int64(len(availableHostsInFailureDomain))))
		randomHost := rHost.Int64()
		chosenHost = availableHostsInFailureDomain[randomHost]
	} else {
		rHost, _ := rand.Int(rand.Reader, big.NewInt(int64(len(availableHosts))))
		randomHost := rHost.Int64()
		chosenHost = availableHosts[randomHost]
	}

	return chosenHost, nil
}

// For a given HostClaim in a given namespace, computes all the namespaces that can contain BMH
// that can be bound to the HostClaim.
//
// The function lists the HostDeployPolicy and keeps the namespaces of the ones that
// match the namespace of the claim. If the namespace argument is not empty,
// HostDeployPolicies are only listed in that namespace and the result is either
// an empty set or a singleton containing that namespace.
func (m *Manager) acceptableNamespaces(ctx context.Context, namespace string) (Set[string], error) {
	m.Log.V(VerbosityLevelDebug).Info("Searching for suitable namespaces")
	hostdeploypolicies := metal3api.HostDeployPolicyList{}
	options := []client.ListOption{}
	if namespace != "" {
		options = append(options, client.InNamespace(namespace))
	}
	err := m.client.List(ctx, &hostdeploypolicies, options...)
	if err != nil {
		m.Log.Error(err, "cannot list the HostDeployPolicies")
		return nil, err
	}
	hostNs := m.HostClaim.Namespace
	hostNsResource := &corev1.Namespace{}
	err = m.client.Get(ctx, client.ObjectKey{Name: hostNs}, hostNsResource)
	if err != nil {
		m.Log.Error(err, "cannot access the namespace of the claim")
		return nil, err
	}
	nsLabels := hostNsResource.Labels
	if nsLabels == nil {
		nsLabels = map[string]string{}
	}
	namespaces := NewSet[string]()
LOOP_POLICY:
	for _, hostDeployPolicy := range hostdeploypolicies.Items {
		log := m.Log.WithValues(LogFieldHostDeployPolicyNamespace, hostDeployPolicy.Namespace, LogFieldHostDeployPolicy, hostDeployPolicy.Name)
		if !hostDeployPolicy.DeletionTimestamp.IsZero() {
			// The HostDeployPolicy is being deleted. Its finalizer guarantees
			// that this DeletionTimestamp is visible in the cache before the
			// object disappears, so skipping the policy here is enough to
			// make sure no new association uses a HostDeployPolicy that the
			// user has asked to delete.
			log.V(1).Info("Ignoring HostDeployPolicy because it is being deleted")
			continue
		}
		if SetContains(namespaces, hostDeployPolicy.Namespace) {
			// namespace already added, no reason to check this hdp.
			continue
		}
		constraints := hostDeployPolicy.Spec.HostClaimNamespaces
		if constraints == nil {
			log.V(VerbosityLevelDebug).Info("Ignoring HostDeployPolicy without constraint")
			continue
		}
		if constraints.Names != nil && !slices.Contains(constraints.Names, hostNs) {
			log.V(VerbosityLevelDebug).Info("Ignoring HostDeployPolicy because claim namespace not in names", "hostdeploypolicyNames", constraints.Names)
			continue
		}
		if constraints.NameMatches != "" {
			b, err := regexp.MatchString(constraints.NameMatches, hostNs)
			if err != nil {
				log.Error(
					err, "Error during regexp matching on HostClaim namespace (bad regexp)",
					"regexp", constraints.NameMatches)
				return nil, err
			}
			if !b {
				log.V(VerbosityLevelDebug).Info("Ignoring HostDeployPolicy because claim namespace does not match regex")
				continue
			}
		}
		// Behaves as a 'forall' on labels
		for _, pair := range constraints.HasLabels {
			if v, ok := nsLabels[pair.Name]; ok {
				if pair.Value != "" && v != pair.Value {
					log.V(VerbosityLevelDebug).Info(
						"Ignoring HostDeployPolicy because claim namespace labels does not have correct value",
						LogFieldLabel, pair.Name, LogFieldLabelValue, v, "expectedValue", pair.Value)
					continue LOOP_POLICY
				}
			} else {
				log.V(VerbosityLevelDebug).Info(
					"Ignoring HostDeployPolicy because claim namespace labels does not have a required label",
					LogFieldLabel, pair.Name)
				continue LOOP_POLICY
			}
		}
		log.V(VerbosityLevelDebug).Info("Accepting namespace because of HostDeployPolicy", LogFieldHostDeployPolicyNamespace, hostDeployPolicy.Namespace)
		AddSet(namespaces, hostDeployPolicy.Namespace)
	}
	m.Log.Info("Acceptable namespaces", "namespaces", namespaces)
	return namespaces, nil
}

func (m *Manager) hostLabelSelectorForHostClaim() (labels.Selector, error) {
	labelSelector := labels.NewSelector()

	for labelKey, labelVal := range m.HostClaim.Spec.HostSelector.MatchLabels {
		r, err := labels.NewRequirement(labelKey, selection.Equals, []string{labelVal})
		if err != nil {
			m.Log.Error(err, "Failed to create MatchLabel requirement, not choosing host")
			return nil, err
		}
		labelSelector = labelSelector.Add(*r)
	}

	for _, req := range m.HostClaim.Spec.HostSelector.MatchExpressions {
		lowercaseOperator := selection.Operator(strings.ToLower(string(req.Operator)))
		r, err := labels.NewRequirement(req.Key, lowercaseOperator, req.Values)
		if err != nil {
			m.Log.Error(err, "Failed to create MatchExpression requirement, not choosing host")
			return nil, err
		}
		labelSelector = labelSelector.Add(*r)
	}
	return labelSelector, nil
}

// chooseBMH iterates through known bare-metal hosts and returns one that can be
// associated with the HostClaim. It searches all hosts in case one already has an
// association with this HostClaim.
func (m *Manager) chooseBMH(ctx context.Context) (*metal3api.BareMetalHost, error) {
	namespaces, err := m.acceptableNamespaces(ctx, m.HostClaim.Spec.HostSelector.InNamespace)
	if err != nil {
		return nil, err
	}
	if len(namespaces) == 0 {
		return nil, ErrNoAvailableBMH
	}
	// get list of BMH.
	labelSelector, err := m.hostLabelSelectorForHostClaim()
	if err != nil {
		return nil, err
	}

	// Different from M3M: We do not restrict to a single namespace (namespace of Metal3Machine)

	availableHosts := []*metal3api.BareMetalHost{}

	for namespace := range namespaces {
		bmhs := metal3api.BareMetalHostList{}
		m.Log.V(VerbosityLevelDebug).Info("Looking for BMHs in namespace", LogFieldNamespace, namespace)
		err = m.client.List(ctx, &bmhs, client.MatchingLabelsSelector{Selector: labelSelector}, client.InNamespace(namespace))
		if err != nil {
			return nil, err
		}
		for i, bmh := range bmhs.Items {
			if bmh.Spec.ConsumerRef != nil && consumerRefMatches(bmh.Spec.ConsumerRef, m.HostClaim) {
				m.Log.Info("Found host with existing ConsumerRef", LogFieldHostName, bmh.Name, LogFieldHostNamespace, bmh.Namespace)
				return &bmh, nil
			}

			if bmh.Spec.ConsumerRef != nil {
				continue
			}
			if bmh.GetDeletionTimestamp() != nil {
				continue
			}
			// continue if BaremetalHost is paused or marked with UnhealthyAnnotation.
			annotations := bmh.GetAnnotations()
			if annotations != nil {
				if _, ok := annotations[metal3api.PausedAnnotation]; ok {
					continue
				}
			}

			switch bmh.Status.Provisioning.State {
			case metal3api.StateReady, metal3api.StateAvailable:
			default:
				continue
			}

			if bmh.Status.ErrorMessage != "" {
				m.Log.Info("Found an available host with an error message (should not occur)",
					LogFieldHostName, bmh.Name, LogFieldHostNamespace, bmh.Namespace)
				continue
			}

			m.Log.Info("Host matched hostSelector for Host, adding it to availableHosts list",
				LogFieldHostName, bmh.Name, LogFieldHostNamespace, bmh.Namespace)
			availableHosts = append(availableHosts, &bmhs.Items[i])
		}
	}

	m.Log.Info("Host count available while choosing host for HostClaim", "hostcount", len(availableHosts))
	if len(availableHosts) == 0 {
		return nil, ErrNoAvailableBMH
	}

	chosenHost, err := m.selectBMH(availableHosts)
	if err != nil {
		m.Log.Error(err, "Failed to select a Host")
		return nil, err
	}

	return chosenHost, err
}

// updateHostClaimStatus updates the status of the HostClaim with information from BareMetalHost.
func (m *Manager) updateHostClaimStatus(bmh *metal3api.BareMetalHost) {
	hostOld := m.HostClaim.Status.DeepCopy()

	m.HostClaim.Status.PoweredOn = bmh.Status.PoweredOn
	m.HostClaim.Status.HardwareData = &metal3api.ObjectReference{
		Namespace: bmh.Namespace,
		Name:      bmh.Name,
	}
	conditions.SetMirrorCondition(bmh, m.HostClaim, metal3api.AvailableForProvisioningCondition)
	conditions.SetMirrorCondition(bmh, m.HostClaim, metal3api.ProvisionedCondition)
	conditions.SetMirrorCondition(bmh, m.HostClaim, metal3api.ReadyCondition, conditions.TargetConditionType(metal3api.HostReadyCondition))
	m.SetConditionHostToTrue(metal3api.AssociatedCondition, metal3api.BareMetalHostAssociatedReason)

	if !equality.Semantic.DeepEqual(m.HostClaim.Status, *hostOld) {
		m.Log.Info("Status of HostClaim changed")
		now := metav1.Now()
		m.HostClaim.Status.LastUpdated = &now
	}
}

type Set[T comparable] = map[T]struct{}

func NewSet[T comparable]() Set[T] {
	return Set[T]{}
}

func AddSet[T comparable](m Set[T], s T) {
	m[s] = struct{}{}
}

func SetContains[T comparable](m Set[T], s T) bool {
	_, ok := m[s]
	return ok
}
