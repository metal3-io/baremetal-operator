//go:build e2e
// +build e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	irsov1alpha1 "github.com/metal3-io/ironic-standalone-operator/api/v1alpha1"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	gomegatypes "github.com/onsi/gomega/types"
	"golang.org/x/crypto/ssh"
	"gopkg.in/yaml.v2"
	v1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/cluster-api/test/framework"
	testexec "sigs.k8s.io/cluster-api/test/framework/exec"
	"sigs.k8s.io/cluster-api/util/deprecated/v1beta1/patch"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/kustomize/api/krusty"
	"sigs.k8s.io/kustomize/kyaml/filesys"
)

type PowerState string

const (
	PoweredOn  PowerState = "on"
	PoweredOff PowerState = "off"

	filePerm600 = 0600
	filePerm644 = 0644
	filePerm750 = 0750
	filePerm755 = 0755

	// sshDialTimeout limits how long one SSH dial attempt may take.
	sshDialTimeout = 10 * time.Second
)

// vmLogPositions tracks the last read position for each VM's serial log.
// This enables incremental log collection per test.
var vmLogPositions = make(map[string]int64)
var vmLogPositionsMu sync.Mutex

// CollectSerialLogs copies incremental VM serial log content for the current test.
// It appends to the log file so that multiple It blocks within the same specName
// accumulate their logs in one place. The logs are written to destFolder.
func CollectSerialLogs(vmName, destFolder string) {
	if vmName == "" {
		return
	}
	err := CopyIncrementalVMLog(vmName, destFolder)
	if err != nil {
		Logf("Warning: Failed to copy VM serial log for %s: %v", vmName, err)
	}
}

// CopyIncrementalVMLog copies new content from a VM's serial log since last collection.
// It tracks the read position per VM to enable per-test log separation.
// New content is appended to the destination file so that sequential It blocks
// within the same test accumulate their logs.
func CopyIncrementalVMLog(vmName, destFolder string) error {
	vmLogPositionsMu.Lock()
	defer vmLogPositionsMu.Unlock()

	sourcePath := fmt.Sprintf("/var/log/libvirt/qemu/%s-serial0.log", vmName)
	destPath := filepath.Join(destFolder, vmName+"-serial0.log")

	// Create destination folder
	if err := os.MkdirAll(destFolder, filePerm755); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}

	// Read source file using sudo (VM logs are owned by libvirt-qemu)
	cmd := testexec.NewCommand(
		testexec.WithCommand("sudo"),
		testexec.WithArgs("cat", sourcePath),
	)
	stdout, stderr, err := cmd.Run(context.Background())
	if err != nil {
		return fmt.Errorf("read source %s (stderr: %s): %w", sourcePath, string(stderr), err)
	}
	sourceBytes := stdout

	// Get last position
	lastPos := vmLogPositions[vmName]
	currentSize := int64(len(sourceBytes))

	// Extract incremental content
	var incrementalContent []byte
	if lastPos < currentSize {
		incrementalContent = sourceBytes[lastPos:]
	}

	// Append to destination
	if len(incrementalContent) > 0 {
		f, err := os.OpenFile(destPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerm644)
		if err != nil {
			return fmt.Errorf("open dest: %w", err)
		}
		defer f.Close()
		if _, err := f.Write(incrementalContent); err != nil {
			return fmt.Errorf("write dest: %w", err)
		}
	}

	// Update position
	vmLogPositions[vmName] = currentSize

	return nil
}

func isUndesiredState(currentState metal3api.ProvisioningState, undesiredStates []metal3api.ProvisioningState) bool {
	if undesiredStates == nil {
		return false
	}

	for _, state := range undesiredStates {
		if (state == "" && currentState == "") || currentState == state {
			return true
		}
	}
	return false
}

type WaitForBmhInProvisioningStateInput struct {
	Client          client.Client
	Bmh             metal3api.BareMetalHost
	State           metal3api.ProvisioningState
	UndesiredStates []metal3api.ProvisioningState
}

type WaitForBmhInOperationalStatusInput struct {
	Client          client.Client
	Bmh             metal3api.BareMetalHost
	State           metal3api.OperationalStatus
	UndesiredStates []metal3api.OperationalStatus
}

type PatchBMHForProvisioningInput struct {
	client         client.Client
	bmh            *metal3api.BareMetalHost
	bmc            BMC
	e2eConfig      *Config
	namespace      string
	userDataSecret *corev1.SecretReference
}

func WaitForBmhInProvisioningState(ctx context.Context, input WaitForBmhInProvisioningStateInput, intervals ...interface{}) {
	Eventually(func(g Gomega) {
		bmh := metal3api.BareMetalHost{}
		key := types.NamespacedName{Namespace: input.Bmh.Namespace, Name: input.Bmh.Name}
		g.Expect(input.Client.Get(ctx, key, &bmh)).To(Succeed())

		currentStatus := bmh.Status.Provisioning.State

		// Check if the current state matches any of the undesired states
		if isUndesiredState(currentStatus, input.UndesiredStates) {
			StopTrying(fmt.Sprintf("BMH is in an unexpected state: %s", currentStatus)).Now()
		}

		g.Expect(currentStatus).To(Equal(input.State))
	}, intervals...).Should(Succeed())
}

func WaitForBmhInOperationalStatus(ctx context.Context, input WaitForBmhInOperationalStatusInput, intervals ...interface{}) {
	Eventually(func(g Gomega) {
		bmh := metal3api.BareMetalHost{}
		key := types.NamespacedName{Namespace: input.Bmh.Namespace, Name: input.Bmh.Name}
		g.Expect(input.Client.Get(ctx, key, &bmh)).To(Succeed())

		currentStatus := bmh.Status.OperationalStatus

		// Check if the current state matches any of the undesired states
		if slices.Contains(input.UndesiredStates, currentStatus) {
			StopTrying(fmt.Sprintf("BMH is in an unexpected state: %s", currentStatus)).Now()
		}

		g.Expect(currentStatus).To(Equal(input.State))
	}, intervals...).Should(Succeed())
}

// PatchBMHForProvisioning patches the BMH to set the image and root device hints.
// If setUserDataSecret is true, it also sets the user data secret for SSH access.
func PatchBMHForProvisioning(ctx context.Context, input PatchBMHForProvisioningInput) error {
	helper, err := patch.NewHelper(input.bmh, input.client)
	if err != nil {
		return err
	}
	input.bmh.Spec.Image = &metal3api.Image{
		URL:          input.e2eConfig.GetVariable("IMAGE_URL"),
		Checksum:     input.e2eConfig.GetVariable("IMAGE_CHECKSUM"),
		ChecksumType: metal3api.AutoChecksum,
	}
	input.bmh.Spec.RootDeviceHints = &input.bmc.RootDeviceHints
	if input.userDataSecret != nil {
		input.bmh.Spec.UserData = input.userDataSecret
	}
	return helper.Patch(ctx, input.bmh)
}

