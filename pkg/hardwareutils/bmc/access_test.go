package bmc

import (
	"reflect"
	"testing"
)

func TestParse(t *testing.T) {
	for _, tc := range []struct {
		Scenario    string
		Address     string
		Type        string
		Host        string
		Hostname    string
		Port        string
		Path        string
		ExpectError bool
		Query       map[string][]string
	}{
		{
			Scenario: "libvirt url",
			Address:  "libvirt://192.168.122.1:6233/?abc=def",
			Type:     "libvirt",
			Port:     "6233",
			Host:     "192.168.122.1",
			Hostname: "192.168.122.1:6233",
			Path:     "/",
			Query: map[string][]string{
				"abc": {"def"},
			},
		},

		{
			Scenario: "ipmi default scheme and port",
			Address:  "192.168.122.1",
			Type:     "ipmi",
			Port:     "",
			Host:     "192.168.122.1",
			Hostname: "192.168.122.1",
			Path:     "",
		},

		{
			Scenario: "ipmi default scheme and port, hostname",
			Address:  "my.favoritebmc.com",
			Type:     "ipmi",
			Port:     "",
			Host:     "my.favoritebmc.com",
			Hostname: "my.favoritebmc.com",
			Path:     "",
		},

		{
			Scenario: "valid dns hostname",
			Address:  "my.examplehost.com",
			Type:     "ipmi",
			Port:     "",
			Host:     "my.examplehost.com",
			Hostname: "my.examplehost.com",
			Path:     "",
		},

		{
			Scenario:    "invalid dns hostname",
			Address:     "my-.examplehost.com",
			Type:        "ipmi",
			Port:        "",
			Host:        "my-.examplehost.com",
			Hostname:    "my-.examplehost.com",
			Path:        "",
			ExpectError: true,
		},

		{
			Scenario:    "invalid ipv6 host address",
			Address:     "[fe80::fc33:62ff:fe33:8xff]:6223",
			Type:        "ipmi",
			Port:        "6223",
			Host:        "fe80::fc33:62ff:fe33.8xff",
			Hostname:    "[fe80::fc33:62ff:fe33:8xff]:6223",
			Path:        "",
			ExpectError: true,
		},

		{
			Scenario: "host and port",
			Address:  "192.168.122.1:6233",
			Type:     "ipmi",
			Port:     "6233",
			Host:     "192.168.122.1",
			Hostname: "192.168.122.1:6233",
			Path:     "",
		},

		{
			Scenario: "host and port, dns hostname",
			Address:  "my.favoritebmc.com:6233",
			Type:     "ipmi",
			Port:     "6233",
			Host:     "my.favoritebmc.com",
			Hostname: "my.favoritebmc.com:6233",
			Path:     "",
		},

		{
			Scenario: "host and port, short hostname with hyphen",
			Address:  "bmc-01:6233",
			Type:     "ipmi",
			Port:     "6233",
			Host:     "bmc-01",
			Hostname: "bmc-01:6233",
			Path:     "",
		},

		{
			Scenario: "host and port, ipv6",
			Address:  "[fe80::fc33:62ff:fe83:8a76]:6233",
			Type:     "ipmi",
			Port:     "6233",
			Host:     "fe80::fc33:62ff:fe83:8a76",
			Path:     "",
			Hostname: "[fe80::fc33:62ff:fe83:8a76]:6233",
		},

		{
			Scenario:    "host and no port, ipv6",
			Address:     "[fe80::fc33:62ff:fe83:8a76]",
			ExpectError: true,
		},

		{
			Scenario: "ipmi full url",
			Address:  "ipmi://192.168.122.1:6233",
			Type:     "ipmi",
			Port:     "6233",
			Host:     "192.168.122.1",
			Path:     "",
			Hostname: "192.168.122.1:6233",
		},

		{
			Scenario: "ipmi url, no sep",
			Address:  "ipmi:192.168.122.1",
			Type:     "ipmi",
			Port:     "",
			Host:     "192.168.122.1",
			Hostname: "192.168.122.1",
			Path:     "",
		},

		{
			Scenario: "ipmi url with port, no sep",
			Address:  "ipmi:192.168.122.1:6233",
			Type:     "ipmi",
			Port:     "6233",
			Host:     "192.168.122.1",
			Hostname: "192.168.122.1:6233",
			Path:     "",
		},

		{
			Scenario: "redfish url",
			Address:  "redfish://192.168.122.1",
			Type:     "redfish",
			Port:     "",
			Host:     "192.168.122.1",
			Hostname: "192.168.122.1",
			Path:     "",
		},

		{
			Scenario: "redfish url path",
			Address:  "redfish://192.168.122.1:6233/foo",
			Type:     "redfish",
			Port:     "6233",
			Host:     "192.168.122.1",
			Hostname: "192.168.122.1:6233",
			Path:     "/foo",
		},

		{
			Scenario: "redfish url ipv6",
			Address:  "redfish://[fe80::fc33:62ff:fe83:8a76]",
			Type:     "redfish",
			Port:     "",
			Host:     "fe80::fc33:62ff:fe83:8a76",
			Hostname: "[fe80::fc33:62ff:fe83:8a76]",
			Path:     "",
		},

		{
			Scenario: "redfish url path ipv6",
			Address:  "redfish://[fe80::fc33:62ff:fe83:8a76]:6233/foo",
			Type:     "redfish",
			Port:     "6233",
			Host:     "fe80::fc33:62ff:fe83:8a76",
			Hostname: "[fe80::fc33:62ff:fe83:8a76]:6233",
			Path:     "/foo",
		},

		{
			Scenario: "redfish url no sep",
			Address:  "redfish:192.168.122.1",
			Type:     "redfish",
			Port:     "",
			Host:     "192.168.122.1",
			Hostname: "192.168.122.1",
			Path:     "",
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			url, err := GetParsedURL(tc.Address)

			if tc.ExpectError {
				if err == nil {
					t.Fatal("Expected error, did not get one")
				}
				// Expected an error and did get one, so no need to
				// test anything else.
				return
			}
			if !tc.ExpectError && err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}

			if url.Scheme != tc.Type {
				t.Fatalf("expected type %q but got %q", tc.Type, url.Scheme)
			}

			if url.Port() != tc.Port {
				t.Fatalf("expected port %q but got %q", tc.Port, url.Port())
			}

			if url.Hostname() != tc.Host {
				t.Fatalf("expected host %q but got %q", tc.Host, url.Hostname())
			}

			if url.Host != tc.Hostname {
				t.Fatalf("expected hostname %q but got %q", tc.Hostname, url.Host)
			}

			if url.Path != tc.Path {
				t.Fatalf("expected path %q but got %q", tc.Path, url.Path)
			}

			if len(url.Query()) != len(tc.Query) {
				t.Fatalf("unexpected query length: %d , expected %d",
					len(url.Query()), len(tc.Query))
			}

			for queryKey, queryArg := range tc.Query {
				if len(url.Query()[queryKey]) != len(queryArg) {
					t.Fatalf("unexpected query length: %d , expected %d",
						len(url.Query()[queryKey]), len(queryArg))
				}

				for queryArgPos := range queryArg {
					if url.Query()[queryKey][queryArgPos] != queryArg[queryArgPos] {
						t.Fatalf("unexpected query: %q=%q", queryArg[queryArgPos],
							url.Query()[queryKey][queryArgPos])
					}
				}
			}
		})
	}
}

