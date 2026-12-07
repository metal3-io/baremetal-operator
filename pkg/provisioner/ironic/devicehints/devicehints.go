package devicehints

import (
	"fmt"
	"strings"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
)

// MakeHintMap converts a RootDeviceHints instance into a string map
// suitable to pass to ironic.
func MakeHintMap(source *metal3api.RootDeviceHints) map[string]string {
	hints := map[string]string{}

	if source == nil {
		return hints
	}

	if source.DeviceName != "" {
		if strings.HasPrefix(source.DeviceName, "/dev/disk/by-path/") {
			hints["by_path"] = "s== " + source.DeviceName
		} else {
			hints["name"] = "s== " + source.DeviceName
		}
	}
	if source.HCTL != "" {
		hints["hctl"] = "s== " + source.HCTL
	}
	if source.Model != "" {
		hints["model"] = "<in> " + source.Model
	}
	if source.Vendor != "" {
		hints["vendor"] = "<in> " + source.Vendor
	}
	if source.SerialNumber != "" {
		hints["serial"] = "s== " + source.SerialNumber
	}
	if source.MinSizeGigabytes != 0 {
		hints["size"] = fmt.Sprintf(">= %d", source.MinSizeGigabytes)
	}
	if source.WWN != "" {
		hints["wwn"] = "s== " + source.WWN
	}
	if source.WWNWithExtension != "" {
		hints["wwn_with_extension"] = "s== " + source.WWNWithExtension
	}
	if source.WWNVendorExtension != "" {
		hints["wwn_vendor_extension"] = "s== " + source.WWNVendorExtension
	}
	switch {
	case source.Rotational == nil:
	case *source.Rotational:
		hints["rotational"] = "true"
	case !*source.Rotational:
		hints["rotational"] = "false"
	}

	return hints
}

// MakeSkipList converts a list of device hints into the value of the
// skip_block_devices node property of ironic. It returns nil when there is
// nothing to skip, so that the property can be removed from the node.
func MakeSkipList(source []metal3api.RootDeviceHints) any {
	skipList := make([]any, 0, len(source))

	for i := range source {
		hints := MakeHintMap(&source[i])
		// A hint that matches nothing in particular matches every device.
		if len(hints) == 0 {
			continue
		}
		// The element types match what is decoded from the ironic API, so
		// that an unchanged list is not sent again on every update.
		entry := make(map[string]any, len(hints))
		for name, value := range hints {
			entry[name] = value
		}
		skipList = append(skipList, entry)
	}

	if len(skipList) == 0 {
		return nil
	}
	return skipList
}