// WaitForBmhReconciled waits for the BMO controller to process a BMH update.
// This is used after BMO deployment rollout to ensure the controller is actually
// processing events before making further changes. It works by adding/updating
// an annotation and waiting for the status.lastUpdated timestamp to change,
// which proves the controller reconciled the BMH.
func WaitForBmhReconciled(ctx context.Context, c client.Client, bmh metal3api.BareMetalHost, intervals ...interface{}) {
	key := types.NamespacedName{Namespace: bmh.Namespace, Name: bmh.Name}

	// Get the initial lastUpdated timestamp before we trigger a reconcile
	currentBmh := &metal3api.BareMetalHost{}
	Expect(c.Get(ctx, key, currentBmh)).To(Succeed())
	initialLastUpdated := currentBmh.Status.LastUpdated

	// Touch the BMH with an annotation update to trigger a reconcile.
	// Use Eventually because the webhook may not be ready immediately after
	// BMO deployment upgrade - it can take time for the webhook service
	// endpoint to become available.
	// We delete the annotation first, then add it, to ensure we always trigger
	// a fresh change even if a previous retry partially succeeded.
	Eventually(func() error {
		currentBmh := &metal3api.BareMetalHost{}
		if err := c.Get(ctx, key, currentBmh); err != nil {
			return err
		}
		helper, err := patch.NewHelper(currentBmh, c)
		if err != nil {
			return err
		}
		// Delete annotation first to ensure a fresh change on each retry
		delete(currentBmh.Annotations, "e2e.metal3.io/reconcile-check")
		if err = helper.Patch(ctx, currentBmh); err != nil {
			return err
		}
		// Now add the annotation to trigger reconcile
		helper, err = patch.NewHelper(currentBmh, c)
		if err != nil {
			return err
		}
		if currentBmh.Annotations == nil {
			currentBmh.Annotations = make(map[string]string)
		}
		currentBmh.Annotations["e2e.metal3.io/reconcile-check"] = metav1.Now().Format("2006-01-02T15:04:05Z")
		return helper.Patch(ctx, currentBmh)
	}, intervals...).Should(Succeed(), "failed to patch BMH to trigger reconcile (webhook may not be ready)")

	// Wait for lastUpdated to change, proving the controller processed our update
	Eventually(func(g Gomega) {
		updatedBmh := &metal3api.BareMetalHost{}
		g.Expect(c.Get(ctx, key, updatedBmh)).To(Succeed())
		// Check that lastUpdated has changed (controller reconciled)
		g.Expect(updatedBmh.Status.LastUpdated).NotTo(BeNil(), "BMH status.lastUpdated should not be nil")
		if initialLastUpdated != nil {
			g.Expect(updatedBmh.Status.LastUpdated.Before(initialLastUpdated)).To(BeFalse(),
				"BMH status.lastUpdated should have been updated by controller")
		}
	}, intervals...).Should(Succeed())
}

// DeleteBmhsInNamespace deletes all BMHs in the given namespace.
func DeleteBmhsInNamespace(ctx context.Context, deleter client.Client, namespace string) {
	bmh := metal3api.BareMetalHost{}
	opts := client.DeleteAllOfOptions{
		ListOptions: client.ListOptions{
			Namespace: namespace,
		},
	}
	err := deleter.DeleteAllOf(ctx, &bmh, &opts)
	Expect(err).NotTo(HaveOccurred(), "Unable to delete BMHs")
}

// CleanupBMH deletes the given BMH and waits for it to be fully removed.
// If the BMH has no name set (i.e. it was never created), it is a no-op.
// This function is safe to use when tests run in parallel and share a namespace,
// because it only deletes the specific BMH that belongs to the current test.
func CleanupBMH(ctx context.Context, cl client.Client, bmh *metal3api.BareMetalHost, intervals ...interface{}) {
	if bmh.Name == "" {
		return
	}
	Logf("Cleaning up BMH %s/%s", bmh.Namespace, bmh.Name)
	err := cl.Delete(ctx, bmh)
	if err != nil && !k8serrors.IsNotFound(err) {
		Expect(err).NotTo(HaveOccurred(), "Unable to delete BMH %s/%s", bmh.Namespace, bmh.Name)
	}
	WaitForBmhDeleted(ctx, WaitForBmhDeletedInput{
		Client:    cl,
		BmhName:   bmh.Name,
		Namespace: bmh.Namespace,
	}, intervals...)
}

// DeleteSecretIfExists deletes the named secret from the given namespace if it exists.
// If the secret does not exist, this is a no-op. It is used to clean up BMC
// credentials secrets in namespace-scoped runs where the namespace is reused
// between test runs, to prevent CreateSecret from failing on the next run.
func DeleteSecretIfExists(ctx context.Context, cl client.Client, namespace, name string) {
	if name == "" {
		return
	}
	secret := &corev1.Secret{}
	err := cl.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, secret)
	if k8serrors.IsNotFound(err) {
		return
	}
	Expect(err).NotTo(HaveOccurred(), "Unable to look up secret %s/%s", namespace, name)
	err = cl.Delete(ctx, secret)
	if err != nil && !k8serrors.IsNotFound(err) {
		Expect(err).NotTo(HaveOccurred(), "Unable to delete secret %s/%s", namespace, name)
	}
	Logf("Deleted secret %s/%s", namespace, name)
}

// WaitForBmhDeletedInput is the input for WaitForBmhDeleted.
type WaitForBmhDeletedInput struct {
	Client          client.Client
	BmhName         string
	Namespace       string
	UndesiredStates []metal3api.ProvisioningState
}

// WaitForBmhDeleted waits until the BMH object has been deleted.
func WaitForBmhDeleted(ctx context.Context, input WaitForBmhDeletedInput, intervals ...interface{}) {
	Eventually(func(g Gomega) bool {
		bmh := &metal3api.BareMetalHost{}
		key := types.NamespacedName{Namespace: input.Namespace, Name: input.BmhName}
		err := input.Client.Get(ctx, key, bmh)

		// If BMH is not found, it's considered deleted, which is the desired outcome.
		if k8serrors.IsNotFound(err) {
			return true
		}
		g.Expect(err).NotTo(HaveOccurred())

		currentStatus := bmh.Status.Provisioning.State

		// If the BMH is found, check for undesired states.
		if isUndesiredState(currentStatus, input.UndesiredStates) {
			StopTrying(fmt.Sprintf("BMH is in an unexpected state: %s", currentStatus)).Now()
		}

		return false
	}, intervals...).Should(BeTrue(), fmt.Sprintf("BMH %s in namespace %s should be deleted", input.BmhName, input.Namespace))
}

