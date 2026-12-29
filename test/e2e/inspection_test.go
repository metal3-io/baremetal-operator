//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"path"

	ironicPort "github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/ports"
	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Inspection", Label("required", "inspection", "ironic"), func() {
	var (
		specName      = "inspection"
		namespace     *corev1.Namespace
		cancelWatches context.CancelFunc
		toCleanup     []client.Object
		forceTrue     = ptr.To("{\"force\": true}")
	)
	BeforeEach(func() {
		toCleanup = nil
		isNamespaced := e2eConfig.GetBoolVariable("NAMESPACE_SCOPED")

		namespaceInput := framework.CreateNamespaceAndWatchEventsInput{
			Creator:   clusterProxy.GetClient(),
			ClientSet: clusterProxy.GetClientSet(),
			LogFolder: artifactFolder,
		}

		if isNamespaced {
			namespaceInput.Name = specName
			namespaceInput.IgnoreAlreadyExists = true
		} else {
			namespaceInput.Name = fmt.Sprintf("%s-%s", specName, util.RandomString(6))
		}

		namespace, cancelWatches = framework.CreateNamespaceAndWatchEvents(ctx, namespaceInput)
	})

	It("should put BMH without BMC credentials in unmanaged state", func() {
		By("creating a BMH")
		bmh := metal3api.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      specName + "-unmanaged",
				Namespace: namespace.Name,
			},
		}
		err := clusterProxy.GetClient().Create(ctx, &bmh)
		Expect(err).NotTo(HaveOccurred())
		toCleanup = append(toCleanup, &bmh)

		By("waiting for the BMH to be in unmanaged state")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateUnmanaged,
		}, e2eConfig.GetIntervals(specName, "wait-unmanaged")...)

	})

	It("should fail to register the BMH if the secret is missing", func() {
		By("creating a BMH")
		bmh := metal3api.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      specName + "-registration-error",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalHostSpec{
				BMC: metal3api.BMCDetails{
					Address:                        "ipmi://127.0.0.1:5678",
					CredentialsName:                "bmc-credentials",
					DisableCertificateVerification: bmc.DisableCertificateVerification,
				},
			},
		}
		err := clusterProxy.GetClient().Create(ctx, &bmh)
		Expect(err).NotTo(HaveOccurred())
		toCleanup = append(toCleanup, &bmh)

		By("trying to register the BMH")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateRegistering,
		}, e2eConfig.GetIntervals(specName, "wait-registering")...)

		By("waiting for registration error on the BMH")
		Eventually(func(g Gomega) {
			key := types.NamespacedName{Namespace: bmh.Namespace, Name: bmh.Name}
			g.Expect(clusterProxy.GetClient().Get(ctx, key, &bmh)).To(Succeed())
			g.Expect(bmh.Status.ErrorType).To(Equal(metal3api.RegistrationError))
		}, e2eConfig.GetIntervals(specName, "wait-registration-error")...).Should(Succeed())
	})

	It("should inspect a BMH using fast (out-of-band) inspection", func() {
		if bmc.AccessDetails.InspectInterface() == "" {
			Skip("BMC driver does not support out-of-band inspection")
		}

		bmhName := specName + "-fast"
		secretName := bmhName + "-bmc"

		By("Creating a secret with BMH credentials")
		bmcCredentialsData := map[string]string{
			"username": bmc.User,
			"password": bmc.Password,
		}
		secret := CreateSecret(ctx, clusterProxy.GetClient(), namespace.Name, secretName, bmcCredentialsData)
		toCleanup = append(toCleanup, secret)

		By("creating a BMH with inspectionMode fast")
		bmh := metal3api.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      bmhName,
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalHostSpec{
				BMC: metal3api.BMCDetails{
					Address:                        bmc.Address,
					CredentialsName:                secretName,
					DisableCertificateVerification: bmc.DisableCertificateVerification,
				},
				BootMode:       metal3api.BootMode(e2eConfig.GetVariable("BOOT_MODE")),
				InspectionMode: metal3api.InspectionModeFast,
			},
		}
		if bmc.AccessDetails.NeedsMAC() {
			bmh.Spec.BootMACAddress = bmc.BootMacAddress
		}
		err := clusterProxy.GetClient().Create(ctx, &bmh)
		Expect(err).NotTo(HaveOccurred())
		toCleanup = append(toCleanup, &bmh)

		By("waiting for the BMH to be in inspecting state")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateInspecting,
		}, e2eConfig.GetIntervals(specName, "wait-inspecting")...)

		By("waiting for the BMH to become available")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateAvailable,
		}, e2eConfig.GetIntervals(specName, "wait-available")...)

		By("checking the hardware details were populated")
		key := types.NamespacedName{Namespace: bmh.Namespace, Name: bmh.Name}
		Expect(clusterProxy.GetClient().Get(ctx, key, &bmh)).To(Succeed())

		Expect(bmh.Status.HardwareDetails).NotTo(BeNil())
		Expect(bmh.Status.HardwareDetails.RAMMebibytes).To(BeNumerically(">", 0))
		Expect(bmh.Status.HardwareDetails.CPU.Count).To(BeNumerically(">", 0))
		Expect(bmh.Status.HardwareDetails.NIC).NotTo(BeEmpty())

		By("checking that HardwareData resource was created")
		hwData := &metal3api.HardwareData{}
		Expect(clusterProxy.GetClient().Get(ctx, key, hwData)).To(Succeed())

		Expect(hwData.Spec.HardwareDetails).NotTo(BeNil())
		Expect(hwData.Spec.HardwareDetails.RAMMebibytes).To(BeNumerically(">", 0))
		Expect(hwData.Spec.HardwareDetails.CPU.Count).To(BeNumerically(">", 0))
		Expect(hwData.Spec.HardwareDetails.NIC).NotTo(BeEmpty())

		if e2eConfig.GetBoolVariable("DEPLOY_IRONIC") {
			By("checking that fast inspection did not populate a hostname or IP (no ramdisk was booted)")
			Expect(bmh.Status.HardwareDetails.Hostname).To(BeEmpty())
			Expect(bmh.Status.HardwareDetails.NIC[0].IP).To(BeEmpty())
			Expect(hwData.Spec.HardwareDetails.Hostname).To(BeEmpty())
			Expect(hwData.Spec.HardwareDetails.NIC[0].IP).To(BeEmpty())
		}

		By("deleting HardwareData resource to test re-inspection")
		oldInspectEnd := bmh.Status.OperationHistory.Inspect.End.Time
		Expect(clusterProxy.GetClient().Delete(ctx, hwData)).To(Succeed())

		By("starting a new inspection")
		AnnotateBmh(ctx, clusterProxy.GetClient(), bmh, metal3api.InspectAnnotationPrefix, new(""))

		By("waiting for the BMH to be in inspecting state")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateInspecting,
		}, e2eConfig.GetIntervals(specName, "wait-inspecting")...)

		By("waiting for the BMH to become available")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateAvailable,
		}, e2eConfig.GetIntervals(specName, "wait-available")...)

		By("checking that new inspection happened after old inspection")
		Expect(clusterProxy.GetClient().Get(ctx, key, &bmh)).To(Succeed())

		Expect(bmh.Status.OperationHistory.Inspect.Start.Time).To(BeTemporally(">=", oldInspectEnd),
			"New inspection must start after the old ended")
		Expect(bmh.Status.OperationHistory.Inspect.End.Time).To(BeTemporally(">=", bmh.Status.OperationHistory.Inspect.Start.Time),
			"Inspection end time must not be before start time")

		By("checking that HardwareData resource was created")
		Expect(clusterProxy.GetClient().Get(ctx, key, hwData)).To(Succeed())

		Expect(hwData.Spec.HardwareDetails).NotTo(BeNil())
		Expect(hwData.Spec.HardwareDetails.RAMMebibytes).To(BeNumerically(">", 0))
		Expect(hwData.Spec.HardwareDetails.CPU.Count).To(BeNumerically(">", 0))
		Expect(hwData.Spec.HardwareDetails.NIC).NotTo(BeEmpty())

		if e2eConfig.GetBoolVariable("DEPLOY_IRONIC") {
			By("checking that fast inspection did not populate a hostname or IP (no ramdisk was booted)")
			Expect(bmh.Status.HardwareDetails.Hostname).To(BeEmpty())
			Expect(bmh.Status.HardwareDetails.NIC[0].IP).To(BeEmpty())
			Expect(hwData.Spec.HardwareDetails.Hostname).To(BeEmpty())
			Expect(hwData.Spec.HardwareDetails.NIC[0].IP).To(BeEmpty())
		}
	})

	It("should inspect a newly created BMH", func() {
		By("Creating a secret with BMH credentials")

		bmcCredentialsData := map[string]string{
			"username": bmc.User,
			"password": bmc.Password,
		}
		secret := CreateSecret(ctx, clusterProxy.GetClient(), namespace.Name, "bmc-credentials", bmcCredentialsData)
		toCleanup = append(toCleanup, secret)

		By("creating a BMH")
		bmh := metal3api.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      specName + "-inspect",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalHostSpec{
				BMC: metal3api.BMCDetails{
					Address:                        bmc.Address,
					CredentialsName:                "bmc-credentials",
					DisableCertificateVerification: bmc.DisableCertificateVerification,
				},
				BootMode: metal3api.BootMode(e2eConfig.GetVariable("BOOT_MODE")),
			},
		}
		// BootMacAddress is optional for redfish-virtualmedia
		if bmc.AccessDetails.NeedsMAC() {
			bmh.Spec.BootMACAddress = bmc.BootMacAddress
		}
		err := clusterProxy.GetClient().Create(ctx, &bmh)
		Expect(err).NotTo(HaveOccurred())
		toCleanup = append(toCleanup, &bmh)

		By("waiting for the BMH to be in inspecting state")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateInspecting,
		}, e2eConfig.GetIntervals(specName, "wait-inspecting")...)

		// BMO powers the host off once it becomes available (spec.online is
		// false), which stops IPA. Check while IPA is still running.
		if e2eConfig.GetVariable("SSH_CHECK_PROVISIONED") == "true" {
			By("verifying IPA booted from the expected Ironic-managed boot source")
			VerifyIronicManagedBoot(ctx, e2eConfig, bmc.Address, bmc.IPAddress,
				e2eConfig.GetIntervals(specName, "wait-connect-ssh")...)
		} else {
			Logf("WARNING: Skipping boot source verification since SSH_CHECK_PROVISIONED != true")
		}

		By("waiting for the BMH to become available")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateAvailable,
		}, e2eConfig.GetIntervals(specName, "wait-available")...)

		if e2eConfig.GetBoolVariable("DEPLOY_IRONIC") {
			getMacList := func(ports []ironicPort.Port) []string {
				macs := make([]string, 0, len(ports))
				for _, port := range ports {
					macs = append(macs, port.Address)
				}
				return macs
			}
			ironicNodeName := IronicNodeName(bmh.Namespace, bmh.Name)

			By("Get ports in Ironic before detachment and check if they are not empty")
			portsBefore, errPortsBefore := getIronicNodePorts(ctx, e2eConfig, ironicNodeName)
			Expect(errPortsBefore).NotTo(HaveOccurred())
			Expect(portsBefore).To(Not(BeEmpty()))

			By("Adding the detached annotation")
			AnnotateBmh(ctx, clusterProxy.GetClient(), bmh, metal3api.DetachedAnnotation, forceTrue)

			By("Waiting for the BMH to be detached")
			WaitForBmhInOperationalStatus(ctx, WaitForBmhInOperationalStatusInput{
				Client: clusterProxy.GetClient(),
				Bmh:    bmh,
				State:  metal3api.OperationalStatusDetached,
				UndesiredStates: []metal3api.OperationalStatus{
					metal3api.OperationalStatusError,
				},
			}, e2eConfig.GetIntervals(specName, "wait-detached")...)

			By("Retrieving the latest BMH object")
			err = clusterProxy.GetClient().Get(ctx, types.NamespacedName{
				Name:      bmh.Name,
				Namespace: bmh.Namespace,
			}, &bmh)
			Expect(err).NotTo(HaveOccurred())

			By("Removing the detached annotation")
			AnnotateBmh(ctx, clusterProxy.GetClient(), bmh, metal3api.DetachedAnnotation, nil)

			By("Waiting for BMH to be reconciled")
			WaitForBmhReconciled(ctx, clusterProxy.GetClient(), bmh,
				e2eConfig.GetIntervals("default", "wait-deployment")...)

			By("Waiting for the BMH to be OK")
			WaitForBmhInOperationalStatus(ctx, WaitForBmhInOperationalStatusInput{
				Client: clusterProxy.GetClient(),
				Bmh:    bmh,
				State:  metal3api.OperationalStatusOK,
				UndesiredStates: []metal3api.OperationalStatus{
					metal3api.OperationalStatusError,
				},
			}, e2eConfig.GetIntervals(specName, "wait-deployment")...)

			By("Get ports in Ironic after re-attachment and check if they are the same")
			Eventually(func(g Gomega) {
				portsAfter, errPortsAfter := getIronicNodePorts(ctx, e2eConfig, ironicNodeName)
				g.Expect(errPortsAfter).NotTo(HaveOccurred())
				g.Expect(getMacList(portsAfter)).To(ConsistOf(getMacList(portsBefore)))
			}, e2eConfig.GetIntervals(specName, "wait-deployment")...).Should(Succeed())

		}
	})

	AfterEach(func() {
		CollectSerialLogs(bmc.Name, path.Join(artifactFolder, specName))
		DumpResources(ctx, e2eConfig, clusterProxy, path.Join(artifactFolder, specName))
		if !skipCleanup {
			Cleanup(ctx, clusterProxy, namespace, cancelWatches, e2eConfig, toCleanup)
		}
	})
})
