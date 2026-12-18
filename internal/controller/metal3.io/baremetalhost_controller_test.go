package controllers

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/metal3-io/baremetal-operator/pkg/hardwareutils/bmc"
	"github.com/metal3-io/baremetal-operator/pkg/hostclaim"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner/fixture"
	"github.com/metal3-io/baremetal-operator/pkg/secretutils"
	promutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/cluster-api/util/conditions"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

const (
	namespace         string = "test-namespace"
	defaultSecretName string = "bmc-creds-valid" // #nosec
	statusAnnotation  string = `{"operationalStatus":"OK","lastUpdated":"2020-04-15T15:00:50Z","hardwareProfile":"StatusProfile","hardware":{"systemVendor":{"manufacturer":"QEMU","productName":"Standard PC (Q35 + ICH9, 2009)","serialNumber":""},"firmware":{"bios":{"date":"","vendor":"","version":""}},"ramMebibytes":4096,"nics":[{"name":"eth0","model":"0x1af4 0x0001","mac":"00:b7:8b:bb:3d:f6","ip":"172.22.0.64","speedGbps":0,"vlanId":0,"pxe":true},{"name":"eth1","model":"0x1af4  0x0001","mac":"00:b7:8b:bb:3d:f8","ip":"192.168.111.20","speedGbps":0,"vlanId":0,"pxe":false}],"storage":[{"name":"/dev/sda","rotational":true,"sizeBytes":53687091200,"vendor":"QEMU","model":"QEMU HARDDISK","serialNumber":"drive-scsi0-0-0-0","hctl":"6:0:0:0"}],"cpu":{"arch":"x86_64","model":"Intel Xeon E3-12xx v2 (IvyBridge)","clockMegahertz":2494.224,"flags":["aes","apic","arat","avx","clflush","cmov","constant_tsc","cx16","cx8","de","eagerfpu","ept","erms","f16c","flexpriority","fpu","fsgsbase","fxsr","hypervisor","lahf_lm","lm","mca","mce","mmx","msr","mtrr","nopl","nx","pae","pat","pclmulqdq","pge","pni","popcnt","pse","pse36","rdrand","rdtscp","rep_good","sep","smep","sse","sse2","sse4_1","sse4_2","ssse3","syscall","tpr_shadow","tsc","tsc_adjust","tsc_deadline_timer","vme","vmx","vnmi","vpid","x2apic","xsave","xsaveopt","xtopology"],"count":4},"hostname":"node-0"},"provisioning":{"state":"provisioned","ID":"8a0ede17-7b87-44ac-9293-5b7d50b94b08","image":{"url":"bar","checksum":""}},"goodCredentials":{"credentials":{"name":"node-0-bmc-secret","namespace":"metal3"},"credentialsVersion":"879"},"triedCredentials":{"credentials":{"name":"node-0-bmc-secret","namespace":"metal3"},"credentialsVersion":"879"},"errorMessage":"","poweredOn":true,"operationHistory":{"register":{"start":"2020-04-15T12:06:26Z","end":"2020-04-15T12:07:12Z"},"inspect":{"start":"2020-04-15T12:07:12Z","end":"2020-04-15T12:09:29Z"},"provision":{"start":null,"end":null},"deprovision":{"start":null,"end":null}}}`
	hwdAnnotation     string = `{"systemVendor":{"manufacturer":"QEMU","productName":"Standard PC (Q35 + ICH9, 2009)","serialNumber":""},"firmware":{"bios":{"date":"","vendor":"","version":""}},"ramMebibytes":4096,"nics":[{"name":"eth0","model":"0x1af4 0x0001","mac":"00:b7:8b:bb:3d:f6","ip":"172.22.0.64","speedGbps":0,"vlanId":0,"pxe":true}],"storage":[{"name":"/dev/sda","rotational":true,"sizeBytes":53687091200,"vendor":"QEMU","model":"QEMU HARDDISK","serialNumber":"drive-scsi0-0-0-0","hctl":"6:0:0:0"}],"cpu":{"arch":"x86_64","model":"Intel Xeon E3-12xx v2 (IvyBridge)","clockMegahertz":2494.224,"flags":["foo"],"count":4},"hostname":"hwdAnnotation-0"}`
)

func newSecret(name string, data map[string]string) *corev1.Secret {
	return newSecretInNamespace(name, namespace, data)
}

func newSecretInNamespace(name, namespace string, data map[string]string) *corev1.Secret {
	secretData := make(map[string][]byte)
	for k, v := range data {
		secretData[k] = []byte(base64.StdEncoding.EncodeToString([]byte(v)))
	}

	secret := &corev1.Secret{
		TypeMeta: metav1.TypeMeta{
			Kind:       "Secret",
			APIVersion: "v1",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: secretData,
	}

	return secret
}

func newBMCCredsSecret(name, username, password string) *corev1.Secret {
	return newSecret(name, map[string]string{"username": username, "password": password})
}

func newHost(name string, spec *metal3api.BareMetalHostSpec) *metal3api.BareMetalHost {
	return &metal3api.BareMetalHost{
		TypeMeta: metav1.TypeMeta{
			Kind:       "BareMetalHost",
			APIVersion: "metal3.io/v1alpha1",
		}, ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Spec: *spec,
	}
}

func newHostFirmwareSettings(host *metal3api.BareMetalHost, conditions []metav1.Condition) *metal3api.HostFirmwareSettings {
	hfs := &metal3api.HostFirmwareSettings{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: host.Namespace,
		},
		Spec: metal3api.HostFirmwareSettingsSpec{
			Settings: metal3api.DesiredSettingsMap{
				"ProcVirtualization": intstr.FromString("Disabled"),
				"SecureBoot":         intstr.FromString("Enabled"),
			},
		},
		Status: metal3api.HostFirmwareSettingsStatus{
			Settings: metal3api.SettingsMap{
				"ProcVirtualization": "Disabled",
				"SecureBoot":         "Enabled",
			},
		},
	}

	hfs.Status.Conditions = conditions

	return hfs
}

func newDefaultNamedHost(t *testing.T, name string) *metal3api.BareMetalHost {
	t.Helper()
	spec := &metal3api.BareMetalHostSpec{
		BMC: metal3api.BMCDetails{
			Address:         "ipmi://192.168.122.1:6233",
			CredentialsName: defaultSecretName,
		},
		HardwareProfile: "libvirt",
		RootDeviceHints: &metal3api.RootDeviceHints{
			DeviceName:         "userd_devicename",
			HCTL:               "1:2:3:4",
			Model:              "userd_model",
			Vendor:             "userd_vendor",
			SerialNumber:       "userd_serial",
			MinSizeGigabytes:   40,
			WWN:                "userd_wwn",
			WWNWithExtension:   "userd_with_extension",
			WWNVendorExtension: "userd_vendor_extension",
		},
	}
	t.Logf("newNamedHost(%s)", name)
	host := newHost(name, spec)
	host.Status.HardwareProfile = "libvirt"
	return host
}

func newDefaultHost(t *testing.T) *metal3api.BareMetalHost {
	t.Helper()
	return newDefaultNamedHost(t, t.Name())
}

func newTestReconcilerWithFixture(t *testing.T, fix *fixture.Fixture, initObjs ...runtime.Object) *BareMetalHostReconciler {
	t.Helper()
	clientBuilder := fakeclient.NewClientBuilder().WithRuntimeObjects(initObjs...)
	for _, v := range initObjs {
		object, ok := v.(client.Object)
		require.True(t, ok, "failed to cast object to client.Object")
		clientBuilder = clientBuilder.WithStatusSubresource(object)
	}
	c := clientBuilder.Build()
	// Add a default secret that can be used by most hosts.
	bmcSecret := newBMCCredsSecret(defaultSecretName, "User", "Pass")
	_ = c.Create(t.Context(), bmcSecret)

	return &BareMetalHostReconciler{
		Client:             c,
		ProvisionerFactory: fix,
		Log:                ctrl.Log.WithName("controllers").WithName("BareMetalHost"),
		APIReader:          c,
	}
}

func newTestReconciler(t *testing.T, initObjs ...runtime.Object) *BareMetalHostReconciler {
	t.Helper()
	fix := fixture.Fixture{}
	return newTestReconcilerWithFixture(t, &fix, initObjs...)
}

type DoneFunc func(host *metal3api.BareMetalHost, result reconcile.Result) bool

func newRequest(host *metal3api.BareMetalHost) ctrl.Request {
	namespacedName := types.NamespacedName{
		Namespace: host.ObjectMeta.Namespace,
		Name:      host.ObjectMeta.Name,
	}
	return ctrl.Request{NamespacedName: namespacedName}
}

func tryReconcile(t *testing.T, r *BareMetalHostReconciler, host *metal3api.BareMetalHost, isDone DoneFunc) {
	t.Helper()
	request := newRequest(host)

	for i := 0; ; i++ {
		t.Logf("tryReconcile: top of loop %d", i)
		if i >= 25 {
			t.Fatal("Exceeded 25 iterations")
		}

		result, err := r.Reconcile(t.Context(), request)

		if err != nil {
			t.Fatal(err)
		}

		// The FakeClient keeps a copy of the object we update, so we
		// need to replace the one we have with the updated data in
		// order to test it. In case it was not found, let's set it to nil
		updatedHost := &metal3api.BareMetalHost{}
		if err = r.Get(t.Context(), request.NamespacedName, updatedHost); k8serrors.IsNotFound(err) {
			host = nil
		} else {
			updatedHost.DeepCopyInto(host)
		}

		if isDone(host, result) {
			t.Logf("tryReconcile: loop done %d", i)
			break
		}

		t.Logf("tryReconcile: loop bottom %d result=%v", i, result)
		if !result.Requeue && result.RequeueAfter == 0 {
			t.Fatalf("Ended reconcile at iteration %d without test condition being true", i)
		}
	}
}

func waitForStatus(t *testing.T, r *BareMetalHostReconciler, host *metal3api.BareMetalHost, desiredStatus metal3api.OperationalStatus) {
	t.Helper()
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			state := host.OperationalStatus()
			t.Logf("Waiting for status %s: %s", desiredStatus, state)
			return state == desiredStatus
		},
	)
}

func waitForError(t *testing.T, r *BareMetalHostReconciler, host *metal3api.BareMetalHost) {
	t.Helper()
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("Waiting for error: %q", host.Status.ErrorMessage)
			return host.Status.ErrorMessage != ""
		},
	)
}

func waitForNoError(t *testing.T, r *BareMetalHostReconciler, host *metal3api.BareMetalHost) {
	t.Helper()
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("Waiting for no error message: %q", host.Status.ErrorMessage)
			return host.Status.ErrorMessage == ""
		},
	)
}

func waitForProvisioningState(t *testing.T, r *BareMetalHostReconciler, host *metal3api.BareMetalHost, desiredState metal3api.ProvisioningState) {
	t.Helper()
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("Waiting for state %q have state %q", desiredState, host.Status.Provisioning.State)
			return host.Status.Provisioning.State == desiredState
		},
	)
}

// TestHardwareDetails_EmptyStatus ensures that hardware details in
// the status field are populated when the hardwaredetails annotation
// is present and no existing HarwareDetails are present.
func TestHardwareDetails_EmptyStatus(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.HardwareDetailsAnnotation: hwdAnnotation,
	}

	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, found := host.Annotations[metal3api.HardwareDetailsAnnotation]
			if host.Status.HardwareDetails != nil && host.Status.HardwareDetails.Hostname == "hwdAnnotation-0" && !found {
				return true
			}
			return false
		},
	)
}

// TestHardwareDetails_FromHardwareData ensures that hardware details in
// the status field are populated when the HardwareData object
// is present and no existing HarwareDetails are present.
func TestHardwareDetails_FromHardwareData(t *testing.T) {
	host := newDefaultHost(t)
	hwdata := &metal3api.HardwareData{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: host.Namespace,
		},
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{},
		},
	}
	err := json.Unmarshal([]byte(hwdAnnotation), hwdata.Spec.HardwareDetails)
	require.NoError(t, err)

	r := newTestReconciler(t, host, hwdata)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, found := host.Annotations[metal3api.HardwareDetailsAnnotation]
			if host.Status.HardwareDetails != nil && host.Status.HardwareDetails.Hostname == "hwdAnnotation-0" && !found {
				return true
			}
			return false
		},
	)
}

// TestHardwareDetails_StatusPresent ensures that hardware details in
// the hardwaredetails annotation is ignored with existing Status.
func TestHardwareDetails_StatusPresent(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.HardwareDetailsAnnotation: hwdAnnotation,
	}
	time := metav1.Now()
	host.Status.LastUpdated = &time
	hwd := metal3api.HardwareDetails{}
	hwd.Hostname = "existinghost"
	host.Status.HardwareDetails = &hwd

	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, found := host.Annotations[metal3api.HardwareDetailsAnnotation]
			if host.Status.HardwareDetails != nil && host.Status.HardwareDetails.Hostname == "existinghost" && !found {
				return true
			}
			return false
		},
	)
}

// TestHardwareDetails_StatusPresentInspectDisabled ensures that
// hardware details in the hardwaredetails annotation are consumed
// even when existing status exists, when inspection is disabled.
func TestHardwareDetails_StatusPresentInspectDisabled(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.InspectAnnotationPrefix:   "disabled",
		metal3api.HardwareDetailsAnnotation: hwdAnnotation,
	}
	time := metav1.Now()
	host.Status.LastUpdated = &time
	hwd := metal3api.HardwareDetails{}
	hwd.Hostname = "existinghost"
	host.Status.HardwareDetails = &hwd

	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, found := host.Annotations[metal3api.HardwareDetailsAnnotation]
			if host.Status.HardwareDetails != nil && host.Status.HardwareDetails.Hostname == "hwdAnnotation-0" && !found {
				return true
			}
			return false
		},
	)
}

// TestHardwareDetails_StatusPresentInspectDisabled ensures that
// hardware details in the HardwareData object are consumed
// even when existing status exists, when inspection is disabled.
func TestHardwareDetails_HardwareDataStatusPresentInspectDisabled(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.InspectionMode = metal3api.InspectionModeDisabled
	time := metav1.Now()
	host.Status.LastUpdated = &time
	hwd := metal3api.HardwareDetails{}
	hwd.Hostname = "existinghost"
	host.Status.HardwareDetails = &hwd

	hwdata := &metal3api.HardwareData{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: host.Namespace,
		},
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{},
		},
	}
	err := json.Unmarshal([]byte(hwdAnnotation), hwdata.Spec.HardwareDetails)
	require.NoError(t, err)

	r := newTestReconciler(t, host, hwdata)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, found := host.Annotations[metal3api.HardwareDetailsAnnotation]
			if host.Status.HardwareDetails != nil && host.Status.HardwareDetails.Hostname == "hwdAnnotation-0" && !found {
				return true
			}
			return false
		},
	)
}

// TestHardwareDetails_Invalid
// Tests scenario where the hardwaredetails value is invalid.
func TestHardwareDetails_Invalid(t *testing.T) {
	host := newDefaultHost(t)
	badAnnotation := fmt.Sprintf("{\"hardware\": %s}", hwdAnnotation)
	host.Annotations = map[string]string{
		metal3api.InspectAnnotationPrefix:   "disabled",
		metal3api.HardwareDetailsAnnotation: badAnnotation,
	}
	time := metav1.Now()
	host.Status.LastUpdated = &time
	hwd := metal3api.HardwareDetails{}
	hwd.Hostname = "existinghost"
	host.Status.HardwareDetails = &hwd

	r := newTestReconciler(t, host)
	request := newRequest(host)
	_, err := r.Reconcile(t.Context(), request)
	expectedErr := "json: unknown field"
	assert.Contains(t, err.Error(), expectedErr)
}

// TestStatusAnnotation_EmptyStatus ensures that status is manually populated
// when status annotation is present and status field is empty.
func TestStatusAnnotation_EmptyStatus(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.StatusAnnotation: statusAnnotation,
	}
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}

	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			if host.Status.HardwareProfile == "StatusProfile" && host.Status.Provisioning.Image.URL == "bar" {
				return true
			}
			return false
		},
	)
}

// TestStatusAnnotation_StatusPresent tests that if status is present
// status annotation is ignored and deleted.
func TestStatusAnnotation_StatusPresent(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.StatusAnnotation: statusAnnotation,
	}

	host.Spec.Online = true
	time := metav1.Now()
	host.Status.LastUpdated = &time
	host.Status.Provisioning.Image = metal3api.Image{URL: "foo", Checksum: "123"}
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, found := host.Annotations[metal3api.StatusAnnotation]
			if host.Status.HardwareProfile != "StatusProfile" && host.Status.Provisioning.Image.URL == "foo" && !found {
				return true
			}
			return false
		},
	)
}

