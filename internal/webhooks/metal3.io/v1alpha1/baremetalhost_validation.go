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

package webhooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strings"

	"github.com/google/uuid"
	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/metal3-io/baremetal-operator/pkg/hardwareutils/bmc"
	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	supportedRebootModes           = []string{"hard", "soft", ""}
	supportedRebootModesString     = "\"hard\", \"soft\" or \"\""
	inspectAnnotationAllowed       = []string{"disabled", ""}
	inspectAnnotationAllowedString = "\"disabled\" or \"\""
)

// validateHost validates BareMetalHost resource for creation.
func (webhook *BareMetalHost) validateHost(host *metal3api.BareMetalHost) []error {
	var errs []error
	var bmcAccess bmc.AccessDetails

	if host.Spec.BMC.Address != "" {
		var err error
		bmcAccess, err = bmc.NewAccessDetails(host.Spec.BMC.Address, host.Spec.BMC.DisableCertificateVerification)
		if err != nil {
			errs = append(errs, err)
		}
	}

	if host.Spec.Firmware != nil {
		errs = append(errs, errors.New("the Firmware field is no longer supported, use HostFirmwareSettings resource instead"))
	}

	errs = append(errs, webhook.validateCrossNamespaceSecretReferences(host)...)

	if raidErrors := validateRAID(host); raidErrors != nil {
		errs = append(errs, raidErrors...)
	}

	errs = append(errs, validateBMCAccess(host, bmcAccess)...)

	if err := validateBMHName(host.Name); err != nil {
		errs = append(errs, err)
	}

	if err := validateDNSName(host.Spec.BMC.Address); err != nil {
		errs = append(errs, err)
	}

	if err := validateRootDeviceHints(host.Spec.RootDeviceHints); err != nil {
		errs = append(errs, err)
	}

	errs = append(errs, validateSkipCleaningDevices(host.Spec.SkipCleaningDevices)...)

	if host.Spec.Image != nil {
		if err := validateImage(host.Spec.Image); err != nil {
			errs = append(errs, err...)
		}
	}

	if annotationErrors := validateAnnotations(host); annotationErrors != nil {
		errs = append(errs, annotationErrors...)
	}

	if err := validateInspectionMode(host, bmcAccess); err != nil {
		errs = append(errs, err)
	}

	if err := validatePowerStatus(host); err != nil {
		errs = append(errs, err)
	}

	if len(host.Spec.NetworkInterfaces) > 0 {
		if ifaceErrors := validateNetworkInterfaces(host.Spec.NetworkInterfaces); ifaceErrors != nil {
			errs = append(errs, ifaceErrors...)
		}
	}

	return errs
}

// validateChanges validates BareMetalHost resource on changes
// but also covers the validations of creation.
func (webhook *BareMetalHost) validateChanges(oldObj *metal3api.BareMetalHost, newObj *metal3api.BareMetalHost) []error {
	var errs []error

	if err := webhook.validateHost(newObj); err != nil {
		errs = append(errs, err...)
	}

	if oldObj.Spec.BMC.Address != "" &&
		newObj.Spec.BMC.Address != oldObj.Spec.BMC.Address &&
		oldObj.Status.OperationalStatus != metal3api.OperationalStatusDetached &&
		newObj.Status.OperationalStatus != metal3api.OperationalStatusDetached &&
		oldObj.Status.Provisioning.State != metal3api.StateRegistering &&
		newObj.Status.Provisioning.State != metal3api.StateRegistering {
		errs = append(errs, errors.New("BMC address can not be changed if the BMH is not in the Registering state, or if the BMH is not detached"))
	}

	if oldObj.Spec.BootMACAddress != "" && !strings.EqualFold(newObj.Spec.BootMACAddress, oldObj.Spec.BootMACAddress) {
		errs = append(errs, errors.New("bootMACAddress can not be changed once it is set"))
	}

	// Only allow enabling externallyProvisioned from Available state.
	if !oldObj.Spec.ExternallyProvisioned && newObj.Spec.ExternallyProvisioned &&
		oldObj.Status.Provisioning.State != metal3api.StateAvailable &&
		newObj.Status.Provisioning.State != metal3api.StateAvailable {
		errs = append(errs, fmt.Errorf(
			"externallyProvisioned can only be enabled when in Available state, currently in %s",
			oldObj.Status.Provisioning.State))
	}

	return errs
}

