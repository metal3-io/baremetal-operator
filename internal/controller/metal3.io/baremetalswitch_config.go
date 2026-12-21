/*
Copyright 2026 The Metal3 Authors.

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

package controllers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"text/template"
	"unicode"

	"github.com/go-logr/logr"
	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/metal3-io/baremetal-operator/pkg/secretutils"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const switchConfigKey = "switch-configs.conf"

// credentialConfigError indicates a switch has an invalid credentials reference
// or a credentials secret that cannot be accessed or used.
type credentialConfigError struct {
	msg string
	err error
}

func (e *credentialConfigError) Error() string { return e.msg }

func (e *credentialConfigError) Unwrap() error { return e.err }

// credentialSecretNotFoundError indicates a switch's credentials secret
// does not exist. The Owns() watch cannot detect creation of a secret
// that has no owner reference, so the controller must requeue.
type credentialSecretNotFoundError struct {
	msg string
}

func (e *credentialSecretNotFoundError) Error() string { return e.msg }

// duplicateSwitchError indicates that a switch conflicts with an older switch.
type duplicateSwitchError struct {
	msg string
}

func (e *duplicateSwitchError) Error() string { return e.msg }

// switchConfigResult holds the per-switch config entries and any collected
// SSH private key files for publickey-authenticated switches. Both maps
// are keyed per-switch: configEntries by switch name, keyFiles by MAC address.
type switchConfigResult struct {
	// configEntries maps switch name to its INI-format configuration section.
	configEntries map[string][]byte
	// keyFiles maps "<mac-address>.key" to SSH private key bytes for
	// publickey-authenticated switches.
	keyFiles map[string][]byte
	// errors maps switch UIDs to errors that caused the switches to be skipped
	// during config generation, including credential and duplicate conflicts.
	errors map[types.UID]error
}

// generateSwitchConfig generates the INI-format switch configuration for ironic-networking.
// It returns per-switch config entries and a map of key files for publickey switches.
// Switches with credential errors are skipped with a warning log instead of failing
// the entire config generation.
func generateSwitchConfig(ctx context.Context, c client.Client, sm secretutils.SecretManager, credentialsPath string, logger logr.Logger) (*switchConfigResult, error) {
	switchList := &metal3api.BareMetalSwitchList{}
	if err := c.List(ctx, switchList); err != nil {
		return nil, fmt.Errorf("failed to list BareMetalSwitch resources: %w", err)
	}

	// Process older switches first so they win duplicate names and MAC addresses.
	// Namespace and name provide stable tie-breaks.
	slices.SortFunc(switchList.Items, compareBareMetalSwitches)

	result := &switchConfigResult{
		configEntries: make(map[string][]byte),
		keyFiles:      make(map[string][]byte),
		errors:        make(map[types.UID]error),
	}

	seenNames := make(map[string]*metal3api.BareMetalSwitch, len(switchList.Items))
	seenMACAddresses := make(map[string]*metal3api.BareMetalSwitch, len(switchList.Items))
	for i := range switchList.Items {
		sw := &switchList.Items[i]
		var duplicateReasons []string
		if existing, exists := seenNames[sw.Name]; exists {
			duplicateReasons = append(duplicateReasons, fmt.Sprintf(
				"name %q conflicts with %s/%s", sw.Name, existing.Namespace, existing.Name))
		}
		// MAC addresses are case-insensitive, and the CRD allows either case.
		macAddressKey := strings.ToLower(sw.Spec.MACAddress)
		if existing, exists := seenMACAddresses[macAddressKey]; exists {
			duplicateReasons = append(duplicateReasons, fmt.Sprintf(
				"MAC address %q conflicts with %s/%s", sw.Spec.MACAddress, existing.Namespace, existing.Name))
		}
		if len(duplicateReasons) > 0 {
			result.errors[sw.UID] = &duplicateSwitchError{msg: fmt.Sprintf(
				"BareMetalSwitch %s/%s is a duplicate: %s",
				sw.Namespace, sw.Name, strings.Join(duplicateReasons, "; "),
			)}
			logger.Info("skipping duplicate BareMetalSwitch",
				"namespace", sw.Namespace, "switch", sw.Name,
				"duplicateReasons", duplicateReasons)
			continue
		}
		// A skipped duplicate does not reserve its other identifier, allowing an
		// otherwise unique switch to be included in the generated config.
		seenNames[sw.Name] = sw
		seenMACAddresses[macAddressKey] = sw

		if err := writeSwitchEntry(ctx, sm, sw, credentialsPath, result.configEntries, result.keyFiles); err != nil {
			if errors.As(err, new(*credentialConfigError)) || errors.As(err, new(*credentialSecretNotFoundError)) {
				switchLogger := logger.WithValues("namespace", sw.Namespace, "switch", sw.Name, "error", err)
				if cause := errors.Unwrap(err); cause != nil {
					switchLogger = switchLogger.WithValues("cause", cause)
				}
				switchLogger.Info("skipping switch due to credential error")
				result.errors[sw.UID] = err
				continue
			}
			return nil, fmt.Errorf("failed to generate config for switch %s/%s: %w", sw.Namespace, sw.Name, err)
		}
	}

	return result, nil
}

func compareBareMetalSwitches(a, b metal3api.BareMetalSwitch) int {
	if a.CreationTimestamp.Before(&b.CreationTimestamp) {
		return -1
	}
	if b.CreationTimestamp.Before(&a.CreationTimestamp) {
		return 1
	}
	if a.Namespace < b.Namespace {
		return -1
	}
	if a.Namespace > b.Namespace {
		return 1
	}
	if a.Name < b.Name {
		return -1
	}
	if a.Name > b.Name {
		return 1
	}
	return 0
}

// switchConfigData holds the template data for generating a switch's INI config entry.
type switchConfigData struct {
	Name          string
	Address       string
	MACAddress    string
	Port          *int32
	Driver        string
	DeviceType    string
	Insecure      bool
	Persist       bool
	Username      string
	Password      string //nolint: gosec
	KeyFile       string
	AdminPassword string
}

// validateSingleLineINIValue rejects control characters that can corrupt an
// INI value or split it across multiple lines.
func validateSingleLineINIValue(field, value string) error {
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("value for %q contains control characters", field)
		}
	}
	return nil
}

// switchConfigTemplate is the INI-format template for a single switch config section.
var switchConfigTemplate = template.Must(template.New("switchConfig").Parse(
	`[switch:{{.Name}}]
address={{.Address}}
mac_address={{.MACAddress}}
{{- if .Port}}
port={{.Port}}
{{- end}}
driver_type={{.Driver}}
device_type={{.DeviceType}}
{{- if .Insecure}}
insecure={{.Insecure}}
{{- end}}
{{- if .Persist}}
persist={{.Persist}}
{{- end}}
username={{.Username}}
{{- if .KeyFile}}
key_file={{.KeyFile}}
{{- else}}
password={{.Password}}
{{- end}}
{{- if .AdminPassword}}
enable_secret={{.AdminPassword}}
{{- end}}

`))

// writeSwitchEntry generates a single switch's INI config entry and adds it
// to configEntries (keyed by switch name). For publickey-authenticated switches,
// it also adds the SSH private key to keyFiles (keyed by "<mac-address>.key")
// and emits a key_file= directive in the config instead of password=.
func writeSwitchEntry(ctx context.Context, sm secretutils.SecretManager, sw *metal3api.BareMetalSwitch, credentialsPath string, configEntries map[string][]byte, keyFiles map[string][]byte) error {
	if sw.Spec.Credentials == nil || sw.Spec.Credentials.Name == "" {
		return &credentialConfigError{msg: "credentials secret name is not set"}
	}

	secretName := sw.Spec.Credentials.Name
	secretNamespace := sw.Spec.Credentials.Namespace
	if secretNamespace == "" {
		secretNamespace = sw.Namespace
	} else if secretNamespace != sw.Namespace {
		// AcquireSecret sets an owner reference, which requires the same namespace.
		return &credentialConfigError{
			msg: fmt.Sprintf("credentials secret %s/%s must be in the switch namespace %s", secretNamespace, secretName, sw.Namespace),
		}
	}

	// Fetch credentials from secret
	secretKey := types.NamespacedName{
		Namespace: secretNamespace,
		Name:      secretName,
	}
	secret, err := sm.AcquireSecret(ctx, secretKey, sw, false)
	if err != nil {
		switch {
		case k8serrors.IsNotFound(err):
			return &credentialSecretNotFoundError{
				msg: fmt.Sprintf("credentials secret %s/%s not found", secretNamespace, secretName),
			}
		case k8serrors.IsForbidden(err):
			return &credentialConfigError{
				msg: fmt.Sprintf("access to credentials secret %s/%s is forbidden", secretNamespace, secretName),
				err: err,
			}
		default:
			return fmt.Errorf("failed to get credentials secret %s/%s: %w",
				secretNamespace, secretName, err)
		}
	}

	// Username (required for all credential types)
	username, ok := secret.Data["username"]
	if !ok {
		return &credentialConfigError{msg: fmt.Sprintf("credentials secret %s missing 'username' key", secretName)}
	}
	if err := validateSingleLineINIValue("username", string(username)); err != nil {
		return &credentialConfigError{msg: fmt.Sprintf("credentials secret %s: %v", secretName, err)}
	}

	// Infer auth type from secret keys before adding any generated files, so a
	// credential validation error cannot leave a partial config behind.
	privateKey, hasPrivateKey := secret.Data["ssh-privatekey"]
	password, hasPassword := secret.Data["password"]
	if !hasPrivateKey && !hasPassword {
		return &credentialConfigError{msg: fmt.Sprintf("credentials secret %s missing 'password' or 'ssh-privatekey' key", secretName)}
	}
	if hasPassword {
		if err := validateSingleLineINIValue("password", string(password)); err != nil {
			return &credentialConfigError{msg: fmt.Sprintf("credentials secret %s: %v", secretName, err)}
		}
	}

	adminPassword, hasAdminPassword := secret.Data["admin-password"]
	if hasAdminPassword {
		if err := validateSingleLineINIValue("admin-password", string(adminPassword)); err != nil {
			return &credentialConfigError{msg: fmt.Sprintf("credentials secret %s: %v", secretName, err)}
		}
	}

	// Driver type (CRD defaults to "generic-switch", but defend against empty)
	driverType := sw.Spec.Driver
	if driverType == "" {
		driverType = "generic-switch"
	}

	data := switchConfigData{
		Name:       sw.Name,
		Address:    sw.Spec.Address,
		MACAddress: sw.Spec.MACAddress,
		Port:       sw.Spec.Port,
		Driver:     driverType,
		DeviceType: sw.Spec.DeviceType,
		Insecure:   sw.Spec.DisableCertificateVerification,
		Persist:    sw.Spec.Persist,
		Username:   string(username),
	}

	if hasPrivateKey {
		// Store the private key in the key files map, keyed by MAC address.
		// Replace colons with dashes because colons are not valid in
		// Kubernetes secret data keys.
		keyFileName := strings.ReplaceAll(sw.Spec.MACAddress, ":", "-") + ".key"
		keyFiles[keyFileName] = privateKey

		data.KeyFile = filepath.Join(credentialsPath, keyFileName)
	} else {
		// The missing-auth check above guarantees the password is present.
		data.Password = string(password)
	}

	if hasAdminPassword {
		data.AdminPassword = string(adminPassword)
	}

	var buf bytes.Buffer
	if err := switchConfigTemplate.Execute(&buf, data); err != nil {
		return fmt.Errorf("failed to render switch config template for %s: %w", sw.Name, err)
	}

	configEntries[sw.Name] = buf.Bytes()
	return nil
}

// updateSwitchConfigSecret generates switch configuration from all visible
// BareMetalSwitch CRDs and updates both output secrets in secretNamespace.
// It returns the switchConfigResult so the caller can inspect per-switch credential errors.
func updateSwitchConfigSecret(ctx context.Context, c client.Client, sm secretutils.SecretManager, secretNamespace, configSecretName, credentialSecretName, credentialPath string, logger logr.Logger) (*switchConfigResult, error) {
	// Generate the switch config from all BareMetalSwitch CRDs visible to BMO.
	result, err := generateSwitchConfig(ctx, c, sm, credentialPath, logger)
	if err != nil {
		return nil, err
	}

	// Concatenate per-switch config entries into a single INI blob,
	// sorted by switch name for deterministic output.
	switchNames := make([]string, 0, len(result.configEntries))
	for name := range result.configEntries {
		switchNames = append(switchNames, name)
	}
	sort.Strings(switchNames)

	var configBuf bytes.Buffer
	configBuf.WriteString("# This file is managed by the Baremetal Operator\n\n")
	for _, name := range switchNames {
		configBuf.Write(result.configEntries[name])
	}

	// Update the switch configs secret
	if err := updateSecretData(ctx, c, sm, secretNamespace, configSecretName, map[string][]byte{
		switchConfigKey: configBuf.Bytes(),
	}, logger); err != nil {
		return nil, fmt.Errorf("failed to update switch configs secret: %w", err)
	}

	// Update the switch credentials secret
	if err := updateSecretData(ctx, c, sm, secretNamespace, credentialSecretName, result.keyFiles, logger); err != nil {
		return nil, fmt.Errorf("failed to update switch credentials secret: %w", err)
	}

	return result, nil
}

// updateSecretData updates a secret's data if it has changed. The secret's
// data is fully replaced with newData. The SecretManager is used to fetch the
// secret so that unlabelled secrets are found via the API reader and
// automatically labelled for the filtered cache.
func updateSecretData(ctx context.Context, c client.Client, sm secretutils.SecretManager, namespace, secretName string, newData map[string][]byte, logger logr.Logger) error {
	secret, err := sm.ObtainSecret(ctx, types.NamespacedName{
		Name:      secretName,
		Namespace: namespace,
	})
	if err != nil {
		return fmt.Errorf("failed to get secret %s: %w", secretName, err)
	}

	// Only update if the data has changed
	if secretDataEqual(secret.Data, newData) {
		return nil
	}

	secret.Data = newData

	if err := c.Update(ctx, secret); err != nil {
		return fmt.Errorf("failed to update secret %s: %w", secretName, err)
	}
	logger.Info("updated BareMetalSwitch output secret data", "namespace", namespace, "secret", secretName)

	return nil
}

// secretDataEqual compares two secret data maps for equality.
func secretDataEqual(a, b map[string][]byte) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || !bytes.Equal(v, bv) {
			return false
		}
	}
	return true
}