// WaitForNamespaceDeletedInput is the input for WaitForNamespaceDeleted.
type WaitForNamespaceDeletedInput struct {
	Getter    framework.Getter
	Namespace corev1.Namespace
}

// WaitForNamespaceDeleted waits until the namespace object has been deleted.
func WaitForNamespaceDeleted(ctx context.Context, input WaitForNamespaceDeletedInput, intervals ...interface{}) {
	Eventually(func() bool {
		namespace := &corev1.Namespace{}
		key := client.ObjectKey{
			Name: input.Namespace.Name,
		}
		return k8serrors.IsNotFound(input.Getter.Get(ctx, key, namespace))
	}, intervals...).Should(BeTrue())
}

// Cleanup cleans up resources created by a test. It should only be called when
// skipCleanup is false. For cluster-scoped BMO (NAMESPACE_SCOPED=false), the entire
// namespace is deleted, which implicitly removes all resources including BMHs and
// secrets. For namespace-scoped BMO (NAMESPACE_SCOPED=true), the namespace is shared
// across tests and must not be deleted; instead, we delete the objects in toCleanup
// so that subsequent runs can start clean.
// cancelWatches stops the namespace event watcher in both cases.
func Cleanup(ctx context.Context, clusterProxy framework.ClusterProxy, namespace *corev1.Namespace, cancelWatches context.CancelFunc, cfg *Config, toCleanup []client.Object) {
	if namespace == nil {
		// The test was likely skipped before the namespace was created.
		return
	}

	if !cfg.GetBoolVariable("NAMESPACE_SCOPED") {
		// When not namespace-scoped, we can delete the whole namespace which
		// takes care of all remaining resources.
		// Trigger deletion of BMHs before deleting the namespace.
		// This way there should be no risk of BMO getting stuck trying to progress
		// and create HardwareDetails or similar, while the namespace is terminating.
		DeleteBmhsInNamespace(ctx, clusterProxy.GetClient(), namespace.Name)
		framework.DeleteNamespace(ctx, framework.DeleteNamespaceInput{
			Deleter: clusterProxy.GetClient(),
			Name:    namespace.Name,
		})
		WaitForNamespaceDeleted(ctx, WaitForNamespaceDeletedInput{
			Getter:    clusterProxy.GetClient(),
			Namespace: *namespace,
		}, cfg.GetIntervals("default", "wait-namespace-deleted")...)
	} else {
		// When namespace-scoped, the namespace is reused between tests; clean up
		// individual resources to allow the next run to start clean.
		// Delete BMHs before other tracked resources so that dependent secrets
		// remain available for deprovisioning and finalizer handling.
		bmhIntervals := cfg.GetIntervals("default", "wait-bmh-deleted")
		for _, obj := range toCleanup {
			if bmh, ok := obj.(*metal3api.BareMetalHost); ok {
				CleanupBMH(ctx, clusterProxy.GetClient(), bmh, bmhIntervals...)
			}
		}
		for _, obj := range toCleanup {
			if _, ok := obj.(*metal3api.BareMetalHost); ok {
				continue
			}
			if err := clusterProxy.GetClient().Delete(ctx, obj); err != nil && !k8serrors.IsNotFound(err) {
				Expect(err).NotTo(HaveOccurred(), "Unable to delete %T %s/%s", obj, obj.GetNamespace(), obj.GetName())
			}
		}
	}
	if cancelWatches != nil {
		cancelWatches()
	}
}

type WaitForBmhInPowerStateInput struct {
	Client client.Client
	Bmh    metal3api.BareMetalHost
	State  PowerState
}

func WaitForBmhInPowerState(ctx context.Context, input WaitForBmhInPowerStateInput, intervals ...interface{}) {
	Eventually(func(g Gomega) {
		bmh := metal3api.BareMetalHost{}
		key := types.NamespacedName{Namespace: input.Bmh.Namespace, Name: input.Bmh.Name}
		g.Expect(input.Client.Get(ctx, key, &bmh)).To(Succeed())
		g.Expect(bmh.Status.PoweredOn).To(Equal(input.State == PoweredOn))
	}, intervals...).Should(Succeed())
}

func BuildKustomizeManifest(source string) ([]byte, error) {
	kustomizer := krusty.MakeKustomizer(krusty.MakeDefaultOptions())
	fSys := filesys.MakeFsOnDisk()
	resources, err := kustomizer.Run(fSys, source)
	if err != nil {
		return nil, err
	}
	return resources.AsYaml()
}

func CreateSecret(ctx context.Context, cl client.Client, secretNamespace, secretName string, data map[string]string) *corev1.Secret {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: secretNamespace,
		},
		StringData: data,
	}

	Expect(cl.Create(ctx, secret)).NotTo(HaveOccurred(), fmt.Sprintf("Failed to create secret '%s/%s'", secretNamespace, secretName))
	return secret
}

func executeSSHCommand(client *ssh.Client, command string) (string, error) {
	session, err := client.NewSession()
	if err != nil {
		return "", fmt.Errorf("failed to create SSH session: %w", err)
	}
	defer session.Close()

	output, err := session.CombinedOutput(command)
	if err != nil {
		return "", fmt.Errorf("failed to execute command '%s': %w", command, err)
	}

	return string(output), nil
}

// HasRootOnDisk parses the output from 'df -h' and checks if the root filesystem is on a disk (as opposed to tmpfs).
func HasRootOnDisk(output string) bool {
	lines := strings.Split(output, "\n")

	for _, line := range lines[1:] { // Skip header line
		if line == "" {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 6 { //nolint: mnd
			continue // Skip malformed lines
		}

		// When booting from memory or live-ISO we can have root on tmpfs or airootfs
		if fields[5] == "/" && !(strings.Contains(fields[0], "tmpfs") || strings.Contains(fields[0], "airootfs")) {
			return true
		}
	}

	return false
}

// IsBootedFromDisk checks if the system, accessed via the provided ssh.Client, is booted
// from a disk. It executes the 'df -h' command on the remote system to analyze the filesystem
// layout. In the case of a disk boot, the output includes a disk-based root filesystem
// (e.g., '/dev/vda1'). Conversely, in the case of a Live-ISO boot, the primary filesystems
// are memory-based (tmpfs).
func IsBootedFromDisk(client *ssh.Client) (bool, error) {
	cmd := "df -h"
	output, err := executeSSHCommand(client, cmd)
	if err != nil {
		return false, fmt.Errorf("error executing 'df -h': %w", err)
	}

	bootedFromDisk := HasRootOnDisk(output)
	if bootedFromDisk {
		Logf("System is booted from a disk.")
	} else {
		Logf("System is booted from a live ISO.")
	}

	return bootedFromDisk, nil
}

// sshClientConfig returns the address and client configuration for SSHing
// into ipAddress with the e2e test key.
func sshClientConfig(e2eConfig *Config, ipAddress string) (string, *ssh.ClientConfig) {
	user := e2eConfig.GetVariable("SSH_USERNAME")
	keyPath := e2eConfig.GetVariable("SSH_PRIV_KEY")
	key, err := os.ReadFile(keyPath)
	Expect(err).NotTo(HaveOccurred(), "unable to read private key")
	signer, err := ssh.ParsePrivateKey(key)
	Expect(err).NotTo(HaveOccurred(), "unable to parse private key")
	auth := ssh.PublicKeys(signer)
	address := fmt.Sprintf("%s:%s", ipAddress, e2eConfig.GetVariable("SSH_PORT"))

	config := &ssh.ClientConfig{
		User:            user,
		Auth:            []ssh.AuthMethod{auth},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), // #nosec G106
	}

	return address, config
}

