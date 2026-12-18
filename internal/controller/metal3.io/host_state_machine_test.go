package controllers

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1/profile"
	"github.com/metal3-io/baremetal-operator/pkg/features"
	"github.com/metal3-io/baremetal-operator/pkg/hardwareutils/bmc"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner"
	promutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	featuregatetesting "k8s.io/component-base/featuregate/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

func testStateMachine(t *testing.T, host *metal3api.BareMetalHost) *hostStateMachine {
	t.Helper()
	r := newTestReconciler(t)
	p, _ := r.ProvisionerFactory.NewProvisioner(t.Context(), provisioner.BuildHostData(*host, bmc.Credentials{}),
		func(reason, message string) {})
	return newHostStateMachine(host, r, p, true)
}

// Create a reconciler with a fake client to satisfy states that use the client.
func testNewReconciler(host *metal3api.BareMetalHost) *BareMetalHostReconciler {
	reconciler := &BareMetalHostReconciler{
		Client:             fakeclient.NewClientBuilder().WithObjects(host).Build(),
		ProvisionerFactory: nil,
		Log:                ctrl.Log.WithName("host_state_machine").WithName("BareMetalHost"),
	}

	return reconciler
}

func TestProvisioningCapacity(t *testing.T) {
	testCases := []struct {
		Scenario string

		HasProvisioningCapacity bool
		Host                    *metal3api.BareMetalHost

		ExpectedProvisioningState metal3api.ProvisioningState
		ExpectedDelayed           bool
		// Delayed events published by this reconcile
		ExpectedDelayEvents []string
	}{
		{
			Scenario:                "transition-to-inspecting-delayed",
			Host:                    host(metal3api.StateRegistering).build(),
			HasProvisioningCapacity: false,

			ExpectedProvisioningState: metal3api.StateRegistering,
			ExpectedDelayed:           true,
			ExpectedDelayEvents:       []string{"Delayed"},
		},
		{
			Scenario:                "transition-to-provisioning-delayed",
			Host:                    host(metal3api.StateAvailable).SaveHostProvisioningSettings().build(),
			HasProvisioningCapacity: false,

			ExpectedProvisioningState: metal3api.StateAvailable,
			ExpectedDelayed:           true,
			ExpectedDelayEvents:       []string{"Delayed"},
		},
		{
			Scenario:                "transition-to-provisioning-delayed-deprecated-ready",
			Host:                    host(metal3api.StateReady).SaveHostProvisioningSettings().build(),
			HasProvisioningCapacity: false,

			ExpectedProvisioningState: metal3api.StateReady,
			ExpectedDelayed:           true,
			ExpectedDelayEvents:       []string{"Delayed"},
		},
		{
			Scenario:                "transition-to-inspecting-ok",
			Host:                    host(metal3api.StateRegistering).build(),
			HasProvisioningCapacity: true,

			ExpectedProvisioningState: metal3api.StateInspecting,
			ExpectedDelayed:           false,
		},
		{
			Scenario:                "transition-to-provisioning-ok",
			Host:                    host(metal3api.StateAvailable).SaveHostProvisioningSettings().build(),
			HasProvisioningCapacity: true,

			ExpectedProvisioningState: metal3api.StateProvisioning,
			ExpectedDelayed:           false,
		},

		{
			Scenario:                "already-delayed-delayed",
			Host:                    host(metal3api.StateAvailable).SetOperationalStatus(metal3api.OperationalStatusDelayed).build(),
			HasProvisioningCapacity: false,

			ExpectedProvisioningState: metal3api.StateAvailable,
			ExpectedDelayed:           true,
		},
		{
			Scenario:                "already-delayed-ok",
			Host:                    host(metal3api.StateAvailable).SetOperationalStatus(metal3api.OperationalStatusDelayed).build(),
			HasProvisioningCapacity: true,

			ExpectedProvisioningState: metal3api.StateAvailable,
			ExpectedDelayed:           false,
		},

		{
			Scenario:                "untracked-inspecting-delayed",
			Host:                    host(metal3api.StateInspecting).build(),
			HasProvisioningCapacity: false,

			ExpectedProvisioningState: metal3api.StateInspecting,
			ExpectedDelayed:           true,
			ExpectedDelayEvents:       []string{"Delayed"},
		},
		{
			Scenario:                "non-forced-detach-still-waits-for-capacity",
			Host:                    host(metal3api.StateInspecting).setDetached("").build(),
			HasProvisioningCapacity: false,

			ExpectedProvisioningState: metal3api.StateInspecting,
			ExpectedDelayed:           true,
			ExpectedDelayEvents:       []string{"Delayed"},
		},
		{
			Scenario:                "untracked-inspecting-ok",
			Host:                    host(metal3api.StateInspecting).build(),
			HasProvisioningCapacity: true,

			ExpectedProvisioningState: metal3api.StatePreparing,
			ExpectedDelayed:           false,
		},
		{
			Scenario:                "untracked-provisioning-delayed",
			Host:                    host(metal3api.StateProvisioning).build(),
			HasProvisioningCapacity: false,

			ExpectedProvisioningState: metal3api.StateProvisioning,
			ExpectedDelayed:           true,
			ExpectedDelayEvents:       []string{"Delayed"},
		},
		{
			Scenario:                "untracked-provisioning-ok",
			Host:                    host(metal3api.StateProvisioning).build(),
			HasProvisioningCapacity: true,

			ExpectedProvisioningState: metal3api.StateProvisioned,
			ExpectedDelayed:           false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			prov := newMockProvisioner()
			prov.setHasCapacity(tc.HasProvisioningCapacity)
			reconciler := testNewReconciler(tc.Host)
			hsm := newHostStateMachine(tc.Host, reconciler, prov, true)
			info := makeDefaultReconcileInfo(tc.Host)
			delayedProvisioningHostCounters.Reset()

			result := hsm.ReconcileState(t.Context(), info)

			assert.Equal(t, tc.ExpectedProvisioningState, tc.Host.Status.Provisioning.State)
			assert.Equal(t, tc.ExpectedDelayed, metal3api.OperationalStatusDelayed == tc.Host.Status.OperationalStatus, "Expected OperationalStatusDelayed")
			assert.Equal(t, tc.ExpectedDelayed, assert.ObjectsAreEqual(actionDelayed{}, result), "Expected actionDelayed")

			var delayEvents []string
			for _, event := range info.events {
				if event.Reason == "Delayed" {
					delayEvents = append(delayEvents, event.Reason)
					assert.Contains(t, event.Message, "the limit of 20 hosts")
				}
			}
			assert.Equal(t, tc.ExpectedDelayEvents, delayEvents, "Expected delay events")

			if tc.ExpectedDelayed {
				counter, _ := delayedProvisioningHostCounters.GetMetricWith(hostMetricLabels(info.request))
				initialCounterValue := promutil.ToFloat64(counter)
				for _, sb := range info.postSaveCallbacks {
					sb()
				}
				assert.Greater(t, promutil.ToFloat64(counter), initialCounterValue)
			}
		})
	}
}

func TestNetworkInterfacesProvisioningGate(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.CurrentFeatureGate, features.FeatureIronicNetworking, true)

	dummyNICs := []metal3api.NetworkInterface{{Name: "eno1"}}

	testCases := []struct {
		Scenario                  string
		Host                      *metal3api.BareMetalHost
		ExpectedProvisioningState metal3api.ProvisioningState
	}{
		{
			Scenario:                  "no-network-interfaces-provisions",
			Host:                      host(metal3api.StateAvailable).SaveHostProvisioningSettings().build(),
			ExpectedProvisioningState: metal3api.StateProvisioning,
		},
		{
			Scenario: "valid-condition-true-provisions",
			Host: host(metal3api.StateAvailable).SaveHostProvisioningSettings().
				SetNetworkInterfaces(dummyNICs).
				SetHardwareDetails(&metal3api.HardwareDetails{
					NIC: []metal3api.NIC{{Name: "eno1", MAC: "aa:bb:cc:dd:ee:ff"}},
				}).
				SetCondition(metal3api.NetworkInterfacesValidCondition, metav1.ConditionTrue,
					"AllInterfacesValid", "All network interfaces and attachments are valid").
				build(),
			ExpectedProvisioningState: metal3api.StateProvisioning,
		},
		{
			Scenario: "valid-condition-false-blocks",
			Host: host(metal3api.StateAvailable).SaveHostProvisioningSettings().
				SetNetworkInterfaces(dummyNICs).
				SetCondition(metal3api.NetworkInterfacesValidCondition, metav1.ConditionFalse, "Invalid", "bad config").
				build(),
			ExpectedProvisioningState: metal3api.StateAvailable,
		},
		{
			Scenario: "valid-condition-unknown-blocks",
			Host: host(metal3api.StateAvailable).SaveHostProvisioningSettings().
				SetNetworkInterfaces(dummyNICs).
				SetCondition(metal3api.NetworkInterfacesValidCondition, metav1.ConditionUnknown, "Pending", "validating").
				build(),
			ExpectedProvisioningState: metal3api.StateAvailable,
		},
		{
			Scenario: "missing-condition-blocks",
			Host: host(metal3api.StateAvailable).SaveHostProvisioningSettings().
				SetNetworkInterfaces(dummyNICs).
				build(),
			ExpectedProvisioningState: metal3api.StateAvailable,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			prov := newMockProvisioner()
			prov.setHasCapacity(true)
			reconciler := testNewReconciler(tc.Host)
			hsm := newHostStateMachine(tc.Host, reconciler, prov, true)
			info := makeDefaultReconcileInfo(tc.Host)

			hsm.ReconcileState(t.Context(), info)

			assert.Equal(t, tc.ExpectedProvisioningState, tc.Host.Status.Provisioning.State)
		})
	}
}

func TestNetworkInterfacesProvisioningGateRejectsStaleCondition(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.CurrentFeatureGate, features.FeatureIronicNetworking, true)

	testHost := host(metal3api.StateAvailable).SaveHostProvisioningSettings().
		SetNetworkInterfaces([]metal3api.NetworkInterface{{Name: "eno1"}}).
		build()
	testHost.Generation = 2
	testHost.Status.Conditions = []metav1.Condition{{
		Type:               metal3api.NetworkInterfacesValidCondition,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: 1,
		Reason:             "AllInterfacesValid",
		Message:            "All network interfaces and attachments are valid",
	}}

	prov := newMockProvisioner()
	reconciler := testNewReconciler(testHost)
	hsm := newHostStateMachine(testHost, reconciler, prov, true)
	info := makeDefaultReconcileInfo(testHost)

	// Call the handler directly to isolate the gate from the validation performed
	// by ensureRegistered before handleAvailable is reached.
	result := hsm.handleAvailable(t.Context(), info)

	assert.Equal(t, metal3api.StateAvailable, hsm.NextState)
	assert.True(t, assert.ObjectsAreEqual(actionContinue{hostErrorRetryDelay}, result))
}

