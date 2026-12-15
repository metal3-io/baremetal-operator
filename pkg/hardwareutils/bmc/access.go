package bmc

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

const (
	noRaid   = "no-raid"
	ipxe     = "ipxe"
	enabled  = "Enabled"
	disabled = "Disabled"
	ipmi     = "ipmi"
)

// AccessDetailsFactory describes a callable that returns a new
// AccessDetails based on the input parameters.
type AccessDetailsFactory func(parsedURL *url.URL, disableCertificateVerification bool) (AccessDetails, error)

var factories = map[string]AccessDetailsFactory{}

// RegisterFactory maps a BMC type name to an AccessDetailsFactory,
// with optional scheme extensions.
//
// RegisterFactory("bmcname", theFunc, []string{"http", "https"})
// maps "bmcname", "bmcname+http", and "bmcname+https" to theFunc.
func RegisterFactory(name string, factory AccessDetailsFactory, schemes []string) {
	factories[name] = factory

	for _, scheme := range schemes {
		factories[fmt.Sprintf("%s+%s", name, scheme)] = factory
	}
}

// AccessDetails contains the information about how to get to a BMC.
type AccessDetails interface {
	// Type returns the kind of the BMC, indicating the driver that
	// will be used to communicate with it.
	Type() string

	// NeedsMAC returns true when the driver requires a BootMACAddress to be
	// populated regardless of whether inspection is enabled, for example
	// VirtualBMC where the MAC cannot be discovered. Drivers whose MAC can be
	// discovered during inspection return false; for those, a MAC is only
	// required when inspection is disabled, which the callers enforce
	// separately via host.InspectionDisabled().
	NeedsMAC() bool

	// The name of the driver to instantiate the BMC with. This may differ
	// from the Type - both the ipmi and libvirt types use the ipmi driver.
	Driver() string

	// DriverInfo returns a data structure to pass as the DriverInfo
	// parameter when creating a node in Ironic. The structure is
	// pre-populated with the access information, and the caller is
	// expected to add any other information that might be needed
	// (such as the kernel and ramdisk locations).
	DriverInfo(bmcCreds Credentials) map[string]interface{}

	// DriverInfoSettings returns the DriverInfo fields that follow from the
	// BMC settings other than the address and the credentials, such as the
	// port or the certificate verification. A field that the driver does
	// not set at the moment has the value nil, so that an existing value
	// can be removed from a node.
	DriverInfoSettings() map[string]interface{}

	BIOSInterface() string

	// Boot interface to set
	BootInterface() string

	ManagementInterface() string
	PowerInterface() string
	RAIDInterface() string
	VendorInterface() string

	// Firmware interface to set
	FirmwareInterface() string

	// Whether the driver supports changing secure boot state.
	SupportsSecureBoot() bool

	// InspectInterface returns the Ironic inspect interface to use for
	// out-of-band inspection (e.g. "redfish"). An empty string means
	// the BMC type does not support out-of-band inspection.
	InspectInterface() string

	// Whether the driver supports booting a preprovisioning image in ISO format
	SupportsISOPreprovisioningImage() bool

	// RequiresProvisioningNetwork checks the driver requires provisioning network
	RequiresProvisioningNetwork() bool
}

// addDriverInfoSettings adds the settings that are set (not nil) to driverInfo.
func addDriverInfoSettings(driverInfo, settings map[string]interface{}) map[string]interface{} {
	for key, value := range settings {
		if value != nil {
			driverInfo[key] = value
		}
	}
	return driverInfo
}

func GetParsedURL(address string) (parsedURL *url.URL, err error) {
	parsedURL, err = url.Parse(address)
	if err != nil {
		// We failed to parse the URL, but it may just be a schemeless IP or
		// IP:port string (which the URL parser rejects because ":"
		// is not allowed in the first segment of a
		// path. Unfortunately there is no error class to represent
		// that specific error, so we have to guess.
		if strings.Contains(address, ":") {
			// If we can parse host:port, carry on with those
			// values. Otherwise, report the original parser error.
			_, _, err2 := net.SplitHostPort(address)
			if err2 != nil {
				return nil, fmt.Errorf("failed to parse BMC address information: %w", err)
			}
		}
		parsedURL = &url.URL{
			Scheme: ipmi,
			Host:   address,
		}
	} else {
		// Successfully parsed the URL

		// Check if the opaque part is a port number: ParseUint with base 10
		// and 16 bits only accepts decimal numbers from 0 to 65535.
		if _, portErr := strconv.ParseUint(parsedURL.Opaque, 10, 16); portErr == nil {
			// A host name followed by a port, like "bmc.example.com:623",
			// is parsed as the scheme "bmc.example.com" with the port as
			// opaque data. Handle it as host:port, like the IP address case.
			parsedURL = &url.URL{
				Scheme: ipmi,
				Host:   address,
			}
		} else if parsedURL.Opaque != "" {
			parsedURL, err = url.Parse(strings.Replace(address, ":", "://", 1))
			if err != nil {
				return nil, fmt.Errorf("failed to parse BMC address information: %w", err)
			}
		}
		if parsedURL.Scheme == "" {
			if parsedURL.Hostname() == "" {
				// If there was no scheme at all, the hostname was
				// interpreted as a path.
				parsedURL, err = url.Parse("ipmi://" + address)
				if err != nil {
					return nil, fmt.Errorf("failed to parse BMC address information: %w", err)
				}
			}
		}
	}

	// Check for expected hostname format
	if err := checkDNSValid(parsedURL.Hostname()); err != nil {
		return nil, fmt.Errorf("failed to parse BMC address information: %w", err)
	}

	return parsedURL, nil
}

// NewAccessDetails creates an AccessDetails structure from the URL
// for a BMC.
func NewAccessDetails(address string, disableCertificateVerification bool) (AccessDetails, error) {
	if address == "" {
		return nil, errors.New("missing BMC address")
	}

	parsedURL, err := GetParsedURL(address)
	if err != nil {
		return nil, err
	}

	factory, ok := factories[parsedURL.Scheme]
	if !ok {
		return nil, &UnknownBMCTypeError{address, parsedURL.Scheme}
	}

	return factory(parsedURL, disableCertificateVerification)
}

func checkDNSValid(address string) error {
	// Allowing empty BMC address
	if address == "" {
		return nil
	}

	// Check if its a IPv6/IPv4 address
	if net.ParseIP(address) != nil {
		return nil
	}

	// Check if BMC address hostname follows DNS Standard
	valid, _ := regexp.MatchString(`^(([a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9\-]{0,61}[a-zA-Z0-9])\.)*([A-Za-z0-9]|[A-Za-z0-9][A-Za-z0-9\-]{0,61}[A-Za-z0-9])$`, address)
	if !valid {
		return fmt.Errorf("BMC address hostname/IP : [%s] is invalid", address)
	}
	return nil
}
