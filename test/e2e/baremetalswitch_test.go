//go:build e2e
// +build e2e

package e2e

import (
	"context"
	"fmt"
	"path"
	"strings"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/cluster-api/test/framework"
	"sigs.k8s.io/cluster-api/util"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	configSecretName       = "metal3-switch-configs"
	credentialSecretName   = "metal3-switch-credentials"
	switchSecretsNamespace = "baremetal-operator-system"
	credentialPath         = "/etc/ironic/switch-credentials"
	switchConfigKey        = "switch-configs.conf"
	switchConfigHeader     = "# This file is managed by the Baremetal Operator\n\n"
)

// createCredentialSecret creates a Kubernetes secret for switch credentials.
// The secret does not need pre-labeling because the controller uses
// SecretManager.AcquireSecret which finds unlabeled secrets via the API
// reader and labels them automatically for the filtered cache.
func createCredentialSecret(ctx context.Context, c client.Client, namespace, name string, data map[string]string) {
	secret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		StringData: data,
	}
	Expect(c.Create(ctx, &secret)).NotTo(HaveOccurred(), fmt.Sprintf("Failed to create secret '%s/%s'", namespace, name))
}

// createEmptySecret creates an empty secret for the controller to update.
// The secret does not need pre-labeling because the controller uses
// SecretManager.ObtainSecret which finds unlabeled secrets via the API
// reader and labels them automatically for the filtered cache.
func createEmptySecret(ctx context.Context, c client.Client, namespace, name string) {
	secret := corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
		Data: map[string][]byte{},
	}
	err := c.Create(ctx, &secret)
	if err != nil {
		Expect(k8serrors.IsAlreadyExists(err)).To(BeTrue(), fmt.Sprintf("Failed to create empty secret '%s/%s': %v", namespace, name, err))
	}
}

// getSwitchConfig retrieves the switch config from the config secret.
func getSwitchConfig(ctx context.Context, c client.Client, namespace string) string {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: namespace, Name: configSecretName}
	Expect(c.Get(ctx, key, secret)).To(Succeed())
	return string(secret.Data[switchConfigKey])
}

// getCredentialSecret retrieves the credential secret data.
func getCredentialSecret(ctx context.Context, c client.Client, namespace string) map[string][]byte {
	secret := &corev1.Secret{}
	key := types.NamespacedName{Namespace: namespace, Name: credentialSecretName}
	Expect(c.Get(ctx, key, secret)).To(Succeed())
	return secret.Data
}