func TestNetworkInterfacesDoNotBlockProvisioningWhenIronicNetworkingDisabled(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.CurrentFeatureGate, features.FeatureIronicNetworking, false)

	testHost := host(metal3api.StateAvailable).SaveHostProvisioningSettings().
		SetNetworkInterfaces([]metal3api.NetworkInterface{{Name: "eno1"}}).
		SetCondition(metal3api.NetworkInterfacesValidCondition, metav1.ConditionFalse, "Invalid", "bad config").
		build()
	prov := newMockProvisioner()
	reconciler := testNewReconciler(testHost)
	hsm := newHostStateMachine(testHost, reconciler, prov, true)
	info := makeDefaultReconcileInfo(testHost)

	hsm.handleAvailable(t.Context(), info)

	assert.Equal(t, metal3api.StateProvisioning, hsm.NextState)
}

func TestDeprovisioningCapacity(t *testing.T) {
	testCases := []struct {
		Scenario string

		HasDeprovisioningCapacity bool
		Host                      *metal3api.BareMetalHost

		ExpectedDeprovisioningState metal3api.ProvisioningState
		ExpectedDelayed             bool
	}{
		{
			Scenario:                    "deletion-waits-for-deprovisioning-capacity",
			Host:                        host(metal3api.StateProvisioned).setDeletion().withFinalizer().build(),
			ExpectedDeprovisioningState: metal3api.StateProvisioned,
			ExpectedDelayed:             true,
		},
		{
			Scenario:                    "deleting-untracked-host-waits-for-deprovisioning-capacity",
			Host:                        host(metal3api.StateDeprovisioning).setDeletion().withFinalizer().build(),
			ExpectedDeprovisioningState: metal3api.StateDeprovisioning,
			ExpectedDelayed:             true,
		},
		{
			Scenario:                  "transition-to-deprovisionig-ready",
			Host:                      host(metal3api.StateDeprovisioning).build(),
			HasDeprovisioningCapacity: true,

			ExpectedDeprovisioningState: metal3api.StateAvailable,
			ExpectedDelayed:             false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			prov := newMockProvisioner()
			prov.setHasCapacity(tc.HasDeprovisioningCapacity)
			reconciler := testNewReconciler(tc.Host)
			hsm := newHostStateMachine(tc.Host, reconciler, prov, true)
			info := makeDefaultReconcileInfo(tc.Host)
			delayedDeprovisioningHostCounters.Reset()

			result := hsm.ReconcileState(t.Context(), info)

			assert.Equal(t, tc.ExpectedDeprovisioningState, tc.Host.Status.Provisioning.State)
			assert.Equal(t, tc.ExpectedDelayed, metal3api.OperationalStatusDelayed == tc.Host.Status.OperationalStatus, "Expected OperationalStatusDelayed")
			assert.Equal(t, tc.ExpectedDelayed, assert.ObjectsAreEqual(actionDelayed{}, result), "Expected actionDelayed")

			if tc.ExpectedDelayed {
				counter, _ := delayedDeprovisioningHostCounters.GetMetricWith(hostMetricLabels(info.request))
				initialCounterValue := promutil.ToFloat64(counter)
				for _, sb := range info.postSaveCallbacks {
					sb()
				}
				assert.Greater(t, promutil.ToFloat64(counter), initialCounterValue)
			}
		})
	}
}

func TestDelayedHostDeletionWithoutCapacity(t *testing.T) {
	tests := []struct {
		state           metal3api.ProvisioningState
		expectedState   metal3api.ProvisioningState
		disablePowerOff bool
	}{
		{metal3api.StateRegistering, metal3api.StateDeleting, false},
		{metal3api.StateInspecting, metal3api.StatePoweringOffBeforeDelete, false},
		{metal3api.StateAvailable, metal3api.StatePoweringOffBeforeDelete, false},
		{metal3api.StatePoweringOffBeforeDelete, metal3api.StatePoweringOffBeforeDelete, false},
		{metal3api.StatePoweringOffBeforeDelete, metal3api.StatePoweringOffBeforeDelete, true},
		{metal3api.StateDeleting, metal3api.StateDeleting, false},
	}
	for _, tc := range tests {
		for _, errorType := range []metal3api.ErrorType{"", metal3api.PowerManagementError} {
			t.Run(fmt.Sprintf("%s/disablePowerOff=%t/error=%s", tc.state, tc.disablePowerOff, errorType), func(t *testing.T) {
				testHost := host(tc.state).SetOperationalStatus(metal3api.OperationalStatusDelayed).setDeletion().withFinalizer().build()
				testHost.Spec.DisablePowerOff = tc.disablePowerOff
				testHost.Status.ErrorType = errorType
				expectedStatus := metal3api.OperationalStatusOK
				if errorType != "" {
					expectedStatus = metal3api.OperationalStatusError
					testHost.Status.ErrorMessage = "power management failed"
					testHost.Status.ErrorCount = 2
				}
				errorMessage, errorCount := testHost.Status.ErrorMessage, testHost.Status.ErrorCount
				prov := newMockProvisioner()
				prov.setHasCapacity(false)
				hsm := newHostStateMachine(testHost, testNewReconciler(testHost), prov, false)

				result := hsm.ReconcileState(t.Context(), makeDefaultReconcileInfo(testHost))

				_, err := result.Result()
				require.NoError(t, err)
				_, delayed := result.(actionDelayed)
				assert.False(t, delayed)
				assert.True(t, result.Dirty(), "persist the cleared delayed status")
				assert.Equal(t, tc.expectedState, testHost.Status.Provisioning.State)
				assert.Equal(t, expectedStatus, testHost.Status.OperationalStatus)
				assert.Equal(t, errorType, testHost.Status.ErrorType)
				assert.Equal(t, errorMessage, testHost.Status.ErrorMessage)
				assert.Equal(t, errorCount, testHost.Status.ErrorCount)
				assert.False(t, prov.calledNoError("PowerOff"))

				if tc.disablePowerOff {
					result = hsm.ReconcileState(t.Context(), makeDefaultReconcileInfo(testHost))
					_, err = result.Result()
					require.NoError(t, err)
					assert.Equal(t, metal3api.StateDeleting, testHost.Status.Provisioning.State)
					assert.Equal(t, expectedStatus, testHost.Status.OperationalStatus)
					assert.False(t, prov.calledNoError("PowerOff"))
				}
			})
		}
	}
}

func TestDelayedHostDetachWithoutCapacity(t *testing.T) {
	tests := []struct {
		state      metal3api.ProvisioningState
		annotation string
	}{
		{metal3api.StateAvailable, ""},
		{metal3api.StateReady, ""},
		{metal3api.StateProvisioned, ""},
		{metal3api.StateExternallyProvisioned, ""},
		{metal3api.StateInspecting, `{"force":true}`},
		{metal3api.StateProvisioning, `{"force":true}`},
		{metal3api.StateDeprovisioning, `{"force":true}`},
	}
	for _, tc := range tests {
		t.Run(string(tc.state), func(t *testing.T) {
			testHost := host(tc.state).SetOperationalStatus(metal3api.OperationalStatusDelayed).setDetached(tc.annotation).build()
			prov := newMockProvisioner()
			prov.setHasCapacity(false)
			hsm := newHostStateMachine(testHost, testNewReconciler(testHost), prov, true)

			result := hsm.ReconcileState(t.Context(), makeDefaultReconcileInfo(testHost))

			_, err := result.Result()
			require.NoError(t, err)
			assert.True(t, result.Dirty())
			assert.True(t, prov.calledNoError("Detach"))
			assert.Equal(t, metal3api.OperationalStatusDetached, testHost.Status.OperationalStatus)
			assert.Equal(t, tc.state, testHost.Status.Provisioning.State)
		})
	}
}

// TestRegisterHostPersistsCredentialsWhileWaitingForPreprovisioningImage
// ensures that, when registration cannot complete because the
// PreprovisioningImage is not yet available, any state already detected
// during this reconcile (such as newly tried credentials) is still saved.
// Otherwise the same work is repeated, and logged, on every reconcile
// until the image becomes available.
func TestRegisterHostPersistsCredentialsWhileWaitingForPreprovisioningImage(t *testing.T) {
	testHost := host(metal3api.StateInspecting).build()
	// Simulate credentials that have not been tried yet.
	testHost.Status.TriedCredentials.Version = "99"

	reconciler := testNewReconciler(testHost)
	prov := newMockProvisioner()
	prov.preprovImageFormats = []metal3api.ImageFormat{metal3api.ImageFormatISO}
	prov.registerErr = provisioner.ErrNeedsPreprovisioningImage

	info := makeDefaultReconcileInfo(testHost)

	result := reconciler.registerHost(t.Context(), prov, info)

	assert.True(t, result.Dirty(), "expected a dirty result so newly tried credentials are persisted")
	assert.Equal(t, info.bmcCredsSecret.ResourceVersion, testHost.Status.TriedCredentials.Version)
}

// TestRegisterHostNotDirtyWhileWaitingForPreprovisioningImage ensures that,
// when there is nothing new to persist, waiting for the PreprovisioningImage
// still results in a plain (non-dirty) retry rather than forcing an
// unnecessary status update on every reconcile.
func TestRegisterHostNotDirtyWhileWaitingForPreprovisioningImage(t *testing.T) {
	testHost := host(metal3api.StateInspecting).build()

	reconciler := testNewReconciler(testHost)
	prov := newMockProvisioner()
	prov.preprovImageFormats = []metal3api.ImageFormat{metal3api.ImageFormatISO}
	prov.registerErr = provisioner.ErrNeedsPreprovisioningImage

	info := makeDefaultReconcileInfo(testHost)

	result := reconciler.registerHost(t.Context(), prov, info)

	assert.False(t, result.Dirty(), "expected no forced status update when nothing changed")
}

func networkRegistrationFixture(t *testing.T, state metal3api.ProvisioningState) (*metal3api.BareMetalHost, *BareMetalHostReconciler, *mockProvisioner) {
	t.Helper()

	const macAddress = "00:11:22:33:44:55"
	testHost := host(state).build()
	testHost.Status.Provisioning.ID = "old-ironic-id"
	testHost.Status.HardwareDetails = &metal3api.HardwareDetails{
		NIC: []metal3api.NIC{{Name: "eth0", MAC: macAddress}},
	}
	testHost.Spec.NetworkInterfaces = []metal3api.NetworkInterface{{
		Name:                  "eth0",
		HostNetworkAttachment: metal3api.HostNetworkAttachmentRef{Name: "test-attachment"},
	}}
	testHost.Status.AppliedNetworkAttachmentConfigs = []metal3api.AppliedNetworkAttachmentConfig{{
		Name:       "eth0",
		MACAddress: macAddress,
		SwitchPortConfig: metal3api.SwitchPortConfig{
			Mode:       metal3api.SwitchportModeAccess,
			NativeVLAN: 100,
		},
	}}
	attachment := &metal3api.HostNetworkAttachment{
		ObjectMeta: metav1.ObjectMeta{Name: "test-attachment", Namespace: testHost.Namespace},
		Spec: metal3api.HostNetworkAttachmentSpec{
			Mode:       metal3api.SwitchportModeAccess,
			NativeVLAN: 200,
		},
	}
	scheme := runtime.NewScheme()
	require.NoError(t, metal3api.AddToScheme(scheme))
	reconciler := &BareMetalHostReconciler{
		Client: fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(attachment).Build(),
		Log:    ctrl.Log.WithName("network-registration"),
	}
	// Skip unrelated firmware resource creation during registration.
	testHost.Name = ""
	prov := newMockProvisioner()
	prov.registerID = "new-ironic-id"
	return testHost, reconciler, prov
}