// TestStatusAnnotation_Partial ensures that if the status annotation
// does not include the LastUpdated value reconciliation does not go
// into an infinite loop.
func TestStatusAnnotation_Partial(t *testing.T) {
	// Build a version of the annotation text that does not include
	// a LastUpdated value.
	unpackedStatus, err := unmarshalStatusAnnotation([]byte(statusAnnotation))
	if err != nil {
		t.Fatal(err)
		return
	}
	unpackedStatus.LastUpdated = nil
	packedStatus, err := json.Marshal(unpackedStatus)
	if err != nil {
		t.Fatal(err)
		return
	}

	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.StatusAnnotation: string(packedStatus),
	}
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}

	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			if host.Status.HardwareProfile == "StatusProfile" && host.Status.Provisioning.Image.URL == "bar" {
				return true
			}
			return false
		},
	)
}

// TestHardwareDataExist ensures hardwareData takes precedence over
// statusAnnotation when updating during BareMetalHost status.
func TestHardwareDataExist(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.StatusAnnotation: statusAnnotation,
	}
	host.Spec.Online = true

	hardwareData := &metal3api.HardwareData{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: host.Namespace,
		},
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				CPU: metal3api.CPU{
					Model: "fake-model",
				},
				Hostname: host.Name,
			},
		},
	}

	r := newTestReconciler(t, host, hardwareData)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, found := host.Annotations[metal3api.StatusAnnotation]
			if found && host.Status.HardwareDetails.CPU.Model != "fake-model" {
				return false
			}
			return true
		},
	)
}

// TestPause ensures that the requeue happens when the pause annotation is there.
func TestPause(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.PausedAnnotation: "true",
	}
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			// Because the host is created with the annotation, we
			// expect it to never have any reconciling done at all, so
			// it has no finalizer.
			t.Logf("requeue: %v  finalizers: %v", result.Requeue, host.Finalizers)
			if !result.Requeue && len(host.Finalizers) == 0 {
				return true
			}
			return false
		},
	)
}

// TestInspectDisabled ensures that Inspection is skipped when disabled.
func TestInspectDisabled(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{
		metal3api.InspectAnnotationPrefix: "disabled",
	}
	r := newTestReconciler(t, host)
	waitForProvisioningState(t, r, host, metal3api.StatePreparing)
	assert.Nil(t, host.Status.HardwareDetails)
}

// TestInspectEnabled ensures that Inspection is completed when not disabled.
func TestInspectEnabled(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)
	waitForProvisioningState(t, r, host, metal3api.StatePreparing)
	assert.NotNil(t, host.Status.HardwareDetails)
}

// TestInspectLLDPData ensures that LLDP data is removed from BareMetalHost status
// but retained in HardwareData resource.
func TestInspectLLDPData(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	// Wait for inspection to complete
	waitForProvisioningState(t, r, host, metal3api.StatePreparing)

	// Verify that the BMH status has hardware details
	assert.NotNil(t, host.Status.HardwareDetails, "Hardware details should not be nil")
	assert.Len(t, host.Status.HardwareDetails.NIC, 2, "Should have 2 NICs")

	// Verify that HardwareData resource was created with LLDP data intact
	hardwareData := &metal3api.HardwareData{}
	hardwareDataKey := client.ObjectKey{
		Name:      host.Name,
		Namespace: host.Namespace,
	}
	err := r.Client.Get(t.Context(), hardwareDataKey, hardwareData)
	require.NoError(t, err, "HardwareData should be created")
	assert.NotNil(t, hardwareData.Spec.HardwareDetails, "HardwareData should have hardware details")
	assert.Len(t, hardwareData.Spec.HardwareDetails.NIC, 2, "HardwareData should have 2 NICs")

	// Verify LLDP data is present in HardwareData
	assert.NotNil(t, hardwareData.Spec.HardwareDetails.NIC[0].LLDP, "LLDP data should be present in HardwareData for NIC 0")
	assert.Equal(t, "aa:bb:cc:dd:ee:ff", hardwareData.Spec.HardwareDetails.NIC[0].LLDP.SwitchID)
	assert.Equal(t, "Ethernet1/1", hardwareData.Spec.HardwareDetails.NIC[0].LLDP.PortID)
	assert.Equal(t, "switch01.example.com", hardwareData.Spec.HardwareDetails.NIC[0].LLDP.SwitchSystemName)

	assert.NotNil(t, hardwareData.Spec.HardwareDetails.NIC[1].LLDP, "LLDP data should be present in HardwareData for NIC 1")
	assert.Equal(t, "ff:ee:dd:cc:bb:aa", hardwareData.Spec.HardwareDetails.NIC[1].LLDP.SwitchID)
	assert.Equal(t, "Ethernet1/2", hardwareData.Spec.HardwareDetails.NIC[1].LLDP.PortID)
	assert.Equal(t, "switch02.example.com", hardwareData.Spec.HardwareDetails.NIC[1].LLDP.SwitchSystemName)
}

// TestAddFinalizers ensures that the finalizers for the host are
// updated as part of reconciling it.
func TestAddFinalizers(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("host finalizers: %v", host.ObjectMeta.Finalizers)
			if !slices.Contains(host.ObjectMeta.Finalizers, metal3api.BareMetalHostFinalizer) {
				return false
			}

			hostSecret := getHostSecret(t, r, host)
			t.Logf("BMC secret finalizers: %v", hostSecret.ObjectMeta.Finalizers)

			return slices.Contains(hostSecret.ObjectMeta.Finalizers, secretutils.SecretsFinalizer)
		},
	)
}

// TestDoNotAddSecretFinalizersDuringDelete verifies that during a host deletion,
// in case the removal of a secret finalizer triggers an immediate reconcile loop,
// then the secret finalizer is not added again.
func TestDoNotAddSecretFinalizersDuringDelete(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	// Let the host reach the available state before deleting it
	waitForProvisioningState(t, r, host, metal3api.StateAvailable)
	err := doDeleteHost(host, r)
	require.NoError(t, err)
	waitForProvisioningState(t, r, host, metal3api.StateDeleting)

	// The next reconcile loop will start the delete process,
	// and as a first step the Ironic node will be removed
	request := newRequest(host)
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)

	// The next reconcile loop remove the finalizers from
	// both the host and the secret.
	// The fake client will immediately remove the host
	// from its cache, so let's keep the latest updated
	// host
	err = r.Get(t.Context(), request.NamespacedName, host)
	require.NoError(t, err)
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)

	// To simulate an immediate reconciliation loop due the
	// secret update (and a slow host deletion), let's push
	// back the host in the client cache.
	host.ResourceVersion = ""
	err = r.Client.Create(t.Context(), host)
	require.NoError(t, err)
	previousSecret := getHostSecret(t, r, host)
	_, err = r.Reconcile(t.Context(), request)
	require.NoError(t, err)

	// Secret must remain unchanged
	actualSecret := getHostSecret(t, r, host)
	assert.Empty(t, actualSecret.Finalizers)
	assert.Equal(t, previousSecret.ResourceVersion, actualSecret.ResourceVersion)
}

// TestSetLastUpdated ensures that the lastUpdated timestamp in the
// status is set to a non-zero value during reconciliation.
func TestSetLastUpdated(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("LastUpdated: %v", host.Status.LastUpdated)
			return !host.Status.LastUpdated.IsZero()
		},
	)
}

func makeReconcileInfo(host *metal3api.BareMetalHost) *reconcileInfo {
	return &reconcileInfo{
		log:  logf.Log.WithName("controllers").WithName("BareMetalHost").WithName("baremetal_controller"),
		host: host,
	}
}

func TestHasRebootAnnotation(t *testing.T) {
	testCases := []struct {
		Scenario       string
		Annotations    map[string]string
		expectForce    bool
		expectedReboot bool
		expectedMode   metal3api.RebootMode
	}{
		{
			Scenario: "No annotations",
		},
		{
			Scenario: "Simple with empty value",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix: "",
			},
			expectedReboot: true,
		},
		{
			Scenario: "Suffixed with empty value",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "",
			},
			expectedReboot: true,
		},
		{
			Scenario: "Two suffixed with empty value",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "",
				metal3api.RebootAnnotationPrefix + "/bar": "",
			},
			expectedReboot: true,
		},
		{
			Scenario: "Suffixed with soft reboot",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "{\"mode\": \"soft\"}",
			},
			expectedReboot: true,
			expectedMode:   metal3api.RebootModeSoft,
		},
		{
			Scenario: "Suffixed with hard reboot",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "{\"mode\": \"hard\"}",
			},
			expectedReboot: true,
			expectedMode:   metal3api.RebootModeHard,
		},
		{
			Scenario: "Suffixed with bad JSON",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "{\"bad\"= \"json\"]",
			},
			expectedReboot: true,
		},
		{
			Scenario: "Two suffixed with different values",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "{\"mode\": \"hard\"}",
				metal3api.RebootAnnotationPrefix + "/bar": "{\"mode\": \"soft\"}",
			},
			expectedReboot: true,
			expectedMode:   metal3api.RebootModeHard,
		},
		{
			Scenario: "Suffixed with force",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "{\"force\": true}",
			},
			expectForce:    true,
			expectedReboot: true,
		},
		{
			Scenario: "Expect force",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "{\"mode\": \"hard\"}",
			},
			expectForce:    true,
			expectedReboot: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := newDefaultHost(t)
			info := makeReconcileInfo(host)
			host.Annotations = tc.Annotations

			if tc.expectedMode == "" {
				tc.expectedMode = metal3api.RebootModeSoft
			}

			hasReboot, rebootMode := hasRebootAnnotation(info, tc.expectForce)
			assert.Equal(t, tc.expectedReboot, hasReboot)
			assert.Equal(t, tc.expectedMode, rebootMode)
		})
	}
}

func TestClearRebootAnnotations(t *testing.T) {
	testCases := []struct {
		Scenario            string
		Annotations         map[string]string
		ExpectedAnnotations map[string]string
		ExpectedDirty       bool
	}{
		{
			Scenario: "Base reboot annotation",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix: "",
			},
			ExpectedAnnotations: map[string]string{},
			ExpectedDirty:       true,
		},
		{
			Scenario: "Suffixed reboot annotation",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "",
			},
			ExpectedAnnotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "",
			},
			ExpectedDirty: false,
		},
		{
			Scenario: "Base and suffixed reboot annotations",
			Annotations: map[string]string{
				metal3api.RebootAnnotationPrefix:          "",
				metal3api.RebootAnnotationPrefix + "/foo": "",
				metal3api.RebootAnnotationPrefix + "/bar": "{\"mode\":\"hard\"}",
			},
			ExpectedAnnotations: map[string]string{
				metal3api.RebootAnnotationPrefix + "/foo": "",
				metal3api.RebootAnnotationPrefix + "/bar": "{\"mode\":\"hard\"}",
			},
			ExpectedDirty: true,
		},
		{
			Scenario: "No reboot annotations",
			Annotations: map[string]string{
				"example.metal3.io/not-reboot": "true",
			},
			ExpectedAnnotations: map[string]string{
				"example.metal3.io/not-reboot": "true",
			},
			ExpectedDirty: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := newDefaultHost(t)
			host.Annotations = tc.Annotations

			dirty := clearRebootAnnotations(host)

			assert.Equal(t, tc.ExpectedDirty, dirty)
			assert.Equal(t, tc.ExpectedAnnotations, host.Annotations)
		})
	}
}

// TestRebootWithSuffixlessAnnotation tests full reboot cycle with suffixless
// annotation which doesn't wait for annotation removal before power on.
func TestRebootWithSuffixlessAnnotation(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = make(map[string]string)
	host.Annotations[metal3api.RebootAnnotationPrefix] = ""
	host.Status.PoweredOn = true
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Spec.Image.URL = "foo"
	host.Status.Provisioning.Image.URL = "foo"

	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return !host.Status.PoweredOn
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			if _, exists := host.Annotations[metal3api.RebootAnnotationPrefix]; exists {
				return false
			}

			return true
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)

	// make sure we don't go into another reboot
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)
}

// TestRebootWithSuffixedAnnotation tests a full reboot cycle, with suffixed annotation
// to verify that controller holds power off until annotation removal.
func TestRebootWithSuffixedAnnotation(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = make(map[string]string)
	annotation := metal3api.RebootAnnotationPrefix + "/foo"
	host.Annotations[annotation] = ""
	host.Status.PoweredOn = true
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Spec.Image.URL = "foo"
	host.Status.Provisioning.Image.URL = "foo"

	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return !host.Status.PoweredOn
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			// we expect that the machine will be powered off until we remove annotation
			return !host.Status.PoweredOn
		},
	)

	delete(host.Annotations, annotation)
	err := r.Update(t.Context(), host)
	require.NoError(t, err)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)

	// make sure we don't go into another reboot
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)
}

// TestRebootWithSuffixedAnnotation tests a full reboot cycle, with suffixed annotation
// to verify that controller holds power off until annotation removal.
func TestRebootWithSuffixedAnnotationPowerOffDisabled(t *testing.T) {
	host := newDefaultHost(t)
	host.Status.PoweredOn = true
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Spec.Image.URL = "foo"
	host.Status.Provisioning.Image.URL = "foo"
	host.Spec.DisablePowerOff = true

	fix := fixture.Fixture{DisablePowerOff: true, PoweredOn: true}
	r := newTestReconcilerWithFixture(t, &fix, host)

	// bmh reconcils until credentials are verified as valid
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.GoodCredentials.Reference != nil
		},
	)

	assert.True(t, host.Status.PoweredOn)
	assert.False(t, fix.RebootCalled)

	// Add the reboot annotation
	host.Annotations = make(map[string]string)
	host.Annotations[metal3api.RebootAnnotationPrefix] = "{\"mode\":\"soft\"}"
	err := r.Update(t.Context(), host)
	require.NoError(t, err)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, ok := host.Annotations[metal3api.RebootAnnotationPrefix]
			return !ok
		},
	)

	assert.True(t, host.Status.PoweredOn)
	assert.True(t, fix.RebootCalled)
}

// TestRebootWithServicing tests full reboot cycle with suffixless
// annotation and servicing.
func TestRebootWithServicing(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = make(map[string]string)
	host.Annotations[metal3api.RebootAnnotationPrefix] = ""
	host.Status.PoweredOn = true
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Spec.Image.URL = "foo"
	host.Status.Provisioning.Image.URL = "foo"

	// HUP creation
	hup := &metal3api.HostUpdatePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: namespace,
		},
		Spec: metal3api.HostUpdatePolicySpec{
			FirmwareSettings: metal3api.HostUpdatePolicyOnReboot,
			FirmwareUpdates:  metal3api.HostUpdatePolicyOnReboot,
		},
	}

	hfs := newHostFirmwareSettings(host,
		[]metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	)
	hfsKey := client.ObjectKey{
		Name:      hfs.Name,
		Namespace: hfs.Namespace,
	}

	r := newTestReconciler(t, host, hup, hfs)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.OperationalStatus == metal3api.OperationalStatusOK && !host.Status.PoweredOn
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			_, exists := host.Annotations[metal3api.RebootAnnotationPrefix]
			return host.Status.OperationalStatus == metal3api.OperationalStatusOK && !exists
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			if host.Status.OperationalStatus == metal3api.OperationalStatusServicing && !host.Status.PoweredOn {
				assert.NoError(t, r.Client.Get(t.Context(), hfsKey, hfs))
				hfs.Status.Conditions = []metav1.Condition{
					{Type: "ChangeDetected", Status: "False", Reason: "Success"},
					{Type: "Valid", Status: "True", Reason: "Success"},
				}
				assert.NoError(t, r.Client.Status().Update(t.Context(), hfs))
				return true
			}
			return false
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.OperationalStatus == metal3api.OperationalStatusOK && !host.Status.PoweredOn
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)

	// make sure we don't go into another reboot
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)
}

