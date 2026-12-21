//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"path"

	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/nodes"
	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	metal3bmc "github.com/metal3-io/baremetal-operator/pkg/hardwareutils/bmc"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("Live-ISO", Label("required", "live-iso", "ironic"), func() {
	var (
		specName      = "live-iso-ops"
		namespace     *corev1.Namespace
		cancelWatches context.CancelFunc
		imageURL      string
		toCleanup     []client.Object
	)

	BeforeEach(func() {
		toCleanup = nil

		// Check what kind of BMC we are dealing with
		// It may be *possible* to boot a live-ISO over (i)PXE, but there are severe limitations.
		// Therefore we skip the test if it doesn't support ISO preprovisioning images.
		// See https://docs.openstack.org/ironic/latest/admin/ramdisk-boot.html
		accessDetails, err := metal3bmc.NewAccessDetails(bmc.Address, false)
		Expect(err).NotTo(HaveOccurred())
		if !accessDetails.SupportsISOPreprovisioningImage() {
			Skip("BMC does not support ISO images. It does not make sense to test live-ISO here. BMC address: " + bmc.Address)
		}

		imageURL = e2eConfig.GetVariable("ISO_IMAGE_URL")

		namespace, cancelWatches = framework.CreateNamespaceAndWatchEvents(ctx, framework.CreateNamespaceAndWatchEventsInput{
			Creator:             clusterProxy.GetClient(),
			ClientSet:           clusterProxy.GetClientSet(),
			Name:                specName,
			LogFolder:           artifactFolder,
			IgnoreAlreadyExists: true,
		})
	})

	It("should provision a BMH with live ISO and then deprovision it", func() {
		By("Creating a secret with BMH credentials")
		bmcCredentialsData := map[string]string{
			"username": bmc.User,
			"password": bmc.Password,
		}
		secret := CreateSecret(ctx, clusterProxy.GetClient(), namespace.Name, "bmc-credentials", bmcCredentialsData)
		toCleanup = append(toCleanup, secret)

		By("Creating a BMH with inspection disabled")
		bmh := metal3api.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{
				Name:      specName,
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalHostSpec{
				Online: true,
				BMC: metal3api.BMCDetails{
					Address:                        bmc.Address,
					CredentialsName:                "bmc-credentials",
					DisableCertificateVerification: bmc.DisableCertificateVerification,
				},
				Image: &metal3api.Image{
					URL:        imageURL,
					DiskFormat: ptr.To("live-iso"),
				},
				BootMode:              metal3api.BootMode(e2eConfig.GetVariable("BOOT_MODE")),
				BootMACAddress:        bmc.BootMacAddress,
				AutomatedCleaningMode: metal3api.CleaningModeDisabled,
				InspectionMode:        metal3api.InspectionModeDisabled,
			},
		}
		err := clusterProxy.GetClient().Create(ctx, &bmh)
		Expect(err).NotTo(HaveOccurred())
		toCleanup = append(toCleanup, &bmh)

		By("Waiting for the BMH to be in provisioning state")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateProvisioning,
		}, e2eConfig.GetIntervals(specName, "wait-provisioning")...)

		By("Waiting for the BMH to become provisioned")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateProvisioned,
		}, e2eConfig.GetIntervals(specName, "wait-provisioned")...)

		// The ssh check is not possible in all situations (e.g. fixture) so it can be skipped.
		// For live ISO boots, userdata is not delivered by Ironic, so we cannot inject a
		// static IP via userdata. Instead, the VM gets a predictable IP via dnsmasq DHCP
		// host reservation configured in the Ironic CR (spec.networking.dhcp.hosts).
		if e2eConfig.GetVariable("SSH_CHECK_PROVISIONED") == "true" {
			By("Verifying the node booted from live ISO image")
			PerformSSHBootCheck(e2eConfig, "memory", bmc.IPAddress)
		} else {
			Logf("WARNING: Skipping SSH check since SSH_CHECK_PROVISIONED != true")
		}

		// Detaching deletes the node from Ironic. Re-attaching registers it
		// again and adopts it, which needs the live-ISO instance info
		// restored (https://github.com/metal3-io/baremetal-operator/issues/3903).
		By("Adding the detached annotation")
		AnnotateBmh(ctx, clusterProxy.GetClient(), bmh, metal3api.DetachedAnnotation, ptr.To("true"))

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
		Expect(clusterProxy.GetClient().Get(ctx, client.ObjectKeyFromObject(&bmh), &bmh)).To(Succeed())

		By("Removing the detached annotation")
		AnnotateBmh(ctx, clusterProxy.GetClient(), bmh, metal3api.DetachedAnnotation, nil)

		// The operational status turns OK as soon as the annotation is gone,
		// before the node is registered again, so wait for Ironic to finish
		// adopting the node instead.
		if e2eConfig.GetBoolVariable("DEPLOY_IRONIC") {
			By("Waiting for Ironic to adopt the re-registered node")
			WaitForIronicNodeProvisionState(ctx, WaitForIronicNodeProvisionStateInput{
				Client:   CreateIronicClient(e2eConfig),
				NodeName: IronicNodeName(bmh.Namespace, bmh.Name),
				States:   []nodes.ProvisionState{nodes.Active},
			}, e2eConfig.GetIntervals(specName, "wait-provisioned")...)
		}

		By("Checking that the BMH is still provisioned and OK")
		WaitForBmhInOperationalStatus(ctx, WaitForBmhInOperationalStatusInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.OperationalStatusOK,
			UndesiredStates: []metal3api.OperationalStatus{
				metal3api.OperationalStatusError,
			},
		}, e2eConfig.GetIntervals(specName, "wait-provisioned")...)
		Expect(clusterProxy.GetClient().Get(ctx, client.ObjectKeyFromObject(&bmh), &bmh)).To(Succeed())
		Expect(bmh.Status.Provisioning.State).To(Equal(metal3api.StateProvisioned))

		By("Triggering the deprovisioning of the BMH")
		helper, err := patch.NewHelper(&bmh, clusterProxy.GetClient())
		Expect(err).NotTo(HaveOccurred())
		bmh.Spec.Image = nil
		Expect(helper.Patch(ctx, &bmh)).To(Succeed())

		By("Waiting for the BMH to be in deprovisioning state")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateDeprovisioning,
		}, e2eConfig.GetIntervals(specName, "wait-deprovisioning")...)

		By("Waiting for the BMH to become available again")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(),
			Bmh:    bmh,
			State:  metal3api.StateAvailable,
		}, e2eConfig.GetIntervals(specName, "wait-available")...)

	})

	AfterEach(func() {
		CollectSerialLogs(bmc.Name, path.Join(artifactFolder, specName))
		DumpResources(ctx, e2eConfig, clusterProxy, path.Join(artifactFolder, specName))
		if !skipCleanup {
			Cleanup(ctx, clusterProxy, namespace, cancelWatches, e2eConfig, toCleanup)
		}
	})
})