func TestRegisterHostSelectsNetworkConfig(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.CurrentFeatureGate, features.FeatureIronicNetworking, true)

	tests := []struct {
		name              string
		state             metal3api.ProvisioningState
		initial           bool
		emptySnapshot     bool
		removeInterfaces  bool
		missingAttachment bool
		invalidInterface  bool
		busy              bool
		wantNil           bool
		wantVLAN          int
		wantSnapshotVLAN  int
	}{
		{name: "initial registration", state: metal3api.StateRegistering, initial: true, emptySnapshot: true, wantVLAN: 200, wantSnapshotVLAN: 200},
		{name: "initial registration still busy", state: metal3api.StateRegistering, initial: true, emptySnapshot: true, busy: true, wantVLAN: 200},
		{name: "registration retry before snapshot is populated", state: metal3api.StateRegistering, emptySnapshot: true, wantVLAN: 200, wantSnapshotVLAN: 200},
		{name: "initial registration without interfaces", state: metal3api.StateRegistering, initial: true, emptySnapshot: true, removeInterfaces: true, wantNil: true},
		{name: "registering applies desired config", state: metal3api.StateRegistering, wantVLAN: 200, wantSnapshotVLAN: 200},
		{name: "available applies desired config", state: metal3api.StateAvailable, wantVLAN: 200, wantSnapshotVLAN: 200},
		{name: "busy registration preserves snapshot", state: metal3api.StateAvailable, busy: true, wantVLAN: 200, wantSnapshotVLAN: 100},
		{name: "provisioned preserves applied config", state: metal3api.StateProvisioned, wantVLAN: 100, wantSnapshotVLAN: 100},
		{name: "preparing preserves applied config", state: metal3api.StatePreparing, wantVLAN: 100, wantSnapshotVLAN: 100},
		{name: "deprovisioning preserves applied config", state: metal3api.StateDeprovisioning, wantVLAN: 100, wantSnapshotVLAN: 100},
		{name: "provisioned defers newly added config", state: metal3api.StateProvisioned, emptySnapshot: true},
		{name: "provisioned defers config removal", state: metal3api.StateProvisioned, removeInterfaces: true, wantVLAN: 100, wantSnapshotVLAN: 100},
		{name: "available clears removed config", state: metal3api.StateAvailable, removeInterfaces: true},
		{name: "available recovers deleted attachment", state: metal3api.StateAvailable, missingAttachment: true, wantVLAN: 100, wantSnapshotVLAN: 100},
		{name: "available recovers invalid interface", state: metal3api.StateAvailable, invalidInterface: true, wantVLAN: 100, wantSnapshotVLAN: 100},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testHost, reconciler, prov := networkRegistrationFixture(t, tt.state)
			if tt.initial {
				testHost.Status.Provisioning.ID = ""
			}
			if tt.emptySnapshot {
				testHost.Status.AppliedNetworkAttachmentConfigs = nil
			}
			if tt.removeInterfaces {
				testHost.Spec.NetworkInterfaces = nil
			}
			if tt.invalidInterface {
				testHost.Spec.NetworkInterfaces[0].Name = "missing-nic"
			}
			if tt.missingAttachment {
				require.NoError(t, reconciler.Delete(t.Context(), &metal3api.HostNetworkAttachment{
					ObjectMeta: metav1.ObjectMeta{Name: "test-attachment", Namespace: testHost.Namespace},
				}))
			}
			if tt.busy {
				prov.nextResults["ValidateManagementAccess"] = provisioner.Result{Dirty: true, RequeueAfter: time.Second}
			}

			result := reconciler.registerHost(t.Context(), prov, makeDefaultReconcileInfo(testHost))

			require.NotNil(t, result)
			assert.True(t, result.Dirty(), "the replacement Ironic ID should be persisted")
			assert.Equal(t, "new-ironic-id", testHost.Status.Provisioning.ID)
			configs := prov.registerData.PortConfigs
			if tt.wantNil {
				assert.Nil(t, configs)
			} else {
				require.NotNil(t, configs, "an empty map must suppress pending configuration during recovery")
				if tt.wantVLAN == 0 {
					assert.Empty(t, configs)
				} else {
					require.Len(t, configs, 1)
					require.Contains(t, configs, "00:11:22:33:44:55")
					assert.Equal(t, tt.wantVLAN, configs["00:11:22:33:44:55"].SwitchPortConfig.NativeVLAN)
				}
			}
			if tt.wantSnapshotVLAN == 0 {
				assert.Empty(t, testHost.Status.AppliedNetworkAttachmentConfigs)
			} else {
				require.Len(t, testHost.Status.AppliedNetworkAttachmentConfigs, 1)
				assert.Equal(t, tt.wantSnapshotVLAN, testHost.Status.AppliedNetworkAttachmentConfigs[0].SwitchPortConfig.NativeVLAN)
			}
			if tt.missingAttachment || tt.invalidInterface {
				condition := meta.FindStatusCondition(testHost.Status.Conditions, metal3api.NetworkInterfacesValidCondition)
				require.NotNil(t, condition)
				assert.Equal(t, metav1.ConditionFalse, condition.Status)
			}
		})
	}
}

func TestRegisterHostNetworkConfigAcrossRecovery(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.CurrentFeatureGate, features.FeatureIronicNetworking, true)

	for _, scenario := range []string{"changed attachment", "removed interfaces", "newly added interfaces"} {
		t.Run(scenario, func(t *testing.T) {
			testHost, reconciler, prov := networkRegistrationFixture(t, metal3api.StateProvisioned)
			if scenario == "removed interfaces" {
				testHost.Spec.NetworkInterfaces = nil
			}
			if scenario == "newly added interfaces" {
				testHost.Status.AppliedNetworkAttachmentConfigs = nil
			}
			snapshot := testHost.DeepCopy().Status.AppliedNetworkAttachmentConfigs
			prov.nextResults["ValidateManagementAccess"] = provisioner.Result{Dirty: true, RequeueAfter: time.Second}

			result := reconciler.registerHost(t.Context(), prov, makeDefaultReconcileInfo(testHost))
			require.NotNil(t, result)
			assert.True(t, result.Dirty())
			assert.Equal(t, "new-ironic-id", testHost.Status.Provisioning.ID)
			assert.Equal(t, snapshot, testHost.Status.AppliedNetworkAttachmentConfigs)
			require.NotNil(t, prov.registerData.PortConfigs)
			firstConfigs := prov.registerData.PortConfigs

			// Registration completes with the replacement UUID already stored.
			prov.clearNextError("ValidateManagementAccess")
			result = reconciler.registerHost(t.Context(), prov, makeDefaultReconcileInfo(testHost))
			assert.Nil(t, result, "an unchanged snapshot should not require another status update")
			assert.Equal(t, firstConfigs, prov.registerData.PortConfigs)
			assert.Equal(t, snapshot, testHost.Status.AppliedNetworkAttachmentConfigs)

			// Once Available, apply pending changes or clear removed configuration.
			testHost.Status.Provisioning.State = metal3api.StateAvailable
			result = reconciler.registerHost(t.Context(), prov, makeDefaultReconcileInfo(testHost))
			require.NotNil(t, result)
			assert.True(t, result.Dirty())
			require.NotNil(t, prov.registerData.PortConfigs)
			if scenario == "removed interfaces" {
				assert.Empty(t, prov.registerData.PortConfigs)
				assert.Empty(t, testHost.Status.AppliedNetworkAttachmentConfigs)
			} else {
				require.Len(t, prov.registerData.PortConfigs, 1)
				assert.Equal(t, 200, prov.registerData.PortConfigs["00:11:22:33:44:55"].SwitchPortConfig.NativeVLAN)
				require.Len(t, testHost.Status.AppliedNetworkAttachmentConfigs, 1)
				assert.Equal(t, 200, testHost.Status.AppliedNetworkAttachmentConfigs[0].SwitchPortConfig.NativeVLAN)
			}
		})
	}
}

func TestRegisterHostPersistsReplacementIDWithoutOtherChanges(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.CurrentFeatureGate, features.FeatureIronicNetworking, true)
	testHost := host(metal3api.StateAvailable).build()
	testHost.Status.Provisioning.ID = "old-ironic-id"
	reconciler := testNewReconciler(testHost)
	testHost.Name = ""
	prov := newMockProvisioner()
	prov.registerID = "new-ironic-id"

	result := reconciler.registerHost(t.Context(), prov, makeDefaultReconcileInfo(testHost))

	require.NotNil(t, result)
	assert.True(t, result.Dirty(), "the new UUID must be persisted even when the profile is unchanged")
	assert.Equal(t, "new-ironic-id", testHost.Status.Provisioning.ID)
}

func TestRegisterHostPersistsNetworkValidationChangesBeforeRegistrationCompletes(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.CurrentFeatureGate, features.FeatureIronicNetworking, true)

	testCases := []struct {
		name      string
		configure func(*mockProvisioner)
	}{
		{
			name: "waiting for preprovisioning image",
			configure: func(prov *mockProvisioner) {
				prov.preprovImageFormats = []metal3api.ImageFormat{metal3api.ImageFormatISO}
				prov.registerErr = provisioner.ErrNeedsPreprovisioningImage
			},
		},
		{
			name: "provisioner is still busy",
			configure: func(prov *mockProvisioner) {
				prov.nextResults["ValidateManagementAccess"] = provisioner.Result{
					Dirty:        true,
					RequeueAfter: time.Second,
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			testHost := host(metal3api.StateInspecting).
				SetCondition(metal3api.NetworkInterfacesValidCondition, metav1.ConditionTrue,
					"AllInterfacesValid", "All network interfaces and attachments are valid").
				build()
			reconciler := testNewReconciler(testHost)
			prov := newMockProvisioner()
			tc.configure(prov)

			result := reconciler.registerHost(t.Context(), prov, makeDefaultReconcileInfo(testHost))

			assert.True(t, result.Dirty(), "network validation changes must be persisted")
			assert.Nil(t, meta.FindStatusCondition(testHost.Status.Conditions, metal3api.NetworkInterfacesValidCondition))
		})
	}
}