// TestServicingEvents checks that a servicing run publishes one
// ServicingStarted and one ServicingComplete event.
func TestServicingEvents(t *testing.T) {
	host := newDefaultHost(t)
	host.Status.PoweredOn = false
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Status.Provisioning.Image.URL = "foo"

	hup := &metal3api.HostUpdatePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: namespace,
		},
		Spec: metal3api.HostUpdatePolicySpec{
			FirmwareSettings: metal3api.HostUpdatePolicyOnReboot,
		},
	}

	hfs := newHostFirmwareSettings(host,
		[]metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	)
	hfsKey := client.ObjectKey{
		Name:      hfs.Name,
		Namespace: hfs.Namespace,
	}

	r := newTestReconciler(t, host, hup, hfs)

	eventsWithReason := func(reason string) []corev1.Event {
		events := &corev1.EventList{}
		require.NoError(t, r.Client.List(t.Context(), events))
		return slices.DeleteFunc(events.Items, func(e corev1.Event) bool {
			return e.Reason != reason
		})
	}
	countEvents := func(reason string) int {
		return len(eventsWithReason(reason))
	}

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.OperationalStatus == metal3api.OperationalStatusServicing
		},
	)
	assert.Equal(t, 1, countEvents("ServicingStarted"))
	assert.Equal(t, 0, countEvents("ServicingComplete"))

	// Reconcile again while servicing is in progress, the event must not repeat.
	for range 3 {
		_, err := r.Reconcile(t.Context(), newRequest(host))
		require.NoError(t, err)
	}
	assert.Equal(t, 1, countEvents("ServicingStarted"))

	// The settings are applied.
	require.NoError(t, r.Client.Get(t.Context(), hfsKey, hfs))
	hfs.Status.Conditions = []metav1.Condition{
		{Type: "ChangeDetected", Status: "False", Reason: "Success"},
		{Type: "Valid", Status: "True", Reason: "Success"},
	}
	require.NoError(t, r.Client.Status().Update(t.Context(), hfs))

	waitForStatus(t, r, host, metal3api.OperationalStatusOK)
	assert.Equal(t, 1, countEvents("ServicingStarted"))
	assert.Equal(t, 1, countEvents("ServicingComplete"))
	// The message must not claim success: servicing also ends this way when
	// the provisioner aborts it because the firmware specs were removed.
	if completed := eventsWithReason("ServicingComplete"); assert.Len(t, completed, 1) {
		assert.Equal(t, "Host servicing finished", completed[0].Message)
	}

	// Nothing to service anymore, the servicing events must not repeat.
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)
	assert.Equal(t, 1, countEvents("ServicingStarted"))
	assert.Equal(t, 1, countEvents("ServicingComplete"))
}

// TestRebootWithoutServicing ensures Servicing is not triggered if HostUpdatePolicy doesn't exist.
func TestRebootWithoutServicing(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = make(map[string]string)
	host.Annotations[metal3api.RebootAnnotationPrefix] = ""
	host.Status.PoweredOn = true
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Spec.Image.URL = "foo"
	host.Status.Provisioning.Image.URL = "foo"

	hfs := newHostFirmwareSettings(host,
		[]metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	)

	r := newTestReconciler(t, host, hfs)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return !host.Status.PoweredOn
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			if _, exists := host.Annotations[metal3api.RebootAnnotationPrefix]; exists {
				return false
			}

			return true
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)

	// make sure we don't go into another reboot
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn
		},
	)
}

// TestRebootWithOnRequestPolicy ensures that a reboot does not apply changes
// whose HostUpdatePolicy is onRequest.
func TestRebootWithOnRequestPolicy(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{metal3api.RebootAnnotationPrefix: ""}
	host.Status.PoweredOn = true
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Status.Provisioning.Image.URL = "foo"

	hup := newHostUpdatePolicy(host, metal3api.HostUpdatePolicyOnRequest)
	hfs := newHostFirmwareSettings(host,
		[]metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	)

	fix := fixture.Fixture{PoweredOn: true}
	r := newTestReconcilerWithFixture(t, &fix, host, hup, hfs)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.NotEqual(t, metal3api.OperationalStatusServicing, host.Status.OperationalStatus)
			return !host.Status.PoweredOn
		},
	)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.NotEqual(t, metal3api.OperationalStatusServicing, host.Status.OperationalStatus)
			return host.Status.PoweredOn
		},
	)
}

func newHostUpdatePolicy(host *metal3api.BareMetalHost, policy metal3api.UpdatePolicy) *metal3api.HostUpdatePolicy {
	return &metal3api.HostUpdatePolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: host.Namespace,
		},
		Spec: metal3api.HostUpdatePolicySpec{
			FirmwareSettings: policy,
			FirmwareUpdates:  policy,
		},
	}
}

func hasEventWithReason(t *testing.T, r *BareMetalHostReconciler, host *metal3api.BareMetalHost, reason string) bool {
	t.Helper()
	events := &corev1.EventList{}
	require.NoError(t, r.List(t.Context(), events, client.InNamespace(host.Namespace)))
	for _, event := range events.Items {
		if event.Reason == reason && event.InvolvedObject.Name == host.Name {
			return true
		}
	}
	return false
}

// TestServiceAnnotationWithServicing tests that the service annotation
// triggers servicing without powering the host off.
func TestServiceAnnotationWithServicing(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{metal3api.ServiceAnnotation: ""}
	host.Status.PoweredOn = true
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Status.Provisioning.Image.URL = "foo"

	hup := newHostUpdatePolicy(host, metal3api.HostUpdatePolicyOnRequest)
	hfs := newHostFirmwareSettings(host,
		[]metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	)

	fix := fixture.Fixture{PoweredOn: true}
	r := newTestReconcilerWithFixture(t, &fix, host, hup, hfs)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.True(t, host.Status.PoweredOn)
			return host.Status.OperationalStatus == metal3api.OperationalStatusServicing
		},
	)

	// The annotation is kept while servicing is in progress
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.True(t, host.Status.PoweredOn)
			assert.Equal(t, metal3api.OperationalStatusServicing, host.Status.OperationalStatus)
			assert.Contains(t, host.Annotations, metal3api.ServiceAnnotation)
			return fix.LastServicingData != nil
		},
	)

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(hfs), hfs))
	hfs.Status.Conditions = []metav1.Condition{
		{Type: "ChangeDetected", Status: "False", Reason: "Success"},
		{Type: "Valid", Status: "True", Reason: "Success"},
	}
	require.NoError(t, r.Status().Update(t.Context(), hfs))

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.True(t, host.Status.PoweredOn)
			return host.Status.OperationalStatus == metal3api.OperationalStatusOK
		},
	)

	// The annotation is removed once servicing has finished
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.True(t, host.Status.PoweredOn)
			assert.Equal(t, metal3api.OperationalStatusOK, host.Status.OperationalStatus)
			_, exists := host.Annotations[metal3api.ServiceAnnotation]
			return !exists
		},
	)

	// make sure we don't go into another servicing or power cycle
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.PoweredOn && host.Status.OperationalStatus == metal3api.OperationalStatusOK
		},
	)

	assert.False(t, hasEventWithReason(t, r, host, "ServiceAnnotationIgnored"))
}

// TestServiceAnnotationPoweredOff tests that the service annotation triggers
// servicing of a powered off host without powering it on.
func TestServiceAnnotationPoweredOff(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{metal3api.ServiceAnnotation: ""}
	host.Status.PoweredOn = false
	host.Status.Provisioning.State = metal3api.StateProvisioned
	host.Spec.Online = false
	host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
	host.Status.Provisioning.Image.URL = "foo"

	hup := newHostUpdatePolicy(host, metal3api.HostUpdatePolicyOnRequest)
	hfs := newHostFirmwareSettings(host,
		[]metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	)

	fix := fixture.Fixture{PoweredOn: false}
	r := newTestReconcilerWithFixture(t, &fix, host, hup, hfs)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.False(t, host.Status.PoweredOn)
			return host.Status.OperationalStatus == metal3api.OperationalStatusServicing
		},
	)

	require.NoError(t, r.Get(t.Context(), client.ObjectKeyFromObject(hfs), hfs))
	hfs.Status.Conditions = []metav1.Condition{
		{Type: "ChangeDetected", Status: "False", Reason: "Success"},
		{Type: "Valid", Status: "True", Reason: "Success"},
	}
	require.NoError(t, r.Status().Update(t.Context(), hfs))

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.False(t, host.Status.PoweredOn)
			_, exists := host.Annotations[metal3api.ServiceAnnotation]
			return host.Status.OperationalStatus == metal3api.OperationalStatusOK && !exists
		},
	)
}

func newHostFirmwareComponents(host *metal3api.BareMetalHost) *metal3api.HostFirmwareComponents {
	return &metal3api.HostFirmwareComponents{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: host.Namespace,
		},
		Spec: metal3api.HostFirmwareComponentsSpec{
			Updates: []metal3api.FirmwareUpdate{
				{Component: "bmc", URL: "http://example.com/bmc.exe"},
			},
		},
		Status: metal3api.HostFirmwareComponentsStatus{
			Conditions: []metav1.Condition{
				{Type: string(metal3api.HostFirmwareComponentsChangeDetected), Status: "True", Reason: "Success"},
				{Type: string(metal3api.HostFirmwareComponentsValid), Status: "True", Reason: "Success"},
			},
		},
	}
}

// TestSaveHostFirmwareComponentsClearsChangeDetected verifies that once the
// firmware updates are handed over to the provisioner, ChangeDetected is
// cleared right away, so that the host does not see a stale pending change
// (and go back to preparing) before the HFC controller reconciles again.
func TestSaveHostFirmwareComponentsClearsChangeDetected(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)
	prov, err := r.ProvisionerFactory.NewProvisioner(t.Context(), provisioner.BuildHostData(*host, bmc.Credentials{}), nil)
	require.NoError(t, err)
	info := makeReconcileInfo(host)

	hfc := newHostFirmwareComponents(host)
	hfc.Generation = 2
	for i := range hfc.Status.Conditions {
		hfc.Status.Conditions[i].ObservedGeneration = 2
	}

	// Before saving, the BMH controller sees a pending change.
	changed, valid, err := hostObjectHasChanges(hfc.Status.Conditions,
		string(metal3api.HostFirmwareComponentsChangeDetected), string(metal3api.HostFirmwareComponentsValid), hfc.Generation)
	require.NoError(t, err)
	assert.True(t, changed)
	assert.True(t, valid)

	dirty, err := r.saveHostFirmwareComponents(t.Context(), prov, info, hfc)
	require.NoError(t, err)
	assert.True(t, dirty)
	assert.Equal(t, hfc.Spec.Updates, hfc.Status.Updates)

	cond := meta.FindStatusCondition(hfc.Status.Conditions, string(metal3api.HostFirmwareComponentsChangeDetected))
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionFalse, cond.Status)
	assert.Equal(t, int64(2), cond.ObservedGeneration)
	assert.True(t, meta.IsStatusConditionTrue(hfc.Status.Conditions, string(metal3api.HostFirmwareComponentsValid)))

	// After saving, there is no pending change any more.
	changed, valid, err = hostObjectHasChanges(hfc.Status.Conditions,
		string(metal3api.HostFirmwareComponentsChangeDetected), string(metal3api.HostFirmwareComponentsValid), hfc.Generation)
	require.NoError(t, err)
	assert.False(t, changed)
	assert.True(t, valid)

	// Saving again is a no-op.
	dirty, err = r.saveHostFirmwareComponents(t.Context(), prov, info, hfc)
	require.NoError(t, err)
	assert.False(t, dirty)
}

// TestServicingMixedPolicies ensures that servicing only applies changes
// whose HostUpdatePolicy matches what triggered it.
func TestServicingMixedPolicies(t *testing.T) {
	testCases := []struct {
		Scenario         string
		Annotation       string
		ExpectSettings   bool
		ExpectComponents bool
	}{
		{
			Scenario:         "service annotation applies onRequest changes",
			Annotation:       metal3api.ServiceAnnotation,
			ExpectComponents: true,
		},
		{
			Scenario:       "reboot applies onReboot changes",
			Annotation:     metal3api.RebootAnnotationPrefix,
			ExpectSettings: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := newDefaultHost(t)
			host.Annotations = map[string]string{tc.Annotation: ""}
			host.Status.PoweredOn = true
			host.Status.Provisioning.State = metal3api.StateProvisioned
			host.Spec.Online = true
			host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
			host.Status.Provisioning.Image.URL = "foo"

			hup := &metal3api.HostUpdatePolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      host.Name,
					Namespace: host.Namespace,
				},
				Spec: metal3api.HostUpdatePolicySpec{
					FirmwareSettings: metal3api.HostUpdatePolicyOnReboot,
					FirmwareUpdates:  metal3api.HostUpdatePolicyOnRequest,
				},
			}
			hfs := newHostFirmwareSettings(host,
				[]metav1.Condition{
					{Type: "ChangeDetected", Status: "True", Reason: "Success"},
					{Type: "Valid", Status: "True", Reason: "Success"},
				},
			)
			hfc := newHostFirmwareComponents(host)

			fix := fixture.Fixture{PoweredOn: true}
			r := newTestReconcilerWithFixture(t, &fix, host, hup, hfs, hfc)

			tryReconcile(t, r, host,
				func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
					return fix.LastServicingData != nil
				},
			)

			assert.Equal(t, tc.ExpectSettings, len(fix.LastServicingData.TargetFirmwareSettings) > 0)
			assert.Equal(t, tc.ExpectComponents, len(fix.LastServicingData.TargetFirmwareComponents) > 0)
		})
	}
}

// TestServiceAnnotationWithoutServicing ensures that the service annotation is
// removed without servicing when there is nothing to apply on request.
func TestServiceAnnotationWithoutServicing(t *testing.T) {
	testCases := []struct {
		Scenario      string
		Policy        metal3api.UpdatePolicy
		ChangePending bool
		ExpectEvent   bool
	}{
		{
			Scenario:      "no policy",
			ChangePending: true,
			ExpectEvent:   true,
		},
		{
			Scenario:      "onReboot policy",
			Policy:        metal3api.HostUpdatePolicyOnReboot,
			ChangePending: true,
			ExpectEvent:   true,
		},
		{
			Scenario:      "onRequest policy without changes",
			Policy:        metal3api.HostUpdatePolicyOnRequest,
			ChangePending: false,
			ExpectEvent:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := newDefaultHost(t)
			host.Annotations = map[string]string{metal3api.ServiceAnnotation: ""}
			host.Status.PoweredOn = true
			host.Status.Provisioning.State = metal3api.StateProvisioned
			host.Spec.Online = true
			host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
			host.Status.Provisioning.Image.URL = "foo"

			changeDetected := metav1.ConditionFalse
			if tc.ChangePending {
				changeDetected = metav1.ConditionTrue
			}
			hfs := newHostFirmwareSettings(host,
				[]metav1.Condition{
					{Type: "ChangeDetected", Status: changeDetected, Reason: "Success"},
					{Type: "Valid", Status: "True", Reason: "Success"},
				},
			)
			objects := []runtime.Object{host, hfs}
			if tc.Policy != "" {
				objects = append(objects, newHostUpdatePolicy(host, tc.Policy))
			}

			fix := fixture.Fixture{PoweredOn: true}
			r := newTestReconcilerWithFixture(t, &fix, objects...)

			tryReconcile(t, r, host,
				func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
					assert.True(t, host.Status.PoweredOn)
					assert.NotEqual(t, metal3api.OperationalStatusServicing, host.Status.OperationalStatus)
					_, exists := host.Annotations[metal3api.ServiceAnnotation]
					return !exists
				},
			)

			assert.Equal(t, tc.ExpectEvent, hasEventWithReason(t, r, host, "ServiceAnnotationIgnored"))
		})
	}
}

// TestServiceAnnotationNotProvisioned ensures that the service annotation is
// kept until the host is provisioned.
func TestServiceAnnotationNotProvisioned(t *testing.T) {
	host := newDefaultHost(t)
	host.Annotations = map[string]string{metal3api.ServiceAnnotation: ""}
	host.Status.PoweredOn = true
	host.Status.Provisioning.State = metal3api.StateAvailable
	host.Spec.Online = true

	hup := newHostUpdatePolicy(host, metal3api.HostUpdatePolicyOnRequest)
	hfs := newHostFirmwareSettings(host,
		[]metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	)

	fix := fixture.Fixture{PoweredOn: true}
	r := newTestReconcilerWithFixture(t, &fix, host, hup, hfs)

	iterations := 0
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			assert.True(t, host.Status.PoweredOn)
			assert.NotEqual(t, metal3api.OperationalStatusServicing, host.Status.OperationalStatus)
			assert.Contains(t, host.Annotations, metal3api.ServiceAnnotation)
			iterations++
			return iterations >= 10
		},
	)
}

func getHostSecret(t *testing.T, r *BareMetalHostReconciler, host *metal3api.BareMetalHost) (secret *corev1.Secret) {
	t.Helper()
	secret = &corev1.Secret{}
	secretName := types.NamespacedName{
		Namespace: host.Namespace,
		Name:      host.Spec.BMC.CredentialsName,
	}
	err := r.Get(t.Context(), secretName, secret)
	if err != nil {
		t.Fatal(err)
	}
	return secret
}

func TestSecretUpdateOwnerRefAndEnvironmentLabelOnStartup(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	secret := getHostSecret(t, r, host)
	assert.Empty(t, secret.OwnerReferences)
	assert.Empty(t, secret.Labels)

	waitForProvisioningState(t, r, host, metal3api.StateInspecting)

	secret = getHostSecret(t, r, host)
	assert.Equal(t, host.Name, secret.OwnerReferences[0].Name)
	assert.Equal(t, "BareMetalHost", secret.OwnerReferences[0].Kind)
	assert.Nil(t, secret.OwnerReferences[0].Controller)
	assert.Nil(t, secret.OwnerReferences[0].BlockOwnerDeletion)
	assert.Equal(t, "baremetal", secret.Labels["environment.metal3.io"])
}