func TestStaticDriverInfo(t *testing.T) {
	for _, tc := range []struct {
		Scenario   string
		input      string
		needsMac   bool
		driver     string
		bios       string
		boot       string
		inspect    string
		firmware   string
		management string
		power      string
		vendor     string
	}{
		{
			Scenario:   "ipmi",
			input:      "ipmi://192.168.122.1:6233",
			needsMac:   false,
			driver:     "ipmi",
			bios:       "",
			boot:       "ipxe",
			inspect:    "",
			firmware:   "",
			management: "",
			power:      "",
		},

		{
			Scenario:   "libvirt",
			input:      "libvirt://192.168.122.1",
			needsMac:   true,
			driver:     "ipmi",
			bios:       "",
			boot:       "ipxe",
			inspect:    "",
			firmware:   "",
			management: "",
			power:      "",
		},

		{
			Scenario:   "redfish",
			input:      "redfish://192.168.122.1",
			needsMac:   false,
			driver:     "redfish",
			bios:       "",
			boot:       "ipxe",
			inspect:    "redfish",
			firmware:   "redfish",
			management: "",
			power:      "",
		},

		{
			Scenario:   "redfish virtual media",
			input:      "redfish-virtualmedia://192.168.122.1",
			needsMac:   false,
			driver:     "redfish",
			bios:       "",
			boot:       "redfish-virtual-media",
			inspect:    "redfish",
			firmware:   "redfish",
			management: "",
			power:      "",
		},

		{
			Scenario:   "redfish virtual media HTTP",
			input:      "redfish-virtualmedia+http://192.168.122.1",
			needsMac:   false,
			driver:     "redfish",
			bios:       "",
			boot:       "redfish-virtual-media",
			inspect:    "redfish",
			firmware:   "redfish",
			management: "",
			power:      "",
		},

		{
			Scenario:   "redfish virtual media HTTPS",
			input:      "redfish-virtualmedia+https://192.168.122.1",
			needsMac:   false,
			driver:     "redfish",
			bios:       "",
			boot:       "redfish-virtual-media",
			inspect:    "redfish",
			firmware:   "redfish",
			management: "",
			power:      "",
		},

		{
			Scenario:   "redfish uefi http boot",
			input:      "redfish-uefihttp+https://192.168.122.1",
			needsMac:   false,
			driver:     "redfish",
			bios:       "",
			boot:       "redfish-https",
			inspect:    "redfish",
			firmware:   "redfish",
			management: "",
			power:      "",
		},

		{
			Scenario:   "idrac redfish",
			input:      "idrac-redfish://192.168.122.1",
			needsMac:   false,
			driver:     "idrac",
			bios:       "redfish",
			boot:       "ipxe",
			inspect:    "idrac-redfish",
			firmware:   "redfish",
			management: "idrac-redfish",
			power:      "redfish",
			vendor:     "redfish",
		},

		{
			Scenario: "ilo5 virtual media",
			input:    "ilo5-virtualmedia://192.168.122.1",
			needsMac: false,
			driver:   "redfish",
			bios:     "",
			boot:     "redfish-virtual-media",
			inspect:  "redfish",
			firmware: "redfish",
		},

		{
			Scenario: "ilo5 virtual media HTTP",
			input:    "ilo5-virtualmedia+http://192.168.122.1",
			needsMac: false,
			driver:   "redfish",
			bios:     "",
			boot:     "redfish-virtual-media",
			inspect:  "redfish",
			firmware: "redfish",
		},

		{
			Scenario: "ilo5 virtual media HTTPS",
			input:    "ilo5-virtualmedia+https://192.168.122.1",
			needsMac: false,
			driver:   "redfish",
			bios:     "",
			boot:     "redfish-virtual-media",
			inspect:  "redfish",
			firmware: "redfish",
		},

		{
			Scenario:   "idrac virtual media",
			input:      "idrac-virtualmedia://192.168.122.1",
			needsMac:   false,
			driver:     "idrac",
			bios:       "redfish",
			boot:       "idrac-redfish-virtual-media",
			inspect:    "idrac-redfish",
			firmware:   "redfish",
			management: "idrac-redfish",
			power:      "redfish",
			vendor:     "redfish",
		},

		{
			Scenario:   "idrac virtual media HTTP",
			input:      "idrac-virtualmedia+http://192.168.122.1",
			needsMac:   false,
			driver:     "idrac",
			bios:       "redfish",
			boot:       "idrac-redfish-virtual-media",
			inspect:    "idrac-redfish",
			firmware:   "redfish",
			management: "idrac-redfish",
			power:      "redfish",
			vendor:     "redfish",
		},

		{
			Scenario:   "idrac virtual media HTTPS",
			input:      "idrac-virtualmedia+https://192.168.122.1",
			needsMac:   false,
			driver:     "idrac",
			bios:       "redfish",
			boot:       "idrac-redfish-virtual-media",
			inspect:    "idrac-redfish",
			firmware:   "redfish",
			management: "idrac-redfish",
			power:      "redfish",
			vendor:     "redfish",
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			acc, err := NewAccessDetails(tc.input, false)
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			if acc.NeedsMAC() != tc.needsMac {
				t.Fatalf("MAC needed: %v , expected %v", acc.NeedsMAC(), tc.needsMac)
			}
			if acc.Driver() != tc.driver {
				t.Fatalf("Unexpected driver %q, expected %q", acc.Driver(), tc.driver)
			}
			if acc.BootInterface() != tc.boot {
				t.Fatalf("Unexpected boot interface %q, expected %q",
					acc.BootInterface(), tc.boot)
			}
			if acc.BIOSInterface() != tc.bios {
				t.Fatalf("Unexpected bios interface %q, expected %q",
					acc.BIOSInterface(), tc.bios)
			}
			if acc.InspectInterface() != tc.inspect {
				t.Fatalf("Unexpected inspect interface %q, expected %q",
					acc.InspectInterface(), tc.inspect)
			}
			if acc.FirmwareInterface() != tc.firmware {
				t.Fatalf("Unexpected firmware interface %q, expected %q",
					acc.FirmwareInterface(), tc.firmware)
			}
			if acc.VendorInterface() != tc.vendor {
				t.Fatalf("Unexpected vendor interface %q, expected %q",
					acc.VendorInterface(), tc.vendor)
			}
		})
	}
}