func TestDetach(t *testing.T) {
	testCases := []struct {
		Scenario                  string
		Host                      *metal3api.BareMetalHost
		HasDetachedAnnotation     bool
		ExpectedDetach            bool
		ExpectedDirty             bool
		ExpectedOperationalStatus metal3api.OperationalStatus
		ExpectedState             metal3api.ProvisioningState
	}{
		{
			Scenario:                  "ProvisionedHost",
			Host:                      host(metal3api.StateProvisioned).build(),
			ExpectedDetach:            false,
			ExpectedDirty:             false,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateProvisioned,
		},
		{
			Scenario:                  "DetachProvisionedHost",
			Host:                      host(metal3api.StateProvisioned).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            true,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
			ExpectedState:             metal3api.StateProvisioned,
		},
		{
			Scenario:                  "DeleteDetachedProvisionedHost",
			Host:                      host(metal3api.StateProvisioned).SetOperationalStatus(metal3api.OperationalStatusDetached).setDeletion().withFinalizer().build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
			// Should move to Deleting without any Deprovisioning
			ExpectedState: metal3api.StateDeleting,
		},
		{
			Scenario:                  "DeleteDetachedExternallyProvisionedHost",
			Host:                      host(metal3api.StateExternallyProvisioned).SetOperationalStatus(metal3api.OperationalStatusDetached).setDeletion().withFinalizer().build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
			// Should move to Deleting without any Deprovisioning
			ExpectedState: metal3api.StateDeleting,
		},
		{
			Scenario:                  "ExternallyProvisionedHost",
			Host:                      host(metal3api.StateExternallyProvisioned).SetExternallyProvisioned().build(),
			HasDetachedAnnotation:     false,
			ExpectedDetach:            false,
			ExpectedDirty:             false,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateExternallyProvisioned,
		},
		{
			Scenario:                  "DetachExternallyProvisionedHost",
			Host:                      host(metal3api.StateExternallyProvisioned).SetExternallyProvisioned().build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            true,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
			ExpectedState:             metal3api.StateExternallyProvisioned,
		},
		{
			Scenario:                  "NoneHost",
			Host:                      host(metal3api.StateNone).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusDiscovered,
			ExpectedState:             metal3api.StateUnmanaged,
		},
		{
			Scenario:                  "UnmanagedHost",
			Host:                      host(metal3api.StateUnmanaged).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             false,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateUnmanaged,
		},
		{
			Scenario:                  "RegisteringHost",
			Host:                      host(metal3api.StateRegistering).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateInspecting,
		},
		{
			Scenario:                  "InspectingHost",
			Host:                      host(metal3api.StateInspecting).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StatePreparing,
		},
		{
			Scenario:                  "DetachAvailableHost",
			Host:                      host(metal3api.StateAvailable).SetImageURL("").SetStatusPoweredOn(false).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            true,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
			ExpectedState:             metal3api.StateAvailable,
		},
		{
			Scenario:                  "AttachAvailableHost",
			Host:                      host(metal3api.StateAvailable).SetImageURL("").SetStatusPoweredOn(false).build(),
			HasDetachedAnnotation:     false,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateAvailable,
		},
		{
			Scenario:                  "AvailableHost",
			Host:                      host(metal3api.StateAvailable).build(),
			HasDetachedAnnotation:     false,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateProvisioning,
		},
		{
			Scenario:                  "DeprecatedReadyHost",
			Host:                      host(metal3api.StateReady).build(),
			HasDetachedAnnotation:     false,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateProvisioning,
		},
		{
			Scenario:                  "PreparingHost",
			Host:                      host(metal3api.StatePreparing).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateAvailable,
		},
		{
			Scenario:                  "ProvisioningHost",
			Host:                      host(metal3api.StateProvisioning).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateProvisioned,
		},
		{
			Scenario:                  "DeprovisioningHost",
			Host:                      host(metal3api.StateDeprovisioning).build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             true,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateAvailable,
		},
		{
			Scenario:                  "DeletingHost",
			Host:                      host(metal3api.StateDeleting).setDeletion().withFinalizer().build(),
			HasDetachedAnnotation:     true,
			ExpectedDetach:            false,
			ExpectedDirty:             false,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateDeleting,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			if tc.HasDetachedAnnotation {
				tc.Host.Annotations = map[string]string{
					metal3api.DetachedAnnotation: "true",
				}
			}
			prov := newMockProvisioner()
			reconciler := testNewReconciler(tc.Host)
			hsm := newHostStateMachine(tc.Host, reconciler, prov, true)
			info := makeDefaultReconcileInfo(tc.Host)
			result := hsm.ReconcileState(t.Context(), info)

			assert.Equal(t, tc.ExpectedDetach, prov.calledNoError("Detach"), "ExpectedDetach mismatch")
			assert.Equal(t, tc.ExpectedDirty, result.Dirty(), "ExpectedDirty mismatch")
			assert.Equal(t, tc.ExpectedOperationalStatus, info.host.OperationalStatus())
			assert.Equal(t, tc.ExpectedState, info.host.Status.Provisioning.State)
		})
	}
}

func TestDetachError(t *testing.T) {
	testCases := []struct {
		Scenario                  string
		Host                      *metal3api.BareMetalHost
		ExpectedOperationalStatus metal3api.OperationalStatus
		ExpectedState             metal3api.ProvisioningState
		ClearError                bool
		RemoveAnnotation          bool
	}{
		{
			Scenario:                  "ProvisionerTemporaryError",
			Host:                      host(metal3api.StateProvisioned).build(),
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
			ExpectedState:             metal3api.StateProvisioned,
			ClearError:                true,
		},
		{
			Scenario:                  "AnnotationRemovedAfterDetachError",
			Host:                      host(metal3api.StateProvisioned).build(),
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
			ExpectedState:             metal3api.StateProvisioned,
			RemoveAnnotation:          true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			tc.Host.Annotations = map[string]string{
				metal3api.DetachedAnnotation: "true",
			}
			prov := newMockProvisioner()
			reconciler := testNewReconciler(tc.Host)
			hsm := newHostStateMachine(tc.Host, reconciler, prov, true)
			info := makeDefaultReconcileInfo(tc.Host)

			prov.setNextError("Detach", "some error")
			result := hsm.ReconcileState(t.Context(), info)
			assert.True(t, result.Dirty())
			assert.Equal(t, 1, tc.Host.Status.ErrorCount)
			assert.Equal(t, metal3api.OperationalStatusError, info.host.OperationalStatus())
			assert.Equal(t, metal3api.DetachError, info.host.Status.ErrorType)
			assert.Equal(t, tc.ExpectedState, info.host.Status.Provisioning.State)

			if tc.ClearError {
				prov.clearNextError("Detach")
			}
			if tc.RemoveAnnotation {
				tc.Host.Annotations = map[string]string{}
			}
			result = hsm.ReconcileState(t.Context(), info)
			assert.Equal(t, 0, tc.Host.Status.ErrorCount)
			assert.True(t, result.Dirty())
			assert.Equal(t, tc.ExpectedOperationalStatus, info.host.OperationalStatus())
			assert.Equal(t, tc.ExpectedState, info.host.Status.Provisioning.State)
			assert.Empty(t, info.host.Status.ErrorType)
		})
	}
}

func TestProvisioningCancelled(t *testing.T) {
	testCases := []struct {
		Scenario string
		Host     metal3api.BareMetalHost
		Expected bool
	}{
		{
			Scenario: "with image url, unprovisioned",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "not-empty",
					},
					Online: true,
				},
			},
			Expected: false,
		},

		{
			Scenario: "with custom deploy, unprovisioned",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					CustomDeploy: &metal3api.CustomDeploy{
						Method: "install_everything",
					},
					Online: true,
				},
			},
			Expected: false,
		},

		{
			Scenario: "with image, unprovisioned",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image:  &metal3api.Image{},
					Online: true,
				},
			},
			Expected: true,
		},

		{
			Scenario: "without, unprovisioned",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Online: true,
				},
			},
			Expected: true,
		},

		{
			Scenario: "with image url, offline",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "not-empty",
					},
					Online: false,
				},
			},
			Expected: false,
		},

		{
			Scenario: "with custom deploy, offline",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					CustomDeploy: &metal3api.CustomDeploy{
						Method: "install_everything",
					},
					Online: false,
				},
			},
			Expected: false,
		},

		{
			Scenario: "provisioned with image",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "same",
					},
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						Image: metal3api.Image{
							URL: "same",
						},
					},
				},
			},
			Expected: false,
		},

		{
			Scenario: "provisioned with error",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "same",
					},
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					ErrorType:    metal3api.ProvisionedRegistrationError,
					ErrorMessage: "Adoption failed",
					ErrorCount:   1,
					Provisioning: metal3api.ProvisionStatus{
						Image: metal3api.Image{
							URL: "same",
						},
					},
				},
			},
			Expected: false,
		},

		{

			Scenario: "provisioned with custom deploy",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					CustomDeploy: &metal3api.CustomDeploy{
						Method: "install_everything",
					},
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						CustomDeploy: &metal3api.CustomDeploy{
							Method: "install_everything",
						},
					},
				},
			},
			Expected: false,
		},

		{
			Scenario: "removed image",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						Image: metal3api.Image{
							URL: "same",
						},
					},
				},
			},
			Expected: true,
		},

		{
			Scenario: "removed custom deploy",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						CustomDeploy: &metal3api.CustomDeploy{
							Method: "install_everything",
						},
					},
				},
			},
			Expected: true,
		},

		{
			Scenario: "changed image",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "not-empty",
					},
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						Image: metal3api.Image{
							URL: "also-not-empty",
						},
					},
				},
			},
			Expected: true,
		},

		{
			Scenario: "changed custom deploy",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					CustomDeploy: &metal3api.CustomDeploy{
						Method: "install_not_everything",
					},
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						CustomDeploy: &metal3api.CustomDeploy{
							Method: "install_everything",
						},
					},
				},
			},
			Expected: true,
		},

		{
			Scenario: "changed image with custom deploy",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "not-empty",
					},
					CustomDeploy: &metal3api.CustomDeploy{
						Method: "install_everything",
					},
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						Image: metal3api.Image{
							URL: "also-not-empty",
						},
						CustomDeploy: &metal3api.CustomDeploy{
							Method: "install_everything",
						},
					},
				},
			},
			Expected: true,
		},

		{
			Scenario: "changed custom deploy with image",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "not-empty",
					},
					CustomDeploy: &metal3api.CustomDeploy{
						Method: "install_not_everything",
					},
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						Image: metal3api.Image{
							URL: "not-empty",
						},
						CustomDeploy: &metal3api.CustomDeploy{
							Method: "install_everything",
						},
					},
				},
			},
			Expected: true,
		},

		{
			Scenario: "removed custom deploy with image",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "not-empty",
					},
					Online: true,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						Image: metal3api.Image{
							URL: "not-empty",
						},
						CustomDeploy: &metal3api.CustomDeploy{
							Method: "install_everything",
						},
					},
				},
			},
			Expected: true,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := tc.Host
			hsm := testStateMachine(t, &host)
			actual := hsm.provisioningCancelled()
			if tc.Expected && !actual {
				t.Error("expected to need deprovisioning")
			}
			if !tc.Expected && actual {
				t.Error("did not expect to need deprovisioning")
			}
		})
	}
}