// TestUpdateCredentialsSecretSuccessFields ensures that the
// GoodCredentials fields are updated in the status block of a host
// when the secret used exists and has all of the right fields.
func TestUpdateCredentialsSecretSuccessFields(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("ref: %v ver: %s", host.Status.GoodCredentials.Reference,
				host.Status.GoodCredentials.Version)
			return host.Status.GoodCredentials.Version != ""
		},
	)
}

// TestUpdateGoodCredentialsOnNewSecret ensures that the
// GoodCredentials fields are updated when the secret for a host is
// changed to another secret that is also good.
func TestUpdateGoodCredentialsOnNewSecret(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("ref: %v ver: %s", host.Status.GoodCredentials.Reference,
				host.Status.GoodCredentials.Version)
			return host.Status.GoodCredentials.Version != ""
		},
	)

	// Define a second valid secret and update the host to use it.
	secret2 := newBMCCredsSecret("bmc-creds-valid2", "User", "Pass")
	err := r.Create(t.Context(), secret2)
	if err != nil {
		t.Fatal(err)
	}

	host.Spec.BMC.CredentialsName = "bmc-creds-valid2"
	err = r.Update(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("ref: %v ver: %s", host.Status.GoodCredentials.Reference,
				host.Status.GoodCredentials.Version)
			if host.Status.GoodCredentials.Reference != nil && host.Status.GoodCredentials.Reference.Name == "bmc-creds-valid2" {
				return true
			}
			return false
		},
	)
}

// TestUpdateGoodCredentialsOnBadSecret ensures that the
// GoodCredentials fields are *not* updated when the secret is changed
// to one that is missing data.
func TestUpdateGoodCredentialsOnBadSecret(t *testing.T) {
	host := newDefaultHost(t)
	badSecret := newBMCCredsSecret("bmc-creds-no-user", "", "Pass")
	r := newTestReconciler(t, host, badSecret)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("ref: %v ver: %s", host.Status.GoodCredentials.Reference,
				host.Status.GoodCredentials.Version)
			return host.Status.GoodCredentials.Version != ""
		},
	)

	host.Spec.BMC.CredentialsName = "bmc-creds-no-user"
	err := r.Update(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("ref: %v ver: %s", host.Status.GoodCredentials.Reference,
				host.Status.GoodCredentials.Version)
			if host.Spec.BMC.CredentialsName != "bmc-creds-no-user" {
				return false
			}
			if host.Status.GoodCredentials.Reference != nil && host.Status.GoodCredentials.Reference.Name == "bmc-creds-valid" {
				return true
			}
			return false
		},
	)
}

// TestDiscoveredHost ensures that a host without a BMC IP and
// credentials is placed into the "discovered" state.
func TestDiscoveredHost(t *testing.T) {
	noAddressOrSecret := newHost("missing-bmc-address",
		&metal3api.BareMetalHostSpec{
			BMC: metal3api.BMCDetails{
				Address:         "",
				CredentialsName: "",
			},
		})
	r := newTestReconciler(t, noAddressOrSecret)
	waitForStatus(t, r, noAddressOrSecret, metal3api.OperationalStatusDiscovered)
	if noAddressOrSecret.Status.ErrorType != "" {
		t.Errorf("Unexpected error type %s", noAddressOrSecret.Status.ErrorType)
	}
	if noAddressOrSecret.Status.ErrorMessage != "" {
		t.Errorf("Unexpected error message %s", noAddressOrSecret.Status.ErrorMessage)
	}
}

// TestMissingBMCParameters ensures that a host that is missing some
// of the required BMC settings is put into an error state.
func TestMissingBMCParameters(t *testing.T) {
	testCases := []struct {
		Scenario string
		Secret   *corev1.Secret
		Host     *metal3api.BareMetalHost
	}{
		{
			Scenario: "secret without username",
			Secret:   newBMCCredsSecret("bmc-creds-no-user", "", "Pass"),
			Host: newHost("missing-bmc-username",
				&metal3api.BareMetalHostSpec{
					BMC: metal3api.BMCDetails{
						Address:         "ipmi://192.168.122.1:6233",
						CredentialsName: "bmc-creds-no-user",
					},
				}),
		},

		{
			Scenario: "secret without password",
			Secret:   newBMCCredsSecret("bmc-creds-no-pass", "User", ""),
			Host: newHost("missing-bmc-password",
				&metal3api.BareMetalHostSpec{
					BMC: metal3api.BMCDetails{
						Address:         "ipmi://192.168.122.1:6233",
						CredentialsName: "bmc-creds-no-pass",
					},
				}),
		},

		{
			Scenario: "missing address",
			Secret:   newBMCCredsSecret("bmc-creds-ok", "User", "Pass"),
			Host: newHost("missing-bmc-address",
				&metal3api.BareMetalHostSpec{
					BMC: metal3api.BMCDetails{
						Address:         "",
						CredentialsName: "bmc-creds-ok",
					},
				}),
		},

		{
			Scenario: "missing secret",
			Secret:   newBMCCredsSecret("bmc-creds-ok", "User", "Pass"),
			Host: newHost("missing-bmc-credentials-ref",
				&metal3api.BareMetalHostSpec{
					BMC: metal3api.BMCDetails{
						Address:         "ipmi://192.168.122.1:6233",
						CredentialsName: "",
					},
				}),
		},

		{
			Scenario: "no such secret",
			Secret:   newBMCCredsSecret("bmc-creds-ok", "User", "Pass"),
			Host: newHost("non-existent-bmc-secret-ref",
				&metal3api.BareMetalHostSpec{
					BMC: metal3api.BMCDetails{
						Address:         "ipmi://192.168.122.1:6233",
						CredentialsName: "this-secret-does-not-exist",
					},
				}),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			r := newTestReconciler(t, tc.Secret, tc.Host)
			waitForError(t, r, tc.Host)
			if tc.Host.Status.OperationalStatus != metal3api.OperationalStatusError {
				t.Errorf("Unexpected operational status %s", tc.Host.Status.OperationalStatus)
			}
			if tc.Host.Status.ErrorType != metal3api.RegistrationError {
				t.Errorf("Unexpected error type %s", tc.Host.Status.ErrorType)
			}
		})
	}
}

// TestFixSecret ensures that when the secret for a host is updated to
// be correct the status of the host moves out of the error state.
func TestFixSecret(t *testing.T) {
	secret := newBMCCredsSecret("bmc-creds-no-user", "", "Pass")
	host := newHost("fix-secret",
		&metal3api.BareMetalHostSpec{
			BMC: metal3api.BMCDetails{
				Address:         "ipmi://192.168.122.1:6233",
				CredentialsName: "bmc-creds-no-user",
			},
		})
	r := newTestReconciler(t, host, secret)
	waitForError(t, r, host)

	secret = &corev1.Secret{}
	secretName := types.NamespacedName{
		Namespace: namespace,
		Name:      "bmc-creds-no-user",
	}
	err := r.Get(t.Context(), secretName, secret)
	if err != nil {
		t.Fatal(err)
	}
	secret.Data["username"] = []byte(base64.StdEncoding.EncodeToString([]byte("username")))
	err = r.Update(t.Context(), secret)
	if err != nil {
		t.Fatal(err)
	}
	waitForNoError(t, r, host)
}

// TestBreakThenFixSecret ensures that when the secret for a known host
// is updated to be broken, and then correct, the status of the host
// moves out of the error state.
func TestBreakThenFixSecret(t *testing.T) {
	// Create the host without any errors and wait for it to be
	// registered and get a provisioning ID.
	secret := newBMCCredsSecret("bmc-creds-toggle-user", "User", "Pass")
	host := newHost("break-then-fix-secret",
		&metal3api.BareMetalHostSpec{
			BMC: metal3api.BMCDetails{
				Address:         "ipmi://192.168.122.1:6233",
				CredentialsName: "bmc-creds-toggle-user",
			},
		})
	r := newTestReconciler(t, host, secret)
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			id := host.Status.Provisioning.ID
			t.Logf("Waiting for provisioning ID to be set: %q", id)
			return id != ""
		},
	)

	// Modify the secret to be bad by removing the username. Wait for
	// the host to show the error.
	secret = &corev1.Secret{}
	secretName := types.NamespacedName{
		Namespace: namespace,
		Name:      "bmc-creds-toggle-user",
	}
	err := r.Get(t.Context(), secretName, secret)
	if err != nil {
		t.Fatal(err)
	}
	oldUsername := secret.Data["username"]
	secret.Data["username"] = []byte{}
	err = r.Update(t.Context(), secret)
	if err != nil {
		t.Fatal(err)
	}
	waitForError(t, r, host)

	// Modify the secret to be correct again. Wait for the error to be
	// cleared from the host.
	secret = &corev1.Secret{}
	err = r.Get(t.Context(), secretName, secret)
	if err != nil {
		t.Fatal(err)
	}
	secret.Data["username"] = oldUsername
	err = r.Update(t.Context(), secret)
	if err != nil {
		t.Fatal(err)
	}
	waitForNoError(t, r, host)
}

// TestSetHardwareProfile ensures that the host has a label with
// the hardware profile name.
func TestSetHardwareProfile(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("profile: %v", host.Status.HardwareProfile)
			return host.Status.HardwareProfile != ""
		},
	)
}

// TestCreateHardwareDetails ensures that the HardwareDetails portion
// of the status block is filled in for new hosts.
func TestCreateHardwareDetails(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("new host details: %v", host.Status.HardwareDetails)
			return host.Status.HardwareDetails != nil
		},
	)
}

// TestNeedsProvisioning verifies the logic for deciding when a host
// needs to be provisioned.
func TestNeedsProvisioning(t *testing.T) {
	host := newDefaultHost(t)

	if host.NeedsProvisioning() {
		t.Fatal("host without spec image should not need provisioning")
	}

	host.Spec.Image = &metal3api.Image{
		URL:      "https://example.com/image-name",
		Checksum: "12345",
	}

	if host.NeedsProvisioning() {
		t.Fatal("host with spec image but not online should not need provisioning")
	}

	host.Spec.Online = true

	if !host.NeedsProvisioning() {
		t.Fatal("host with spec image and online without provisioning image should need provisioning")
	}

	host.Status.Provisioning.Image = *host.Spec.Image

	if host.NeedsProvisioning() {
		t.Fatal("host with spec image matching status image should not need provisioning")
	}
}

// TestNeedsProvisioning verifies the logic for deciding when a host
// needs to be provisioned when custom deploy is used.
func TestNeedsProvisioningCustomDeploy(t *testing.T) {
	cases := []struct {
		name string

		customDeploy        string
		currentCustomDeploy string
		online              bool
		image               *metal3api.Image

		needsProvisioning bool
	}{
		{
			name:              "empty host",
			needsProvisioning: false,
		},
		{
			name:              "with custom deploy but not online",
			customDeploy:      "install_everything",
			needsProvisioning: false,
		},
		{
			name:              "with custom deploy and online",
			customDeploy:      "install_everything",
			online:            true,
			needsProvisioning: true,
		},
		{
			name:                "with matching custom deploy and online",
			customDeploy:        "install_everything",
			currentCustomDeploy: "install_everything",
			online:              true,
			needsProvisioning:   false,
		},
		{
			name:                "with custom deploy and new image",
			customDeploy:        "install_everything",
			currentCustomDeploy: "install_everything",
			image: &metal3api.Image{
				URL:      "https://example.com/image-name",
				Checksum: "12345",
			},
			online:            true,
			needsProvisioning: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			host := newDefaultHost(t)

			host.Spec.Online = tc.online
			if tc.customDeploy != "" {
				host.Spec.CustomDeploy = &metal3api.CustomDeploy{
					Method: tc.customDeploy,
				}
			}
			if tc.currentCustomDeploy != "" {
				host.Status.Provisioning.CustomDeploy = &metal3api.CustomDeploy{
					Method: tc.currentCustomDeploy,
				}
			}
			if tc.image != nil {
				host.Spec.Image = tc.image
			}

			assert.Equal(t, tc.needsProvisioning, host.NeedsProvisioning())
		})
	}
}

// TestProvision ensures that the Provisioning.Image portion of the
// status block is filled in for provisioned hosts.
func TestProvision(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Image = &metal3api.Image{
		URL:      "https://example.com/image-name",
		Checksum: "12345",
	}
	host.Spec.Online = true
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("image details: %v", host.Spec.Image)
			t.Logf("provisioning image details: %v", host.Status.Provisioning.Image)
			t.Logf("provisioning state: %v", host.Status.Provisioning.State)
			return host.Status.Provisioning.Image.URL != ""
		},
	)
}

// TestProvisionCustomDeploy ensures that the Provisioning.CustomDeploy portion
// of the status block is filled in for provisioned hosts.
func TestProvisionCustomDeploy(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.CustomDeploy = &metal3api.CustomDeploy{
		Method: "install_everything",
	}
	host.Spec.Online = true
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("custom deploy: %v", host.Spec.CustomDeploy)
			t.Logf("provisioning custom deploy: %v", host.Status.Provisioning.CustomDeploy)
			t.Logf("provisioning state: %v", host.Status.Provisioning.State)
			return host.Status.Provisioning.CustomDeploy != nil && host.Status.Provisioning.CustomDeploy.Method == "install_everything" && host.Status.Provisioning.State == metal3api.StateProvisioned
		},
	)
}

// TestProvisionCustomDeployWithURL ensures that the Provisioning.CustomDeploy
// portion of the status block is filled in for provisioned hosts.
func TestProvisionCustomDeployWithURL(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.CustomDeploy = &metal3api.CustomDeploy{
		Method: "install_everything",
	}
	host.Spec.Image = &metal3api.Image{
		URL:      "https://example.com/image-name",
		Checksum: "12345",
	}
	host.Spec.Online = true
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("image details: %v", host.Spec.Image)
			t.Logf("custom deploy: %v", host.Spec.CustomDeploy)
			t.Logf("provisioning image details: %v", host.Status.Provisioning.Image)
			t.Logf("provisioning custom deploy: %v", host.Status.Provisioning.CustomDeploy)
			t.Logf("provisioning state: %v", host.Status.Provisioning.State)
			return host.Status.Provisioning.CustomDeploy != nil && host.Status.Provisioning.CustomDeploy.Method != "" && host.Status.Provisioning.Image.URL != ""
		},
	)
}

// TestExternallyProvisionedTransitions ensures that host enters the
// expected states when it looks like it has been provisioned by
// another tool.
func TestExternallyProvisionedTransitions(t *testing.T) {
	t.Run("registered to externally provisioned", func(t *testing.T) {
		host := newDefaultHost(t)
		host.Spec.Online = true
		host.Spec.ConsumerRef = &corev1.ObjectReference{} // it doesn't have to point to a real object
		host.Spec.ExternallyProvisioned = true
		r := newTestReconciler(t, host)

		waitForProvisioningState(t, r, host, metal3api.StateExternallyProvisioned)
	})

	t.Run("externally provisioned to provisioned", func(t *testing.T) {
		host := newDefaultHost(t)
		host.Spec.Online = true
		host.Spec.ExternallyProvisioned = true
		host.Spec.Image = &metal3api.Image{URL: "foo", Checksum: "123"}
		r := newTestReconciler(t, host)

		waitForProvisioningState(t, r, host, metal3api.StateExternallyProvisioned)

		host.Spec.ExternallyProvisioned = false
		err := r.Update(t.Context(), host)
		require.NoError(t, err)
		t.Log("set externally provisioned to false")

		tryReconcile(t, r, host,
			func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
				return host.Status.Provisioning.State == metal3api.StateProvisioned &&
					host.Status.Provisioning.Image.URL == "foo"
			},
		)
		assert.Equal(t, "foo", host.Status.Provisioning.Image.URL)
		assert.Equal(t, "123", host.Status.Provisioning.Image.Checksum)
		assert.Nil(t, host.Status.Provisioning.CustomDeploy)
	})

	t.Run("externally provisioned to provisioned copies customDeploy to status", func(t *testing.T) {
		host := newDefaultHost(t)
		host.Spec.Online = true
		host.Spec.ExternallyProvisioned = true
		host.Spec.CustomDeploy = &metal3api.CustomDeploy{Method: "install_everything"}
		r := newTestReconciler(t, host)

		waitForProvisioningState(t, r, host, metal3api.StateExternallyProvisioned)

		host.Spec.ExternallyProvisioned = false
		err := r.Update(t.Context(), host)
		require.NoError(t, err)

		tryReconcile(t, r, host,
			func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
				return host.Status.Provisioning.State == metal3api.StateProvisioned &&
					host.Status.Provisioning.CustomDeploy != nil &&
					host.Status.Provisioning.CustomDeploy.Method == "install_everything"
			},
		)
		assert.Equal(t, "install_everything", host.Status.Provisioning.CustomDeploy.Method)
		assert.Empty(t, host.Status.Provisioning.Image)
	})

	t.Run("externally provisioned without image deprovisions", func(t *testing.T) {
		host := newDefaultHost(t)
		host.Spec.Online = true
		host.Spec.ExternallyProvisioned = true
		r := newTestReconciler(t, host)

		waitForProvisioningState(t, r, host, metal3api.StateExternallyProvisioned)

		host.Spec.ExternallyProvisioned = false
		err := r.Update(t.Context(), host)
		require.NoError(t, err)

		waitForProvisioningState(t, r, host, metal3api.StateDeprovisioning)
	})

	t.Run("preparing to externally provisioned", func(t *testing.T) {
		host := newDefaultHost(t)
		host.Spec.Online = true
		r := newTestReconciler(t, host)

		waitForProvisioningState(t, r, host, metal3api.StatePreparing)

		host.Spec.ExternallyProvisioned = true
		err := r.Update(t.Context(), host)
		if err != nil {
			t.Fatal(err)
		}
		t.Log("set externally provisioned to true")

		waitForProvisioningState(t, r, host, metal3api.StateExternallyProvisioned)
	})
}