func EstablishSSHConnection(e2eConfig *Config, ipAddress string) *ssh.Client {
	address, config := sshClientConfig(e2eConfig, ipAddress)

	var client *ssh.Client
	Eventually(func() error {
		var err error
		client, err = ssh.Dial("tcp", address, config)
		return err
	}, e2eConfig.GetIntervals("default", "wait-connect-ssh")...).Should(Succeed(), "Failed to establish SSH connection")

	return client
}

// createSSHSetupUserdata creates a Kubernetes secret intended for cloud-init usage.
// This userdata sets up SSH authorized keys during BMH's initialization.
func createSSHSetupUserdata(ctx context.Context, client client.Client, namespace string, secretName string, sshPubKeyPath string, staticIP string) *corev1.Secret {
	sshPubKeyData, err := os.ReadFile(sshPubKeyPath) // #nosec G304
	Expect(err).NotTo(HaveOccurred(), "Failed to read SSH public key file")

	userDataContent := fmt.Sprintf(`#!/bin/sh
ip a add %s dev eth0
mkdir /root/.ssh
chmod 700 /root/.ssh
echo "%s" >> /root/.ssh/authorized_keys`, staticIP, sshPubKeyData)

	return CreateSecret(ctx, client, namespace, secretName, map[string]string{"userData": userDataContent})
}

// createDiskTestUserdata creates a Kubernetes secret with cloud-init userdata for disk operations.
// This userdata configures a static IP, sets up SSH authorized keys, formats /dev/vdb, mounts it,
// and creates test files on both disks. Intended for testing automated cleaning of disks.
func createDiskTestUserdata(ctx context.Context, client client.Client, namespace string, secretName string, sshPubKeyPath string, staticIP string) *corev1.Secret {
	sshPubKeyData, err := os.ReadFile(sshPubKeyPath) // #nosec G304
	Expect(err).NotTo(HaveOccurred(), "Failed to read SSH public key file")
	userDataContent := fmt.Sprintf(`#!/bin/sh
ip a add %s dev eth0
mkdir /root/.ssh
chmod 700 /root/.ssh
echo "%s" >> /root/.ssh/authorized_keys

# Format and mount additional disk
mkfs.ext4 /dev/vdb
mkdir -p /mnt/data
mount /dev/vdb /mnt/data

# Create test files on both disks
touch /mnt/data/test_file_vdb.txt
touch /test_file_vda.txt`, staticIP, sshPubKeyData)

	return CreateSecret(ctx, client, namespace, secretName, map[string]string{"userData": userDataContent})
}

// PerformSSHBootCheck performs an SSH check to verify the node's boot source.
// The `expectedBootMode` parameter should be "disk" or "memory".
// The `auth` parameter is an ssh.AuthMethod for authentication.
func PerformSSHBootCheck(e2eConfig *Config, expectedBootMode string, ipAddress string) {
	client := EstablishSSHConnection(e2eConfig, ipAddress)
	defer func() {
		if client != nil {
			client.Close()
		}
	}()

	bootedFromDisk, err := IsBootedFromDisk(client)
	Expect(err).NotTo(HaveOccurred(), "Error in verifying boot mode")

	// Compare actual boot source with expected
	isExpectedBootMode := (expectedBootMode == "disk" && bootedFromDisk) ||
		(expectedBootMode == "memory" && !bootedFromDisk)
	Expect(isExpectedBootMode).To(BeTrue(), fmt.Sprintf("Expected booting from %s, but found different mode", expectedBootMode))
}

// UsesIPXE returns true if the given BMC address uses iPXE boot
// (as opposed to virtual media boot). Virtual media addresses contain
// "virtualmedia" in the protocol prefix.
func UsesIPXE(bmcAddress string) bool {
	return !strings.Contains(bmcAddress, "virtualmedia")
}

// effectiveKernelParam returns the value of the last "key=value" entry in a
// kernel command line, mirroring how IPA parses /proc/cmdline (later
// occurrences override earlier ones). It returns an empty string if the key is
// not present.
func effectiveKernelParam(cmdline, key string) string {
	value := ""
	for field := range strings.FieldsSeq(cmdline) {
		if v, ok := strings.CutPrefix(field, key+"="); ok {
			value = v
		}
	}
	return value
}