func TestErrorCountIncreasedOnActionFailure(t *testing.T) {
	defaultError := "some error"
	poweroffError := "some details"
	tests := []struct {
		Scenario           string
		Host               *metal3api.BareMetalHost
		ProvisionerErrorOn string
		originalError      string
		ExpectedError      string
	}{
		{
			Scenario:           "registration",
			Host:               host(metal3api.StateRegistering).build(),
			ProvisionerErrorOn: "ValidateManagementAccess",
			originalError:      defaultError,
			ExpectedError:      defaultError,
		},
		{
			Scenario:           "inspecting",
			Host:               host(metal3api.StateInspecting).build(),
			ProvisionerErrorOn: "InspectHardware",
			originalError:      defaultError,
			ExpectedError:      defaultError,
		},
		{
			Scenario:           "provisioning",
			Host:               host(metal3api.StateProvisioning).SetImageURL("imageSpecUrl").build(),
			ProvisionerErrorOn: "Provision",
			originalError:      defaultError,
			ExpectedError:      defaultError,
		},
		{
			Scenario:           "deprovisioning",
			Host:               host(metal3api.StateDeprovisioning).build(),
			ProvisionerErrorOn: "Deprovision",
			originalError:      defaultError,
			ExpectedError:      defaultError,
		},
		{
			Scenario:           "available-power-on",
			Host:               host(metal3api.StateAvailable).SetImageURL("").SetStatusPoweredOn(false).build(),
			ProvisionerErrorOn: "PowerOn",
			originalError:      defaultError,
			ExpectedError:      defaultError,
		},
		{
			Scenario:           "available-power-off",
			Host:               host(metal3api.StateAvailable).SetImageURL("").SetOnline(false).build(),
			ProvisionerErrorOn: "PowerOff",
			originalError:      poweroffError,
			ExpectedError:      clarifySoftPoweroffFailure + poweroffError,
		},
		{
			Scenario:           "deprecated-ready-power-on",
			Host:               host(metal3api.StateReady).SetImageURL("").SetStatusPoweredOn(false).build(),
			ProvisionerErrorOn: "PowerOn",
			originalError:      defaultError,
			ExpectedError:      defaultError,
		},
		{
			Scenario:           "deprecated-ready-power-off",
			Host:               host(metal3api.StateReady).SetImageURL("").SetOnline(false).build(),
			ProvisionerErrorOn: "PowerOff",
			originalError:      poweroffError,
			ExpectedError:      clarifySoftPoweroffFailure + poweroffError,
		},
		{
			Scenario:           "externally-provisioned-adopt-failed",
			Host:               host(metal3api.StateExternallyProvisioned).SetExternallyProvisioned().build(),
			ProvisionerErrorOn: "Adopt",
			originalError:      defaultError,
			ExpectedError:      defaultError,
		},
		{
			Scenario:           "provisioned-adopt-failed",
			Host:               host(metal3api.StateProvisioned).build(),
			ProvisionerErrorOn: "Adopt",
			originalError:      defaultError,
			ExpectedError:      defaultError,
		},
	}
	for _, tt := range tests {
		t.Run(tt.Scenario, func(t *testing.T) {
			prov := newMockProvisioner()
			reconciler := testNewReconciler(tt.Host)
			hsm := newHostStateMachine(tt.Host, reconciler, prov, true)
			info := makeDefaultReconcileInfo(tt.Host)

			prov.setNextError(tt.ProvisionerErrorOn, tt.originalError)
			result := hsm.ReconcileState(t.Context(), info)

			assert.Equal(t, 1, tt.Host.Status.ErrorCount)
			assert.Equal(t, tt.ExpectedError, tt.Host.Status.ErrorMessage)
			assert.True(t, result.Dirty())
		})
	}
}

func secretAccessProvisionErr(secretName string) error {
	return fmt.Errorf("could not retrieve user data: %w", SecretAccessError{
		secret: secretName,
		key:    "userData",
		err:    errors.New("not found"),
	})
}

func assertActionFailedBackoff(t *testing.T, result actionResult, errorCount int) {
	t.Helper()
	failed, ok := result.(actionFailed)
	require.True(t, ok)
	assert.Equal(t, errorCount, failed.errorCount)
	reconcileResult, err := result.Result()
	require.NoError(t, err)
	lower, upper := errorBackoffBounds(errorCount)
	assert.Greater(t, reconcileResult.RequeueAfter, lower)
	assert.LessOrEqual(t, reconcileResult.RequeueAfter, upper)
	assert.NotEqual(t, hostErrorRetryDelay, reconcileResult.RequeueAfter)
}

func errorBackoffBounds(errorCount int) (time.Duration, time.Duration) {
	if errorCount > maxBackOffCount {
		errorCount = maxBackOffCount
	}
	base := math.Exp2(float64(errorCount))
	// calculateBackoff subtracts up to defaultBackoff of the base as jitter.
	lower := time.Duration(float64(time.Minute) * base * (1 - defaultBackoff))
	upper := time.Duration(float64(time.Minute) * base)
	return lower, upper
}

func assertSecretAccessFailureMetric(t *testing.T, info *reconcileInfo) {
	t.Helper()
	counter := actionFailureCounters.WithLabelValues("SecretAccessError")
	before := promutil.ToFloat64(counter)
	for _, cb := range info.postSaveCallbacks {
		cb()
	}
	assert.InDelta(t, before+1, promutil.ToFloat64(counter), 0.01)
}

func TestActionProvisioningSecretAccessErrorOnly(t *testing.T) {
	secretErr := secretAccessProvisionErr("user-data")
	var wrapped SecretAccessError
	if !errors.As(secretErr, &wrapped) {
		t.Fatal("test error must wrap SecretAccessError")
	}

	testCases := []struct {
		name      string
		err       error
		wantEvent bool
	}{
		{
			name:      "secret access",
			err:       secretErr,
			wantEvent: true,
		},
		{
			name: "unrelated wrapped failure",
			err:  fmt.Errorf("could not retrieve user data: %w", errors.New("timeout")),
		},
		{
			name: "no data in secret",
			err:  NoDataInSecretError{secret: "user-data", key: "userData"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			h := host(metal3api.StateProvisioning).build()
			prov := newMockProvisioner()
			prov.provisionErr = tc.err
			reconciler := testNewReconciler(h)
			info := makeDefaultReconcileInfo(h)

			result := reconciler.actionProvisioning(t.Context(), prov, info)

			if !tc.wantEvent {
				_, isActionErr := result.(actionError)
				assert.True(t, isActionErr)
				assert.Empty(t, h.Status.ErrorType)
				assert.Empty(t, h.Status.ErrorMessage)
				assert.Equal(t, metal3api.OperationalStatusOK, h.Status.OperationalStatus)
				assert.Empty(t, info.events)
				return
			}

			assert.Equal(t, metal3api.StateProvisioning, h.Status.Provisioning.State)
			assert.Equal(t, metal3api.SecretAccessError, h.Status.ErrorType)
			assert.Equal(t, metal3api.OperationalStatusError, h.Status.OperationalStatus)
			assert.Equal(t, wrapped.Error(), h.Status.ErrorMessage)
			assert.Equal(t, 1, h.Status.ErrorCount)
			assert.Equal(t, 0, h.Status.ProvisioningFailCount)
			assert.Len(t, info.events, 1)
			assert.Equal(t, "SecretAccessError", info.events[0].Reason)
			assert.Equal(t, wrapped.Error(), info.events[0].Message)
			assertActionFailedBackoff(t, result, 1)
			assertSecretAccessFailureMetric(t, info)

			// The same condition stays non-fatal, counts another failure, and
			// uses the ErrorCount backoff instead of a fixed delay.
			info.events = nil
			info.postSaveCallbacks = nil
			again := reconciler.actionProvisioning(t.Context(), prov, info)
			assert.Len(t, info.events, 1)
			assert.Equal(t, "SecretAccessError", info.events[0].Reason)
			assert.Equal(t, 2, h.Status.ErrorCount)
			assert.Equal(t, 0, h.Status.ProvisioningFailCount)
			assert.Equal(t, metal3api.StateProvisioning, h.Status.Provisioning.State)
			assert.Equal(t, metal3api.SecretAccessError, h.Status.ErrorType)
			assertActionFailedBackoff(t, again, 2)
		})
	}
}

func TestProvisioningSecretAccessErrorRetriesWithoutDeprovision(t *testing.T) {
	h := host(metal3api.StateProvisioning).build()
	prov := newMockProvisioner()
	prov.provisionErr = secretAccessProvisionErr("user-data")
	reconciler := testNewReconciler(h)
	hsm := newHostStateMachine(h, reconciler, prov, true)

	info := makeDefaultReconcileInfo(h)
	// Match the host key so later reconciles load subresources created on
	// the first pass instead of trying to create them again.
	info.request.Name = h.Name
	info.request.Namespace = h.Namespace
	result := hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateProvisioning, h.Status.Provisioning.State)
	assert.Equal(t, metal3api.SecretAccessError, h.Status.ErrorType)
	assert.Equal(t, metal3api.OperationalStatusError, h.Status.OperationalStatus)
	assert.Contains(t, h.Status.ErrorMessage, `"user-data"`)
	assert.Equal(t, 1, h.Status.ErrorCount)
	assert.Equal(t, 0, h.Status.ProvisioningFailCount)
	assert.Equal(t, 1, prov.provisionCalls)
	if assert.Len(t, info.events, 1) {
		assert.Equal(t, "SecretAccessError", info.events[0].Reason)
		assert.Equal(t, h.Status.ErrorMessage, info.events[0].Message)
	}
	assertActionFailedBackoff(t, result, 1)
	assertSecretAccessFailureMetric(t, info)

	// The next reconcile must keep provisioning. A fatal ErrorType would
	// move the host to deprovisioning before Provision is called again.
	prov.provisionErr = secretAccessProvisionErr("other-data")
	info = makeDefaultReconcileInfo(h)
	info.request.Name = h.Name
	info.request.Namespace = h.Namespace
	result = hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateProvisioning, h.Status.Provisioning.State)
	assert.Contains(t, h.Status.ErrorMessage, `"other-data"`)
	assert.Equal(t, 2, prov.provisionCalls)
	assert.Equal(t, 2, h.Status.ErrorCount)
	assert.Equal(t, 0, h.Status.ProvisioningFailCount)
	assert.Equal(t, metal3api.OperationalStatusError, h.Status.OperationalStatus)
	assert.Equal(t, metal3api.SecretAccessError, h.Status.ErrorType)
	if assert.Len(t, info.events, 1) {
		assert.Equal(t, "SecretAccessError", info.events[0].Reason)
	}
	assertActionFailedBackoff(t, result, 2)

	prov.provisionErr = nil
	info = makeDefaultReconcileInfo(h)
	info.request.Name = h.Name
	info.request.Namespace = h.Namespace
	hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateProvisioned, h.Status.Provisioning.State)
	assert.Empty(t, h.Status.ErrorType)
	assert.Empty(t, h.Status.ErrorMessage)
	assert.Equal(t, metal3api.OperationalStatusOK, h.Status.OperationalStatus)
	assert.Equal(t, 0, h.Status.ErrorCount)
	assert.Equal(t, 0, h.Status.ProvisioningFailCount)
}