// TestPowerOn verifies that the controller turns the host on when it
// should.
func TestPowerOn(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("power status: %v", host.Status.PoweredOn)
			return host.Status.PoweredOn
		},
	)
}

// TestPowerOff verifies that the controller turns the host on when it
// should.
func TestPowerOff(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = false
	r := newTestReconciler(t, host)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			t.Logf("power status: %v", host.Status.PoweredOn)
			return !host.Status.PoweredOn
		},
	)
}

// TestDeleteHost verifies several delete cases.
func TestDeleteHost(t *testing.T) {
	now := metav1.Now()

	type HostFactory func() *metal3api.BareMetalHost

	testCases := []HostFactory{
		func() *metal3api.BareMetalHost {
			host := newDefaultNamedHost(t, "with-finalizer")
			host.Finalizers = append(host.Finalizers,
				metal3api.BareMetalHostFinalizer)
			return host
		},
		func() *metal3api.BareMetalHost {
			host := newDefaultNamedHost(t, "without-bmc")
			host.Spec.BMC = metal3api.BMCDetails{}
			host.Finalizers = append(host.Finalizers,
				metal3api.BareMetalHostFinalizer)
			return host
		},
		func() *metal3api.BareMetalHost {
			t.Logf("host with bad credentials, no user")
			host := newHost("fix-secret",
				&metal3api.BareMetalHostSpec{
					BMC: metal3api.BMCDetails{
						Address:         "ipmi://192.168.122.1:6233",
						CredentialsName: "bmc-creds-no-user",
					},
				})
			host.Finalizers = append(host.Finalizers,
				metal3api.BareMetalHostFinalizer)
			return host
		},
		func() *metal3api.BareMetalHost {
			host := newDefaultNamedHost(t, "host-with-hw-details")
			host.Status.HardwareDetails = &metal3api.HardwareDetails{}
			host.Finalizers = append(host.Finalizers,
				metal3api.BareMetalHostFinalizer)
			return host
		},
		func() *metal3api.BareMetalHost {
			host := newDefaultNamedHost(t, "provisioned-host")
			host.Status.HardwareDetails = &metal3api.HardwareDetails{}
			host.Status.Provisioning.Image = metal3api.Image{
				URL:      "image-url",
				Checksum: "image-checksum",
			}
			host.Spec.Image = &host.Status.Provisioning.Image
			host.Finalizers = append(host.Finalizers,
				metal3api.BareMetalHostFinalizer)
			return host
		},
	}

	for _, factory := range testCases {
		host := factory()
		t.Run(host.Name, func(t *testing.T) {
			host.DeletionTimestamp = &now
			host.Status.Provisioning.ID = "made-up-id"
			badSecret := newBMCCredsSecret("bmc-creds-no-user", "", "Pass")
			fix := fixture.Fixture{}
			r := newTestReconcilerWithFixture(t, &fix, host, badSecret)

			tryReconcile(t, r, host,
				func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
					return fix.Deleted && host == nil && !slices.Contains(badSecret.Finalizers, secretutils.SecretsFinalizer)
				},
			)
		})
	}
}

// TestUpdateRootDeviceHints verifies that we apply the correct
// precedence rules to the root device hints settings for a host.
func TestUpdateRootDeviceHints(t *testing.T) {
	rotational := true
	rotationalTwo := true
	rotationalFalse := false

	testCases := []struct {
		Scenario string
		Host     metal3api.BareMetalHost
		Dirty    bool
		Expected *metal3api.RootDeviceHints
	}{
		{
			Scenario: "override profile with explicit hints",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
					UID:       "27720611-e5d1-45d3-ba3a-222dcfaa4ca2",
				},
				Spec: metal3api.BareMetalHostSpec{
					HardwareProfile: "libvirt",
					RootDeviceHints: &metal3api.RootDeviceHints{
						DeviceName:         "userd_devicename",
						HCTL:               "1:2:3:4",
						Model:              "userd_model",
						Vendor:             "userd_vendor",
						SerialNumber:       "userd_serial",
						MinSizeGigabytes:   40,
						WWN:                "userd_wwn",
						WWNWithExtension:   "userd_with_extension",
						WWNVendorExtension: "userd_vendor_extension",
						Rotational:         &rotational,
					},
					RAID: &metal3api.RAIDConfig{
						SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
					},
				},
				Status: metal3api.BareMetalHostStatus{
					HardwareProfile: "libvirt",
				},
			},
			Dirty: true,
			Expected: &metal3api.RootDeviceHints{
				DeviceName:         "userd_devicename",
				HCTL:               "1:2:3:4",
				Model:              "userd_model",
				Vendor:             "userd_vendor",
				SerialNumber:       "userd_serial",
				MinSizeGigabytes:   40,
				WWN:                "userd_wwn",
				WWNWithExtension:   "userd_with_extension",
				WWNVendorExtension: "userd_vendor_extension",
				Rotational:         &rotational,
			},
		},

		{
			Scenario: "use profile hints",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
					UID:       "27720611-e5d1-45d3-ba3a-222dcfaa4ca2",
				},
				Spec: metal3api.BareMetalHostSpec{
					HardwareProfile: "libvirt",
				},
				Status: metal3api.BareMetalHostStatus{
					HardwareProfile: "libvirt",
				},
			},
			Dirty: true,
			Expected: &metal3api.RootDeviceHints{
				DeviceName: "/dev/vda",
			},
		},

		{
			Scenario: "default profile hints",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
					UID:       "27720611-e5d1-45d3-ba3a-222dcfaa4ca2",
				},
				Spec: metal3api.BareMetalHostSpec{
					HardwareProfile: "unknown",
				},
				Status: metal3api.BareMetalHostStatus{
					HardwareProfile: "unknown",
				},
			},
			Dirty: true,
			Expected: &metal3api.RootDeviceHints{
				DeviceName: "/dev/sda",
			},
		},

		{
			Scenario: "rotational values same",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
					UID:       "27720611-e5d1-45d3-ba3a-222dcfaa4ca2",
				},
				Spec: metal3api.BareMetalHostSpec{
					HardwareProfile: "libvirt",
					RootDeviceHints: &metal3api.RootDeviceHints{
						MinSizeGigabytes: 40,
						Rotational:       &rotational,
					},
				},
				Status: metal3api.BareMetalHostStatus{
					HardwareProfile: "libvirt",
					Provisioning: metal3api.ProvisionStatus{
						RootDeviceHints: &metal3api.RootDeviceHints{
							MinSizeGigabytes: 40,
							Rotational:       &rotationalTwo,
						},
						RAID: &metal3api.RAIDConfig{
							SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
						}},
				},
			},
			Dirty: false,
			Expected: &metal3api.RootDeviceHints{
				MinSizeGigabytes: 40,
				Rotational:       &rotational,
			},
		},

		{
			Scenario: "rotational values different",
			Host: metal3api.BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
					UID:       "27720611-e5d1-45d3-ba3a-222dcfaa4ca2",
				},
				Spec: metal3api.BareMetalHostSpec{
					HardwareProfile: "libvirt",
					RootDeviceHints: &metal3api.RootDeviceHints{
						MinSizeGigabytes: 40,
						Rotational:       &rotational,
					},
				},
				Status: metal3api.BareMetalHostStatus{
					HardwareProfile: "libvirt",
					Provisioning: metal3api.ProvisionStatus{
						RootDeviceHints: &metal3api.RootDeviceHints{
							MinSizeGigabytes: 40,
							Rotational:       &rotationalFalse,
						},
						RAID: &metal3api.RAIDConfig{
							SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
						}},
				},
			},
			Dirty: true,
			Expected: &metal3api.RootDeviceHints{
				MinSizeGigabytes: 40,
				Rotational:       &rotational,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := tc.Host
			info := makeReconcileInfo(&host)
			dirty, newStatus, err := getHostProvisioningSettings(&host, info)
			if err != nil {
				t.Fatal(err)
			}
			assert.Equal(t, tc.Dirty, dirty, "dirty flag did not match")
			assert.Equal(t, tc.Expected, newStatus.Provisioning.RootDeviceHints)

			dirty, err = saveHostProvisioningSettings(&host, info)
			tc.Host = host

			if err != nil {
				t.Fatal(err)
			}
			assert.Equal(t, tc.Dirty, dirty, "dirty flag did not match")
			assert.Equal(t, tc.Expected, tc.Host.Status.Provisioning.RootDeviceHints)
		})
	}
}

func TestProvisionerIsReady(t *testing.T) {
	host := newDefaultHost(t)

	fix := fixture.Fixture{BecomeReadyCounter: 5}
	r := newTestReconcilerWithFixture(t, &fix, host)

	assert.InDelta(t, 0.0, promutil.ToFloat64(provisionerNotReady), 0.01)
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.Provisioning.State != metal3api.StateNone
		},
	)
	assert.InDelta(t, 4.0, promutil.ToFloat64(provisionerNotReady), 0.01)
}

func TestUpdateEventHandler(t *testing.T) {
	now := metav1.Now()
	later := metav1.Now().Add(time.Second * 20)
	cases := []struct {
		name            string
		event           event.UpdateEvent
		expectedProcess bool
	}{
		{
			name: "process-non-bmh-events",
			event: event.UpdateEvent{
				ObjectOld: &corev1.Secret{},
				ObjectNew: &corev1.Secret{},
			},
			expectedProcess: true,
		},
		{
			name: "process-generation-change",
			event: event.UpdateEvent{
				ObjectOld: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{Generation: 0}},
				ObjectNew: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{Generation: 1}},
			},

			expectedProcess: true,
		},
		{
			name: "skip-if-same-generation-finalizers-and-annotations",
			event: event.UpdateEvent{
				ObjectOld: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation: 0,
					Finalizers: []string{metal3api.BareMetalHostFinalizer},
					Annotations: map[string]string{
						metal3api.PausedAnnotation: "true",
					},
				}},
				ObjectNew: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation: 0,
					Finalizers: []string{metal3api.BareMetalHostFinalizer},
					Annotations: map[string]string{
						metal3api.PausedAnnotation: "true",
					},
				}},
			},

			expectedProcess: false,
		},
		{
			name: "process-same-generation-annotations-change",
			event: event.UpdateEvent{
				ObjectOld: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation:  0,
					Finalizers:  []string{metal3api.BareMetalHostFinalizer},
					Annotations: map[string]string{},
				}},
				ObjectNew: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation: 0,
					Finalizers: []string{metal3api.BareMetalHostFinalizer},
					Annotations: map[string]string{
						metal3api.PausedAnnotation: "true",
					},
				}},
			},

			expectedProcess: true,
		},
		{
			name: "process-same-generation-finalizers-change",
			event: event.UpdateEvent{
				ObjectOld: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation: 0,
					Finalizers: []string{},
					Annotations: map[string]string{
						metal3api.PausedAnnotation: "true",
					},
				}},
				ObjectNew: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation: 0,
					Finalizers: []string{metal3api.BareMetalHostFinalizer},
					Annotations: map[string]string{
						metal3api.PausedAnnotation: "true",
					},
				}},
			},

			expectedProcess: true,
		},
		{
			name: "process-same-generation-finalizers-and-annotation-change",
			event: event.UpdateEvent{
				ObjectOld: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation:  0,
					Finalizers:  []string{},
					Annotations: map[string]string{},
				}},
				ObjectNew: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation: 0,
					Finalizers: []string{metal3api.BareMetalHostFinalizer},
					Annotations: map[string]string{
						metal3api.PausedAnnotation: "true",
					},
				}},
			},

			expectedProcess: true,
		},
		{
			name: "do-not-requeue-when-only-status-lastupdated-are-different",
			event: event.UpdateEvent{
				ObjectOld: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation:  0,
					Finalizers:  []string{},
					Annotations: map[string]string{},
				},
					Status: metal3api.BareMetalHostStatus{
						LastUpdated: &metav1.Time{Time: now.Time},
					},
				},
				ObjectNew: &metal3api.BareMetalHost{ObjectMeta: metav1.ObjectMeta{
					Generation:  0,
					Finalizers:  []string{},
					Annotations: map[string]string{},
				},
					Status: metal3api.BareMetalHostStatus{
						LastUpdated: &metav1.Time{Time: later},
					}},
			},

			expectedProcess: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestReconciler(t)
			assert.Equal(t, tc.expectedProcess, r.updateEventHandler(tc.event))
		})
	}
}

func TestErrorCountIncrementsAlways(t *testing.T) {
	errorTypes := []metal3api.ErrorType{metal3api.RegistrationError, metal3api.InspectionError, metal3api.ProvisioningError, metal3api.PowerManagementError}

	b := &metal3api.BareMetalHost{}
	assert.Equal(t, 0, b.Status.ErrorCount)

	for _, c := range errorTypes {
		before := b.Status.ErrorCount
		setErrorMessage(b, c, "An error message")
		assert.Equal(t, before+1, b.Status.ErrorCount)
	}
}

func TestGetImageAvailable(t *testing.T) {
	host := metal3api.BareMetalHost{
		Spec: metal3api.BareMetalHostSpec{
			Image: &metal3api.Image{
				URL: "http://example.test/image",
			},
		},
		Status: metal3api.BareMetalHostStatus{
			Provisioning: metal3api.ProvisionStatus{
				State: metal3api.StateAvailable,
			},
		},
	}

	img := getCurrentImage(&host)

	assert.Nil(t, img)
}

func TestGetImageProvisioning(t *testing.T) {
	host := metal3api.BareMetalHost{
		Spec: metal3api.BareMetalHostSpec{
			Image: &metal3api.Image{
				URL: "http://example.test/image",
			},
		},
		Status: metal3api.BareMetalHostStatus{
			Provisioning: metal3api.ProvisionStatus{
				State: metal3api.StateProvisioning,
			},
		},
	}

	img := getCurrentImage(&host)

	assert.NotNil(t, img)
	assert.NotSame(t, host.Spec.Image, img)
	assert.Exactly(t, *host.Spec.Image, *img)
}

func TestGetImageProvisioned(t *testing.T) {
	host := metal3api.BareMetalHost{
		Spec: metal3api.BareMetalHostSpec{
			Image: &metal3api.Image{
				URL: "http://example.test/image2",
			},
		},
		Status: metal3api.BareMetalHostStatus{
			Provisioning: metal3api.ProvisionStatus{
				State: metal3api.StateProvisioned,
				Image: metal3api.Image{
					URL: "http://example.test/image",
				},
			},
		},
	}

	img := getCurrentImage(&host)

	assert.NotNil(t, img)
	assert.NotSame(t, &host.Status.Provisioning.Image, img)
	assert.Exactly(t, host.Status.Provisioning.Image, *img)
}

func TestGetImageDeprovisioning(t *testing.T) {
	host := metal3api.BareMetalHost{
		Spec: metal3api.BareMetalHostSpec{
			Image: &metal3api.Image{
				URL: "http://example.test/image2",
			},
		},
		Status: metal3api.BareMetalHostStatus{
			Provisioning: metal3api.ProvisionStatus{
				State: metal3api.StateDeprovisioning,
				Image: metal3api.Image{
					URL: "http://example.test/image",
				},
			},
		},
	}

	img := getCurrentImage(&host)

	assert.NotNil(t, img)
	assert.NotSame(t, &host.Status.Provisioning.Image, img)
	assert.Exactly(t, host.Status.Provisioning.Image, *img)
}

func TestGetImageExternallyPprovisioned(t *testing.T) {
	host := metal3api.BareMetalHost{
		Spec: metal3api.BareMetalHostSpec{
			Image: &metal3api.Image{
				URL: "http://example.test/image",
			},
		},
		Status: metal3api.BareMetalHostStatus{
			Provisioning: metal3api.ProvisionStatus{
				State: metal3api.StateExternallyProvisioned,
			},
		},
	}

	img := getCurrentImage(&host)

	assert.NotNil(t, img)
	assert.NotSame(t, host.Spec.Image, img)
	assert.Exactly(t, *host.Spec.Image, *img)
}