// VerifyIronicManagedBoot SSHes into IPA during inspection and checks
// /proc/cmdline to verify that IPA was booted by an Ironic-managed process
// (per-node iPXE config or virtual media ISO), not the inspector.ipxe fallback.
//
// For iPXE BMCs (IPMI, Redfish), this verifies that the per-node iPXE config
// (rendered from ipxe_config.template) was used instead of the fallback. The
// per-node template hardcodes "selinux=0" in the kernel command line, which
// inspector.ipxe does not include.
//
// For virtual media BMCs (Redfish-VirtualMedia), this verifies that IPA
// booted from the Ironic-managed virtual media ISO by checking for
// "boot_method=vmedia" in the kernel command line. This parameter is set by
// Ironic's redfish boot module and is the same signal IPA uses internally
// to determine it was booted from virtual media.
//
// The detection relies on kernel parameters from Ironic's kernel_append_params
// configuration (e.g. "nofb") which are included in both per-node iPXE configs
// and virtual media ISOs, but NOT in inspector.ipxe. Additionally, "selinux=0"
// is hardcoded in the iPXE per-node template but not in kernel_append_params,
// so its presence confirms iPXE boot and its absence (combined with "nofb")
// confirms virtual media boot.
//
// Call it while the BMH is inspecting: BMO powers the host off as soon as it
// becomes available. The intervals must cover the time IPA needs to boot.
func VerifyIronicManagedBoot(ctx context.Context, e2eConfig *Config, bmcAddress, ipAddress string, intervals ...interface{}) {
	Logf("Verifying IPA boot source by SSHing into IPA at %s", ipAddress)

	address, config := sshClientConfig(e2eConfig, ipAddress)
	// The host may still be in firmware or booting IPA, so do not let one
	// dial attempt hang on a host that does not answer.
	dialer := &net.Dialer{Timeout: sshDialTimeout}

	var cmdline string
	Eventually(func(g Gomega) {
		// Dial on every attempt: a connection closed by an IPA shutdown
		// cannot be reused.
		deadline := time.Now().Add(sshDialTimeout)
		conn, err := dialer.DialContext(ctx, "tcp", address)
		g.Expect(err).NotTo(HaveOccurred(), "Cannot establish TCP connection to IPA")
		defer conn.Close()
		g.Expect(conn.SetDeadline(deadline)).To(Succeed(), "Failed to set IPA SSH deadline")
		sshConn, channels, requests, err := ssh.NewClientConn(conn, address, config)
		g.Expect(err).NotTo(HaveOccurred(), "Failed to connect to IPA via SSH")
		client := ssh.NewClient(sshConn, channels, requests)
		defer client.Close()

		output, err := executeSSHCommand(client, "cat /proc/cmdline")
		g.Expect(err).NotTo(HaveOccurred(), "Failed to read /proc/cmdline from IPA via SSH")
		cmdline = strings.TrimSpace(output)
		g.Expect(cmdline).NotTo(BeEmpty())
	}, intervals...).Should(Succeed())

	Logf("IPA kernel command line: %s", cmdline)

	// Sanity check: verify that the custom marker we set in
	// Ironic.spec.deployRamdisk.extraKernelParams actually made it into
	// the kernel command line. This confirms that Ironic's kernel parameter
	// pipeline (extraKernelParams -> IRONIC_KERNEL_PARAMS -> kernel cmdline)
	// is working correctly. Note that this marker appears in ALL boot paths
	// (including inspector.ipxe), so it does NOT distinguish managed from
	// fallback boot — the checks below do that.
	Expect(cmdline).To(ContainSubstring("bmo-e2e-kernel-params-ok"),
		"Kernel command line does not contain the custom marker "+
			"'bmo-e2e-kernel-params-ok' that was set in "+
			"Ironic.spec.deployRamdisk.extraKernelParams. "+
			"This indicates a problem with Ironic's kernel parameter pipeline. "+
			"Full cmdline: %s", cmdline)

	// ironic-image always renders its own "ipa-insecure=<IRONIC_IPA_INSECURE>"
	// (default 1) *before* IRONIC_KERNEL_PARAMS, so the "ipa-insecure=0" from
	// Ironic.spec.deployRamdisk.extraKernelParams makes the parameter appear
	// twice. IPA parses the kernel command line into a dictionary, so the last
	// occurrence wins. IrSO currently has no way to set IRONIC_IPA_INSECURE, so
	// verify the effective (last) value to catch any change in ordering, which
	// would silently turn TLS verification in IPA off again.
	ipaInsecure := effectiveKernelParam(cmdline, "ipa-insecure")
	Expect(ipaInsecure).To(Equal("0"),
		"The effective (last) 'ipa-insecure' value in the kernel command line "+
			"is %q, expected \"0\" so that IPA verifies TLS certificates. "+
			"'ipa-insecure=0' is set in Ironic.spec.deployRamdisk.extraKernelParams "+
			"and must come after the default set by ironic-image. "+
			"Full cmdline: %s", ipaInsecure, cmdline)

	// All Ironic-managed boots (both iPXE per-node config and virtual media ISO)
	// include kernel parameters from kernel_append_params, which contains "nofb".
	// The inspector.ipxe fallback does NOT use kernel_append_params, so "nofb" is
	// absent when IPA boots from the fallback.
	Expect(cmdline).To(ContainSubstring("nofb"),
		"Kernel command line does not contain 'nofb'. "+
			"IPA appears to have booted from the inspector.ipxe fallback "+
			"instead of an Ironic-managed boot (per-node iPXE or virtual media). "+
			"Full cmdline: %s", cmdline)

	if UsesIPXE(bmcAddress) {
		// The per-node iPXE config template (ipxe_config.template) hardcodes
		// "selinux=0" in the kernel line. This is NOT in kernel_append_params,
		// so it only appears in iPXE per-node boots.
		Expect(cmdline).To(ContainSubstring("selinux=0"),
			"Kernel command line does not contain 'selinux=0'. "+
				"For an iPXE BMC, IPA should boot from the per-node iPXE config "+
				"which hardcodes 'selinux=0'. This may indicate a broken "+
				"ipxe_config.template rendering "+
				"(see https://github.com/metal3-io/ironic-image/issues/971). "+
				"Full cmdline: %s", cmdline)
		Logf("Confirmed: IPA booted from the Ironic per-node iPXE script")
	} else {
		// For virtual media, Ironic sets "boot_method=vmedia" in the kernel
		// command line of the ISO. This is the authoritative signal that IPA
		// uses to determine it was booted from virtual media (see
		// ironic_python_agent/utils.py:_booted_from_vmedia()).
		Expect(cmdline).To(ContainSubstring("boot_method=vmedia"),
			"kernel command line does not contain 'boot_method=vmedia'. "+
				"For a virtual media BMC, Ironic should set this parameter "+
				"in the virtual media ISO kernel command line. "+
				"This may indicate the machine PXE booted instead of booting "+
				"from the Ironic-managed virtual media ISO. "+
				"Full cmdline: %s", cmdline)

		// Additionally, "selinux=0" should NOT be present since it is
		// only hardcoded in the iPXE per-node template. If it IS present,
		// it means IPA PXE booted (using someone else's per-node config or
		// some other iPXE path) instead of booting from the virtual media ISO.
		Expect(cmdline).NotTo(ContainSubstring("selinux=0"),
			"Kernel command line contains 'selinux=0' which is only present in "+
				"the iPXE per-node config template. For a virtual media BMC, "+
				"IPA should boot from the Ironic-managed virtual media ISO, not "+
				"from iPXE. This may indicate the machine PXE booted before "+
				"Ironic attached the virtual media. "+
				"Full cmdline: %s", cmdline)
		Logf("Confirmed: IPA booted from the Ironic virtual media ISO")
	}
}

// BuildAndApplyKustomizationInput provides input for BuildAndApplyKustomize().
// If WaitForDeployment and/or WatchDeploymentLogs is set to true, then DeploymentName
// and DeploymentNamespace are expected.
type BuildAndApplyKustomizationInput struct {
	// Path to the kustomization to build
	Kustomization string

	ClusterProxy framework.ClusterProxy

	// If this is set to true. Perform a wait until the deployment specified by
	// DeploymentName and DeploymentNamespace is available or WaitIntervals is timed out
	WaitForDeployment bool

	// If this is set to true. Set up a log watcher for the deployment specified by
	// DeploymentName and DeploymentNamespace
	WatchDeploymentLogs bool

	// DeploymentName and DeploymentNamespace specified a deployment that will be waited and/or logged
	DeploymentName      string
	DeploymentNamespace string

	// Path to store the deployment logs
	LogPath string

	// Intervals to use in checking and waiting for the deployment
	WaitIntervals []interface{}
}