func validateBMCAccess(host *metal3api.BareMetalHost, bmcAccess bmc.AccessDetails) []error {
	var errs []error
	s := host.Spec

	if bmcAccess == nil {
		return errs
	}

	if s.RAID != nil && len(s.RAID.HardwareRAIDVolumes) > 0 {
		if bmcAccess.RAIDInterface() == "no-raid" {
			errs = append(errs, fmt.Errorf("BMC driver %s does not support configuring RAID", bmcAccess.Type()))
		}
	}

	// Check if bootMACAddress is required
	// Virtual media drivers (NeedsMAC() returns false) still require MAC when inspection is disabled
	requiresMAC := bmcAccess.NeedsMAC() || host.InspectionDisabled()

	if requiresMAC && s.BootMACAddress == "" {
		errs = append(errs, fmt.Errorf("BMC driver %s requires a BootMACAddress value", bmcAccess.Type()))
	}

	if s.BootMACAddress != "" {
		_, err := net.ParseMAC(s.BootMACAddress)
		if err != nil {
			errs = append(errs, err)
		}
	}

	if s.BootMode == metal3api.UEFISecureBoot && !bmcAccess.SupportsSecureBoot() {
		errs = append(errs, fmt.Errorf("BMC driver %s does not support secure boot", bmcAccess.Type()))
	}

	return errs
}

func validateRAID(host *metal3api.BareMetalHost) []error {
	var errs []error
	r := host.Spec.RAID

	if r == nil {
		return nil
	}

	// check if both hardware and software RAID are specified
	if len(r.HardwareRAIDVolumes) > 0 && len(r.SoftwareRAIDVolumes) > 0 {
		errs = append(errs, errors.New("hardwareRAIDVolumes and softwareRAIDVolumes can not be set at the same time"))
	}

	for index, volume := range r.HardwareRAIDVolumes {
		// check if physicalDisks are specified without a controller
		if len(volume.PhysicalDisks) != 0 {
			if volume.Controller == "" {
				errs = append(errs, fmt.Errorf("'physicalDisks' specified without 'controller' in hardware RAID volume %d", index))
			}
		}
		// check if numberOfPhysicalDisks is not same as len(physicalDisks)
		if volume.NumberOfPhysicalDisks != nil && len(volume.PhysicalDisks) != 0 {
			if *volume.NumberOfPhysicalDisks != len(volume.PhysicalDisks) {
				errs = append(errs, fmt.Errorf("the 'numberOfPhysicalDisks'[%d] and number of 'physicalDisks'[%d] is not same for volume %d", *volume.NumberOfPhysicalDisks, len(volume.PhysicalDisks), index))
			}
		}
	}

	// check rootVolume only set for one of the software raid volumes
	rootCount := r.GetRootVolumeCount()
	if rootCount > 1 {
		errs = append(errs, errors.New("softwareRAIDVolumes[*].rootVolume can only be set once"))
	}
	if rootCount == 1 && host.Spec.RootDeviceHints != nil {
		errs = append(errs, errors.New("softwareRAIDVolumes[*].rootVolume and rootDeviceHints can not be set at the same time"))
	}

	// enforce RAID-1 for any volume designated as root, matching the policy in
	// the API types: the deployment device must be RAID-1 to avoid a non-booting
	// host on disk failure. The first volume must also be RAID-1, otherwise the
	// provisioner rejects the configuration later, while preparing the host.
	for index, volume := range r.SoftwareRAIDVolumes {
		if volume.Level != "1" {
			if volume.RootVolume {
				errs = append(errs, fmt.Errorf("softwareRAIDVolumes[%d] with rootVolume set must use RAID level 1", index))
			} else if index == 0 {
				errs = append(errs, errors.New("softwareRAIDVolumes[0] must use RAID level 1"))
			}
		}
	}

	return errs
}

func validateBMHName(bmhname string) error {
	invalidname, _ := regexp.MatchString(`[^A-Za-z0-9\.\-\_]`, bmhname)
	if invalidname {
		return errors.New("BareMetalHost resource name cannot contain characters other than [A-Za-z0-9._-]")
	}

	_, err := uuid.Parse(bmhname)
	if err == nil {
		return errors.New("BareMetalHost resource name cannot be a UUID")
	}

	return nil
}

func validateDNSName(hostaddress string) error {
	if hostaddress == "" {
		return nil
	}

	_, err := bmc.GetParsedURL(hostaddress)
	return err // the error has enough context already
}

func validateAnnotations(host *metal3api.BareMetalHost) []error {
	var errs []error
	var err error

	for annotation, value := range host.Annotations {
		switch {
		case annotation == metal3api.StatusAnnotation:
			err = validateStatusAnnotation(value)
		case strings.HasPrefix(annotation, metal3api.RebootAnnotationPrefix+"/") || annotation == metal3api.RebootAnnotationPrefix:
			err = validateRebootAnnotation(value)
		case annotation == metal3api.InspectAnnotationPrefix:
			err = validateInspectAnnotation(value)
		case annotation == metal3api.HardwareDetailsAnnotation:
			err = validateHwdDetailsAnnotation(value, host.InspectionDisabled())
		default:
			err = nil
		}
		if err != nil {
			errs = append(errs, err)
		}
	}

	return errs
}