func TestProvisioningCancelledClearsSecretAccessError(t *testing.T) {
	const failCount = 2
	h := host(metal3api.StateProvisioning).
		SetStatusError(metal3api.OperationalStatusError, metal3api.SecretAccessError, `could not retrieve userData secret "user-data": not found`, 1).
		build()
	// Removing the image cancels provisioning while the host is still waiting
	// on the Secret.
	h.Spec.Image = nil
	h.Status.ProvisioningFailCount = failCount
	prov := newMockProvisioner()
	reconciler := testNewReconciler(h)
	hsm := newHostStateMachine(h, reconciler, prov, true)
	info := makeDefaultReconcileInfo(h)

	result := hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateDeprovisioning, h.Status.Provisioning.State)
	assert.Empty(t, h.Status.ErrorType)
	assert.Empty(t, h.Status.ErrorMessage)
	assert.Equal(t, metal3api.OperationalStatusOK, h.Status.OperationalStatus)
	assert.Equal(t, failCount, h.Status.ProvisioningFailCount)
	assert.Equal(t, 0, prov.provisionCalls)
	assert.True(t, result.Dirty())
}

func TestProvisioningCancelledFatalErrorIncrementsFailCount(t *testing.T) {
	message := "Image provisioning failed"
	h := host(metal3api.StateProvisioning).
		SetStatusError(metal3api.OperationalStatusError, metal3api.ProvisioningError, message, 1).
		build()
	h.Spec.Image = nil
	prov := newMockProvisioner()
	reconciler := testNewReconciler(h)
	hsm := newHostStateMachine(h, reconciler, prov, true)
	info := makeDefaultReconcileInfo(h)

	hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateDeprovisioning, h.Status.Provisioning.State)
	assert.Equal(t, 1, h.Status.ProvisioningFailCount)
	assert.Equal(t, metal3api.ProvisioningError, h.Status.ErrorType)
	assert.Equal(t, message, h.Status.ErrorMessage)
	assert.Equal(t, metal3api.OperationalStatusError, h.Status.OperationalStatus)
	assert.Equal(t, 0, prov.provisionCalls)
}

func TestProvisioningErrorDeprovisions(t *testing.T) {
	h := host(metal3api.StateProvisioning).
		SetStatusError(metal3api.OperationalStatusError, metal3api.ProvisioningError, "Image provisioning failed", 1).
		build()
	prov := newMockProvisioner()
	reconciler := testNewReconciler(h)
	hsm := newHostStateMachine(h, reconciler, prov, true)
	info := makeDefaultReconcileInfo(h)

	hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateDeprovisioning, h.Status.Provisioning.State)
	assert.Equal(t, 0, prov.provisionCalls)
	assert.Equal(t, metal3api.ProvisioningError, h.Status.ErrorType)
	assert.Equal(t, "Image provisioning failed", h.Status.ErrorMessage)
}

func TestProvisioningMissingOCIAuthSecretRetries(t *testing.T) {
	secretName := "missing-oci-auth"
	h := host(metal3api.StateProvisioning).build()
	h.Spec.Image = &metal3api.Image{
		URL:               "oci://registry.example.com/repo/image:tag",
		OCIAuthSecretName: &secretName,
	}
	prov := newMockProvisioner()
	reconciler := testNewReconciler(h)
	reconciler.APIReader = reconciler.Client
	hsm := newHostStateMachine(h, reconciler, prov, true)

	info := makeDefaultReconcileInfo(h)
	info.request.Name = h.Name
	info.request.Namespace = h.Namespace
	result := hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateProvisioning, h.Status.Provisioning.State)
	assert.Equal(t, metal3api.SecretAccessError, h.Status.ErrorType)
	assert.Equal(t, metal3api.OperationalStatusError, h.Status.OperationalStatus)
	assert.Contains(t, h.Status.ErrorMessage, secretName)
	assert.Equal(t, 1, h.Status.ErrorCount)
	assert.Equal(t, 0, h.Status.ProvisioningFailCount)
	assert.Equal(t, 0, prov.provisionCalls)
	if assert.Len(t, info.events, 1) {
		assert.Equal(t, "SecretAccessError", info.events[0].Reason)
	}
	assertActionFailedBackoff(t, result, 1)

	info = makeDefaultReconcileInfo(h)
	info.request.Name = h.Name
	info.request.Namespace = h.Namespace
	result = hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateProvisioning, h.Status.Provisioning.State)
	assert.Equal(t, metal3api.SecretAccessError, h.Status.ErrorType)
	assert.Equal(t, 2, h.Status.ErrorCount)
	assert.Equal(t, 0, h.Status.ProvisioningFailCount)
	assert.Equal(t, 0, prov.provisionCalls)
	assertActionFailedBackoff(t, result, 2)
}

func TestProvisioningUnsupportedOCIAuthSecretIsFatal(t *testing.T) {
	secretName := "bad-oci-auth"
	h := host(metal3api.StateProvisioning).build()
	h.Spec.Image = &metal3api.Image{
		URL:               "oci://registry.example.com/repo/image:tag",
		OCIAuthSecretName: &secretName,
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: h.Namespace,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"username": []byte("user"),
		},
	}
	prov := newMockProvisioner()
	c := fakeclient.NewClientBuilder().WithObjects(h, secret).Build()
	reconciler := &BareMetalHostReconciler{
		Client:    c,
		APIReader: c,
		Log:       ctrl.Log.WithName("host_state_machine").WithName("BareMetalHost"),
	}
	hsm := newHostStateMachine(h, reconciler, prov, true)
	info := makeDefaultReconcileInfo(h)
	// Match the host key so the firmware settings created while registering
	// are found again instead of failing the next reconcile.
	info.request.Name = h.Name
	info.request.Namespace = h.Namespace

	hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateProvisioning, h.Status.Provisioning.State)
	assert.Equal(t, metal3api.ProvisioningError, h.Status.ErrorType)
	assert.Contains(t, h.Status.ErrorMessage, "unsupported type")
	assert.Equal(t, 1, h.Status.ErrorCount)
	assert.Equal(t, 0, h.Status.ProvisioningFailCount)
	assert.Equal(t, 0, prov.provisionCalls)

	info = makeDefaultReconcileInfo(h)
	info.request.Name = h.Name
	info.request.Namespace = h.Namespace
	hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateDeprovisioning, h.Status.Provisioning.State)
	assert.Equal(t, 1, h.Status.ProvisioningFailCount)
	assert.Equal(t, metal3api.ProvisioningError, h.Status.ErrorType)
	assert.Equal(t, 0, prov.provisionCalls)
}

func TestErrorCountClearedOnStateTransition(t *testing.T) {
	tests := []struct {
		Scenario                     string
		Host                         *metal3api.BareMetalHost
		TargetState                  metal3api.ProvisioningState
		PreserveErrorCountOnComplete bool
	}{
		{
			Scenario:    "registering-to-inspecting",
			Host:        host(metal3api.StateRegistering).build(),
			TargetState: metal3api.StateInspecting,
		},
		{
			Scenario:    "registering-to-preparing",
			Host:        host(metal3api.StateRegistering).DisableInspection().build(),
			TargetState: metal3api.StatePreparing,
		},
		{
			Scenario:    "inspecting-to-preparing",
			Host:        host(metal3api.StateInspecting).build(),
			TargetState: metal3api.StatePreparing,
		},
		{
			Scenario:    "matchprofile-to-preparing",
			Host:        host(metal3api.StateMatchProfile).build(),
			TargetState: metal3api.StatePreparing,
		},
		{
			Scenario:    "preparing-to-ready",
			Host:        host(metal3api.StatePreparing).build(),
			TargetState: metal3api.StateAvailable,
		},
		{
			Scenario:    "provisioning-to-provisioned",
			Host:        host(metal3api.StateProvisioning).build(),
			TargetState: metal3api.StateProvisioned,
		},
		{
			Scenario:    "deprovisioning-to-ready",
			Host:        host(metal3api.StateDeprovisioning).build(),
			TargetState: metal3api.StateAvailable,
		},
		{
			Scenario:    "deprovisioning-to-powering-off",
			Host:        host(metal3api.StateDeprovisioning).setDeletion().withFinalizer().build(),
			TargetState: metal3api.StatePoweringOffBeforeDelete,
		},
		{
			Scenario:    "powering-off-to-deleting",
			Host:        host(metal3api.StatePoweringOffBeforeDelete).setDeletion().withFinalizer().build(),
			TargetState: metal3api.StateDeleting,
		},
	}
	for _, tt := range tests {
		t.Run(tt.Scenario, func(t *testing.T) {
			prov := newMockProvisioner()
			reconciler := testNewReconciler(tt.Host)
			hsm := newHostStateMachine(tt.Host, reconciler, prov, true)
			info := makeDefaultReconcileInfo(tt.Host)

			info.host.Status.ErrorCount = 1
			hsm.ReconcileState(t.Context(), info)

			assert.Equal(t, tt.TargetState, info.host.Status.Provisioning.State)
			assert.Equal(t, 0, info.host.Status.ErrorCount)
		})
	}
}

func TestErrorClean(t *testing.T) {
	tests := []struct {
		Scenario    string
		Host        *metal3api.BareMetalHost
		SecretName  string
		ExpectError bool
	}{
		{
			Scenario: "clean-after-registration-error",
			Host: host(metal3api.StateInspecting).
				SetStatusError(metal3api.OperationalStatusError, metal3api.RegistrationError, "some error", 1).
				build(),
		},
		{
			Scenario: "clean-after-creds-change",
			Host: host(metal3api.StateAvailable).
				SetStatusError(metal3api.OperationalStatusError, metal3api.InspectionError, "some error", 1).
				build(),
			SecretName: "NewCreds",
		},
	}
	for _, tt := range tests {
		t.Run(tt.Scenario, func(t *testing.T) {
			prov := newMockProvisioner()
			hsm := newHostStateMachine(tt.Host, &BareMetalHostReconciler{
				Client: fakeclient.NewFakeClient(),
			}, prov, true)

			info := makeDefaultReconcileInfo(tt.Host)
			if tt.SecretName != "" {
				info.bmcCredsSecret.Name = tt.SecretName
			}

			hsm.ReconcileState(t.Context(), info)

			if tt.ExpectError {
				assert.Equal(t, metal3api.ProvisionedRegistrationError, tt.Host.Status.ErrorType)
				assert.NotEmpty(t, tt.Host.Status.ErrorMessage)
			} else {
				assert.Equal(t, metal3api.OperationalStatusOK, tt.Host.Status.OperationalStatus)
				assert.Empty(t, tt.Host.Status.ErrorType)
				assert.Empty(t, tt.Host.Status.ErrorMessage)
			}
		})
	}
}