func (input *BuildAndApplyKustomizationInput) validate() error {
	// If neither WaitForDeployment nor WatchDeploymentLogs is true, we don't need to validate the input
	if !input.WaitForDeployment && !input.WatchDeploymentLogs {
		return nil
	}
	if input.WaitForDeployment && input.WaitIntervals == nil {
		return errors.New("WaitIntervals is expected if WaitForDeployment is set to true")
	}
	if input.WatchDeploymentLogs && input.LogPath == "" {
		return errors.New("LogPath is expected if WatchDeploymentLogs is set to true")
	}
	if input.DeploymentName == "" || input.DeploymentNamespace == "" {
		return errors.New("DeploymentName and DeploymentNamespace are expected if WaitForDeployment or WatchDeploymentLogs is true")
	}
	return nil
}

// BuildAndApplyKustomization takes input from BuildAndApplyKustomizationInput. It builds the provided kustomization
// and apply it to the cluster provided by clusterProxy.
func BuildAndApplyKustomization(ctx context.Context, input *BuildAndApplyKustomizationInput) error {
	var err error
	if err = input.validate(); err != nil {
		return err
	}
	kustomization := input.Kustomization
	clusterProxy := input.ClusterProxy
	manifest, err := BuildKustomizeManifest(kustomization)
	if err != nil {
		return err
	}

	err = clusterProxy.CreateOrUpdate(ctx, manifest)
	if err != nil {
		return err
	}

	if !input.WaitForDeployment && !input.WatchDeploymentLogs {
		return nil
	}

	deployment := &v1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      input.DeploymentName,
			Namespace: input.DeploymentNamespace,
		},
	}

	if input.WaitForDeployment {
		// Wait for the deployment to become available
		framework.WaitForDeploymentsAvailable(ctx, framework.WaitForDeploymentsAvailableInput{
			Getter:     clusterProxy.GetClient(),
			Deployment: deployment,
		}, input.WaitIntervals...)
	}

	if input.WatchDeploymentLogs {
		// Set up log watcher
		framework.WatchDeploymentLogsByName(ctx, framework.WatchDeploymentLogsByNameInput{
			GetLister:  clusterProxy.GetClient(),
			Cache:      clusterProxy.GetCache(ctx),
			ClientSet:  clusterProxy.GetClientSet(),
			Deployment: deployment,
			LogPath:    input.LogPath,
		})
	}
	return nil
}

func DeploymentRolledOut(ctx context.Context, clusterProxy framework.ClusterProxy, name string, namespace string, desiredGeneration int64) bool {
	clientSet := clusterProxy.GetClientSet()
	deploy, err := clientSet.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	Expect(err).ToNot(HaveOccurred())
	if deploy != nil {
		// When the number of replicas is equal to the number of available and updated
		// replicas, we know that only "new" pods are running. When we also
		// have the desired number of replicas and a new enough generation, we
		// know that the rollout is complete.
		return (deploy.Status.UpdatedReplicas == *deploy.Spec.Replicas) &&
			(deploy.Status.AvailableReplicas == *deploy.Spec.Replicas) &&
			(deploy.Status.Replicas == *deploy.Spec.Replicas) &&
			(deploy.Status.ObservedGeneration >= desiredGeneration)
	}
	return false
}

// KubectlDelete shells out to kubectl delete.
func KubectlDelete(ctx context.Context, kubeconfigPath string, resources []byte, args ...string) error {
	aargs := append([]string{"delete", "--kubeconfig", kubeconfigPath, "-f", "-"}, args...)
	rbytes := bytes.NewReader(resources)
	deleteCmd := testexec.NewCommand(
		testexec.WithCommand("kubectl"),
		testexec.WithArgs(aargs...),
		testexec.WithStdin(rbytes),
	)

	log.Printf("Running kubectl %s\n", strings.Join(aargs, " "))
	stdout, stderr, err := deleteCmd.Run(ctx)
	log.Printf("stderr:\n%s\n", string(stderr))
	log.Printf("stdout:\n%s\n", string(stdout))
	return err
}

// BuildAndRemoveKustomization builds the provided kustomization to resources and removes them from the cluster
// provided by clusterProxy.
func BuildAndRemoveKustomization(ctx context.Context, kustomization string, clusterProxy framework.ClusterProxy) error {
	manifest, err := BuildKustomizeManifest(kustomization)
	if err != nil {
		return err
	}
	return KubectlDelete(ctx, clusterProxy.GetKubeconfigPath(), manifest)
}

// AnnotateBmh annotates BaremetalHost with a given key and value.
func AnnotateBmh(ctx context.Context, client client.Client, host metal3api.BareMetalHost, key string, value *string) {
	helper, err := patch.NewHelper(&host, client)
	Expect(err).NotTo(HaveOccurred())
	annotations := host.GetAnnotations()
	if annotations == nil {
		annotations = make(map[string]string)
	}
	if value == nil {
		delete(annotations, key)
	} else {
		annotations[key] = *value
	}
	host.SetAnnotations(annotations)
	Expect(helper.Patch(ctx, &host)).To(Succeed())
}

func Logf(format string, a ...interface{}) {
	fmt.Fprintf(GinkgoWriter, "INFO: "+format+"\n", a...)
}

// FlakeAttempt retries the given function up to attempts times.
func FlakeAttempt(attempts int, f func() error) error {
	var err error
	for i := range attempts {
		err = f()
		if err == nil {
			return nil
		}
		Logf("Attempt %d failed: %v", i+1, err)
	}
	return err
}

// GetKubeconfigPath returns the path to the kubeconfig file.
func GetKubeconfigPath() string {
	kubeconfigPath := os.Getenv("KUBECONFIG")
	if kubeconfigPath == "" {
		kubeconfigPath = os.Getenv("HOME") + "/.kube/config"
	}
	return kubeconfigPath
}

// writeToFile writes the given content to a file at the specified path.
// It creates any necessary parent directories.
func writeToFile(filePath string, content string) {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, filePerm750); err != nil {
		Logf("Failed to create directory %s: %v", dir, err)
		return
	}
	if err := os.WriteFile(filePath, []byte(content), filePerm600); err != nil {
		Logf("Failed to write file %s: %v", filePath, err)
	}
}