var _ = Describe("baremetalswitch", Serial, Label("required", "baremetalswitch"), func() {
	var (
		specName                         = "baremetalswitch"
		namespace                        *corev1.Namespace
		cancelWatches                    context.CancelFunc
		additionalNamespace              *corev1.Namespace
		cancelAdditionalNamespaceWatches context.CancelFunc
		mainNamespaceCleanup             []client.Object
		additionalNamespaceCleanup       []client.Object
	)

	BeforeEach(func() {
		additionalNamespace = nil
		cancelAdditionalNamespaceWatches = nil
		mainNamespaceCleanup = nil
		additionalNamespaceCleanup = nil

		namespace, cancelWatches = framework.CreateNamespaceAndWatchEvents(ctx, framework.CreateNamespaceAndWatchEventsInput{
			Creator:             clusterProxy.GetClient(),
			ClientSet:           clusterProxy.GetClientSet(),
			Name:                specName,
			LogFolder:           artifactFolder,
			IgnoreAlreadyExists: true,
		})

		By("creating empty output secrets in the BMO/Ironic namespace")
		createEmptySecret(ctx, clusterProxy.GetClient(), switchSecretsNamespace, configSecretName)
		createEmptySecret(ctx, clusterProxy.GetClient(), switchSecretsNamespace, credentialSecretName)
	})

	It("should reject duplicate switch names and MAC addresses across namespaces", func() {
		c := clusterProxy.GetClient()
		if e2eConfig.GetBoolVariable("NAMESPACE_SCOPED") {
			additionalNamespace = &corev1.Namespace{}
			Expect(c.Get(ctx, types.NamespacedName{Name: "networking"}, additionalNamespace)).To(Succeed())
		} else {
			additionalNamespace, cancelAdditionalNamespaceWatches = framework.CreateNamespaceAndWatchEvents(ctx, framework.CreateNamespaceAndWatchEventsInput{
				Creator:   c,
				ClientSet: clusterProxy.GetClientSet(),
				Name:      fmt.Sprintf("%s-zduplicate-%s", namespace.Name, util.RandomString(6)),
				LogFolder: artifactFolder,
			})
		}

		suffix := util.RandomString(6)
		canonicalName := "switch-canonical-" + suffix
		macDuplicateName := "switch-mac-duplicate-" + suffix
		uniqueName := "switch-unique-" + suffix
		canonicalMAC := "02:ab:cd:ef:00:01"
		uniqueMAC := "02:ab:cd:ef:00:02"
		credentialObject := func(ns, name string) *corev1.Secret {
			return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
		}
		canonicalCredentials := canonicalName + "-creds"
		macDuplicateCredentials := macDuplicateName + "-creds"
		nameDuplicateCredentials := "name-duplicate-" + suffix + "-creds"
		uniqueCredentials := uniqueName + "-creds"

		By("creating the canonical switch in the first namespace")
		createCredentialSecret(ctx, c, namespace.Name, canonicalCredentials, map[string]string{
			"username":       "admin",
			"ssh-privatekey": "canonical-private-key",
		})
		canonical := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{Name: canonicalName, Namespace: namespace.Name},
			Spec: metal3api.BareMetalSwitchSpec{
				Address: "192.168.1.1", MACAddress: canonicalMAC, DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{Name: canonicalCredentials},
			},
		}
		mainNamespaceCleanup = append(mainNamespaceCleanup, canonical, credentialObject(namespace.Name, canonicalCredentials))
		Expect(c.Create(ctx, canonical)).To(Succeed())
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:" + canonicalName + "]"))
			sw := &metal3api.BareMetalSwitch{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(canonical), sw)).To(Succeed())
			condition := meta.FindStatusCondition(sw.Status.Conditions, string(metal3api.SwitchConditionValid))
			g.Expect(condition).NotTo(BeNil())
			g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating another switch with the same MAC in a different case")
		createCredentialSecret(ctx, c, additionalNamespace.Name, macDuplicateCredentials, map[string]string{
			"username":       "admin",
			"ssh-privatekey": "duplicate-private-key",
		})
		macDuplicate := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{Name: macDuplicateName, Namespace: additionalNamespace.Name},
			Spec: metal3api.BareMetalSwitchSpec{
				Address: "192.168.1.2", MACAddress: "02:AB:CD:EF:00:01", DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{Name: macDuplicateCredentials},
			},
		}
		additionalNamespaceCleanup = append(additionalNamespaceCleanup, macDuplicate, credentialObject(additionalNamespace.Name, macDuplicateCredentials))
		Expect(c.Create(ctx, macDuplicate)).To(Succeed())

		By("creating a same-name duplicate with a different MAC")
		createCredentialSecret(ctx, c, additionalNamespace.Name, nameDuplicateCredentials, map[string]string{
			"username": "duplicate",
			"password": "duplicate-password",
		})
		nameDuplicate := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{Name: canonicalName, Namespace: additionalNamespace.Name},
			Spec: metal3api.BareMetalSwitchSpec{
				Address: "192.168.1.3", MACAddress: "02:ab:cd:ef:00:03", DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{Name: nameDuplicateCredentials},
			},
		}
		additionalNamespaceCleanup = append(additionalNamespaceCleanup, nameDuplicate, credentialObject(additionalNamespace.Name, nameDuplicateCredentials))
		Expect(c.Create(ctx, nameDuplicate)).To(Succeed())

		By("creating an unrelated switch that must remain in both output secrets")
		createCredentialSecret(ctx, c, namespace.Name, uniqueCredentials, map[string]string{
			"username":       "unique",
			"ssh-privatekey": "unique-private-key",
		})
		unique := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{Name: uniqueName, Namespace: namespace.Name},
			Spec: metal3api.BareMetalSwitchSpec{
				Address: "192.168.1.4", MACAddress: uniqueMAC, DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{Name: uniqueCredentials},
			},
		}
		mainNamespaceCleanup = append(mainNamespaceCleanup, unique, credentialObject(namespace.Name, uniqueCredentials))
		Expect(c.Create(ctx, unique)).To(Succeed())

		By("verifying only the duplicate switches have invalid status and are omitted")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(strings.Count(config, "[switch:"+canonicalName+"]")).To(Equal(1))
			g.Expect(config).To(ContainSubstring("[switch:" + uniqueName + "]"))
			g.Expect(config).NotTo(ContainSubstring("[switch:" + macDuplicateName + "]"))
			canonicalSection := ""
			if sections := strings.SplitN(config, "[switch:"+canonicalName+"]\n", 2); len(sections) == 2 {
				canonicalSection = strings.SplitN(sections[1], "\n\n", 2)[0]
			}
			g.Expect(canonicalSection).To(ContainSubstring("address=192.168.1.1"))
			g.Expect(canonicalSection).NotTo(ContainSubstring("192.168.1.3"))
			g.Expect(config).To(ContainSubstring("key_file=" + path.Join(credentialPath, strings.ReplaceAll(canonicalMAC, ":", "-")+".key")))

			credentials := getCredentialSecret(ctx, c, switchSecretsNamespace)
			g.Expect(credentials).To(HaveKeyWithValue("02-ab-cd-ef-00-01.key", []byte("canonical-private-key")))
			g.Expect(credentials).To(HaveKeyWithValue("02-ab-cd-ef-00-02.key", []byte("unique-private-key")))
			g.Expect(credentials).NotTo(HaveKey("02-AB-CD-EF-00-01.key"))

			for _, expected := range []struct {
				sw     *metal3api.BareMetalSwitch
				status metav1.ConditionStatus
				reason string
			}{
				{sw: canonical, status: metav1.ConditionTrue, reason: "Reconciled"},
				{sw: unique, status: metav1.ConditionTrue, reason: "Reconciled"},
				{sw: macDuplicate, status: metav1.ConditionFalse, reason: "Duplicate"},
				{sw: nameDuplicate, status: metav1.ConditionFalse, reason: "Duplicate"},
			} {
				updated := &metal3api.BareMetalSwitch{}
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(expected.sw), updated)).To(Succeed())
				condition := meta.FindStatusCondition(updated.Status.Conditions, string(metal3api.SwitchConditionValid))
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(expected.status))
				g.Expect(condition.Reason).To(Equal(expected.reason))
			}
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("deleting the canonical switch and admitting the former duplicates")
		Expect(c.Delete(ctx, canonical)).To(Succeed())
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:" + macDuplicateName + "]"))
			g.Expect(config).To(ContainSubstring("[switch:" + canonicalName + "]"))
			g.Expect(config).To(ContainSubstring("address=192.168.1.2"))
			g.Expect(config).To(ContainSubstring("address=192.168.1.3"))
			g.Expect(config).NotTo(ContainSubstring("address=192.168.1.1"))

			credentials := getCredentialSecret(ctx, c, switchSecretsNamespace)
			g.Expect(credentials).To(HaveKeyWithValue("02-AB-CD-EF-00-01.key", []byte("duplicate-private-key")))
			g.Expect(credentials).To(HaveKeyWithValue("02-ab-cd-ef-00-02.key", []byte("unique-private-key")))

			for _, sw := range []*metal3api.BareMetalSwitch{macDuplicate, nameDuplicate} {
				updated := &metal3api.BareMetalSwitch{}
				g.Expect(c.Get(ctx, client.ObjectKeyFromObject(sw), updated)).To(Succeed())
				condition := meta.FindStatusCondition(updated.Status.Conditions, string(metal3api.SwitchConditionValid))
				g.Expect(condition).NotTo(BeNil())
				g.Expect(condition.Status).To(Equal(metav1.ConditionTrue))
				g.Expect(condition.Reason).To(Equal("Reconciled"))
			}
		}, e2eConfig.GetIntervals(specName, "wait-duplicate-promoted")...).Should(Succeed())
	})

	It("should manage switch config from BareMetalSwitch resources", func() {
		c := clusterProxy.GetClient()

		By("creating a credential secret for switch-1")
		createCredentialSecret(ctx, c, namespace.Name, "switch1-creds", map[string]string{
			"username": "admin",
			"password": "secret123",
		})

		By("creating the first BareMetalSwitch resource")
		switch1 := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "switch-1",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.1",
				MACAddress: "00:00:5e:00:53:01",
				DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{
					Name: "switch1-creds",
				},
			},
		}
		Expect(c.Create(ctx, switch1)).To(Succeed())

		By("verifying the config secret contains the first switch")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:switch-1]"))
			g.Expect(config).To(ContainSubstring("address=192.168.1.1"))
			g.Expect(config).To(ContainSubstring("mac_address=00:00:5e:00:53:01"))
			g.Expect(config).To(ContainSubstring("driver_type=generic-switch"))
			g.Expect(config).To(ContainSubstring("device_type=netmiko_cisco_ios"))
			g.Expect(config).To(ContainSubstring("username=admin"))
			g.Expect(config).To(ContainSubstring("password=secret123"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("verifying the Reconciled condition is True on the first switch")
		Eventually(func(g Gomega) {
			sw := &metal3api.BareMetalSwitch{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(switch1), sw)).To(Succeed())
			g.Expect(sw.Status.Conditions).To(ContainCondition(string(metal3api.SwitchConditionValid), metav1.ConditionTrue))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a credential secret for switch-2")
		createCredentialSecret(ctx, c, namespace.Name, "switch2-creds", map[string]string{
			"username": "root",
			"password": "p@ssw0rd",
		})

		By("creating a second BareMetalSwitch resource")
		switch2 := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "switch-2",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.2",
				MACAddress: "00:00:5e:00:53:02",
				DeviceType: "netmiko_dell_os10",
				Credentials: &corev1.SecretReference{
					Name: "switch2-creds",
				},
			},
		}
		Expect(c.Create(ctx, switch2)).To(Succeed())

		By("verifying the config secret contains both switches sorted by name")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:switch-1]"))
			g.Expect(config).To(ContainSubstring("[switch:switch-2]"))
			// Verify sorted order: switch-1 comes before switch-2
			idx1 := strings.Index(config, "[switch:switch-1]")
			idx2 := strings.Index(config, "[switch:switch-2]")
			g.Expect(idx1).To(BeNumerically("<", idx2))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("deleting the first switch")
		Expect(c.Delete(ctx, switch1)).To(Succeed())

		By("verifying the config secret contains only the second switch")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).NotTo(ContainSubstring("[switch:switch-1]"))
			g.Expect(config).To(ContainSubstring("[switch:switch-2]"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("deleting the second switch")
		Expect(c.Delete(ctx, switch2)).To(Succeed())

		By("verifying the config secret contains only the header")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(Equal(switchConfigHeader))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a password-auth switch with credentials")
		createCredentialSecret(ctx, c, namespace.Name, "pw-switch-creds", map[string]string{
			"username": "admin",
			"password": "secret123",
		})
		pwSwitch := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pw-switch",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.1",
				MACAddress: "aa:bb:cc:dd:ee:01",
				DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{
					Name: "pw-switch-creds",
				},
			},
		}
		Expect(c.Create(ctx, pwSwitch)).To(Succeed())

		By("verifying password-auth config contains password field")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:pw-switch]"))
			g.Expect(config).To(ContainSubstring("password=secret123"))
			g.Expect(config).NotTo(ContainSubstring("key_file="))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a publickey-auth switch with SSH key credential")
		createCredentialSecret(ctx, c, namespace.Name, "pk-switch-creds", map[string]string{
			"username":       "sshuser",
			"ssh-privatekey": "-----BEGIN RSA PRIVATE KEY-----\ntest-key-data\n-----END RSA PRIVATE KEY-----\n",
		})
		pkSwitch := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "pk-switch",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.2",
				MACAddress: "aa:bb:cc:dd:ee:02",
				DeviceType: "netmiko_dell_os10",
				Credentials: &corev1.SecretReference{
					Name: "pk-switch-creds",
				},
			},
		}
		Expect(c.Create(ctx, pkSwitch)).To(Succeed())

		By("verifying publickey-auth config contains key_file field")
		expectedKeyFile := credentialPath + "/aa-bb-cc-dd-ee-02.key"
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:pk-switch]"))
			g.Expect(config).To(ContainSubstring("key_file=" + expectedKeyFile))
			g.Expect(config).To(ContainSubstring("username=sshuser"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("verifying the credentials secret contains the SSH key file")
		Eventually(func(g Gomega) {
			credData := getCredentialSecret(ctx, c, switchSecretsNamespace)
			g.Expect(credData).To(HaveKey("aa-bb-cc-dd-ee-02.key"))
			g.Expect(string(credData["aa-bb-cc-dd-ee-02.key"])).To(ContainSubstring("BEGIN RSA PRIVATE KEY"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("cleaning up credential type test switches")
		Expect(c.Delete(ctx, pwSwitch)).To(Succeed())
		Expect(c.Delete(ctx, pkSwitch)).To(Succeed())

		By("verifying config is empty after credential type test cleanup")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(Equal(switchConfigHeader))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a password-auth switch with initial credentials for rotation test")
		createCredentialSecret(ctx, c, namespace.Name, "rotating-creds", map[string]string{
			"username": "admin",
			"password": "old-password",
		})
		rotatingSwitch := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "rotating-switch",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.1",
				MACAddress: "00:00:5e:00:53:01",
				DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{
					Name: "rotating-creds",
				},
			},
		}
		Expect(c.Create(ctx, rotatingSwitch)).To(Succeed())

		By("verifying config has the original password")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("password=old-password"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("updating the credential secret with a new password")
		credSecret := &corev1.Secret{}
		credKey := types.NamespacedName{Namespace: namespace.Name, Name: "rotating-creds"}
		Expect(c.Get(ctx, credKey, credSecret)).To(Succeed())
		credSecret.Data["password"] = []byte("new-password")
		Expect(c.Update(ctx, credSecret)).To(Succeed())

		By("verifying config is updated with the new password")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("password=new-password"))
			g.Expect(config).NotTo(ContainSubstring("password=old-password"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("cleaning up rotation test switch")
		Expect(c.Delete(ctx, rotatingSwitch)).To(Succeed())
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(Equal(switchConfigHeader))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a BareMetalSwitch referencing a non-existent credential secret")
		missingCredsSwitch := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "missing-creds-switch",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.1",
				MACAddress: "00:00:5e:00:53:01",
				DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{
					Name: "nonexistent-creds",
				},
			},
		}
		Expect(c.Create(ctx, missingCredsSwitch)).To(Succeed())

		By("verifying the config secret contains only the header (bad switch is skipped)")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(Equal(switchConfigHeader))
			g.Expect(config).NotTo(ContainSubstring("[switch:missing-creds-switch]"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("verifying the Reconciled condition is False with CredentialError")
		Eventually(func(g Gomega) {
			sw := &metal3api.BareMetalSwitch{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(missingCredsSwitch), sw)).To(Succeed())
			g.Expect(sw.Status.Conditions).To(ContainCondition(string(metal3api.SwitchConditionValid), metav1.ConditionFalse))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating the missing credential secret")
		createCredentialSecret(ctx, c, namespace.Name, "nonexistent-creds", map[string]string{
			"username": "admin",
			"password": "secret123",
		})

		By("verifying the config secret is now populated")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:missing-creds-switch]"))
			g.Expect(config).To(ContainSubstring("password=secret123"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("verifying the Reconciled condition flips to True after secret is created")
		Eventually(func(g Gomega) {
			sw := &metal3api.BareMetalSwitch{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(missingCredsSwitch), sw)).To(Succeed())
			g.Expect(sw.Status.Conditions).To(ContainCondition(string(metal3api.SwitchConditionValid), metav1.ConditionTrue))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("cleaning up missing creds test switch")
		Expect(c.Delete(ctx, missingCredsSwitch)).To(Succeed())
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(Equal(switchConfigHeader))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a credential secret with missing password and ssh-privatekey keys")
		createCredentialSecret(ctx, c, namespace.Name, "bad-creds", map[string]string{
			"username": "admin",
		})
		badCredsSwitch := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "bad-creds-switch",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.1",
				MACAddress: "00:00:5e:00:53:01",
				DeviceType: "netmiko_cisco_ios",
				Credentials: &corev1.SecretReference{
					Name: "bad-creds",
				},
			},
		}
		Expect(c.Create(ctx, badCredsSwitch)).To(Succeed())

		By("verifying the Reconciled condition is False with CredentialError for misconfigured secret")
		Eventually(func(g Gomega) {
			sw := &metal3api.BareMetalSwitch{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(badCredsSwitch), sw)).To(Succeed())
			g.Expect(sw.Status.Conditions).To(ContainCondition(string(metal3api.SwitchConditionValid), metav1.ConditionFalse))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("fixing the misconfigured credential secret by adding the password key")
		badSecret := &corev1.Secret{}
		badSecretKey := types.NamespacedName{Namespace: namespace.Name, Name: "bad-creds"}
		Expect(c.Get(ctx, badSecretKey, badSecret)).To(Succeed())
		badSecret.Data["password"] = []byte("fixed-password")
		Expect(c.Update(ctx, badSecret)).To(Succeed())

		By("verifying the Owns() watch triggers reconciliation and config is populated")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:bad-creds-switch]"))
			g.Expect(config).To(ContainSubstring("password=fixed-password"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("verifying the Reconciled condition flips to True after secret is fixed")
		Eventually(func(g Gomega) {
			sw := &metal3api.BareMetalSwitch{}
			g.Expect(c.Get(ctx, client.ObjectKeyFromObject(badCredsSwitch), sw)).To(Succeed())
			g.Expect(sw.Status.Conditions).To(ContainCondition(string(metal3api.SwitchConditionValid), metav1.ConditionTrue))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("cleaning up misconfigured creds test switch")
		Expect(c.Delete(ctx, badCredsSwitch)).To(Succeed())
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(Equal(switchConfigHeader))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating credential secrets for three switches")
		for _, name := range []string{"a-creds", "b-creds", "c-creds"} {
			createCredentialSecret(ctx, c, namespace.Name, name, map[string]string{
				"username": "admin",
				"password": "pass-" + name,
			})
		}

		By("creating three BareMetalSwitch resources")
		switches := make([]*metal3api.BareMetalSwitch, 3)
		for i, name := range []string{"switch-a", "switch-b", "switch-c"} {
			switches[i] = &metal3api.BareMetalSwitch{
				ObjectMeta: metav1.ObjectMeta{
					Name:      name,
					Namespace: namespace.Name,
				},
				Spec: metal3api.BareMetalSwitchSpec{
					Address:    fmt.Sprintf("192.168.1.%d", i+1),
					MACAddress: fmt.Sprintf("00:00:5e:00:53:%02d", i+1),
					DeviceType: "netmiko_cisco_ios",
					Credentials: &corev1.SecretReference{
						Name: fmt.Sprintf("%c-creds", 'a'+rune(i)),
					},
				},
			}
			Expect(c.Create(ctx, switches[i])).To(Succeed())
		}

		By("verifying all three switches appear in config sorted by name")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:switch-a]"))
			g.Expect(config).To(ContainSubstring("[switch:switch-b]"))
			g.Expect(config).To(ContainSubstring("[switch:switch-c]"))
			// Verify sorted order
			idxA := strings.Index(config, "[switch:switch-a]")
			idxB := strings.Index(config, "[switch:switch-b]")
			idxC := strings.Index(config, "[switch:switch-c]")
			g.Expect(idxA).To(BeNumerically("<", idxB))
			g.Expect(idxB).To(BeNumerically("<", idxC))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("deleting switch-b")
		Expect(c.Delete(ctx, switches[1])).To(Succeed())

		By("verifying config has only switch-a and switch-c")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:switch-a]"))
			g.Expect(config).NotTo(ContainSubstring("[switch:switch-b]"))
			g.Expect(config).To(ContainSubstring("[switch:switch-c]"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("deleting switch-a and switch-c")
		Expect(c.Delete(ctx, switches[0])).To(Succeed())
		Expect(c.Delete(ctx, switches[2])).To(Succeed())

		By("verifying config has only the header comment")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(Equal(switchConfigHeader))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())
	})

	It("should handle optional switch fields", func() {
		c := clusterProxy.GetClient()

		By("creating a credential secret for optional fields test")
		createCredentialSecret(ctx, c, namespace.Name, "optional-creds", map[string]string{
			"username": "admin",
			"password": "secret123",
		})

		By("creating a switch with port set")
		switchWithPort := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "switch-with-port",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.1",
				MACAddress: "00:00:5e:00:53:01",
				DeviceType: "netmiko_cisco_ios",
				Port:       ptr.To(int32(8443)),
				Credentials: &corev1.SecretReference{
					Name: "optional-creds",
				},
			},
		}
		Expect(c.Create(ctx, switchWithPort)).To(Succeed())

		By("verifying config contains port=8443")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:switch-with-port]"))
			g.Expect(config).To(ContainSubstring("port=8443"))
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a switch without port set")
		switchNoPort := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "switch-no-port",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.2",
				MACAddress: "00:00:5e:00:53:02",
				DeviceType: "netmiko_dell_os10",
				Credentials: &corev1.SecretReference{
					Name: "optional-creds",
				},
			},
		}
		Expect(c.Create(ctx, switchNoPort)).To(Succeed())

		By("verifying the no-port switch config does NOT contain port=")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:switch-no-port]"))
			// Extract the switch-no-port section and verify it doesn't contain port=
			sections := strings.Split(config, "[switch:")
			for _, section := range sections {
				if strings.HasPrefix(section, "switch-no-port]") {
					g.Expect(section).NotTo(ContainSubstring("port="))
				}
			}
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a switch with disableCertificateVerification set")
		switchInsecure := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "switch-insecure",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:                        "192.168.1.3",
				MACAddress:                     "00:00:5e:00:53:03",
				DeviceType:                     "netmiko_cisco_ios",
				DisableCertificateVerification: true,
				Credentials: &corev1.SecretReference{
					Name: "optional-creds",
				},
			},
		}
		Expect(c.Create(ctx, switchInsecure)).To(Succeed())

		By("verifying config contains insecure=true for the insecure switch")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:switch-insecure]"))
			// Extract the switch-insecure section and verify it contains insecure=true
			sections := strings.Split(config, "[switch:")
			for _, section := range sections {
				if strings.HasPrefix(section, "switch-insecure]") {
					g.Expect(section).To(ContainSubstring("insecure=true"))
				}
			}
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())

		By("creating a switch with persist set")
		switchPersist := &metal3api.BareMetalSwitch{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "switch-persist",
				Namespace: namespace.Name,
			},
			Spec: metal3api.BareMetalSwitchSpec{
				Address:    "192.168.1.4",
				MACAddress: "00:00:5e:00:53:04",
				DeviceType: "netmiko_cisco_ios",
				Persist:    true,
				Credentials: &corev1.SecretReference{
					Name: "optional-creds",
				},
			},
		}
		Expect(c.Create(ctx, switchPersist)).To(Succeed())

		By("verifying config contains persist=true only for the persist switch")
		Eventually(func(g Gomega) {
			config := getSwitchConfig(ctx, c, switchSecretsNamespace)
			g.Expect(config).To(ContainSubstring("[switch:switch-persist]"))
			sections := strings.Split(config, "[switch:")
			for _, section := range sections {
				if strings.HasPrefix(section, "switch-persist]") {
					g.Expect(section).To(ContainSubstring("persist=true"))
				}
				if strings.HasPrefix(section, "switch-no-port]") {
					g.Expect(section).NotTo(ContainSubstring("persist="))
				}
			}
		}, e2eConfig.GetIntervals(specName, "wait-secret-updated")...).Should(Succeed())
	})

	AfterEach(func() {
		DumpResources(ctx, e2eConfig, clusterProxy, path.Join(artifactFolder, specName))
		if !skipCleanup {
			if additionalNamespace != nil {
				Cleanup(ctx, clusterProxy, additionalNamespace, cancelAdditionalNamespaceWatches, e2eConfig, additionalNamespaceCleanup)
			}
			Cleanup(ctx, clusterProxy, namespace, cancelWatches, e2eConfig, mainNamespaceCleanup)
		}
	})
})