func TestUpdateRAID(t *testing.T) {
	host := metal3api.BareMetalHost{
		Spec: metal3api.BareMetalHostSpec{
			HardwareProfile: "libvirt",
			RootDeviceHints: &metal3api.RootDeviceHints{
				DeviceName:         "userd_devicename",
				HCTL:               "1:2:3:4",
				Model:              "userd_model",
				Vendor:             "userd_vendor",
				SerialNumber:       "userd_serial",
				MinSizeGigabytes:   40,
				WWN:                "userd_wwn",
				WWNWithExtension:   "userd_with_extension",
				WWNVendorExtension: "userd_vendor_extension",
			},
		},
		Status: metal3api.BareMetalHostStatus{
			Provisioning: metal3api.ProvisionStatus{
				RAID: &metal3api.RAIDConfig{
					HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{},
					SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
				},
				RootDeviceHints: &metal3api.RootDeviceHints{
					DeviceName:         "userd_devicename",
					HCTL:               "1:2:3:4",
					Model:              "userd_model",
					Vendor:             "userd_vendor",
					SerialNumber:       "userd_serial",
					MinSizeGigabytes:   40,
					WWN:                "userd_wwn",
					WWNWithExtension:   "userd_with_extension",
					WWNVendorExtension: "userd_vendor_extension",
				},
			},
		},
	}

	cases := []struct {
		name     string
		raid     *metal3api.RAIDConfig
		dirty    bool
		expected *metal3api.RAIDConfig
	}{
		{
			name:  "keep current hardware RAID, clear current software RAID on nil",
			raid:  nil,
			dirty: true,
			expected: &metal3api.RAIDConfig{
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
			},
		},
		{
			name:  "keep current hardware RAID, clear current software RAID on empty config",
			raid:  &metal3api.RAIDConfig{},
			dirty: false,
			expected: &metal3api.RAIDConfig{
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
			},
		},
		{
			name: "Configure hardwareRAIDVolumes",
			raid: &metal3api.RAIDConfig{
				HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{
					{
						Level: "1",
					},
				},
			},
			dirty: true,
			expected: &metal3api.RAIDConfig{
				HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{
					{
						Level: "1",
					},
				},
			},
		},
		{
			name: "Configure hardwareRAIDVolumes and softwareRAIDVolumes",
			raid: &metal3api.RAIDConfig{
				HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{
					{
						Level: "1",
					},
				},
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{
					{
						Level: "1",
					},
				},
			},
			dirty: true,
			expected: &metal3api.RAIDConfig{
				HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{
					{
						Level: "1",
					},
				},
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{
					{
						Level: "1",
					},
				},
			},
		},
		{
			name: "Clear hardwareRAIDVolumes",
			raid: &metal3api.RAIDConfig{
				HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{},
			},
			dirty: true,
			expected: &metal3api.RAIDConfig{
				HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{},
			},
		},
		{
			name: "Clear hardwareRAIDVolumes and softwareRAIDVolumes",
			raid: &metal3api.RAIDConfig{
				HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{},
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
			},
			dirty: true,
			expected: &metal3api.RAIDConfig{
				HardwareRAIDVolumes: []metal3api.HardwareRAIDVolume{},
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
			},
		},
		{
			name: "Configure SoftwareRAIDVolumes",
			raid: &metal3api.RAIDConfig{
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{
					{
						Level: "1",
					},
				},
			},
			dirty: true,
			expected: &metal3api.RAIDConfig{
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{
					{
						Level: "1",
					},
				},
			},
		},
		{
			name: "Clear softwareRAIDVolumes",
			raid: &metal3api.RAIDConfig{
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
			},
			dirty: true,
			expected: &metal3api.RAIDConfig{
				SoftwareRAIDVolumes: []metal3api.SoftwareRAIDVolume{},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			host.Spec.RAID = c.raid
			info := makeReconcileInfo(&host)
			dirty, _ := saveHostProvisioningSettings(&host, info)
			assert.Equal(t, c.dirty, dirty)
			assert.Equal(t, c.expected, host.Status.Provisioning.RAID)
			dirty, _, _ = getHostProvisioningSettings(&host, info)
			assert.False(t, dirty)
		})
	}
}

func doDeleteHost(host *metal3api.BareMetalHost, reconciler *BareMetalHostReconciler) error {
	return reconciler.Client.Delete(context.Background(), host)
}

func TestInvalidBMHCanBeDeleted(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.BMC.Address = fmt.Sprintf("%s%s%s", "<", host.Spec.BMC.Address, ">")

	var fix fixture.Fixture
	r := newTestReconcilerWithFixture(t, &fix, host)

	fix.SetValidateError("malformed url")
	waitForError(t, r, host)
	assert.Equal(t, metal3api.StateRegistering, host.Status.Provisioning.State)
	assert.Equal(t, metal3api.OperationalStatusError, host.Status.OperationalStatus)
	assert.Equal(t, metal3api.RegistrationError, host.Status.ErrorType)
	assert.Equal(t, "malformed url", host.Status.ErrorMessage)

	err := doDeleteHost(host, r)
	require.NoError(t, err)

	tryReconcile(t, r, host, func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
		return host == nil
	})
}

func TestCredentialsFromSecret(t *testing.T) {
	cases := []struct {
		name     string
		input    corev1.Secret
		expected bmc.Credentials
	}{
		{
			name:     "empty",
			input:    corev1.Secret{},
			expected: bmc.Credentials{},
		},
		{
			name: "clean",
			input: corev1.Secret{
				Data: map[string][]byte{
					"username": []byte("username"),
					"password": []byte("password"),
				},
			},
			expected: bmc.Credentials{
				Username: "username",
				Password: "password",
			},
		},
		{
			name: "newline",
			input: corev1.Secret{
				Data: map[string][]byte{
					"username": []byte("username\n"),
					"password": []byte("password\n"),
				},
			},
			expected: bmc.Credentials{
				Username: "username",
				Password: "password",
			},
		},
		{
			name: "non-newline",
			input: corev1.Secret{
				Data: map[string][]byte{
					"username": []byte(" username\t"),
					"password": []byte(" password\t"),
				},
			},
			expected: bmc.Credentials{
				Username: "username",
				Password: "password",
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			input := c.input
			actual := credentialsFromSecret(&input)
			assert.Equal(t, c.expected, *actual)
		})
	}
}

func TestGetHardwareProfileName(t *testing.T) {
	testCases := []struct {
		Scenario      string
		Address       string
		StatusProfile string
		SpecProfile   string
		Expected      string
	}{
		{
			Scenario: "default",
			Expected: "unknown",
		},
		{
			Scenario: "infer libvirt",
			Address:  "libvirt://example.test",
			Expected: "libvirt",
		},
		{
			Scenario:    "not yet set",
			SpecProfile: "foo",
			Expected:    "foo",
		},
		{
			Scenario:      "already set",
			SpecProfile:   "foo",
			StatusProfile: "foo",
			Expected:      "foo",
		},
		{
			Scenario:      "changed",
			SpecProfile:   "bar",
			StatusProfile: "foo",
			Expected:      "foo",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := newHost("test", &metal3api.BareMetalHostSpec{
				BMC: metal3api.BMCDetails{
					Address: tc.Address,
				},
				HardwareProfile: tc.SpecProfile,
			})
			host.Status.HardwareProfile = tc.StatusProfile

			assert.Equal(t, tc.Expected, getHardwareProfileName(host))
		})
	}
}

func TestGetHostArchitecture(t *testing.T) {
	host := newDefaultHost(t)
	// The default architecture comes from the runtime when not specified
	assert.Equal(t, getControllerArchitecture(), getHostArchitecture(host))

	host.Spec.Architecture = "aarch64"
	assert.Equal(t, "aarch64", getHostArchitecture(host))

	host.Spec.Architecture = ""
	host.Status.HardwareDetails = &metal3api.HardwareDetails{
		CPU: metal3api.CPU{
			Arch: "aarch64",
		},
	}
	assert.Equal(t, "aarch64", getHostArchitecture(host))
}

func TestGetPreprovImageNoFormats(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host)
	i := makeReconcileInfo(host)

	imgData, err := r.getPreprovImage(t.Context(), i, nil)

	require.NoError(t, err)
	assert.Nil(t, imgData)

	imgData, err = r.getPreprovImage(t.Context(), i, []metal3api.ImageFormat{})
	require.EqualError(t, err, "no acceptable formats for preprovisioning image")
	require.ErrorAs(t, err, &imageBuildError{})
	assert.Nil(t, imgData)

	assert.Error(t, r.Client.Get(t.Context(), client.ObjectKey{
		Name:      host.Name,
		Namespace: host.Namespace,
	},
		&metal3api.PreprovisioningImage{}))
}

func TestGetPreprovImageCreateUpdate(t *testing.T) {
	secretName := "net_secret"
	host := newDefaultHost(t)
	host.Spec.PreprovisioningNetworkDataName = secretName
	host.Labels = map[string]string{
		"answer.metal3.io": "42",
	}
	r := newTestReconciler(t, host, newSecret(secretName, nil))
	i := makeReconcileInfo(host)

	imgData, err := r.getPreprovImage(t.Context(), i, []metal3api.ImageFormat{"iso"})
	require.NoError(t, err)
	assert.Nil(t, imgData)

	img := metal3api.PreprovisioningImage{}
	require.NoError(t, r.Client.Get(t.Context(), client.ObjectKey{
		Name:      host.Name,
		Namespace: host.Namespace,
	},
		&img))
	assert.Equal(t, getControllerArchitecture(), img.Spec.Architecture)
	assert.Equal(t, secretName, img.Spec.NetworkDataName)
	assert.Equal(t, "42", img.Labels["answer.metal3.io"])
	assert.Contains(t, img.Finalizers, preprovisioningImageFinalizer)

	newSecretName := "new_net_secret"
	host.Spec.PreprovisioningNetworkDataName = newSecretName
	host.Labels["cat.metal3.io"] = "meow"

	imgData, err = r.getPreprovImage(t.Context(), i, []metal3api.ImageFormat{"iso"})
	require.NoError(t, err)
	assert.Nil(t, imgData)

	require.NoError(t, r.Client.Get(t.Context(), client.ObjectKey{
		Name:      host.Name,
		Namespace: host.Namespace,
	},
		&img))
	assert.Equal(t, newSecretName, img.Spec.NetworkDataName)
	assert.Equal(t, "42", img.Labels["answer.metal3.io"])
	assert.Equal(t, "meow", img.Labels["cat.metal3.io"])
}

func TestGetPreprovImage(t *testing.T) {
	host := newDefaultHost(t)
	imageURL := "http://example.test/image.iso"
	acceptFormats := []metal3api.ImageFormat{metal3api.ImageFormatISO, metal3api.ImageFormatInitRD}
	arch := getControllerArchitecture()
	image := &metal3api.PreprovisioningImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:       host.Name,
			Namespace:  namespace,
			Finalizers: []string{preprovisioningImageFinalizer},
		},
		Spec: metal3api.PreprovisioningImageSpec{
			Architecture:  arch,
			AcceptFormats: acceptFormats,
		},
		Status: metal3api.PreprovisioningImageStatus{
			Architecture: arch,
			Format:       metal3api.ImageFormatISO,
			ImageUrl:     imageURL,
			Conditions: []metav1.Condition{
				{
					Type:   string(metal3api.ConditionImageReady),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(metal3api.ConditionImageError),
					Status: metav1.ConditionFalse,
				},
			},
		},
	}
	r := newTestReconciler(t, host, image)
	i := makeReconcileInfo(host)

	imgData, err := r.getPreprovImage(t.Context(), i, acceptFormats)
	require.NoError(t, err)
	assert.NotNil(t, imgData)
	assert.Equal(t, imageURL, imgData.ImageURL)
	assert.Equal(t, metal3api.ImageFormatISO, imgData.Format)
}

func TestGetPreprovImageNotCurrent(t *testing.T) {
	host := newDefaultHost(t)
	imageURL := "http://example.test/image.iso"
	arch := getControllerArchitecture()
	image := &metal3api.PreprovisioningImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: namespace,
		},
		Spec: metal3api.PreprovisioningImageSpec{
			Architecture: arch,
		},
		Status: metal3api.PreprovisioningImageStatus{
			Architecture: arch,
			Format:       metal3api.ImageFormatISO,
			ImageUrl:     imageURL,
			Conditions: []metav1.Condition{
				{
					Type:   string(metal3api.ConditionImageReady),
					Status: metav1.ConditionFalse,
				},
				{
					Type:   string(metal3api.ConditionImageError),
					Status: metav1.ConditionFalse,
				},
			},
		},
	}
	r := newTestReconciler(t, host, image)
	i := makeReconcileInfo(host)

	imgData, err := r.getPreprovImage(t.Context(), i, []metal3api.ImageFormat{metal3api.ImageFormatISO})
	require.NoError(t, err)
	assert.Nil(t, imgData)
}

func TestGetPreprovImageBeingDeleted(t *testing.T) {
	host := newDefaultHost(t)
	imageURL := "http://example.test/image.iso"
	acceptFormats := []metal3api.ImageFormat{metal3api.ImageFormatISO, metal3api.ImageFormatInitRD}
	now := metav1.Now()
	arch := getControllerArchitecture()
	image := &metal3api.PreprovisioningImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:              host.Name,
			Namespace:         namespace,
			DeletionTimestamp: &now, // PPI is being deleted
			Finalizers:        []string{"test-finalizer"},
		},
		Spec: metal3api.PreprovisioningImageSpec{
			Architecture:  arch,
			AcceptFormats: acceptFormats,
		},
		Status: metal3api.PreprovisioningImageStatus{
			Architecture: arch,
			Format:       metal3api.ImageFormatISO,
			ImageUrl:     imageURL,
			Conditions: []metav1.Condition{
				{
					Type:   string(metal3api.ConditionImageReady),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(metal3api.ConditionImageError),
					Status: metav1.ConditionFalse,
				},
			},
		},
	}
	r := newTestReconciler(t, host, image)
	i := makeReconcileInfo(host)

	// Even though the image is ready, it should be treated as unavailable
	// because it has a DeletionTimestamp
	imgData, err := r.getPreprovImage(t.Context(), i, acceptFormats)
	require.NoError(t, err)
	assert.Nil(t, imgData)
}

func TestGetPreprovImageBeingDeletedWithFinalizer(t *testing.T) {
	host := newDefaultHost(t)
	imageURL := "http://example.test/image.iso"
	acceptFormats := []metal3api.ImageFormat{metal3api.ImageFormatISO, metal3api.ImageFormatInitRD}
	now := metav1.Now()
	arch := getControllerArchitecture()
	image := &metal3api.PreprovisioningImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:              host.Name,
			Namespace:         namespace,
			DeletionTimestamp: &now,
			Finalizers:        []string{preprovisioningImageFinalizer},
		},
		Spec: metal3api.PreprovisioningImageSpec{
			Architecture:  arch,
			AcceptFormats: acceptFormats,
		},
		Status: metal3api.PreprovisioningImageStatus{
			Architecture: arch,
			Format:       metal3api.ImageFormatISO,
			ImageUrl:     imageURL,
			Conditions: []metav1.Condition{
				{
					Type:   string(metal3api.ConditionImageReady),
					Status: metav1.ConditionTrue,
				},
				{
					Type:   string(metal3api.ConditionImageError),
					Status: metav1.ConditionFalse,
				},
			},
		},
	}
	r := newTestReconciler(t, host, image)
	i := makeReconcileInfo(host)

	imgData, err := r.getPreprovImage(t.Context(), i, acceptFormats)
	require.NoError(t, err)
	assert.NotNil(t, imgData)
	assert.Equal(t, imageURL, imgData.ImageURL)
	assert.Equal(t, metal3api.ImageFormatISO, imgData.Format)
}

func TestGetPreprovImageAddsFinalizerToExisting(t *testing.T) {
	host := newDefaultHost(t)
	arch := getControllerArchitecture()
	acceptFormats := []metal3api.ImageFormat{metal3api.ImageFormatISO}
	image := &metal3api.PreprovisioningImage{
		ObjectMeta: metav1.ObjectMeta{
			Name:      host.Name,
			Namespace: namespace,
		},
		Spec: metal3api.PreprovisioningImageSpec{
			Architecture:  arch,
			AcceptFormats: acceptFormats,
		},
	}
	r := newTestReconciler(t, host, image)
	i := makeReconcileInfo(host)

	// First call adds the finalizer and returns nil (triggers requeue)
	imgData, err := r.getPreprovImage(t.Context(), i, acceptFormats)
	require.NoError(t, err)
	assert.Nil(t, imgData)

	// Verify finalizer was added
	img := metal3api.PreprovisioningImage{}
	require.NoError(t, r.Client.Get(t.Context(), client.ObjectKey{
		Name:      host.Name,
		Namespace: host.Namespace,
	}, &img))
	assert.Contains(t, img.Finalizers, preprovisioningImageFinalizer)
}