// kubectlDescribe runs kubectl describe for the given resource and returns the output.
func kubectlDescribe(ctx context.Context, kubeconfigPath, resourceType, name, namespace string) (string, error) {
	args := []string{"describe", resourceType, name, "-n", namespace, "--kubeconfig", kubeconfigPath}
	cmd := testexec.NewCommand(
		testexec.WithCommand("kubectl"),
		testexec.WithArgs(args...),
	)

	stdout, stderr, err := cmd.Run(ctx)
	if err != nil {
		return "", fmt.Errorf("kubectl describe %s %s -n %s --kubeconfig %s failed: %w, stderr: %s", resourceType, name, namespace, kubeconfigPath, err, string(stderr))
	}
	return string(stdout), nil
}

// dumpPodDescriptions dumps kubectl describe output for all pods in a namespace.
func dumpPodDescriptions(ctx context.Context, kubeconfigPath string, namespace string, artifactFolder string) {
	args := []string{"get", "pods", "-n", namespace, "-o", "jsonpath={.items[*].metadata.name}", "--kubeconfig", kubeconfigPath}
	cmd := testexec.NewCommand(
		testexec.WithCommand("kubectl"),
		testexec.WithArgs(args...),
	)

	stdout, stderr, err := cmd.Run(ctx)
	if err != nil {
		Logf("Failed to list pods in namespace %s: %v, stderr: %s", namespace, err, string(stderr))
		return
	}

	podNames := strings.Fields(string(stdout))
	for _, podName := range podNames {
		description, err := kubectlDescribe(ctx, kubeconfigPath, "pod", podName, namespace)
		if err != nil {
			Logf("Failed to describe pod %s/%s: %v", namespace, podName, err)
			continue
		}
		filePath := filepath.Join(artifactFolder, "pod-descriptions", podName+".txt")
		writeToFile(filePath, description)
	}
}

// dumpDeploymentDescriptions dumps kubectl describe output for all deployments in a namespace.
func dumpDeploymentDescriptions(ctx context.Context, kubeconfigPath string, namespace string, artifactFolder string) {
	args := []string{"get", "deployments", "-n", namespace, "-o", "jsonpath={.items[*].metadata.name}", "--kubeconfig", kubeconfigPath}
	cmd := testexec.NewCommand(
		testexec.WithCommand("kubectl"),
		testexec.WithArgs(args...),
	)

	stdout, stderr, err := cmd.Run(ctx)
	if err != nil {
		Logf("Failed to list deployments in namespace %s: %v, stderr: %s", namespace, err, string(stderr))
		return
	}

	deployNames := strings.Fields(string(stdout))
	for _, deployName := range deployNames {
		description, err := kubectlDescribe(ctx, kubeconfigPath, "deployment", deployName, namespace)
		if err != nil {
			Logf("Failed to describe deployment %s/%s: %v", namespace, deployName, err)
			continue
		}
		filePath := filepath.Join(artifactFolder, "deployment-descriptions", deployName+".txt")
		writeToFile(filePath, description)
	}
}

// DumpObj tries to dump the given object into a file in YAML format.
func dumpObj[T any](obj T, name string, path string) {
	objYaml, err := yaml.Marshal(obj)
	if err != nil {
		Logf("Failed to marshal %s: %v", name, err)
		return
	}
	fullpath := filepath.Join(path, name)
	filepath.Clean(fullpath)
	if err = os.MkdirAll(filepath.Dir(fullpath), filePerm750); err != nil {
		Logf("Failed to create folders on path %s: %v", filepath.Dir(fullpath), err)
		return
	}
	var f *os.File
	f, err = os.OpenFile(fullpath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerm600)
	if err != nil {
		Logf("Failed to open file with path %s: %v", fullpath, err)
		return
	}
	defer f.Close()
	if err := os.WriteFile(f.Name(), objYaml, filePerm600); err != nil {
		Logf("Failed to write file %s: %v", f.Name(), err)
	}
}

// DumpCRDs fetches all CRDs and filedumps them.
func dumpCRDS(ctx context.Context, cli client.Client, artifactFolder string) {
	crds := apiextensionsv1.CustomResourceDefinitionList{}
	if err := cli.List(ctx, &crds); err != nil {
		Logf("Failed to list CRDs: %v", err)
		return
	}
	for _, crd := range crds.Items {
		dumpObj(crd, crd.ObjectMeta.Name, artifactFolder)
		crGVK, _ := schema.ParseKindArg(crd.Status.AcceptedNames.ListKind + "." + crd.Status.StoredVersions[0] + "." + crd.Spec.Group)
		crs := &unstructured.UnstructuredList{}
		crs.SetGroupVersionKind(*crGVK)
		if err := cli.List(ctx, crs); err != nil {
			Logf("Failed to list CRs for CRD %s: %v", crd.ObjectMeta.Name, err)
			continue
		}
		for _, cr := range crs.Items {
			dumpObj(cr, cr.GetName(), path.Join(artifactFolder, crd.Spec.Names.Plural))
		}
	}
}

// DumpResources dumps resources related to BMO e2e tests as YAML.
func DumpResources(ctx context.Context, e2eConfig *Config, clusterProxy framework.ClusterProxy, artifactFolder string, ironicIP ...string) {
	cli := clusterProxy.GetClient()
	kubeconfigPath := clusterProxy.GetKubeconfigPath()

	// Dump all CRDs and their instances (includes BMH, Ironic, etc.)
	dumpCRDS(ctx, cli, filepath.Join(artifactFolder, "crd"))
	if e2eConfig.GetBoolVariable("FETCH_IRONIC_NODES") {
		ip := e2eConfig.GetVariable("IRONIC_PROVISIONING_IP")
		if len(ironicIP) > 0 && ironicIP[0] != "" {
			ip = ironicIP[0]
		}
		dumpIronicNodes(ctx, e2eConfig, artifactFolder, ip)
	}

	// Dump pod and deployment descriptions for key namespaces using kubectl describe
	namespaces := []string{"baremetal-operator-system", "ironic-standalone-operator-system"}
	for _, ns := range namespaces {
		dumpPodDescriptions(ctx, kubeconfigPath, ns, filepath.Join(artifactFolder, ns))
		dumpDeploymentDescriptions(ctx, kubeconfigPath, ns, filepath.Join(artifactFolder, ns))
	}
}