func validateStatusAnnotation(statusAnnotation string) error {
	if statusAnnotation != "" {
		objBMHStatus := &metal3api.BareMetalHostStatus{}

		deco := json.NewDecoder(strings.NewReader(statusAnnotation))
		deco.DisallowUnknownFields()
		if err := deco.Decode(objBMHStatus); err != nil {
			return fmt.Errorf("error decoding status annotation: %w", err)
		}

		if err := checkStatusAnnotation(objBMHStatus); err != nil {
			return err
		}
	}

	return nil
}

func validateImage(image *metal3api.Image) []error {
	var errs []error

	err := validateURL(image.URL)
	if err != nil {
		errs = append(errs, fmt.Errorf("image URL %s is invalid: %w", image.URL, err))
	}

	if _, _, err = image.GetChecksum(); err != nil {
		errs = append(errs, err)
	}

	return errs
}

func validateRootDeviceHints(rdh *metal3api.RootDeviceHints) error {
	if rdh == nil || rdh.DeviceName == "" {
		return nil
	}

	subpath := strings.TrimPrefix(rdh.DeviceName, "/dev/")
	if rdh.DeviceName == subpath {
		return fmt.Errorf("device name of root device hint must be a /dev/ path, not \"%s\"", rdh.DeviceName)
	}

	subpath = strings.TrimPrefix(subpath, "disk/by-path/")
	if strings.Contains(subpath, "/") {
		return fmt.Errorf("device name of root device hint must be path in /dev/ or /dev/disk/by-path/, not \"%s\"", rdh.DeviceName)
	}
	return nil
}

// validateSkipCleaningDevices rejects an entry without hints: it would match
// every device of the host, which is never what the user means.
func validateSkipCleaningDevices(devices []metal3api.RootDeviceHints) []error {
	var errs []error

	for i := range devices {
		if devices[i] == (metal3api.RootDeviceHints{}) {
			errs = append(errs, fmt.Errorf("skipCleaningDevices[%d] must set at least one hint", i))
			continue
		}
		if err := validateRootDeviceHints(&devices[i]); err != nil {
			errs = append(errs, fmt.Errorf("skipCleaningDevices[%d]: %w", i, err))
		}
	}

	return errs
}

// When making changes to this function for operationalstatus and errortype,
// also make the corresponding changes in the OperationalStatus and
// ErrorType fields in the struct definition of BareMetalHostStatus in
// the file baremetalhost_types.go.
func checkStatusAnnotation(bmhStatus *metal3api.BareMetalHostStatus) error {
	if !slices.Contains(metal3api.OperationalStatusAllowed, string(bmhStatus.OperationalStatus)) {
		return fmt.Errorf("invalid operationalStatus '%s' in the %s annotation", string(bmhStatus.OperationalStatus), metal3api.StatusAnnotation)
	}

	if !slices.Contains(metal3api.ErrorTypeAllowed, string(bmhStatus.ErrorType)) {
		return fmt.Errorf("invalid errorType '%s' in the %s annotation", string(bmhStatus.ErrorType), metal3api.StatusAnnotation)
	}

	return nil
}

func validateHwdDetailsAnnotation(hwdDetAnnotation string, inspectionDisabled bool) error {
	if hwdDetAnnotation == "" {
		return nil
	}

	// Check both the annotation and the new field for disabled inspection
	if !inspectionDisabled {
		return errors.New("when hardware details are provided, inspection must be disabled (either via inspect.metal3.io annotation or inspectionMode field)")
	}

	objHwdDet := &metal3api.HardwareDetails{}

	deco := json.NewDecoder(strings.NewReader(hwdDetAnnotation))
	deco.DisallowUnknownFields()
	if err := deco.Decode(objHwdDet); err != nil {
		return fmt.Errorf("error decoding the %s annotation: %w", metal3api.HardwareDetailsAnnotation, err)
	}

	return nil
}

func validateInspectAnnotation(inspectAnnotation string) error {
	if !slices.Contains(inspectAnnotationAllowed, inspectAnnotation) {
		return fmt.Errorf("invalid value for the %s annotation, allowed are %v", metal3api.InspectAnnotationPrefix, inspectAnnotationAllowedString)
	}

	return nil
}

