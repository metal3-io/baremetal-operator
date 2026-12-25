//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/url"
	"path"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("OCI image provisioning", Label("required", "provision", "oci", "ironic"), func() {
	const specName = "oci-provisioning"
	var (
		namespace     *corev1.Namespace
		cancelWatches context.CancelFunc
		toCleanup     []client.Object
		bmh           *metal3api.BareMetalHost
	)

	BeforeEach(func() {
		namespace = nil
		toCleanup = nil
		if !e2eConfig.GetBoolVariable("DEPLOY_IRONIC") {
			Skip("OCI image provisioning requires a real Ironic deployment")
		}

		namespace, cancelWatches = framework.CreateNamespaceAndWatchEvents(ctx, framework.CreateNamespaceAndWatchEventsInput{
			Creator:             clusterProxy.GetClient(),
			ClientSet:           clusterProxy.GetClientSet(),
			Name:                specName,
			LogFolder:           artifactFolder,
			IgnoreAlreadyExists: true,
		})

		bmcSecret := CreateSecret(ctx, clusterProxy.GetClient(), namespace.Name, "bmc-credentials", map[string]string{
			"username": bmc.User,
			"password": bmc.Password,
		})
		toCleanup = append(toCleanup, bmcSecret)

		bmh = &metal3api.BareMetalHost{
			ObjectMeta: metav1.ObjectMeta{Name: specName, Namespace: namespace.Name},
			Spec: metal3api.BareMetalHostSpec{
				Online: true,
				BMC: metal3api.BMCDetails{
					Address:                        bmc.Address,
					CredentialsName:                bmcSecret.Name,
					DisableCertificateVerification: bmc.DisableCertificateVerification,
				},
				BootMode:              metal3api.BootMode(e2eConfig.GetVariable("BOOT_MODE")),
				BootMACAddress:        bmc.BootMacAddress,
				AutomatedCleaningMode: metal3api.CleaningModeDisabled,
				InspectionMode:        metal3api.InspectionModeDisabled,
			},
		}
		Expect(clusterProxy.GetClient().Create(ctx, bmh)).To(Succeed())
		toCleanup = append(toCleanup, bmh)

		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(), Bmh: *bmh, State: metal3api.StateAvailable,
		}, e2eConfig.GetIntervals(specName, "wait-available")...)
	})

	DescribeTable("provisions a disk image from a local registry", func(imageVariable string, authenticated bool) {
		imageURL := e2eConfig.GetVariable(imageVariable)
		if authenticated {
			parsedURL, err := url.Parse(imageURL)
			Expect(err).NotTo(HaveOccurred())
			registryUser := e2eConfig.GetVariable("OCI_REGISTRY_USER")
			registryPassword := e2eConfig.GetVariable("OCI_REGISTRY_PASSWORD")
			auth := base64.StdEncoding.EncodeToString([]byte(registryUser + ":" + registryPassword))
			dockerConfig, err := json.Marshal(map[string]interface{}{
				"auths": map[string]interface{}{parsedURL.Host: map[string]string{"auth": auth}},
			})
			Expect(err).NotTo(HaveOccurred())
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "oci-credentials", Namespace: namespace.Name},
				Type:       corev1.SecretTypeDockerConfigJson,
				Data:       map[string][]byte{corev1.DockerConfigJsonKey: dockerConfig},
			}
			Expect(clusterProxy.GetClient().Create(ctx, secret)).To(Succeed())
			toCleanup = append(toCleanup, secret)
		}

		var userDataSecret *corev1.SecretReference
		if e2eConfig.GetBoolVariable("SSH_CHECK_PROVISIONED") {
			secret := createSSHSetupUserdata(ctx, clusterProxy.GetClient(), namespace.Name, "user-data",
				e2eConfig.GetVariable("SSH_PUB_KEY"), bmc.IPAddress)
			toCleanup = append(toCleanup, secret)
			userDataSecret = &corev1.SecretReference{Name: secret.Name, Namespace: namespace.Name}
		}

		By("setting the OCI image on the BMH")
		helper, err := patch.NewHelper(bmh, clusterProxy.GetClient())
		Expect(err).NotTo(HaveOccurred())
		bmh.Spec.Image = &metal3api.Image{URL: imageURL}
		bmh.Spec.RootDeviceHints = &bmc.RootDeviceHints
		bmh.Spec.UserData = userDataSecret
		if authenticated {
			secretName := "oci-credentials"
			bmh.Spec.Image.OCIAuthSecretName = &secretName
		}
		Expect(helper.Patch(ctx, bmh)).To(Succeed())

		By("waiting for the OCI artifact to be provisioned")
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(), Bmh: *bmh, State: metal3api.StateProvisioned,
		}, e2eConfig.GetIntervals(specName, "wait-provisioned")...)
		if e2eConfig.GetBoolVariable("SSH_CHECK_PROVISIONED") {
			PerformSSHBootCheck(e2eConfig, "disk", bmc.IPAddress)
		}

		By("deprovisioning the BMH")
		Expect(clusterProxy.GetClient().Get(ctx, types.NamespacedName{
			Name: bmh.Name, Namespace: bmh.Namespace,
		}, bmh)).To(Succeed())
		helper, err = patch.NewHelper(bmh, clusterProxy.GetClient())
		Expect(err).NotTo(HaveOccurred())
		bmh.Spec.Image = nil
		Expect(helper.Patch(ctx, bmh)).To(Succeed())
		WaitForBmhInProvisioningState(ctx, WaitForBmhInProvisioningStateInput{
			Client: clusterProxy.GetClient(), Bmh: *bmh, State: metal3api.StateAvailable,
		}, e2eConfig.GetIntervals(specName, "wait-available")...)
	},
		Entry("with a public tag", "OCI_PUBLIC_IMAGE_URL", false),
		Entry("with an authenticated manifest digest", "OCI_PRIVATE_IMAGE_URL", true),
	)

	AfterEach(func() {
		if namespace == nil {
			return
		}
		CollectSerialLogs(bmc.Name, path.Join(artifactFolder, specName))
		DumpResources(ctx, e2eConfig, clusterProxy, path.Join(artifactFolder, specName))
		if !skipCleanup {
			Cleanup(ctx, clusterProxy, namespace, cancelWatches, e2eConfig, toCleanup)
		}
	})
})