func TestDriverInfo(t *testing.T) {
	for _, tc := range []struct {
		Scenario string
		input    string
		expects  map[string]interface{}
	}{
		{
			Scenario: "ipmi default port",
			input:    "ipmi://192.168.122.1",
			expects: map[string]interface{}{
				"ipmi_port":       ipmiDefaultPort,
				"ipmi_password":   "",
				"ipmi_username":   "",
				"ipmi_address":    "192.168.122.1",
				"ipmi_verify_ca":  false,
				"ipmi_priv_level": "ADMINISTRATOR",
			},
		},

		{
			Scenario: "ipmi hostname and port without scheme",
			input:    "my.favoritebmc.com:6233",
			expects: map[string]interface{}{
				"ipmi_port":       "6233",
				"ipmi_password":   "",
				"ipmi_username":   "",
				"ipmi_address":    "my.favoritebmc.com",
				"ipmi_verify_ca":  false,
				"ipmi_priv_level": "ADMINISTRATOR",
			},
		},

		{
			Scenario: "ipmi setting privilege level",
			input:    "ipmi://192.168.122.1?privilegelevel=OPERATOR",
			expects: map[string]interface{}{
				"ipmi_port":       ipmiDefaultPort,
				"ipmi_password":   "",
				"ipmi_username":   "",
				"ipmi_address":    "192.168.122.1",
				"ipmi_verify_ca":  false,
				"ipmi_priv_level": "OPERATOR",
			},
		},

		{
			Scenario: "Redfish",
			input:    "redfish://192.168.122.1/redfish/v1/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_system_id": "/redfish/v1/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish http",
			input:    "redfish+http://192.168.122.1/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "http://192.168.122.1",
				"redfish_system_id": "/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish https",
			input:    "redfish+https://192.168.122.1/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_system_id": "/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish port",
			input:    "redfish://192.168.122.1:8080/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1:8080",
				"redfish_system_id": "/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish ipv6",
			input:    "redfish://[fe80::fc33:62ff:fe83:8a76]/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "https://[fe80::fc33:62ff:fe83:8a76]",
				"redfish_system_id": "/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish ipv6 port",
			input:    "redfish://[fe80::fc33:62ff:fe83:8a76]:8080/foo",
			expects: map[string]interface{}{
				"redfish_address":   "https://[fe80::fc33:62ff:fe83:8a76]:8080",
				"redfish_system_id": "/foo",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish no system ID",
			input:    "redfish+https://192.168.122.1/",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish wrong system ID",
			input:    "redfish+https://192.168.122.1/redfish/v1/",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish virtual media",
			input:    "redfish-virtualmedia://192.168.122.1/redfish/v1/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_system_id": "/redfish/v1/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "Redfish virtual media wrong system ID",
			input:    "redfish-virtualmedia://192.168.122.1/redfish/v1/",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "ilo5 virtual media",
			input:    "ilo5-virtualmedia://192.168.122.1/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_system_id": "/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "idrac redfish",
			input:    "idrac-redfish://192.168.122.1/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_system_id": "/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "idrac virtual media",
			input:    "idrac-virtualmedia://192.168.122.1/redfish/v1/foo/bar",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_system_id": "/redfish/v1/foo/bar",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},

		{
			Scenario: "idrac virtual media wrong system ID",
			input:    "idrac-virtualmedia://192.168.122.1/redfish/v1/",
			expects: map[string]interface{}{
				"redfish_address":   "https://192.168.122.1",
				"redfish_password":  "",
				"redfish_username":  "",
				"redfish_verify_ca": false,
			},
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			acc, err := NewAccessDetails(tc.input, true)
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			di := acc.DriverInfo(Credentials{})
			// If a key is present when it should not, this will catch it
			if len(di) != len(tc.expects) {
				t.Fatalf("Number of items do not match: %v and %v, %#v", len(di),
					len(tc.expects), di)
			}
			for expectKey, expectArg := range tc.expects {
				value, ok := di[expectKey]
				if value != expectArg && ok {
					t.Fatalf("unexpected value for %v (key present: %v): %v, expected %v",
						ok, expectKey, value, expectArg)
				}
			}
		})
	}
}

func TestDriverInfoSettings(t *testing.T) {
	for _, tc := range []struct {
		Scenario                       string
		input                          string
		disableCertificateVerification bool
		expects                        map[string]interface{}
	}{
		{
			Scenario:                       "ipmi default port, verification disabled",
			input:                          "ipmi://192.168.122.1",
			disableCertificateVerification: true,
			expects: map[string]interface{}{
				"ipmi_port":       ipmiDefaultPort,
				"ipmi_priv_level": "ADMINISTRATOR",
				"ipmi_verify_ca":  false,
			},
		},
		{
			Scenario: "ipmi port and privilege level, verification enabled",
			input:    "ipmi://192.168.122.1:6233?privilegelevel=OPERATOR",
			expects: map[string]interface{}{
				"ipmi_port":       "6233",
				"ipmi_priv_level": "OPERATOR",
				"ipmi_verify_ca":  nil,
			},
		},
		{
			Scenario:                       "redfish with system ID, verification disabled",
			input:                          "redfish://192.168.122.1/foo/bar",
			disableCertificateVerification: true,
			expects: map[string]interface{}{
				"redfish_system_id": "/foo/bar",
				"redfish_verify_ca": false,
			},
		},
		{
			Scenario: "redfish default system ID, verification enabled",
			input:    "redfish://192.168.122.1/redfish/v1",
			expects: map[string]interface{}{
				"redfish_system_id": nil,
				"redfish_verify_ca": nil,
			},
		},
		{
			Scenario: "redfish virtual media with system ID, verification enabled",
			input:    "redfish-virtualmedia://192.168.122.1/redfish/v1/Systems/1",
			expects: map[string]interface{}{
				"redfish_system_id": "/redfish/v1/Systems/1",
				"redfish_verify_ca": nil,
			},
		},
		{
			Scenario:                       "idrac virtual media without system ID, verification disabled",
			input:                          "idrac-virtualmedia://192.168.122.1/redfish/v1/",
			disableCertificateVerification: true,
			expects: map[string]interface{}{
				"redfish_system_id": nil,
				"redfish_verify_ca": false,
			},
		},
		{
			Scenario: "redfish uefihttp, verification enabled",
			input:    "redfish-uefihttp://192.168.122.1/redfish/v1/Systems/1",
			expects: map[string]interface{}{
				"redfish_system_id": "/redfish/v1/Systems/1",
				"redfish_verify_ca": nil,
			},
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			acc, err := NewAccessDetails(tc.input, tc.disableCertificateVerification)
			if err != nil {
				t.Fatalf("unexpected parse error: %v", err)
			}
			settings := acc.DriverInfoSettings()
			if !reflect.DeepEqual(settings, tc.expects) {
				t.Fatalf("unexpected settings: %#v, expected %#v", settings, tc.expects)
			}
			// The settings are part of the DriverInfo, except for the nil ones.
			di := acc.DriverInfo(Credentials{})
			for key, value := range settings {
				diValue, ok := di[key]
				if value == nil && ok {
					t.Fatalf("key %v is nil in the settings but present in DriverInfo: %v", key, diValue)
				}
				if value != nil && (!ok || diValue != value) {
					t.Fatalf("key %v: DriverInfo has %v (present: %v), settings have %v", key, diValue, ok, value)
				}
			}
		})
	}
}

func TestUnknownType(t *testing.T) {
	acc, err := NewAccessDetails("foo://192.168.122.1", false)
	if err == nil || acc != nil {
		t.Fatalf("unexpected parse success")
	}
}