func TestPreprovImageAvailable(t *testing.T) {
	host := newDefaultHost(t)
	r := newTestReconciler(t, host, newSecret("network_secret_1", nil))

	testCases := []struct {
		Scenario   string
		Spec       metal3api.PreprovisioningImageSpec
		Status     metal3api.PreprovisioningImageStatus
		Available  bool
		BuildError bool
	}{
		{
			Scenario: "ready no netdata",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:  "x86_64",
				AcceptFormats: []metal3api.ImageFormat{"iso", "initrd"},
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "iso",
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: true,
		},
		{
			Scenario: "ready",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:    "x86_64",
				AcceptFormats:   []metal3api.ImageFormat{"iso", "initrd"},
				NetworkDataName: "network_secret_1",
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "iso",
				NetworkData: metal3api.SecretStatus{
					Name:    "network_secret_1",
					Version: "1000",
				},
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: true,
		},
		{
			Scenario: "ready initrd",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:    "x86_64",
				AcceptFormats:   []metal3api.ImageFormat{"initrd"},
				NetworkDataName: "network_secret_1",
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "initrd",
				NetworkData: metal3api.SecretStatus{
					Name:    "network_secret_1",
					Version: "1000",
				},
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: true,
		},
		{
			Scenario: "ready initrd fallback",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:    "x86_64",
				AcceptFormats:   []metal3api.ImageFormat{"iso", "initrd"},
				NetworkDataName: "network_secret_1",
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "initrd",
				NetworkData: metal3api.SecretStatus{
					Name:    "network_secret_1",
					Version: "1000",
				},
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: true,
		},
		{
			Scenario: "ready secret outdated",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:    "x86_64",
				AcceptFormats:   []metal3api.ImageFormat{"iso", "initrd"},
				NetworkDataName: "network_secret_1",
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "iso",
				NetworkData: metal3api.SecretStatus{
					Name:    "network_secret_1",
					Version: "42",
				},
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: false,
		},
		{
			Scenario: "ready secret mismatch",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:    "x86_64",
				AcceptFormats:   []metal3api.ImageFormat{"iso", "initrd"},
				NetworkDataName: "network_secret_1",
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "iso",
				NetworkData: metal3api.SecretStatus{
					Name:    "network_secret_0",
					Version: "1",
				},
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: false,
		},
		{
			Scenario: "ready arch mismatch",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:  "aarch64",
				AcceptFormats: []metal3api.ImageFormat{"iso", "initrd"},
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "iso",
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: false,
		},
		{
			Scenario: "ready format mismatch",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:  "x86_64",
				AcceptFormats: []metal3api.ImageFormat{"initrd"},
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "iso",
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionTrue,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: false,
		},
		{
			Scenario: "not ready",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:  "x86_64",
				AcceptFormats: []metal3api.ImageFormat{"iso", "initrd"},
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "iso",
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionFalse,
					},
					{
						Type:   string(metal3api.ConditionImageError),
						Status: metav1.ConditionFalse,
					},
				},
			},
			Available: false,
		},
		{
			Scenario: "failed",
			Spec: metal3api.PreprovisioningImageSpec{
				Architecture:  "x86_64",
				AcceptFormats: []metal3api.ImageFormat{"iso", "initrd"},
			},
			Status: metal3api.PreprovisioningImageStatus{
				Architecture: "x86_64",
				Format:       "iso",
				Conditions: []metav1.Condition{
					{
						Type:   string(metal3api.ConditionImageReady),
						Status: metav1.ConditionFalse,
					},
					{
						Type:    string(metal3api.ConditionImageError),
						Status:  metav1.ConditionTrue,
						Message: "oops",
					},
				},
			},
			Available:  false,
			BuildError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			image := metal3api.PreprovisioningImage{
				ObjectMeta: metav1.ObjectMeta{
					Name:      host.Name,
					Namespace: namespace,
				},
				Spec:   tc.Spec,
				Status: tc.Status,
			}
			available, err := r.preprovImageAvailable(t.Context(), makeReconcileInfo(host), &image)
			if tc.BuildError {
				require.EqualError(t, err, "oops")
				require.ErrorAs(t, err, &imageBuildError{})
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.Available, available)
		})
	}
}

func TestGetUpdatesDifference(t *testing.T) {
	hfc := metal3api.HostFirmwareComponents{
		Status: metal3api.HostFirmwareComponentsStatus{
			Updates: []metal3api.FirmwareUpdate{
				{Component: "bmc", URL: "http://example1.com/bmc.exe"},
				{Component: "bios", URL: "http://example1.com/bios.exe"},
			},
		},
		Spec: metal3api.HostFirmwareComponentsSpec{
			Updates: []metal3api.FirmwareUpdate{
				{Component: "bmc", URL: "http://example1.com/bmc.exe"},
				{Component: "bios", URL: "http://example1.com/bios.exe"},
				{Component: "bios", URL: "http://example2.com/bios.exe"}},
		},
	}

	expected := []metal3api.FirmwareUpdate{
		{Component: "bios", URL: "http://example2.com/bios.exe"},
	}
	diff := getUpdatesDifference(hfc.Spec.Updates, hfc.Status.Updates)

	assert.Equal(t, expected, diff)
}

// TestHostFirwmareSettings verifies that a change to the HFS
// can be detected as it will be used to set state to Preparing.
func TestHostFirmwareSettings(t *testing.T) {
	testCases := []struct {
		Scenario      string
		Conditions    []metav1.Condition
		Generation    int64
		Dirty         bool
		ExpectedError string
	}{
		{
			Scenario: "HFS ignored without conditions",
			Dirty:    false,
		},
		{
			Scenario: "no ChangeDetected",
			Conditions: []metav1.Condition{
				{Type: "Valid", Status: "True", Reason: "Success"},
			},
			Dirty: false,
		},
		{
			Scenario: "ChangeDetected is false",
			Conditions: []metav1.Condition{
				{Type: "ChangeDetected", Status: "False", Reason: "Success"},
				{Type: "Valid", Status: "True", Reason: "Success"},
			},
			Dirty: false,
		},
		{
			Scenario: "spec changed",
			Conditions: []metav1.Condition{
				{Type: "ChangeDetected", Status: "True", Reason: "Success"},
				{Type: "Valid", Status: "True", Reason: "Success"},
			},
			Dirty: true,
		},
		{
			Scenario: "spec changed in old generation",
			Conditions: []metav1.Condition{
				{Type: "ChangeDetected", Status: "True", Reason: "Success"},
				{Type: "Valid", Status: "True", Reason: "Success", ObservedGeneration: 42},
			},
			Generation:    42,
			Dirty:         false,
			ExpectedError: "not ready yet: ChangeDetected generation",
		},
		{
			Scenario: "spec invalid",
			Conditions: []metav1.Condition{
				{Type: "ChangeDetected", Status: "True", Reason: "Success"},
				{Type: "Valid", Status: "False", Reason: "Success"},
			},
			Dirty: false,
		},
		{
			Scenario: "spec valid in old generation",
			Conditions: []metav1.Condition{
				{Type: "ChangeDetected", Status: "True", Reason: "Success", ObservedGeneration: 42},
				{Type: "Valid", Status: "True", Reason: "Success"},
			},
			Generation:    42,
			ExpectedError: "not ready yet: Valid generation",
			Dirty:         false,
		},
		{
			Scenario: "ChangeDetected without Valid",
			Conditions: []metav1.Condition{
				{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			},
			ExpectedError: "not ready yet: Valid condition not present",
			Dirty:         false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := newDefaultHost(t)
			r := newTestReconciler(t, host)
			i := makeReconcileInfo(host)
			i.request = newRequest(host)

			hfs := newHostFirmwareSettings(host, tc.Conditions)
			hfs.Generation = tc.Generation
			err := r.Create(t.Context(), hfs)
			require.NoError(t, err)

			dirty, _, err := r.getHostFirmwareSettings(t.Context(), i)
			if tc.ExpectedError == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.ExpectedError)
			}
			assert.Equal(t, tc.Dirty, dirty, "dirty flag did not match")
		})
	}
}

func TestHostFirmwareSpecsExist(t *testing.T) {
	host := newDefaultHost(t)
	info := makeReconcileInfo(host)
	info.request = newRequest(host)

	t.Run("HFS with settings", func(t *testing.T) {
		hfs := newHostFirmwareSettings(host, nil)
		r := newTestReconciler(t, host, hfs)

		exists, err := r.hostFirmwareSpecsExist(t.Context(), info, true, false)
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("HFS not found", func(t *testing.T) {
		r := newTestReconciler(t, host)

		exists, err := r.hostFirmwareSpecsExist(t.Context(), info, true, false)
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("HFS empty settings", func(t *testing.T) {
		hfs := newHostFirmwareSettings(host, nil)
		hfs.Spec.Settings = nil
		r := newTestReconciler(t, host, hfs)

		exists, err := r.hostFirmwareSpecsExist(t.Context(), info, true, false)
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("HFC with updates", func(t *testing.T) {
		hfc := &metal3api.HostFirmwareComponents{
			ObjectMeta: metav1.ObjectMeta{
				Name:      host.Name,
				Namespace: host.Namespace,
			},
			Spec: metal3api.HostFirmwareComponentsSpec{
				Updates: []metal3api.FirmwareUpdate{
					{Component: "bmc", URL: "http://example.com/bmc"},
				},
			},
		}
		r := newTestReconciler(t, host, hfc)

		exists, err := r.hostFirmwareSpecsExist(t.Context(), info, false, true)
		require.NoError(t, err)
		assert.True(t, exists)
	})

	t.Run("neither HFS nor HFC when both paths enabled", func(t *testing.T) {
		r := newTestReconciler(t, host)

		exists, err := r.hostFirmwareSpecsExist(t.Context(), info, true, true)
		require.NoError(t, err)
		assert.False(t, exists)
	})

	t.Run("Get error is propagated", func(t *testing.T) {
		r := newTestReconciler(t, host)
		r.Client = &getErrorClient{Client: r.Client, err: errors.New("apiserver unavailable")}

		_, err := r.hostFirmwareSpecsExist(t.Context(), info, true, false)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not load host firmware settings")
	})
}

type getErrorClient struct {
	client.Client
	err error
}

func (c *getErrorClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if c.err != nil {
		return c.err
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

// TestServicingErrorAbortWithStaleHFSGeneration covers the case where the
// HFS spec is changed while the host is in ServicingError, but the HFS
// controller has not observed the new generation yet.
func TestServicingErrorAbortWithStaleHFSGeneration(t *testing.T) {
	testCases := []struct {
		name          string
		settings      metal3api.DesiredSettingsMap
		expectAborted bool
	}{
		{
			name:          "spec cleared aborts servicing",
			settings:      metal3api.DesiredSettingsMap{},
			expectAborted: true,
		},
		{
			name: "spec still set does not abort servicing",
			settings: metal3api.DesiredSettingsMap{
				"ProcVirtualization": intstr.FromString("Enabled"),
			},
			expectAborted: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			host := newDefaultHost(t)
			host.Spec.Online = true
			host.Status.Provisioning.State = metal3api.StateProvisioned
			host.Status.OperationalStatus = metal3api.OperationalStatusError
			host.Status.ErrorType = metal3api.ServicingError
			host.Status.ErrorMessage = "servicing failed"

			hup := &metal3api.HostUpdatePolicy{
				ObjectMeta: metav1.ObjectMeta{
					Name:      host.Name,
					Namespace: host.Namespace,
				},
				Spec: metal3api.HostUpdatePolicySpec{
					FirmwareSettings: metal3api.HostUpdatePolicyOnReboot,
				},
			}

			hfs := newHostFirmwareSettings(host, []metav1.Condition{
				{Type: string(metal3api.FirmwareSettingsChangeDetected), Status: metav1.ConditionTrue, Reason: "Success", ObservedGeneration: 1},
				{Type: string(metal3api.FirmwareSettingsValid), Status: metav1.ConditionTrue, Reason: "Success", ObservedGeneration: 1},
			})
			hfs.Generation = 2
			hfs.Spec.Settings = tc.settings

			r := newTestReconciler(t, host, hup, hfs)
			prov, err := r.ProvisionerFactory.NewProvisioner(t.Context(), provisioner.BuildHostData(*host, bmc.Credentials{}), nil)
			require.NoError(t, err)

			info := makeReconcileInfo(host)
			info.request = newRequest(host)

			result := r.doServiceIfNeeded(t.Context(), prov, info, hup,
				[]metal3api.UpdatePolicy{metal3api.HostUpdatePolicyOnReboot})

			if tc.expectAborted {
				assert.Equal(t, metal3api.OperationalStatusOK, host.Status.OperationalStatus)
				assert.Empty(t, host.Status.ErrorType)
				assert.Empty(t, host.Status.ErrorMessage)
				assert.True(t, result.Dirty())
			} else {
				actErr, ok := result.(actionError)
				require.True(t, ok, "expected actionError, got %T", result)
				assert.Contains(t, actErr.err.Error(), "hostFirmwareSettings not ready yet")
				assert.Equal(t, metal3api.ServicingError, host.Status.ErrorType)
			}
		})
	}
}

func TestHFSTransitionToPreparing(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	host.Spec.ConsumerRef = &corev1.ObjectReference{}
	host.Spec.ExternallyProvisioned = false
	r := newTestReconciler(t, host)

	waitForProvisioningState(t, r, host, metal3api.StateAvailable)

	// Update HFS so host will go through cleaning
	hfs := &metal3api.HostFirmwareSettings{}
	key := client.ObjectKey{
		Namespace: host.ObjectMeta.Namespace, Name: host.ObjectMeta.Name}
	if err := r.Get(t.Context(), key, hfs); err != nil {
		t.Fatal(err)
	}

	hfs.Status = metal3api.HostFirmwareSettingsStatus{
		Conditions: []metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
		Settings: metal3api.SettingsMap{
			"ProcVirtualization": "Enabled",
			"SecureBoot":         "Enabled",
		},
	}

	err := r.Update(t.Context(), hfs)
	require.NoError(t, err)

	waitForProvisioningState(t, r, host, metal3api.StatePreparing)
}

// TestHFSEmptyStatusSettings ensures that BMH does not move to the next state
// when a user provides the BIOS settings on a hardware server that does not
// have the required license to configure BIOS.
func TestHFSEmptyStatusSettings(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	host.Spec.ConsumerRef = &corev1.ObjectReference{}
	host.Spec.ExternallyProvisioned = false
	r := newTestReconciler(t, host)

	waitForProvisioningState(t, r, host, metal3api.StatePreparing)

	// Update HFS so host will go through cleaning
	hfs := &metal3api.HostFirmwareSettings{}
	key := client.ObjectKey{
		Namespace: host.ObjectMeta.Namespace, Name: host.ObjectMeta.Name}
	if err := r.Get(t.Context(), key, hfs); err != nil {
		t.Fatal(err)
	}

	hfs.Status = metal3api.HostFirmwareSettingsStatus{
		Conditions: []metav1.Condition{
			{Type: "ChangeDetected", Status: "True", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	}

	err := r.Update(t.Context(), hfs)
	require.NoError(t, err)

	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.Provisioning.State == metal3api.StatePreparing
		},
	)

	// Clear the change, it will no longer be blocked
	hfs.Status = metal3api.HostFirmwareSettingsStatus{
		Conditions: []metav1.Condition{
			{Type: "ChangeDetected", Status: "False", Reason: "Success"},
			{Type: "Valid", Status: "True", Reason: "Success"},
		},
	}

	err = r.Update(t.Context(), hfs)
	require.NoError(t, err)
	tryReconcile(t, r, host,
		func(host *metal3api.BareMetalHost, result reconcile.Result) bool {
			return host.Status.Provisioning.State == metal3api.StateAvailable
		},
	)
}

func bmhWithStatus(operStatus metal3api.OperationalStatus, provStatus metal3api.ProvisioningState) *metal3api.BareMetalHost {
	return &metal3api.BareMetalHost{
		Status: metal3api.BareMetalHostStatus{
			OperationalStatus: operStatus,
			Provisioning: metal3api.ProvisionStatus{
				State: provStatus,
			},
		},
	}
}

func TestComputeHealthyCondition(t *testing.T) {
	testCases := []struct {
		Scenario       string
		Health         string
		ExpectedStatus metav1.ConditionStatus
		ExpectedReason string
	}{
		{
			Scenario:       "OK health",
			Health:         provisioner.HealthOK,
			ExpectedStatus: metav1.ConditionTrue,
			ExpectedReason: metal3api.HealthyReason,
		},
		{
			Scenario:       "Warning health",
			Health:         provisioner.HealthWarning,
			ExpectedStatus: metav1.ConditionFalse,
			ExpectedReason: metal3api.WarningHealthReason,
		},
		{
			Scenario:       "Critical health",
			Health:         provisioner.HealthCritical,
			ExpectedStatus: metav1.ConditionFalse,
			ExpectedReason: metal3api.CriticalHealthReason,
		},
		{
			Scenario:       "unexpected value reports unknown",
			Health:         "SomeUnexpectedValue",
			ExpectedStatus: metav1.ConditionUnknown,
			ExpectedReason: metal3api.UnknownHealthReason,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateAvailable)
			fix := &fixture.Fixture{Health: tc.Health}
			prov, err := fix.NewProvisioner(t.Context(), provisioner.BuildHostData(*host, bmc.Credentials{}), nil)
			require.NoError(t, err)
			computeConditions(t.Context(), host, prov)

			cond := conditions.Get(host, metal3api.HealthyCondition)
			require.NotNil(t, cond)
			assert.Equal(t, tc.ExpectedStatus, cond.Status)
			assert.Equal(t, tc.ExpectedReason, cond.Reason)
		})
	}
}

func TestComputeHealthyConditionEmptyHealth(t *testing.T) {
	host := bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateAvailable)
	fix := &fixture.Fixture{Health: ""}
	prov, err := fix.NewProvisioner(t.Context(), provisioner.BuildHostData(*host, bmc.Credentials{}), nil)
	require.NoError(t, err)

	// On a fresh host with no existing condition, empty health should
	// initialise the condition to Unknown.
	computeConditions(t.Context(), host, prov)
	cond := conditions.Get(host, metal3api.HealthyCondition)
	require.NotNil(t, cond, "empty health on new host should set Unknown condition")
	assert.Equal(t, metav1.ConditionUnknown, cond.Status)

	// Set a real health value, then verify empty health preserves it.
	setConditionTrue(host, metal3api.HealthyCondition, metal3api.HealthyReason)
	computeConditions(t.Context(), host, prov)
	cond = conditions.Get(host, metal3api.HealthyCondition)
	require.NotNil(t, cond)
	assert.Equal(t, metav1.ConditionTrue, cond.Status, "empty health should not overwrite existing condition")
}

func TestComputeConditions(t *testing.T) {
	fix := fixture.Fixture{PowerFailed: true}
	provisionerWithPowerFailure, err := fix.NewProvisioner(t.Context(), provisioner.HostData{}, nil)
	require.NoError(t, err)
	testCases := []struct {
		Scenario      string
		BareMetalHost *metal3api.BareMetalHost
		isManageable  bool
		isAvailable   bool
		isProvisioned bool
		isProgressing bool
		isReady       bool
		provisioner   provisioner.Provisioner
	}{
		{
			Scenario:      "before registration",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateNone),
		},
		{
			Scenario:      "registering",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateRegistering),
			isProgressing: true,
		},
		{
			Scenario:      "available",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateAvailable),
			isManageable:  true,
			isAvailable:   true,
		},
		{
			Scenario:      "inspecting",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateInspecting),
			isManageable:  true,
			isProgressing: true,
		},
		{
			Scenario:      "provisioning",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateProvisioning),
			isManageable:  true,
			isProgressing: true,
		},
		{
			Scenario:      "provisioned",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateProvisioned),
			isManageable:  true,
			isProvisioned: true,
			isReady:       true,
		},
		{
			Scenario:      "provisioned but not ready",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusError, metal3api.StateProvisioned),
			isManageable:  true,
			isProvisioned: true,
		},
		{
			Scenario:      "power failure in provisioned state",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusError, metal3api.StateProvisioned),
			isProvisioned: true,
			provisioner:   provisionerWithPowerFailure,
		},
		{
			Scenario:      "power failure in deleting state",
			BareMetalHost: bmhWithStatus(metal3api.OperationalStatusOK, metal3api.StateDeleting),
			isManageable:  true,
			isProgressing: true,
			provisioner:   provisionerWithPowerFailure,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			computeConditions(t.Context(), tc.BareMetalHost, tc.provisioner)
			if tc.isManageable {
				assert.True(t, conditions.IsTrue(tc.BareMetalHost, metal3api.ManageableCondition))
			} else {
				assert.True(t, conditions.IsFalse(tc.BareMetalHost, metal3api.ManageableCondition))
			}
			if tc.isAvailable {
				assert.True(t, conditions.IsTrue(tc.BareMetalHost, metal3api.AvailableForProvisioningCondition))
			} else {
				assert.True(t, conditions.IsFalse(tc.BareMetalHost, metal3api.AvailableForProvisioningCondition))
			}
			if tc.isProvisioned {
				assert.True(t, conditions.IsTrue(tc.BareMetalHost, metal3api.ProvisionedCondition))
			} else {
				assert.True(t, conditions.IsFalse(tc.BareMetalHost, metal3api.ProvisionedCondition))
			}
			if tc.isProgressing {
				assert.True(t, conditions.IsTrue(tc.BareMetalHost, metal3api.ProgressingCondition))
			} else {
				assert.True(t, conditions.IsFalse(tc.BareMetalHost, metal3api.ProgressingCondition))
			}
			if tc.isReady {
				assert.True(t, conditions.IsTrue(tc.BareMetalHost, metal3api.ReadyCondition))
			} else {
				assert.True(t, conditions.IsFalse(tc.BareMetalHost, metal3api.ReadyCondition))
			}
			cond := conditions.Get(tc.BareMetalHost, metal3api.HealthyCondition)
			require.NotNil(t, cond, "Healthy condition should always be set")
			assert.Equal(t, metav1.ConditionUnknown, cond.Status, "Healthy should be Unknown when no health data is available")
		})
	}
}