func TestDeleteWaitsForDetach(t *testing.T) {
	tests := []struct {
		Scenario                  string
		Host                      *metal3api.BareMetalHost
		ExpectedState             metal3api.ProvisioningState
		ExpectedOperationalStatus metal3api.OperationalStatus
	}{
		{
			Scenario: "detached-delay",
			Host: host(metal3api.StateProvisioned).
				SetOperationalStatus(metal3api.OperationalStatusDetached).
				setDeletion().
				setDetached("{\"deleteAction\": \"delay\"}").
				build(),
			ExpectedState:             metal3api.StateProvisioned,
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
		},
		{
			Scenario: "detached-delete",
			Host: host(metal3api.StateProvisioned).
				SetOperationalStatus(metal3api.OperationalStatusDetached).
				setDeletion().
				setDetached("{\"deleteAction\": \"delete\"}").
				build(),
			ExpectedState:             metal3api.StateDeleting,
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
		},
		{
			Scenario: "detached-not-json",
			Host: host(metal3api.StateProvisioned).
				SetOperationalStatus(metal3api.OperationalStatusDetached).
				setDeletion().
				setDetached("true").
				build(),
			ExpectedState:             metal3api.StateDeleting,
			ExpectedOperationalStatus: metal3api.OperationalStatusDetached,
		},
		{
			Scenario: "detached-no-annotation",
			Host: host(metal3api.StateProvisioned).
				SetOperationalStatus(metal3api.OperationalStatusDetached).
				setDeletion().
				build(),
			ExpectedState:             metal3api.StateProvisioned,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
		{
			Scenario: "attached",
			Host: host(metal3api.StateProvisioned).
				setDeletion().
				build(),
			ExpectedState:             metal3api.StateDeprovisioning,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
		{
			// Deletion requested while the detached annotation is set but the
			// operational status has not been flipped to Detached yet. The host
			// should go straight to Deleting like an already-detached host, not
			// down the Deprovisioning path, which pokes the provisioner the
			// detach was meant to avoid and drags the delete through the
			// 10-minute detached slow poll (issue #3213).
			Scenario: "detached-annotation-delete-before-status",
			Host: host(metal3api.StateProvisioned).
				setDeletion().
				setDetached("{\"deleteAction\": \"delete\"}").
				build(),
			ExpectedState:             metal3api.StateDeleting,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
	}
	for _, tt := range tests {
		t.Run(tt.Scenario, func(t *testing.T) {
			prov := newMockProvisioner()
			hsm := newHostStateMachine(tt.Host, &BareMetalHostReconciler{
				Client: fakeclient.NewFakeClient(),
			}, prov, true)

			info := makeDefaultReconcileInfo(tt.Host)
			hsm.ReconcileState(t.Context(), info)

			assert.Equal(t, tt.ExpectedState, tt.Host.Status.Provisioning.State)
			assert.Equal(t, tt.ExpectedOperationalStatus, tt.Host.Status.OperationalStatus)
		})
	}
}

type hostBuilder struct {
	metal3api.BareMetalHost
}

func host(state metal3api.ProvisioningState) *hostBuilder {
	creds := metal3api.CredentialsStatus{
		Reference: &corev1.SecretReference{
			Name:      "secretRefName",
			Namespace: "secretNs",
		},
		Version: "100",
	}

	return &hostBuilder{
		metal3api.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "foo",
				Namespace: "bar",
			},
			Spec: metal3api.BareMetalHostSpec{
				Online: true,
				Image: &metal3api.Image{
					URL: "not-empty",
				},
				RootDeviceHints: &metal3api.RootDeviceHints{},
			},
			Status: metal3api.BareMetalHostStatus{
				HardwareProfile: profile.DefaultProfileName,
				Provisioning: metal3api.ProvisionStatus{
					State:           state,
					BootMode:        metal3api.DefaultBootMode,
					RootDeviceHints: &metal3api.RootDeviceHints{},
					Image: metal3api.Image{
						URL: "", // needs provisioning
					},
					RAID: &metal3api.RAIDConfig{
						SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
					},
				},
				GoodCredentials:   creds,
				TriedCredentials:  creds,
				OperationalStatus: metal3api.OperationalStatusOK,
				PoweredOn:         true,
			},
		},
	}
}

func (hb *hostBuilder) build() *metal3api.BareMetalHost {
	return &hb.BareMetalHost
}

func (hb *hostBuilder) SaveHostProvisioningSettings() *hostBuilder {
	info := makeDefaultReconcileInfo(&hb.BareMetalHost)
	_, _ = saveHostProvisioningSettings(&hb.BareMetalHost, info)
	return hb
}

func (hb *hostBuilder) SetTriedCredentials() *hostBuilder {
	hb.Status.TriedCredentials = hb.Status.GoodCredentials
	return hb
}

func (hb *hostBuilder) SetExternallyProvisioned() *hostBuilder {
	hb.Spec.ExternallyProvisioned = true
	return hb
}

func (hb *hostBuilder) SetImageURL(url string) *hostBuilder {
	hb.Spec.Image = &metal3api.Image{
		URL: url,
	}
	return hb
}

func (hb *hostBuilder) SetStatusError(opStatus metal3api.OperationalStatus, errType metal3api.ErrorType, errMsg string, errCount int) *hostBuilder {
	hb.Status.OperationalStatus = opStatus
	hb.Status.ErrorType = errType
	hb.Status.ErrorMessage = errMsg
	hb.Status.ErrorCount = errCount

	return hb
}

func (hb *hostBuilder) SetStatusImageURL(url string) *hostBuilder {
	hb.Status.Provisioning.Image.URL = url
	return hb
}

func (hb *hostBuilder) SetStatusPoweredOn(status bool) *hostBuilder {
	hb.Status.PoweredOn = status
	return hb
}

func (hb *hostBuilder) SetOnline(status bool) *hostBuilder {
	hb.Spec.Online = status
	return hb
}

func (hb *hostBuilder) SetOperationalStatus(status metal3api.OperationalStatus) *hostBuilder {
	hb.Status.OperationalStatus = status
	return hb
}

func (hb *hostBuilder) DisableInspection() *hostBuilder {
	if hb.Annotations == nil {
		hb.Annotations = make(map[string]string, 1)
	}
	hb.Annotations[metal3api.InspectAnnotationPrefix] = "disabled"
	return hb
}

func (hb *hostBuilder) setDeletion() *hostBuilder {
	date := metav1.Date(2021, time.January, 18, 10, 18, 0, 0, time.UTC)
	hb.DeletionTimestamp = &date
	return hb
}

func (hb *hostBuilder) withFinalizer() *hostBuilder {
	hb.Finalizers = []string{"test"}
	return hb
}

func (hb *hostBuilder) setDetached(val string) *hostBuilder {
	if hb.Annotations == nil {
		hb.Annotations = make(map[string]string, 1)
	}
	hb.Annotations[metal3api.DetachedAnnotation] = val
	return hb
}

func (hb *hostBuilder) SetNetworkInterfaces(nics []metal3api.NetworkInterface) *hostBuilder {
	hb.Spec.NetworkInterfaces = nics
	return hb
}

func (hb *hostBuilder) SetHardwareDetails(details *metal3api.HardwareDetails) *hostBuilder {
	hb.Status.HardwareDetails = details
	return hb
}

func (hb *hostBuilder) SetCondition(condType string, status metav1.ConditionStatus, reason, message string) *hostBuilder {
	meta.SetStatusCondition(&hb.Status.Conditions, metav1.Condition{
		Type:    condType,
		Status:  status,
		Reason:  reason,
		Message: message,
	})
	return hb
}

func makeDefaultReconcileInfo(host *metal3api.BareMetalHost) *reconcileInfo {
	return &reconcileInfo{
		log:     logf.Log.WithName("controllers").WithName("BareMetalHost").WithName("host_state_machine"),
		host:    host,
		request: ctrl.Request{},
		hardwareData: &metal3api.HardwareData{
			Spec: metal3api.HardwareDataSpec{
				HardwareDetails: host.Status.HardwareDetails,
			},
		},
		bmcCredsSecret: &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:            host.Status.GoodCredentials.Reference.Name,
				Namespace:       host.Status.GoodCredentials.Reference.Namespace,
				ResourceVersion: host.Status.GoodCredentials.Version,
			},
		},
	}
}

func newMockProvisioner() *mockProvisioner {
	return &mockProvisioner{
		hasCapacity:  true,
		nextResults:  make(map[string]provisioner.Result),
		callsNoError: make(map[string]bool),
	}
}

type mockProvisioner struct {
	hasCapacity         bool
	nextResults         map[string]provisioner.Result
	callsNoError        map[string]bool
	registerErr         error
	registerID          string
	registerData        provisioner.ManagementAccessData
	preprovImageFormats []metal3api.ImageFormat
	provisionErr        error
	provisionCalls      int
}

func (m *mockProvisioner) getNextResultByMethod(name string) (result provisioner.Result) {
	if value, ok := m.nextResults[name]; ok {
		result = value
	} else {
		m.callsNoError[name] = true
	}
	return
}

func (m *mockProvisioner) setHasCapacity(hasCapacity bool) {
	m.hasCapacity = hasCapacity
}

func (m *mockProvisioner) HasCapacity(context.Context) (result bool, err error) {
	return m.hasCapacity, nil
}

func (m *mockProvisioner) ProvisioningLimit() int {
	return 20
}

func (m *mockProvisioner) setNextError(methodName, msg string) {
	m.nextResults[methodName] = provisioner.Result{
		ErrorMessage: msg,
	}
}

func (m *mockProvisioner) clearNextError(methodName string) {
	m.nextResults[methodName] = provisioner.Result{}
}

func (m *mockProvisioner) calledNoError(methodName string) bool {
	return m.callsNoError[methodName]
}

func (m *mockProvisioner) Register(_ context.Context, data provisioner.ManagementAccessData, _, _ bool) (result provisioner.Result, provID string, err error) {
	m.registerData = data
	return m.getNextResultByMethod("ValidateManagementAccess"), m.registerID, m.registerErr
}

func (m *mockProvisioner) PreprovisioningImageFormats(_ context.Context) ([]metal3api.ImageFormat, error) {
	return m.preprovImageFormats, nil
}

func (m *mockProvisioner) InspectHardware(_ context.Context, _ provisioner.InspectData, _, _, _ bool) (result provisioner.Result, started bool, details *metal3api.HardwareDetails, err error) {
	details = &metal3api.HardwareDetails{}
	return m.getNextResultByMethod("InspectHardware"), true, details, err
}

func (m *mockProvisioner) UpdateHardwareState(context.Context) (hwState provisioner.HardwareState, err error) {
	return
}

func (m *mockProvisioner) Prepare(_ context.Context, _ provisioner.PrepareData, _ bool, _ bool) (result provisioner.Result, started bool, err error) {
	return m.getNextResultByMethod("Prepare"), m.nextResults["Prepare"].Dirty, err
}

func (m *mockProvisioner) Service(_ context.Context, _ provisioner.ServicingData, _ bool, _ bool) (result provisioner.Result, started bool, err error) {
	return m.getNextResultByMethod("Service"), m.nextResults["Service"].Dirty, err
}

func (m *mockProvisioner) Adopt(_ context.Context, _ provisioner.AdoptData, _ bool) (result provisioner.Result, err error) {
	return m.getNextResultByMethod("Adopt"), err
}

func (m *mockProvisioner) Provision(_ context.Context, _ provisioner.ProvisionData, _ bool) (result provisioner.Result, err error) {
	m.provisionCalls++
	if m.provisionErr != nil {
		return provisioner.Result{}, m.provisionErr
	}
	return m.getNextResultByMethod("Provision"), nil
}

func (m *mockProvisioner) Deprovision(_ context.Context, _ bool, _ metal3api.AutomatedCleaningMode) (result provisioner.Result, err error) {
	return m.getNextResultByMethod("Deprovision"), err
}

func (m *mockProvisioner) Delete(_ context.Context) (result provisioner.Result, err error) {
	return m.getNextResultByMethod("Delete"), err
}