func validateRebootAnnotation(rebootAnnotation string) error {
	if rebootAnnotation == "" {
		return nil
	}

	objStatus := &metal3api.RebootAnnotationArguments{}
	err := json.Unmarshal([]byte(rebootAnnotation), objStatus)
	if err != nil {
		return fmt.Errorf("failed to unmarshal the data from the %s annotation: %w", metal3api.RebootAnnotationPrefix, err)
	}

	if !slices.Contains(supportedRebootModes, string(objStatus.Mode)) {
		return fmt.Errorf("invalid mode in the %s annotation, allowed are %v", metal3api.RebootAnnotationPrefix, supportedRebootModesString)
	}

	return nil
}

// validateCrossNamespaceSecretReferences validates that a SecretReference does not refer to a Secret
// in a different namespace than the host resource.
func validateCrossNamespaceSecretReferences(resourceName, hostNamespace, hostName, fieldName string, ref *corev1.SecretReference) error {
	if ref != nil &&
		ref.Namespace != "" &&
		ref.Namespace != hostNamespace {
		return k8serrors.NewForbidden(
			schema.GroupResource{
				Group:    "metal3.io",
				Resource: resourceName,
			},
			hostName,
			fmt.Errorf("%s: cross-namespace Secret references are not allowed", fieldName),
		)
	}
	return nil
}

// validateCrossNamespaceSecretReferences checks all Secret references in the BareMetalHost spec
// to ensure they do not reference Secrets from other namespaces. This includes userData,
// networkData, and metaData Secret references.
func (webhook *BareMetalHost) validateCrossNamespaceSecretReferences(host *metal3api.BareMetalHost) []error {
	secretRefs := map[*corev1.SecretReference]string{
		host.Spec.UserData:    "userData",
		host.Spec.NetworkData: "networkData",
		host.Spec.MetaData:    "metaData",
	}
	errs := []error{}
	for ref, fieldName := range secretRefs {
		if err := validateCrossNamespaceSecretReferences("baremetalhosts", host.Namespace, host.Name, fieldName, ref); err != nil {
			errs = append(errs, err)
		}
	}
	return errs
}

func validateInspectionMode(host *metal3api.BareMetalHost, bmcAccess bmc.AccessDetails) error {
	inspectAnnotation := host.Annotations[metal3api.InspectAnnotationPrefix]

	// Check for contradicting values when both are set
	if inspectAnnotation != "" && host.Spec.InspectionMode != "" {
		// Annotation logic: "disabled" means disabled, anything else means enabled
		annotationDisabled := inspectAnnotation == metal3api.InspectAnnotationValueDisabled
		fieldDisabled := host.Spec.InspectionMode == metal3api.InspectionModeDisabled

		if annotationDisabled != fieldDisabled {
			return errors.New("inspect.metal3.io annotation and inspectionMode field have contradicting values")
		}
	}

	// If InspectionMode is set, it must be a valid value (kubebuilder validation handles this for the API,
	// but we validate here for safety)
	if host.Spec.InspectionMode != "" &&
		host.Spec.InspectionMode != metal3api.InspectionModeDisabled &&
		host.Spec.InspectionMode != metal3api.InspectionModeAgent &&
		host.Spec.InspectionMode != metal3api.InspectionModeFast {
		return fmt.Errorf("invalid inspectionMode value: %s, allowed values are 'disabled', 'agent', or 'fast'", host.Spec.InspectionMode)
	}

	if host.Spec.InspectionMode == metal3api.InspectionModeFast && bmcAccess != nil && bmcAccess.InspectInterface() == "" {
		return fmt.Errorf("BMC driver %s does not support fast (out-of-band) inspection", bmcAccess.Type())
	}

	return nil
}

func validatePowerStatus(host *metal3api.BareMetalHost) error {
	if host.Spec.DisablePowerOff && !host.Spec.Online {
		return errors.New("node can't simultaneously have online set to false and have power off disabled")
	}
	return nil
}

// validateNetworkInterfaces validates NetworkInterface specifications.
func validateNetworkInterfaces(networkInterfaces []metal3api.NetworkInterface) []error {
	var errs []error
	seen := make(map[string]bool, len(networkInterfaces))

	for i, iface := range networkInterfaces {
		// At least one identifier (Name or MACAddress) must be specified
		if !iface.IsValid() {
			errs = append(errs, fmt.Errorf("networkInterfaces[%d]: must specify either name or macAddress", i))
			continue
		}

		// Name and MACAddress are mutually exclusive
		if iface.Name != "" && iface.MACAddress != "" {
			errs = append(errs, fmt.Errorf("networkInterfaces[%d]: name and macAddress are mutually exclusive", i))
			continue
		}

		key := strings.ToLower(iface.GetKey())
		if seen[key] {
			errs = append(errs, fmt.Errorf("networkInterfaces[%d]: duplicate interface selector for %q", i, iface.GetKey()))
		}
		seen[key] = true
	}

	return errs
}