// TestGetImageAuthSecret_OCIImageWithValidSecret tests that credentials are extracted
// successfully when an OCI image has a valid auth secret configured.
func TestGetImageAuthSecret_OCIImageWithValidSecret(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	ociAuthSecretName := "oci-auth-secret"
	host.Spec.Image = &metal3api.Image{
		URL:               "oci://registry.example.com/repo/image:tag",
		OCIAuthSecretName: &ociAuthSecretName,
	}

	// Create the OCI auth secret
	ociSecret := createDockerConfigJSONSecretForTest(t, ociAuthSecretName, namespace, map[string]map[string]string{
		"registry.example.com": {
			"username": "testuser",
			"password": "testpass",
		},
	})

	r := newTestReconciler(t, host, ociSecret)

	// Manually call getImageAuthSecret to test the function directly
	credentials, err := r.getImageAuthSecret(t.Context(), host, host.Spec.Image)

	require.NoError(t, err)
	require.NotEmpty(t, credentials, "expected non-empty credentials")

	// Verify credentials are in plain text username:password format
	assert.Equal(t, "testuser:testpass", credentials)
}

// TestGetImageAuthSecret_OCIImageWithoutSecret tests that no error occurs
// when an OCI image does not have an auth secret configured.
func TestGetImageAuthSecret_OCIImageWithoutSecret(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	host.Spec.Image = &metal3api.Image{
		URL: "oci://registry.example.com/repo/image:tag",
		// No OCIAuthSecretName set
	}

	r := newTestReconciler(t, host)

	credentials, err := r.getImageAuthSecret(t.Context(), host, host.Spec.Image)

	require.NoError(t, err)
	assert.Empty(t, credentials, "expected empty credentials when no auth secret is configured")
}

// TestGetImageAuthSecret_OCIImageWithInvalidSecret tests the behavior when
// the configured auth secret cannot be parsed or doesn't have valid credentials.
func TestGetImageAuthSecret_OCIImageWithInvalidSecret(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	ociAuthSecretName := "invalid-auth-secret"
	host.Spec.Image = &metal3api.Image{
		URL:               "oci://registry.example.com/repo/image:tag",
		OCIAuthSecretName: &ociAuthSecretName,
	}

	// Create an invalid secret (wrong format)
	invalidSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ociAuthSecretName,
			Namespace: namespace,
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			// Missing proper dockerconfigjson format
			corev1.DockerConfigJsonKey: []byte(`{"invalid": "json"}`),
		},
	}

	r := newTestReconciler(t, host, invalidSecret)

	credentials, err := r.getImageAuthSecret(t.Context(), host, host.Spec.Image)

	require.Error(t, err, "expected error for invalid secret")
	var secretErr SecretAccessError
	assert.NotErrorAs(t, err, &secretErr)
	assert.Empty(t, credentials, "expected empty credentials for invalid secret")
}

// TestGetImageAuthSecret_OCIImageWithMissingSecret tests the behavior when
// the configured auth secret doesn't exist.
func TestGetImageAuthSecret_OCIImageWithMissingSecret(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	ociAuthSecretName := "nonexistent-secret"
	host.Spec.Image = &metal3api.Image{
		URL:               "oci://registry.example.com/repo/image:tag",
		OCIAuthSecretName: &ociAuthSecretName,
	}

	r := newTestReconciler(t, host)

	credentials, err := r.getImageAuthSecret(t.Context(), host, host.Spec.Image)

	require.Error(t, err, "expected error for missing secret")
	var secretErr SecretAccessError
	require.ErrorAs(t, err, &secretErr)
	assert.Equal(t, ociAuthSecretName, secretErr.secret)
	assert.Equal(t, ociAuthSecretKey, secretErr.key)
	assert.True(t, k8serrors.IsNotFound(err))
	assert.Empty(t, credentials, "expected empty credentials for missing secret")
}

// TestGetImageAuthSecret_NonOCIImageWithAuthSecret tests that auth secrets
// are ignored for non-OCI images.
func TestGetImageAuthSecret_NonOCIImageWithAuthSecret(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	ociAuthSecretName := "oci-auth-secret"
	host.Spec.Image = &metal3api.Image{
		URL:               "http://example.com/image.qcow2", // Non-OCI URL
		OCIAuthSecretName: &ociAuthSecretName,
	}

	// Create the auth secret even though it shouldn't be used
	ociSecret := createDockerConfigJSONSecretForTest(t, ociAuthSecretName, namespace, map[string]map[string]string{
		"registry.example.com": {
			"username": "testuser",
			"password": "testpass",
		},
	})

	r := newTestReconciler(t, host, ociSecret)

	credentials, err := r.getImageAuthSecret(t.Context(), host, host.Spec.Image)

	require.NoError(t, err)
	assert.Empty(t, credentials, "expected empty credentials for non-OCI image")
}

// TestGetImageAuthSecret_NilImage tests that the function handles nil image gracefully.
func TestGetImageAuthSecret_NilImage(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	host.Spec.Image = nil

	r := newTestReconciler(t, host)

	credentials, err := r.getImageAuthSecret(t.Context(), host, host.Spec.Image)

	require.NoError(t, err)
	assert.Empty(t, credentials, "expected empty credentials for nil image")
}

// TestGetImageAuthSecret_RegistryMismatch tests the behavior when the auth secret
// doesn't contain credentials for the image's registry.
func TestGetImageAuthSecret_RegistryMismatch(t *testing.T) {
	host := newDefaultHost(t)
	host.Spec.Online = true
	ociAuthSecretName := "oci-auth-secret"
	host.Spec.Image = &metal3api.Image{
		URL:               "oci://registry.example.com/repo/image:tag",
		OCIAuthSecretName: &ociAuthSecretName,
	}

	// Create secret with credentials for a different registry
	ociSecret := createDockerConfigJSONSecretForTest(t, ociAuthSecretName, namespace, map[string]map[string]string{
		"different-registry.com": {
			"username": "testuser",
			"password": "testpass",
		},
	})

	r := newTestReconciler(t, host, ociSecret)

	credentials, err := r.getImageAuthSecret(t.Context(), host, host.Spec.Image)

	require.Error(t, err, "expected error when registry doesn't match")
	var secretErr SecretAccessError
	assert.NotErrorAs(t, err, &secretErr)
	assert.Empty(t, credentials, "expected empty credentials when registry doesn't match")
}

// Helper function to create a dockerconfigjson secret for testing.
func createDockerConfigJSONSecretForTest(t *testing.T, name, ns string, auths map[string]map[string]string) *corev1.Secret {
	t.Helper()
	dockerAuths := make(map[string]interface{})
	for registry, creds := range auths {
		username := creds["username"]
		password := creds["password"]
		// Encode credentials as base64("username:password") in the Auth field
		auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
		dockerAuths[registry] = map[string]string{
			"auth": auth,
		}
	}

	dockerConfig := map[string]interface{}{
		"auths": dockerAuths,
	}
	dockerConfigJSON, err := json.Marshal(dockerConfig)
	require.NoError(t, err)

	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: ns,
		},
		Type: corev1.SecretTypeDockerConfigJson,
		Data: map[string][]byte{
			corev1.DockerConfigJsonKey: dockerConfigJSON,
		},
	}
}

func TestGetHostClaimIfExists(t *testing.T) {
	name := "bmh"
	hc := metal3api.HostClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hostclaim",
			Namespace: "ns",
		},
		Status: metal3api.HostClaimStatus{
			BareMetalHost: &metal3api.ObjectReference{
				Namespace: namespace,
				Name:      name,
			},
		},
	}
	testCases := []struct {
		Scenario       string
		Host           *metal3api.BareMetalHost
		HostClaim      *metal3api.HostClaim
		ErrExpected    bool
		FoundHostClaim bool
	}{
		{
			Scenario: "getHostClaim finds nothing (no consumerRef)",
			Host: newHost(name,
				&metal3api.BareMetalHostSpec{}),
		},
		{
			Scenario: "getHostClaim finds nothing (bad kind)",
			Host: newHost(name,
				&metal3api.BareMetalHostSpec{
					ConsumerRef: &corev1.ObjectReference{
						Kind:       "BareMetalHost",
						Namespace:  "ns",
						Name:       "hostclaim",
						APIVersion: "metal3.io/v1alpha1",
					},
				}),
			HostClaim: &hc,
		},
		{
			Scenario: "getHostClaim finds nothing (bad group)",
			Host: newHost(name,
				&metal3api.BareMetalHostSpec{
					ConsumerRef: &corev1.ObjectReference{
						Kind:       hostclaim.HostClaimKind,
						Namespace:  "ns",
						Name:       "hostclaim",
						APIVersion: "other.io/v1alpha1",
					},
				}),
			HostClaim: &hc,
		},
		{
			Scenario: "getHostClaim returns nil (does not exist)",
			Host: newHost(name,
				&metal3api.BareMetalHostSpec{
					ConsumerRef: &corev1.ObjectReference{
						Kind:       hostclaim.HostClaimKind,
						Namespace:  "other",
						Name:       "ref",
						APIVersion: "metal3.io/v1alpha1",
					},
				}),
			HostClaim: &hc,
		},
		{
			Scenario: "getHostClaim fails (bad back link)",
			Host: newHost(name,
				&metal3api.BareMetalHostSpec{
					ConsumerRef: &corev1.ObjectReference{
						Kind:       hostclaim.HostClaimKind,
						Name:       "hostclaim",
						Namespace:  "ns",
						APIVersion: "metal3.io/v1alpha1",
					},
				}),
			HostClaim: &metal3api.HostClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hostclaim",
					Namespace: "ns",
				},
				Status: metal3api.HostClaimStatus{
					BareMetalHost: &metal3api.ObjectReference{
						Namespace: namespace,
						Name:      "other",
					},
				},
			},
		},
		{
			Scenario: "getHostClaim succeeds",
			Host: newHost(name,
				&metal3api.BareMetalHostSpec{
					ConsumerRef: &corev1.ObjectReference{
						Kind:       hostclaim.HostClaimKind,
						Name:       "hostclaim",
						Namespace:  "ns",
						APIVersion: "metal3.io/versionignored",
					},
				}),
			HostClaim:      &hc,
			FoundHostClaim: true,
		},
		{
			Scenario: "getHostClaim pending (status not populated yet)",
			Host: newHost(name,
				&metal3api.BareMetalHostSpec{
					ConsumerRef: &corev1.ObjectReference{
						Kind:       hostclaim.HostClaimKind,
						Name:       "hostclaim",
						Namespace:  "ns",
						APIVersion: "metal3.io/v1alpha1",
					},
				}),
			HostClaim: &metal3api.HostClaim{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "hostclaim",
					Namespace: "ns",
				},
			},
			ErrExpected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			initObjs := []runtime.Object{tc.Host}
			if tc.HostClaim != nil {
				initObjs = append(initObjs, tc.HostClaim)
			}
			r := newTestReconciler(t, initObjs...)
			ctx := context.TODO()
			hostClaim, err := r.getHostClaimIfExists(ctx, tc.Host)
			if (err != nil) != tc.ErrExpected {
				t.Fatal("return error not as expected", err)
			}
			if tc.FoundHostClaim && hostClaim == nil {
				t.Fatal("hostClaim should be given back")
			}
			if !tc.FoundHostClaim && hostClaim != nil {
				t.Fatal("hostClaim should not be returned (wrong invariants)")
			}
		})
	}
}