func (m *mockProvisioner) Detach(_ context.Context, _ bool) (result provisioner.Result, err error) {
	res := m.getNextResultByMethod("Detach")
	return res, err
}

func (m *mockProvisioner) PowerOn(_ context.Context, _ bool) (result provisioner.Result, err error) {
	return m.getNextResultByMethod("PowerOn"), err
}

func (m *mockProvisioner) PowerOff(_ context.Context, _ metal3api.RebootMode, _ bool, _ metal3api.AutomatedCleaningMode) (result provisioner.Result, err error) {
	return m.getNextResultByMethod("PowerOff"), err
}

func (m *mockProvisioner) GetFirmwareSettings(_ context.Context, _ bool) (settings metal3api.SettingsMap, schema map[string]metal3api.SettingSchema, err error) {
	return
}

func (m *mockProvisioner) AddBMCEventSubscriptionForNode(_ context.Context, _ *metal3api.BMCEventSubscription, _ provisioner.HTTPHeaders) (result provisioner.Result, err error) {
	return result, nil
}

func (m *mockProvisioner) RemoveBMCEventSubscriptionForNode(_ context.Context, _ metal3api.BMCEventSubscription) (result provisioner.Result, err error) {
	return result, nil
}

func (p *mockProvisioner) GetFirmwareComponents(context.Context) (components []metal3api.FirmwareComponentStatus, err error) {
	return components, nil
}

func (p *mockProvisioner) GetDataImageStatus(context.Context) (isImageAttached bool, err error) {
	return false, nil
}

func (p *mockProvisioner) AttachDataImage(_ context.Context, url string) (err error) {
	return nil
}

func (p *mockProvisioner) DetachDataImage(context.Context) (err error) {
	return nil
}

func (p *mockProvisioner) HasPowerFailure(_ context.Context) bool {
	return false
}

func (p *mockProvisioner) GetHealth(_ context.Context) string {
	return ""
}

func TestHandleAvailableBlocksProvisioningWhenNIInvalid(t *testing.T) {
	featuregatetesting.SetFeatureGateDuringTest(t, features.CurrentFeatureGate, features.FeatureIronicNetworking, true)

	theHost := host(metal3api.StateAvailable).build()

	theHost.Spec.NetworkInterfaces = []metal3api.NetworkInterface{
		{Name: "eth0", HostNetworkAttachment: metal3api.HostNetworkAttachmentRef{Name: "missing-hna"}},
	}
	theHost.Spec.Image = &metal3api.Image{URL: "http://example.com/image"}
	theHost.Status.Provisioning.Image = metal3api.Image{}
	theHost.Status.HardwareDetails = &metal3api.HardwareDetails{
		NIC: []metal3api.NIC{
			{Name: "eth0", MAC: "00:11:22:33:44:55"},
		},
	}
	// Simulate state after initial Preparing cycle set the condition
	theHost.Status.Conditions = append(theHost.Status.Conditions, metav1.Condition{
		Type:   metal3api.NetworkInterfacesValidCondition,
		Status: metav1.ConditionFalse,
		Reason: "AttachmentNotFound",
	})

	prov := newMockProvisioner()
	reconciler := testNewReconciler(theHost)
	hsm := newHostStateMachine(theHost, reconciler, prov, true)
	info := makeDefaultReconcileInfo(theHost)

	hsm.ReconcileState(t.Context(), info)

	assert.Equal(t, metal3api.StateAvailable, hsm.NextState, "should remain in Available when NI validation is False")

	cond := meta.FindStatusCondition(theHost.Status.Conditions, metal3api.NetworkInterfacesValidCondition)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, "AttachmentNotFound", cond.Reason)
}

func TestUpdateBootModeStatus(t *testing.T) {
	testCases := []struct {
		Scenario       string
		SpecValue      metal3api.BootMode
		StatusValue    metal3api.BootMode
		ExpectedValue  metal3api.BootMode
		ExpectedChange bool
	}{
		{
			Scenario:       "default",
			SpecValue:      "",
			StatusValue:    "",
			ExpectedValue:  metal3api.DefaultBootMode,
			ExpectedChange: true,
		},

		{
			Scenario:       "set UEFI",
			SpecValue:      metal3api.UEFI,
			StatusValue:    "",
			ExpectedValue:  metal3api.UEFI,
			ExpectedChange: true,
		},

		{
			Scenario:       "already UEFI",
			SpecValue:      metal3api.UEFI,
			StatusValue:    metal3api.UEFI,
			ExpectedValue:  metal3api.UEFI,
			ExpectedChange: false,
		},

		{
			Scenario:       "set Legacy",
			SpecValue:      metal3api.Legacy,
			StatusValue:    "",
			ExpectedValue:  metal3api.Legacy,
			ExpectedChange: true,
		},

		{
			Scenario:       "already Legacy",
			SpecValue:      metal3api.Legacy,
			StatusValue:    metal3api.Legacy,
			ExpectedValue:  metal3api.Legacy,
			ExpectedChange: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: metal3api.BareMetalHostSpec{
					Image: &metal3api.Image{
						URL: "not-empty",
					},
					Online:   true,
					BootMode: tc.SpecValue,
				},
				Status: metal3api.BareMetalHostStatus{
					Provisioning: metal3api.ProvisionStatus{
						Image: metal3api.Image{
							URL: "also-not-empty",
						},
						BootMode: tc.StatusValue,
					},
				},
			}
			changed := updateBootModeStatus(&host)
			assert.Equal(t, tc.ExpectedChange, changed, "unexpected change response")
			assert.Equal(t, tc.ExpectedValue, host.Status.Provisioning.BootMode)
		})
	}
}

func TestProvisioningRetryLimit(t *testing.T) {
	testCases := []struct {
		Scenario string

		Host                   *metal3api.BareMetalHost
		MaxProvisioningRetries int

		ExpectedState             metal3api.ProvisioningState
		ExpectedProvisioningFail  int
		ExpectedOperationalStatus metal3api.OperationalStatus
	}{
		{
			Scenario: "provisioning-error-increments-fail-count",
			Host: func() *metal3api.BareMetalHost {
				h := host(metal3api.StateProvisioning).build()
				h.Status.ErrorType = metal3api.ProvisioningError
				h.Status.ErrorMessage = "deploy failed"
				h.Status.ProvisioningFailCount = 2
				return h
			}(),
			MaxProvisioningRetries: 5,

			ExpectedState:             metal3api.StateDeprovisioning,
			ExpectedProvisioningFail:  3,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
		{
			Scenario: "retry-limit-reached-stays-available",
			Host: func() *metal3api.BareMetalHost {
				h := host(metal3api.StateAvailable).SaveHostProvisioningSettings().build()
				h.Status.ProvisioningFailCount = 5
				h.Status.LastAttemptedImage = &metal3api.Image{URL: "not-empty"}
				return h
			}(),
			MaxProvisioningRetries: 5,

			ExpectedState:             metal3api.StateAvailable,
			ExpectedProvisioningFail:  5,
			ExpectedOperationalStatus: metal3api.OperationalStatusError,
		},
		{
			Scenario: "below-retry-limit-allows-provisioning",
			Host: func() *metal3api.BareMetalHost {
				h := host(metal3api.StateAvailable).SaveHostProvisioningSettings().build()
				h.Status.ProvisioningFailCount = 4
				h.Status.LastAttemptedImage = &metal3api.Image{URL: "not-empty"}
				return h
			}(),
			MaxProvisioningRetries: 5,

			ExpectedState:             metal3api.StateProvisioning,
			ExpectedProvisioningFail:  4,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
		{
			Scenario: "image-url-change-resets-fail-count",
			Host: func() *metal3api.BareMetalHost {
				h := host(metal3api.StateAvailable).SaveHostProvisioningSettings().build()
				h.Status.ProvisioningFailCount = 5
				h.Status.LastAttemptedImage = &metal3api.Image{URL: "old-image-url", Checksum: "abc123"}
				h.Spec.Image = &metal3api.Image{URL: "new-image-url", Checksum: "abc123"}
				return h
			}(),
			MaxProvisioningRetries: 5,

			ExpectedState:             metal3api.StateProvisioning,
			ExpectedProvisioningFail:  0,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
		{
			Scenario: "checksum-change-resets-fail-count",
			Host: func() *metal3api.BareMetalHost {
				h := host(metal3api.StateAvailable).SaveHostProvisioningSettings().build()
				h.Status.ProvisioningFailCount = 5
				h.Status.LastAttemptedImage = &metal3api.Image{URL: "not-empty", Checksum: "old-checksum"}
				h.Spec.Image = &metal3api.Image{URL: "not-empty", Checksum: "new-checksum"}
				return h
			}(),
			MaxProvisioningRetries: 5,

			ExpectedState:             metal3api.StateProvisioning,
			ExpectedProvisioningFail:  0,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
		{
			Scenario: "same-image-does-not-reset-fail-count",
			Host: func() *metal3api.BareMetalHost {
				h := host(metal3api.StateAvailable).SaveHostProvisioningSettings().build()
				h.Status.ProvisioningFailCount = 3
				h.Status.LastAttemptedImage = &metal3api.Image{URL: "not-empty", Checksum: "abc123"}
				h.Spec.Image = &metal3api.Image{URL: "not-empty", Checksum: "abc123"}
				return h
			}(),
			MaxProvisioningRetries: 5,

			ExpectedState:             metal3api.StateProvisioning,
			ExpectedProvisioningFail:  3,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
		{
			Scenario: "limit-zero-disables-retry-limit",
			Host: func() *metal3api.BareMetalHost {
				h := host(metal3api.StateAvailable).SaveHostProvisioningSettings().build()
				h.Status.ProvisioningFailCount = 100
				h.Status.LastAttemptedImage = &metal3api.Image{URL: "not-empty"}
				return h
			}(),
			MaxProvisioningRetries: 0,

			ExpectedState:             metal3api.StateProvisioning,
			ExpectedProvisioningFail:  100,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
		{
			Scenario: "successful-provisioning-resets-fail-count",
			Host: func() *metal3api.BareMetalHost {
				h := host(metal3api.StateProvisioning).build()
				h.Status.ProvisioningFailCount = 3
				return h
			}(),
			MaxProvisioningRetries: 5,

			ExpectedState:             metal3api.StateProvisioned,
			ExpectedProvisioningFail:  0,
			ExpectedOperationalStatus: metal3api.OperationalStatusOK,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			prov := newMockProvisioner()
			prov.setHasCapacity(true)
			reconciler := testNewReconciler(tc.Host)
			reconciler.MaxProvisioningRetries = tc.MaxProvisioningRetries
			hsm := newHostStateMachine(tc.Host, reconciler, prov, true)
			info := makeDefaultReconcileInfo(tc.Host)

			hsm.ReconcileState(t.Context(), info)

			assert.Equal(t, tc.ExpectedState, tc.Host.Status.Provisioning.State)
			assert.Equal(t, tc.ExpectedProvisioningFail, tc.Host.Status.ProvisioningFailCount)
			assert.Equal(t, tc.ExpectedOperationalStatus, tc.Host.Status.OperationalStatus)
		})
	}
}