// dumpIronicNodes dumps the nodes in ironic's view into json file inside the provided artifactFolder.
func dumpIronicNodes(ctx context.Context, e2eConfig *Config, artifactFolder string, ironicProvisioningIP string) {
	ironicProvisioningPort := e2eConfig.GetVariable("IRONIC_PROVISIONING_PORT")
	ironicURL := fmt.Sprintf("https://%s/v1/nodes", net.JoinHostPort(ironicProvisioningIP, ironicProvisioningPort))
	username := e2eConfig.GetVariable("IRONIC_USERNAME")
	password := e2eConfig.GetVariable("IRONIC_PASSWORD")

	// Create HTTP client with TLS settings
	tlsConfig := &tls.Config{
		InsecureSkipVerify: true, // #nosec G402 Skip verification as we are using self-signed certificates
	}
	httpClient := &http.Client{
		Transport: &http.Transport{TLSClientConfig: tlsConfig},
	}

	// Create the request
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ironicURL, http.NoBody)
	if err != nil {
		Logf("Failed to create request for ironic nodes: %v", err)
		return
	}

	// Set basic auth header
	auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + password))
	req.Header.Add("Authorization", "Basic "+auth)

	// Make the request
	resp, err := httpClient.Do(req)
	if err != nil {
		Logf("Failed to send request for ironic nodes: %v", err)
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		Logf("Unexpected status code when fetching ironic nodes: %d", resp.StatusCode)
		return
	}

	// Read and output the response
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		Logf("Failed to read ironic nodes response body: %v", err)
		return
	}

	var logOutput bytes.Buffer

	// Format the JSON with indentation
	if err = json.Indent(&logOutput, body, "", "    "); err != nil {
		Logf("Error formatting ironic nodes JSON: %v", err)
		return
	}

	file, err := os.Create(path.Join(artifactFolder, "ironic-nodes.json"))
	if err != nil {
		Logf("Error creating ironic-nodes.json file: %v", err)
		return
	}
	defer file.Close()

	// Write indented JSON to file
	if _, err = file.Write(logOutput.Bytes()); err != nil {
		Logf("Error writing ironic nodes JSON to file: %v", err)
	}
}

// WaitForIronicReady waits until the given Ironic resource has Ready condition = True.
func WaitForIronicReady(ctx context.Context, input WaitForIronicInput) {
	Logf("Waiting for Ironic %q to be Ready", input.Name)

	Eventually(func(g Gomega) {
		ironic := &irsov1alpha1.Ironic{}
		err := input.Client.Get(ctx, client.ObjectKey{
			Namespace: input.Namespace,
			Name:      input.Name,
		}, ironic)
		g.Expect(err).ToNot(HaveOccurred())

		ready := false
		for _, cond := range ironic.Status.Conditions {
			if cond.Type == string(irsov1alpha1.IronicStatusReady) && cond.Status == metav1.ConditionTrue && ironic.Status.InstalledVersion != "" {
				ready = true
				break
			}
		}
		g.Expect(ready).To(BeTrue(), "Ironic %q is not Ready yet", input.Name)
	}, input.Intervals...).Should(Succeed())

	Logf("Ironic %q is Ready", input.Name)

	if input.SecurityConfig != nil {
		VerifyIronicSecurityConfig(ctx, *input.SecurityConfig)
	}
}

// WaitForIronicInput bundles the parameters for WaitForIronicReady.
type WaitForIronicInput struct {
	Client    client.Client
	Name      string
	Namespace string
	Intervals []interface{} // e.g. []interface{}{time.Minute * 15, time.Second * 5}
	// SecurityConfig is optional. When non-nil, TLS and basic-auth security
	// configuration of the Ironic API endpoint will also be verified.
	SecurityConfig *IronicSecurityConfig
}

// ConfigureProvisioningNetwork adds the provisioning IP with /24 netmask to the kind cluster node.
// TODO(lentzi90): Implement support for this in the keepalived image we use.
// This is a workaround for the fact that keepalived only adds a /32 address, which causes
// dnsmasq to fail with "no address range available for DHCP request" because it cannot
// find a matching subnet for the DHCP range.
// See https://github.com/metal3-io/baremetal-operator/issues/2792
func ConfigureProvisioningNetwork(ctx context.Context, clusterName string, provisioningIP string) {
	containerName := clusterName + "-control-plane"
	// Add the provisioning IP with /24 netmask to eth0
	// This allows dnsmasq to see the DHCP range as part of the local subnet
	ipWithCIDR := provisioningIP + "/24"

	Logf("Configuring provisioning network: adding %s to %s", ipWithCIDR, containerName)

	cmd := testexec.NewCommand(
		testexec.WithCommand("docker"),
		testexec.WithArgs("exec", containerName, "ip", "addr", "add", ipWithCIDR, "dev", "eth0"),
	)

	stdout, stderr, err := cmd.Run(ctx)
	// Ignore "RTNETLINK answers: File exists" error - the address may already be configured
	if err != nil && !strings.Contains(string(stderr), "File exists") {
		Logf("Warning: failed to configure provisioning network: %v\nstdout: %s\nstderr: %s", err, string(stdout), string(stderr))
	} else {
		Logf("Provisioning network configured successfully")
	}
}

// WaitForDataImageAttachedInput is the input for WaitForDataImageAttached.
type WaitForDataImageAttachedInput struct {
	Client      client.Client
	Name        string
	Namespace   string
	ExpectedURL string
}

// WaitForDataImageAttached waits until the DataImage's attached image URL matches the expected URL.
func WaitForDataImageAttached(ctx context.Context, input WaitForDataImageAttachedInput, intervals ...interface{}) {
	Eventually(func(g Gomega) {
		di := metal3api.DataImage{}
		key := types.NamespacedName{Namespace: input.Namespace, Name: input.Name}
		g.Expect(input.Client.Get(ctx, key, &di)).To(Succeed())
		g.Expect(di.Status.AttachedImage.URL).To(Equal(input.ExpectedURL))
	}, intervals...).Should(Succeed())
}

// ContainCondition is a Gomega matcher for Kubernetes conditions.
func ContainCondition(conditionType string, conditionStatus metav1.ConditionStatus) gomegatypes.GomegaMatcher {
	return ContainElement(
		And(
			HaveField("Type", conditionType),
			HaveField("Status", conditionStatus),
		),
	)
}

type WaitForHostClaimConditionInput struct {
	Client        client.Client
	HostClaim     *metal3api.HostClaim
	ConditionType string
	Status        metav1.ConditionStatus
}

func WaitForHostClaimCondition(ctx context.Context, input WaitForHostClaimConditionInput, intervals ...interface{}) {
	Eventually(func(g Gomega) {
		hostclaim := metal3api.HostClaim{}
		key := types.NamespacedName{Namespace: input.HostClaim.Namespace, Name: input.HostClaim.Name}
		g.Expect(input.Client.Get(ctx, key, &hostclaim)).To(Succeed())
		g.Expect(hostclaim.Status.Conditions).To(ContainCondition(input.ConditionType, input.Status))
	}, intervals...).Should(Succeed())
}

func WaitForHostClaimDeleted(ctx context.Context, cli client.Client, hostClaim *metal3api.HostClaim, intervals ...interface{}) {
	Eventually(func(g Gomega) {
		claim := &metal3api.HostClaim{}
		key := types.NamespacedName{Namespace: hostClaim.Namespace, Name: hostClaim.Name}
		err := cli.Get(ctx, key, claim)
		g.Expect(k8serrors.IsNotFound(err)).To(BeTrue())
	}, intervals...).Should(Succeed())
}
