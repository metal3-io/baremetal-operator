package ironic

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/nodes"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/ports"
	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/metal3-io/baremetal-operator/pkg/hardwareutils/bmc"
	"github.com/metal3-io/baremetal-operator/pkg/imageprovider"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner/ironic/clients"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner/ironic/testserver"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRegisterNoMAC(t *testing.T) {
	// Create a host without a bootMACAddress and with a BMC that
	// requires one.
	host := makeHost()
	host.Spec.BMC.Address = "test-needs-mac://"
	host.Spec.BootMACAddress = ""
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	ironic := testserver.NewIronic(t).NoNode(host.Namespace + nameSeparator + host.Name).NoNode(host.Name)
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Contains(t, result.ErrorMessage, "requires a BootMACAddress")
}

func TestRegisterMACOptional(t *testing.T) {
	// Create a host without a bootMACAddress and with a BMC that
	// does not require one.
	host := makeHost()
	host.Spec.BootMACAddress = ""

	// Set up ironic server to return the node
	ironic := testserver.NewIronic(t).
		WithDrivers().
		Node(nodes.Node{
			Name: host.Namespace + nameSeparator + host.Name,
			UUID: host.Status.Provisioning.ID,
		}).NodeUpdate(nodes.Node{
		UUID: host.Status.Provisioning.ID,
	})
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
}

func TestRegisterNoMACInspectionDisabled(t *testing.T) {
	// Create a host whose BMC driver does not inherently require a MAC and
	// without a bootMACAddress, but with inspection disabled. A MAC is then
	// required because it cannot be discovered through inspection.
	host := makeHost()
	host.Spec.BootMACAddress = ""
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	ironic := testserver.NewIronic(t).NoNode(host.Namespace + nameSeparator + host.Name).NoNode(host.Name)
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{DisableInspection: true}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Contains(t, result.ErrorMessage, "requires a BootMACAddress")
}

func TestRegisterCreateNode(t *testing.T) {
	// Create a host without a bootMACAddress and with a BMC that
	// does not require one.
	host := makeHost()
	host.Spec.BootMACAddress = ""
	host.Spec.Image = nil
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	var createdNode *nodes.Node

	createCallback := func(node nodes.Node) {
		createdNode = &node
	}

	ironic := testserver.NewIronic(t).WithDrivers().CreateNodes(createCallback).NoNode(host.Namespace + nameSeparator + host.Name).NoNode(host.Name)
	ironic.AddDefaultResponse("/v1/nodes/node-0", "PATCH", http.StatusOK, "{}")
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.NotEmpty(t, createdNode.UUID)
	assert.Equal(t, createdNode.UUID, provID)
	assert.Empty(t, createdNode.DeployInterface)
	assert.Equal(t, "agent", createdNode.InspectInterface)
}

func TestRegisterCreateNodeFastInspection(t *testing.T) {
	host := makeHost()
	host.Spec.BMC.Address = "redfish://192.168.122.1/redfish/v1/Systems/1"
	host.Spec.BootMACAddress = ""
	host.Spec.Image = nil
	host.Status.Provisioning.ID = ""

	var createdNode *nodes.Node

	createCallback := func(node nodes.Node) {
		createdNode = &node
	}

	ironic := testserver.NewIronic(t).WithDrivers().CreateNodes(createCallback).NoNode(host.Namespace + nameSeparator + host.Name).NoNode(host.Name)
	ironic.AddDefaultResponse("/v1/nodes/node-0", "PATCH", http.StatusOK, "{}")
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		InspectionMode: metal3api.InspectionModeFast,
	}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.NotEmpty(t, createdNode.UUID)
	assert.Equal(t, createdNode.UUID, provID)
	assert.Equal(t, "redfish", createdNode.InspectInterface)
}

func TestRegisterFastInspectionUnsupported(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = ""
	host.Status.Provisioning.ID = ""

	ironic := testserver.NewIronic(t).NoNode(host.Namespace + nameSeparator + host.Name).NoNode(host.Name)
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		InspectionMode: metal3api.InspectionModeFast,
	}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Contains(t, result.ErrorMessage, "does not support fast (out-of-band) inspection")
}

func TestRegisterCreateNodeInspectionDisabled(t *testing.T) {
	testCases := []struct {
		Scenario          string
		InspectInterfaces map[string][]string
		ExpectedInterface string
	}{
		{
			Scenario:          "no-inspect enabled",
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
			ExpectedInterface: "no-inspect",
		},
		{
			Scenario:          "no-inspect not enabled",
			InspectInterfaces: map[string][]string{"test": {"agent", "redfish"}},
			ExpectedInterface: "agent",
		},
		{
			Scenario:          "no-inspect only enabled for another driver",
			InspectInterfaces: map[string][]string{"test": {"agent"}, "ipmi": {"agent", "no-inspect"}},
			ExpectedInterface: "agent",
		},
		{
			Scenario:          "driver without any inspect interface enabled",
			InspectInterfaces: map[string][]string{"test": nil},
			ExpectedInterface: "agent",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := makeHost()
			// A MAC is required when inspection is disabled
			host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
			host.Spec.Image = nil
			host.Status.Provisioning.ID = "" // so we don't lookup by uuid

			var createdNode *nodes.Node
			createdPorts := []ports.Port{}

			createCallback := func(node nodes.Node) {
				createdNode = &node
			}

			ironic := testserver.NewIronic(t).CreateNodes(createCallback).NoNode(host.Namespace + nameSeparator + host.Name).NoNode(host.Name)
			ironic.AddDefaultResponse("/v1/nodes/node-0", "PATCH", http.StatusOK, "{}")
			ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
			ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)
			ironic.Start()
			defer ironic.Stop()

			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			require.NoError(t, err)
			prov.availableFeatures.InspectInterfaces = tc.InspectInterfaces

			result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{DisableInspection: true}, false, false)
			require.NoError(t, err)
			assert.Empty(t, result.ErrorMessage)
			// The enabled interfaces come with the client, so Register
			// does not call the drivers API.
			assert.NotContains(t, ironic.Requests, "/v1/drivers")
			require.NotNil(t, createdNode)
			assert.Equal(t, tc.ExpectedInterface, createdNode.InspectInterface)
		})
	}
}

func TestRegisterExistingNodeInspectionDisabled(t *testing.T) {
	testCases := []struct {
		Scenario          string
		ProvisionState    nodes.ProvisionState
		NodeDriver        string // the driver of the BMC ("test") if empty
		InspectInterface  string
		DisableInspection bool
		InspectInterfaces map[string][]string
		ExpectedInterface string // empty if the interface must not be changed
	}{
		{
			Scenario:          "manageable",
			ProvisionState:    nodes.Manageable,
			InspectInterface:  "agent",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
			ExpectedInterface: "no-inspect",
		},
		{
			Scenario:          "enroll",
			ProvisionState:    nodes.Enroll,
			InspectInterface:  "agent",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
			ExpectedInterface: "no-inspect",
		},
		{
			Scenario:          "available",
			ProvisionState:    nodes.Available,
			InspectInterface:  "agent",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
			ExpectedInterface: "no-inspect",
		},
		{
			Scenario:          "active, changing interfaces is not allowed",
			ProvisionState:    nodes.Active,
			InspectInterface:  "agent",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
		},
		{
			Scenario:          "verifying, changing interfaces is not allowed",
			ProvisionState:    nodes.Verifying,
			InspectInterface:  "agent",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
		},
		{
			Scenario:          "inspect wait, inspection is running",
			ProvisionState:    nodes.InspectWait,
			InspectInterface:  "agent",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
		},
		{
			Scenario:          "no-inspect only enabled for the BMC driver",
			ProvisionState:    nodes.Manageable,
			NodeDriver:        "ipmi",
			InspectInterface:  "agent",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}, "ipmi": {"agent"}},
		},
		{
			Scenario:          "no-inspect not enabled",
			ProvisionState:    nodes.Manageable,
			InspectInterface:  "agent",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent"}},
		},
		{
			Scenario:          "inspection enabled",
			ProvisionState:    nodes.Manageable,
			InspectInterface:  "agent",
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
		},
		{
			Scenario:          "already no-inspect",
			ProvisionState:    nodes.Manageable,
			InspectInterface:  "no-inspect",
			DisableInspection: true,
			InspectInterfaces: map[string][]string{"test": {"agent", "no-inspect"}},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := makeHost()
			host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"

			createCallback := func(node nodes.Node) {
				t.Fatal("create callback should not be invoked for existing node")
			}

			nodeDriver := tc.NodeDriver
			if nodeDriver == "" {
				nodeDriver = "test"
			}

			ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(nodes.Node{
				Name:             host.Namespace + nameSeparator + host.Name,
				UUID:             host.Status.Provisioning.ID,
				Driver:           nodeDriver,
				ProvisionState:   string(tc.ProvisionState),
				InspectInterface: tc.InspectInterface,
			}).NodeUpdate(nodes.Node{
				UUID:           host.Status.Provisioning.ID,
				ProvisionState: string(tc.ProvisionState),
			}).WithNodeStatesProvisionUpdate(host.Status.Provisioning.ID)
			createdPorts := []ports.Port{}
			ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
			ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)
			ironic.Start()
			defer ironic.Stop()

			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			require.NoError(t, err)
			prov.availableFeatures.InspectInterfaces = tc.InspectInterfaces

			result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{DisableInspection: tc.DisableInspection}, false, false)
			require.NoError(t, err)
			assert.Empty(t, result.ErrorMessage)
			assert.NotContains(t, ironic.Requests, "/v1/drivers")

			// Register can send more than one PATCH for an existing
			// node, so check all of them.
			var changedInterfaces []any
			for _, updates := range ironic.GetNodeUpdateRequestsFor(host.Status.Provisioning.ID) {
				for _, update := range updates {
					if update.Path == "/inspect_interface" {
						changedInterfaces = append(changedInterfaces, update.Value)
					}
				}
			}
			if tc.ExpectedInterface == "" {
				assert.Empty(t, changedInterfaces)
			} else {
				assert.Equal(t, []any{tc.ExpectedInterface}, changedInterfaces)
			}
		})
	}
}

func TestRegisterExistingNode(t *testing.T) {
	// Create a host without a bootMACAddress and with a BMC that
	// does not require one.
	host := makeHost()
	host.Spec.BootMACAddress = ""
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	createCallback := func(node nodes.Node) {
		t.Fatal("create callback should not be invoked for existing node")
	}

	ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(nodes.Node{
		Name: host.Namespace + nameSeparator + host.Name,
		UUID: "uuid",
	}).NodeUpdate(
		nodes.Node{
			UUID: "uuid",
		})
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "uuid", provID)
}

func TestRegisterExistingNodeNameUpdate(t *testing.T) {
	// Create a host without a bootMACAddress and with a BMC that
	// does not require one.
	host := makeHost()
	host.Spec.BootMACAddress = ""
	host.Status.Provisioning.ID = "uuid"

	ironic := testserver.NewIronic(t).
		Node(
			nodes.Node{
				Name: host.Name,
				UUID: "uuid",
			}).
		NodeUpdate(
			nodes.Node{
				Name: host.Namespace + nameSeparator + host.Name,
				UUID: "uuid",
			})
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.False(t, result.Dirty)
}

func TestRegisterExistingNodeContinue(t *testing.T) {
	statuses := []nodes.ProvisionState{
		nodes.Manageable,
		nodes.Available,
		nodes.Active,
		nodes.DeployWait,
		nodes.Deploying,
		nodes.DeployFail,
		nodes.DeployDone,
		nodes.Deleting,
		nodes.Deleted,
		nodes.Cleaning,
		nodes.CleanWait,
		nodes.CleanFail,
		nodes.Error,
		nodes.Rebuild,
		nodes.Inspecting,
		nodes.InspectFail,
		nodes.InspectWait,
		nodes.Adopting,
		nodes.AdoptFail,
		nodes.Rescue,
		nodes.RescueFail,
		nodes.Rescuing,
		nodes.UnrescueFail,
	}
	clean := true

	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			// Create a host without a bootMACAddress and with a BMC that
			// does not require one.
			host := makeHost()
			host.Spec.BootMACAddress = ""
			host.Status.Provisioning.ID = "" // so we don't lookup by uuid

			createCallback := func(node nodes.Node) {
				t.Fatal("create callback should not be invoked for existing node")
			}

			ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(nodes.Node{
				Name:           host.Namespace + nameSeparator + host.Name,
				UUID:           "uuid", // to match status in host
				ProvisionState: string(status),
				AutomatedClean: &clean,
				DriverInfo: map[string]any{
					"deploy_kernel":  "http://deploy.test/ipa.kernel",
					"deploy_ramdisk": "http://deploy.test/ipa.initramfs",
					"test_address":   "test.bmc",
					"test_username":  "",
					"test_password":  "******", // ironic returns a placeholder
					"test_port":      "42",
				},
				Properties: map[string]any{"capabilities": ""},
			}).NodeUpdate(nodes.Node{
				UUID: "uuid",
			})
			ironic.Start()
			defer ironic.Stop()

			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			if err != nil {
				t.Fatalf("could not create provisioner: %s", err)
			}

			result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
			if err != nil {
				t.Fatalf("error from Register: %s", err)
			}
			assert.Empty(t, result.ErrorMessage)
			assert.False(t, result.Dirty)
			assert.Empty(t, ironic.GetLastNodeUpdateRequestFor("uuid"))
		})
	}
}

func TestRegisterExistingSteadyStateNoUpdate(t *testing.T) {
	liveFormat := "live-iso"
	imageTypes := []struct {
		DeployInterface string
		Image           *metal3api.Image
		HasCustomDeploy bool
		InstanceInfo    map[string]any
		DriverInfo      map[string]any
		ProvisionState  string
	}{
		{
			DeployInterface: "",
			InstanceInfo: map[string]any{
				"capabilities": map[string]any{},
			},
			DriverInfo: map[string]any{
				"deploy_kernel":  "http://deploy.test/ipa.kernel",
				"deploy_ramdisk": "http://deploy.test/ipa.initramfs",
				"test_address":   "test.bmc",
				"test_username":  "",
				"test_password":  "******", // ironic returns a placeholder
				"test_port":      "42",
			},
		},
		{
			Image: &metal3api.Image{
				URL:          "theimage",
				Checksum:     "thechecksum",
				ChecksumType: "auto",
			},
			InstanceInfo: map[string]any{
				"image_source":   "theimage",
				"image_checksum": "thechecksum",
				"capabilities":   map[string]any{},
			},
			DriverInfo: map[string]any{
				"force_persistent_boot_device": "Default",
				"deploy_kernel":                "http://deploy.test/ipa.kernel",
				"deploy_ramdisk":               "http://deploy.test/ipa.initramfs",
				"test_address":                 "test.bmc",
				"test_username":                "",
				"test_password":                "******", // ironic returns a placeholder
				"test_port":                    "42",
			},
		},
		{
			Image: &metal3api.Image{
				URL:          "theimage",
				Checksum:     "thechecksum",
				ChecksumType: "sha256",
			},
			InstanceInfo: map[string]any{
				"image_source":        "theimage",
				"image_os_hash_algo":  "sha256",
				"image_os_hash_value": "thechecksum",
				"capabilities":        map[string]any{},
			},
			DriverInfo: map[string]any{
				"force_persistent_boot_device": "Default",
				"deploy_kernel":                "http://deploy.test/ipa.kernel",
				"deploy_ramdisk":               "http://deploy.test/ipa.initramfs",
				"test_address":                 "test.bmc",
				"test_username":                "",
				"test_password":                "******", // ironic returns a placeholder
				"test_port":                    "42",
			},
		},
		{
			DeployInterface: "ramdisk",
			Image: &metal3api.Image{
				URL:        "theimage",
				DiskFormat: &liveFormat,
			},
			InstanceInfo: map[string]any{
				"boot_iso":     "theimage",
				"capabilities": map[string]any{},
			},
			DriverInfo: map[string]any{
				"force_persistent_boot_device": "Default",
				"deploy_kernel":                "http://deploy.test/ipa.kernel",
				"deploy_ramdisk":               "http://deploy.test/ipa.initramfs",
				"test_address":                 "test.bmc",
				"test_username":                "",
				"test_password":                "******", // ironic returns a placeholder
				"test_port":                    "42",
			},
		},
		{
			DeployInterface: "custom-agent",
			HasCustomDeploy: true,
			InstanceInfo: map[string]any{
				"capabilities": map[string]any{},
			},
			DriverInfo: map[string]any{
				"force_persistent_boot_device": "Default",
				"deploy_kernel":                "http://deploy.test/ipa.kernel",
				"deploy_ramdisk":               "http://deploy.test/ipa.initramfs",
				"test_address":                 "test.bmc",
				"test_username":                "",
				"test_password":                "******", // ironic returns a placeholder
				"test_port":                    "42",
			},
		},
		// NOTE(dtantsur): This is a corner case. If the node is active, do not change any instance information until it's deprovisioned.
		// Otherwise, clean up may not work correctly (and updates to deploy_interface will be rejected anyway).
		{
			ProvisionState: string(nodes.Active),
			Image: &metal3api.Image{
				URL:        "theimage",
				DiskFormat: &liveFormat,
			},
			InstanceInfo: map[string]any{
				"image_source":        "theimage",
				"image_os_hash_algo":  "md5",
				"image_os_hash_value": "thechecksum",
				"image_checksum":      "thechecksum",
				"capabilities":        map[string]any{},
			},
			DriverInfo: map[string]any{
				"force_persistent_boot_device": "Default",
				"deploy_kernel":                "http://deploy.test/ipa.kernel",
				"deploy_ramdisk":               "http://deploy.test/ipa.initramfs",
				"test_address":                 "test.bmc",
				"test_username":                "",
				"test_password":                "******", // ironic returns a placeholder
				"test_port":                    "42",
			},
		},
	}
	clean := true

	for _, imageType := range imageTypes {
		t.Run(imageType.DeployInterface, func(t *testing.T) {
			// Create a host without a bootMACAddress and with a BMC that
			// does not require one.
			host := makeHost()
			host.Spec.BootMACAddress = ""
			host.Status.Provisioning.ID = "" // so we don't lookup by uuid

			createCallback := func(node nodes.Node) {
				t.Fatal("create callback should not be invoked for existing node")
			}

			provisionState := imageType.ProvisionState
			if provisionState == "" {
				provisionState = string(nodes.Manageable)
			}
			ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(nodes.Node{
				Name:            host.Namespace + nameSeparator + host.Name,
				UUID:            "uuid", // to match status in host
				ProvisionState:  provisionState,
				AutomatedClean:  &clean,
				InstanceUUID:    string(host.UID),
				DeployInterface: imageType.DeployInterface,
				InstanceInfo:    imageType.InstanceInfo,
				DriverInfo:      imageType.DriverInfo,
				Properties:      map[string]any{"capabilities": ""},
			}).NodeUpdate(nodes.Node{
				UUID: "uuid",
			})
			ironic.Start()
			defer ironic.Stop()

			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			if err != nil {
				t.Fatalf("could not create provisioner: %s", err)
			}

			data := provisioner.ManagementAccessData{CurrentImage: imageType.Image, HasCustomDeploy: imageType.HasCustomDeploy}
			result, _, err := prov.Register(t.Context(), data, false, false)
			if err != nil {
				t.Fatalf("error from Register: %s", err)
			}
			assert.Empty(t, result.ErrorMessage)
			assert.False(t, result.Dirty)
			assert.Empty(t, ironic.GetLastNodeUpdateRequestFor("uuid"))
		})
	}
}

func TestRegisterLiveISOAdoptionInfo(t *testing.T) {
	liveFormat := "live-iso"
	liveISO := &metal3api.Image{URL: "http://images.test/live.iso", DiskFormat: &liveFormat}
	rawImage := &metal3api.Image{URL: "http://images.test/disk.img", Checksum: "thechecksum", ChecksumType: "sha256"}

	testCases := []struct {
		name            string
		image           *metal3api.Image
		hasCustomDeploy bool
		state           metal3api.ProvisioningState
		provisionState  nodes.ProvisionState
		instanceInfo    map[string]any
		expectBootISO   bool
	}{
		{
			name:           "provisioned live ISO, manageable after re-registration",
			image:          liveISO,
			state:          metal3api.StateProvisioned,
			provisionState: nodes.Manageable,
			expectBootISO:  true,
		},
		{
			name:           "provisioned live ISO, adoption failed",
			image:          liveISO,
			state:          metal3api.StateProvisioned,
			provisionState: nodes.AdoptFail,
			expectBootISO:  true,
		},
		{
			name:           "externally provisioned live ISO",
			image:          liveISO,
			state:          metal3api.StateExternallyProvisioned,
			provisionState: nodes.Manageable,
			expectBootISO:  true,
		},
		{
			name:           "deprovisioning live ISO, adoption failed",
			image:          liveISO,
			state:          metal3api.StateDeprovisioning,
			provisionState: nodes.AdoptFail,
			expectBootISO:  true,
		},
		{
			name:           "deprovisioning live ISO, manageable",
			image:          liveISO,
			state:          metal3api.StateDeprovisioning,
			provisionState: nodes.Manageable,
		},
		{
			name:           "provisioned live ISO, boot_iso already set",
			image:          liveISO,
			state:          metal3api.StateProvisioned,
			provisionState: nodes.Manageable,
			instanceInfo:   map[string]any{"boot_iso": liveISO.URL},
		},
		{
			name:           "provisioning live ISO",
			image:          liveISO,
			state:          metal3api.StateProvisioning,
			provisionState: nodes.Manageable,
		},
		{
			name:           "provisioned raw image",
			image:          rawImage,
			state:          metal3api.StateProvisioned,
			provisionState: nodes.Manageable,
		},
		{
			name:            "provisioned custom deploy",
			image:           liveISO,
			hasCustomDeploy: true,
			state:           metal3api.StateProvisioned,
			provisionState:  nodes.Manageable,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			host := makeHost()
			host.Status.Provisioning.ID = "uuid"

			deployInterface := ""
			if tc.image.IsLiveISO() {
				deployInterface = "ramdisk"
			}
			if tc.hasCustomDeploy {
				deployInterface = "custom-agent"
			}

			node := nodes.Node{
				Name:            host.Namespace + nameSeparator + host.Name,
				UUID:            "uuid",
				ProvisionState:  string(tc.provisionState),
				DeployInterface: deployInterface,
				InstanceInfo:    tc.instanceInfo,
			}
			// Like Ironic, answer the update with the node itself, so that
			// Register keeps seeing the same provision state.
			ironic := testserver.NewIronic(t).Node(node).NodeUpdate(node)
			ironic.Start()
			defer ironic.Stop()

			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			require.NoError(t, err)

			data := provisioner.ManagementAccessData{
				State:           tc.state,
				CurrentImage:    tc.image,
				HasCustomDeploy: tc.hasCustomDeploy,
			}
			result, _, err := prov.Register(t.Context(), data, false, false)
			require.NoError(t, err)
			assert.Empty(t, result.ErrorMessage)

			var bootISO *nodes.UpdateOperation
			for _, update := range ironic.GetLastNodeUpdateRequestFor("uuid") {
				if update.Path == "/instance_info/boot_iso" {
					bootISO = &update
				}
				assert.NotEqual(t, "/deploy_interface", update.Path, "deploy_interface must not change")
			}
			if tc.expectBootISO {
				require.NotNil(t, bootISO, "expected boot_iso in the node update")
				assert.Equal(t, nodes.AddOp, bootISO.Op)
				assert.Equal(t, liveISO.URL, bootISO.Value)
			} else {
				assert.Nil(t, bootISO, "unexpected boot_iso in the node update")
			}
		})
	}
}

func TestRegisterExistingNodeWaiting(t *testing.T) {
	statuses := []nodes.ProvisionState{
		nodes.Enroll,
		nodes.Verifying,
		nodes.Manageable,
		nodes.Inspecting,
	}

	for _, status := range statuses {
		t.Run(string(status), func(t *testing.T) {
			// Create a host without a bootMACAddress and with a BMC that
			// does not require one.
			host := makeHost()
			host.Spec.BootMACAddress = ""
			host.Status.Provisioning.ID = "uuid"

			createCallback := func(node nodes.Node) {
				t.Fatal("create callback should not be invoked for existing node")
			}

			node := nodes.Node{
				Name:           host.Namespace + nameSeparator + host.Name,
				UUID:           "uuid", // to match status in host
				ProvisionState: string(status),
				DriverInfo: map[string]any{
					"deploy_kernel":  "http://deploy.test/ipa.kernel",
					"deploy_ramdisk": "http://deploy.test/ipa.initramfs",
					"test_address":   "test.bmc",
					"test_username":  "",
					"test_password":  "******", // ironic returns a placeholder
					"test_port":      "42",
				},
				Properties: map[string]any{"capabilities": ""},
			}
			ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(node).NodeUpdate(nodes.Node{
				UUID: "uuid",
			}).WithNodeStatesProvisionUpdate(node.UUID)
			ironic.Start()
			defer ironic.Stop()

			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			if err != nil {
				t.Fatalf("could not create provisioner: %s", err)
			}

			result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
			if err != nil {
				t.Fatalf("error from Register: %s", err)
			}
			assert.Empty(t, result.ErrorMessage)

			switch status {
			case nodes.Manageable:
				assert.False(t, result.Dirty)
				updates := ironic.GetLastNodeUpdateRequestFor("uuid")
				assert.Len(t, updates, 1)
				assert.Equal(t, "/automated_clean", updates[0].Path)
				assert.Equal(t, true, updates[0].Value)

			case nodes.Inspecting:
				assert.False(t, result.Dirty)

			default:
				assert.True(t, result.Dirty)
			}
		})
	}
}

func TestRegisterNewCredentials(t *testing.T) {
	// Create a host without a bootMACAddress and with a BMC that
	// does not require one.
	host := makeHost()
	host.Spec.BootMACAddress = ""
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	ironic := testserver.NewIronic(t).
		Node(
			nodes.Node{
				Name:           host.Namespace + nameSeparator + host.Name,
				ProvisionState: string(nodes.Verifying),
				UUID:           "uuid",
			}).
		NodeUpdate(
			nodes.Node{
				Name:           host.Namespace + nameSeparator + host.Name,
				ProvisionState: string(nodes.Verifying),
				UUID:           "uuid",
				DriverInfo: map[string]any{
					"test_address": "test.bmc",
				},
			})
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, true, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "uuid", provID)

	updates := ironic.GetLastNodeUpdateRequestFor("uuid")
	assert.Equal(t, "/driver_info", updates[0].Path)
	newValues, ok := updates[0].Value.(map[string]any)
	require.True(t, ok, "expected to be a map")
	assert.Equal(t, "test.bmc", newValues["test_address"])
}

func TestRegisterLinkExistingIronicNodeByMAC(t *testing.T) {
	// Create an Ironic node, and then create a host with a matching MAC
	// Test to see if the node was found, and if the link is made

	existingNode := nodes.Node{
		UUID: "33ce8659-7400-4c68-9535-d10766f07a58",
	}

	existingNodePort := ports.Port{
		NodeUUID: existingNode.UUID,
		Address:  "11:11:11:11:11:11",
	}

	createCallback := func(node nodes.Node) {
		t.Fatal("create callback should not be invoked for existing node")
	}

	ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(existingNode).Port(existingNodePort)
	ironic.AddDefaultResponse("/v1/nodes/myns"+nameSeparator+"myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/"+existingNode.UUID, "PATCH", http.StatusOK, "{\"uuid\": \"33ce8659-7400-4c68-9535-d10766f07a58\"}")
	ironic.Start()
	defer ironic.Stop()

	host := makeHost()
	host.Spec.BootMACAddress = "11:11:11:11:11:11"
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.NotEmpty(t, provID)
}

func TestRegisterExistingPortWithWrongUUID(t *testing.T) {
	// Create a node, and a port.  The port has a node uuid that doesn't match the node.
	// Register should return an error.

	existingNode := nodes.Node{
		UUID: "33ce8659-7400-4c68-9535-d10766f07a58",
	}

	existingNodePort := ports.Port{
		NodeUUID: "random-wrong-id",
		Address:  "11:11:11:11:11:11",
	}

	createCallback := func(node nodes.Node) {
		t.Fatal("create callback should not be invoked for existing node")
	}

	ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(existingNode).Port(existingNodePort)
	ironic.AddDefaultResponse("/v1/nodes/myns"+nameSeparator+"myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/random-wrong-id", "GET", http.StatusNotFound, "")
	ironic.Start()
	defer ironic.Stop()

	host := makeHost()
	host.Spec.BootMACAddress = "11:11:11:11:11:11"
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	_, _, err = prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	expected := "failed to find existing host: port 11:11:11:11:11:11 exists but linked node random-wrong-id doesn't:"
	assert.ErrorContains(t, err, expected)
}

func TestRegisterExistingPortButHasName(t *testing.T) {
	// Create a node, and a port.
	// The port is linked to the node.
	// The port address matches the BMH BootMACAddress.
	// The node has a name, and the name doesn't match the BMH.
	// Register should return an error.

	existingNode := nodes.Node{
		UUID: "33ce8659-7400-4c68-9535-d10766f07a58",
		Name: "wrong-name",
	}

	existingNodePort := ports.Port{
		NodeUUID: existingNode.UUID,
		Address:  "11:11:11:11:11:11",
	}

	createCallback := func(node nodes.Node) {
		t.Fatal("create callback should not be invoked for existing node")
	}

	ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(existingNode).Port(existingNodePort)
	ironic.AddDefaultResponse("/v1/nodes/myns"+nameSeparator+"myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/myhost", "GET", http.StatusNotFound, "")
	ironic.Start()
	defer ironic.Stop()

	host := makeHost()
	host.Spec.BootMACAddress = "11:11:11:11:11:11"
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	res, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	require.NoError(t, err)
	assert.Equal(t, "MAC address 11:11:11:11:11:11 conflicts with existing node wrong-name", res.ErrorMessage)
}

func TestRegisterAddTwoHostsWithSameMAC(t *testing.T) {
	existingNode := nodes.Node{
		UUID: "33ce8659-7400-4c68-9535-d10766f07a58",
		Name: "myns" + nameSeparator + "myhost",
	}

	existingNodePort := ports.Port{
		NodeUUID: existingNode.UUID,
		Address:  "11:11:11:11:11:11",
	}

	createCallback := func(node nodes.Node) {
		t.Fatal("create callback should not be invoked for existing node")
	}

	ironic := testserver.NewIronic(t).CreateNodes(createCallback).Node(existingNode).NodeUpdate(nodes.Node{
		UUID: "33ce8659-7400-4c68-9535-d10766f07a58",
	}).Port(existingNodePort)
	ironic.Start()
	defer ironic.Stop()

	host := makeHost()
	// This value is different than the port that actually exists
	host.Spec.BootMACAddress = "22:22:22:22:22:22"
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	// MAC address value is different than the port that actually exists
	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.NotEmpty(t, provID)
}

func TestRegisterUnsupportedSecureBoot(t *testing.T) {
	// Create a host without a bootMACAddress and with a BMC that
	// requires one.
	host := makeHost()
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	ironic := testserver.NewIronic(t).NoNode("myns" + nameSeparator + host.Name).NoNode(host.Name)
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{BootMode: metal3api.UEFISecureBoot}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Contains(t, result.ErrorMessage, "does not support secure boot")
}

func TestRegisterUnsupportedDriverWithoutProvNet(t *testing.T) {
	host := makeHost()
	host.Status.Provisioning.ID = "" // so we don't lookup by uuid

	ironic := testserver.NewIronic(t).NoNode("myns" + nameSeparator + host.Name).NoNode(host.Name)
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}
	prov.config.provNetDisabled = true

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Contains(t, result.ErrorMessage, "requires a provisioning network")
}

func TestRegisterNoBMCDetails(t *testing.T) {
	ironic := testserver.NewIronic(t)
	ironic.Start()
	defer ironic.Stop()

	host := makeHost()
	host.Spec.BMC = metal3api.BMCDetails{}

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Equal(t, "failed to parse BMC address information: missing BMC address", result.ErrorMessage)
}

func TestRegisterMalformedBMCAddress(t *testing.T) {
	ironic := testserver.NewIronic(t)
	ironic.Start()
	defer ironic.Stop()

	host := makeHost()
	host.Spec.BMC = metal3api.BMCDetails{
		Address: "<ipmi://192.168.122.1:6233>",
	}

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Equal(t, "failed to parse BMC address information: failed to parse BMC address information: parse \"<ipmi://192.168.122.1:6233>\": first path segment in URL cannot contain colon", result.ErrorMessage)
}

func TestRegisterUpdateBMCAddressIP(t *testing.T) {
	host := makeHost()
	host.Spec.BMC.Address = "ipmi://192.168.122.10:623"
	host.Status.Provisioning.ID = "uuid"

	ironic := testserver.NewIronic(t).
		Node(nodes.Node{
			Name: host.Namespace + nameSeparator + host.Name,
			UUID: "uuid",
			DriverInfo: map[string]any{
				"ipmi_address":    "192.168.122.1",
				"ipmi_port":       623,
				"ipmi_username":   "",
				"ipmi_password":   "",
				"ipmi_priv_level": "ADMINISTRATOR",
			},
			ProvisionState: string(nodes.Verifying),
		}).NodeUpdate(
		nodes.Node{
			Name: host.Namespace + nameSeparator + host.Name,
			UUID: "uuid",
			DriverInfo: map[string]any{
				"ipmi_address":    "192.168.122.10",
				"ipmi_port":       623,
				"ipmi_username":   "",
				"ipmi_password":   "",
				"ipmi_priv_level": "ADMINISTRATOR",
			},
			ProvisionState: string(nodes.Verifying),
		})

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)

	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "uuid", provID)

	updates := ironic.GetLastNodeUpdateRequestFor("uuid")
	assert.Equal(t, "/driver_info", updates[0].Path)
	newValues, ok := updates[0].Value.(map[string]any)
	require.True(t, ok, "expected to be a map")
	assert.Equal(t, "192.168.122.10", newValues["ipmi_address"])
}

func TestRegisterUpdateBMCAddressProtocol(t *testing.T) {
	host := makeHost()
	host.Spec.BMC.Address = "redfish://192.168.122.1:623"
	host.Spec.BootMACAddress = "11:11:11:11:11:11"
	host.Status.Provisioning.ID = "uuid"

	nodePort := ports.Port{
		NodeUUID: "uuid",
		Address:  "11:11:11:11:11:11",
	}

	ironic := testserver.NewIronic(t).
		Node(nodes.Node{
			Name: host.Namespace + nameSeparator + host.Name,
			UUID: "uuid",
			DriverInfo: map[string]any{
				"ipmi_address":    "192.168.122.1",
				"ipmi_port":       623,
				"ipmi_username":   "",
				"ipmi_password":   "",
				"ipmi_priv_level": "ADMINISTRATOR",
				"ipmi_verify_ca":  false,
			},
			ProvisionState: string(nodes.Verifying),
		}).NodeUpdate(
		nodes.Node{
			Name: host.Namespace + nameSeparator + host.Name,
			UUID: "uuid",
			DriverInfo: map[string]any{
				"redfish_address":   "https://192.168.122.1:443",
				"redfish_username":  "",
				"redfish_password":  "",
				"redfish_system_id": "/redfish/v1/Systems/1/",
				"redfish_verify_ca": false,
			},
			ProvisionState: string(nodes.Verifying),
		}).Port(nodePort)

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)

	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "uuid", provID)

	updates := ironic.GetLastNodeUpdateRequestFor("uuid")
	assert.Equal(t, "/driver_info", updates[0].Path)
	newValues, ok := updates[0].Value.(map[string]any)
	require.True(t, ok, "expected to be a map")
	assert.Equal(t, "https://192.168.122.1:623", newValues["redfish_address"])
}

// The BMC address field in Ironic only holds the host name or IP address, so a
// change to anything else in spec.bmc must still reach driver_info.
func TestRegisterUpdateBMCSettings(t *testing.T) {
	for _, tc := range []struct {
		Scenario                       string
		Address                        string
		DisableCertificateVerification bool
		DriverInfo                     map[string]any
		ExpectedUpdates                []nodes.UpdateOperation
	}{
		{
			Scenario:                       "certificate verification disabled",
			Address:                        "redfish://192.168.122.1/redfish/v1/Systems/1",
			DisableCertificateVerification: true,
			DriverInfo: map[string]any{
				"redfish_address":   "https://192.168.122.1",
				"redfish_username":  "",
				"redfish_password":  "******", // ironic returns a placeholder
				"redfish_system_id": "/redfish/v1/Systems/1",
			},
			ExpectedUpdates: []nodes.UpdateOperation{
				{Op: nodes.AddOp, Path: "/driver_info/redfish_verify_ca", Value: false},
			},
		},
		{
			Scenario: "certificate verification enabled again",
			Address:  "redfish://192.168.122.1/redfish/v1/Systems/1",
			DriverInfo: map[string]any{
				"redfish_address":   "https://192.168.122.1",
				"redfish_username":  "",
				"redfish_password":  "******",
				"redfish_system_id": "/redfish/v1/Systems/1",
				"redfish_verify_ca": false,
			},
			ExpectedUpdates: []nodes.UpdateOperation{
				{Op: nodes.RemoveOp, Path: "/driver_info/redfish_verify_ca"},
			},
		},
		{
			Scenario: "redfish system ID changed",
			Address:  "redfish://192.168.122.1/redfish/v1/Systems/2",
			DriverInfo: map[string]any{
				"redfish_address":   "https://192.168.122.1",
				"redfish_username":  "",
				"redfish_password":  "******",
				"redfish_system_id": "/redfish/v1/Systems/1",
			},
			ExpectedUpdates: []nodes.UpdateOperation{
				{Op: nodes.AddOp, Path: "/driver_info/redfish_system_id", Value: "/redfish/v1/Systems/2"},
			},
		},
		{
			Scenario: "ipmi port changed",
			Address:  "ipmi://192.168.122.1:624",
			DriverInfo: map[string]any{
				"ipmi_address":    "192.168.122.1",
				"ipmi_port":       "623",
				"ipmi_username":   "",
				"ipmi_password":   "******",
				"ipmi_priv_level": "ADMINISTRATOR",
			},
			ExpectedUpdates: []nodes.UpdateOperation{
				{Op: nodes.AddOp, Path: "/driver_info/ipmi_port", Value: "624"},
			},
		},
		{
			Scenario:                       "nothing changed",
			Address:                        "redfish://192.168.122.1/redfish/v1/Systems/1",
			DisableCertificateVerification: true,
			DriverInfo: map[string]any{
				"redfish_address":   "https://192.168.122.1",
				"redfish_username":  "",
				"redfish_password":  "******",
				"redfish_system_id": "/redfish/v1/Systems/1",
				"redfish_verify_ca": false,
			},
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := makeHost()
			host.Spec.BMC.Address = tc.Address
			host.Spec.BMC.DisableCertificateVerification = tc.DisableCertificateVerification
			host.Status.Provisioning.ID = "uuid"

			node := nodes.Node{
				Name:           host.Namespace + nameSeparator + host.Name,
				UUID:           "uuid",
				DriverInfo:     tc.DriverInfo,
				ProvisionState: string(nodes.Verifying),
			}
			ironic := testserver.NewIronic(t).Node(node).NodeUpdate(node)
			ironic.Start()
			defer ironic.Stop()

			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			require.NoError(t, err)

			result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{}, false, false)
			require.NoError(t, err)
			assert.Empty(t, result.ErrorMessage)
			assert.Equal(t, "uuid", provID)

			updates := ironic.GetLastNodeUpdateRequestFor("uuid")
			assert.ElementsMatch(t, tc.ExpectedUpdates, updates)
		})
	}
}

func TestPreprovisioningImageFormats(t *testing.T) {
	ironicEndpoint := "http://ironic.test"
	auth := clients.AuthConfig{Type: clients.NoAuth}

	testCases := []struct {
		Name              string
		Address           string
		PreprovImgEnabled bool
		Expected          []metal3api.ImageFormat
	}{
		{
			Name:     "disabled ipmi",
			Address:  "ipmi://example.test",
			Expected: nil,
		},
		{
			Name:     "disabled virtualmedia",
			Address:  "redfish-virtualmedia://example.test",
			Expected: nil,
		},
		{
			Name:              "enabled ipmi",
			Address:           "ipmi://example.test",
			PreprovImgEnabled: true,
			Expected:          []metal3api.ImageFormat{"initrd"},
		},
		{
			Name:              "enabled virtualmedia",
			Address:           "redfish-virtualmedia://example.test",
			PreprovImgEnabled: true,
			Expected:          []metal3api.ImageFormat{"iso", "initrd"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Name, func(t *testing.T) {
			host := makeHost()
			host.Spec.BMC.Address = tc.Address

			prov, _ := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironicEndpoint, auth)
			prov.config.havePreprovImgBuilder = tc.PreprovImgEnabled

			fmts, err := prov.PreprovisioningImageFormats(context.Background())

			require.NoError(t, err)
			assert.Equal(t, tc.Expected, fmts)
		})
	}
}

func TestSetDeployImage(t *testing.T) {
	isoDriver, _ := bmc.NewAccessDetails("redfish-virtualmedia://example.test/", true)
	pxeDriver, _ := bmc.NewAccessDetails("ipmi://example.test/", true)

	const (
		localKernel  = "http://local.test/ipa.kernel"
		localRamdisk = "http://local.test/ipa.initrd"
		localIso     = "http://local.test/ipa.iso"

		buildKernel  = "http://build.test/ipa.kernel"
		buildRamdisk = "http://build.test/ipa.initrd"
		buildIso     = "http://build.test/ipa.iso"
		kernelParams = "cat meow"

		expectedKernelParams = "%default% cat meow"
	)

	testCases := []struct {
		Scenario           string
		Config             ironicConfig
		Driver             bmc.AccessDetails
		Image              *provisioner.PreprovisioningImage
		ExpectBuild        bool
		ExpectISO          bool
		ExpectPXE          bool
		ExpectNewKernel    bool
		ExpectKernelParams bool
	}{
		{
			Scenario: "iso no imgbuilder",
			Config: ironicConfig{
				havePreprovImgBuilder: false,
				deployKernelURL:       localKernel,
				deployRamdiskURL:      localRamdisk,
				deployISOURL:          localIso,
			},
			Driver:      isoDriver,
			ExpectBuild: false,
			ExpectISO:   true,
			ExpectPXE:   false,
		},
		{
			Scenario: "no imgbuilder no iso",
			Config: ironicConfig{
				havePreprovImgBuilder: false,
				deployKernelURL:       localKernel,
				deployRamdiskURL:      localRamdisk,
			},
			Driver:      isoDriver,
			ExpectBuild: false,
			ExpectISO:   false,
			ExpectPXE:   true,
		},
		{
			Scenario: "pxe no imgbuilder",
			Config: ironicConfig{
				havePreprovImgBuilder: false,
				deployKernelURL:       localKernel,
				deployRamdiskURL:      localRamdisk,
				deployISOURL:          localIso,
			},
			Driver:      pxeDriver,
			ExpectBuild: false,
			ExpectISO:   false,
			ExpectPXE:   true,
		},
		{
			Scenario: "iso no build",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
				deployKernelURL:       localKernel,
				deployRamdiskURL:      localRamdisk,
				deployISOURL:          localIso,
			},
			Driver:    isoDriver,
			ExpectISO: false,
			ExpectPXE: false,
		},
		{
			Scenario: "iso build",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
				deployKernelURL:       localKernel,
				deployRamdiskURL:      localRamdisk,
				deployISOURL:          localIso,
			},
			Driver: isoDriver,
			Image: &provisioner.PreprovisioningImage{
				GeneratedImage: imageprovider.GeneratedImage{
					ImageURL: buildIso,
				},
				Format: metal3api.ImageFormatISO,
			},
			ExpectBuild: true,
			ExpectISO:   true,
			ExpectPXE:   false,
		},
		{
			Scenario: "pxe build",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
				deployKernelURL:       localKernel,
				deployRamdiskURL:      localRamdisk,
				deployISOURL:          localIso,
			},
			Driver: pxeDriver,
			Image: &provisioner.PreprovisioningImage{
				GeneratedImage: imageprovider.GeneratedImage{
					ImageURL: buildRamdisk,
				},
				Format: metal3api.ImageFormatInitRD,
			},
			ExpectBuild: true,
			ExpectISO:   false,
			ExpectPXE:   true,
		},
		{
			Scenario: "pxe build with new kernel and kernel params",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
				deployKernelURL:       localKernel,
				deployRamdiskURL:      localRamdisk,
				deployISOURL:          localIso,
			},
			Driver: pxeDriver,
			Image: &provisioner.PreprovisioningImage{
				GeneratedImage: imageprovider.GeneratedImage{
					ImageURL:          buildRamdisk,
					KernelURL:         buildKernel,
					ExtraKernelParams: kernelParams,
				},
				Format: metal3api.ImageFormatInitRD,
			},
			ExpectBuild:        true,
			ExpectISO:          false,
			ExpectPXE:          true,
			ExpectNewKernel:    true,
			ExpectKernelParams: true,
		},
		{
			Scenario: "pxe iso build",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
				deployKernelURL:       localKernel,
				deployRamdiskURL:      localRamdisk,
				deployISOURL:          localIso,
			},
			Driver: pxeDriver,
			Image: &provisioner.PreprovisioningImage{
				GeneratedImage: imageprovider.GeneratedImage{
					ImageURL: buildIso,
				},
				Format: metal3api.ImageFormatISO,
			},
			ExpectBuild: false,
			ExpectISO:   false,
			ExpectPXE:   false,
		},
		{
			Scenario: "pxe build no kernel",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
				deployISOURL:          localIso,
			},
			Driver: pxeDriver,
			Image: &provisioner.PreprovisioningImage{
				GeneratedImage: imageprovider.GeneratedImage{
					ImageURL: buildRamdisk,
				},
				Format: metal3api.ImageFormatInitRD,
			},
			ExpectISO: false,
			ExpectPXE: false,
		},
		{
			Scenario: "pxe iso build no kernel",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
			},
			Driver: pxeDriver,
			Image: &provisioner.PreprovisioningImage{
				GeneratedImage: imageprovider.GeneratedImage{
					ImageURL: buildRamdisk,
				},
				Format: metal3api.ImageFormatISO,
			},
			ExpectISO: false,
			ExpectPXE: false,
		},
		{
			Scenario: "pxe iso build no initrd",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
				deployKernelURL:       localKernel,
			},
			Driver: pxeDriver,
			Image: &provisioner.PreprovisioningImage{
				GeneratedImage: imageprovider.GeneratedImage{
					ImageURL: buildRamdisk,
				},
				Format: metal3api.ImageFormatISO,
			},
			ExpectISO: false,
			ExpectPXE: false,
		},
		{
			Scenario: "no build no initrd",
			Config: ironicConfig{
				havePreprovImgBuilder: true,
				deployKernelURL:       localKernel,
			},
			Driver:    pxeDriver,
			ExpectISO: false,
			ExpectPXE: false,
		},
		{
			Scenario: "pxe no imgbuilder no pxe",
			Config: ironicConfig{
				havePreprovImgBuilder: false,
				deployISOURL:          localIso,
			},
			Driver:    pxeDriver,
			ExpectISO: false,
			ExpectPXE: false,
		},
		{
			Scenario: "iso no imgbuilder no images",
			Config: ironicConfig{
				havePreprovImgBuilder: false,
			},
			Driver:    isoDriver,
			ExpectISO: false,
			ExpectPXE: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			opts := setDeployImage(tc.Config, tc.Driver, tc.Image)

			switch {
			case tc.ExpectISO:
				if tc.ExpectBuild {
					assert.Equal(t, buildIso, opts["deploy_iso"])
				} else {
					assert.Equal(t, localIso, opts["deploy_iso"])
				}
				assert.Nil(t, opts["deploy_kernel"])
				assert.Nil(t, opts["deploy_ramdisk"])
				assert.Nil(t, opts["kernel_append_params"])
			case tc.ExpectPXE:
				assert.Nil(t, opts["deploy_iso"])
				if tc.ExpectBuild {
					if tc.ExpectNewKernel {
						assert.Equal(t, buildKernel, opts["deploy_kernel"])
					} else {
						assert.Equal(t, localKernel, opts["deploy_kernel"])
					}
					assert.Equal(t, buildRamdisk, opts["deploy_ramdisk"])
				} else {
					assert.Equal(t, localKernel, opts["deploy_kernel"])
					assert.Equal(t, localRamdisk, opts["deploy_ramdisk"])
				}
				if tc.ExpectKernelParams {
					assert.Equal(t, expectedKernelParams, opts["kernel_append_params"])
				} else {
					assert.Nil(t, opts["kernel_append_params"])
				}
			default:
				assert.Nil(t, opts)
			}
		})
	}
}

func TestSetExternalURL(t *testing.T) {
	host := makeHost()
	host.Spec.BMC.Address = "redfish-virtualmedia://[fe80::fc33:62ff:fe83:8a76]:6233"

	ironic := testserver.NewIronic(t).
		Node(nodes.Node{
			Name: host.Namespace + nameSeparator + host.Name,
			UUID: host.Status.Provisioning.ID,
		}).NodeUpdate(nodes.Node{
		UUID: host.Status.Provisioning.ID,
	})

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)

	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	prov.config.externalURL = "XXX"

	driverInfo := make(map[string]any, 0)
	updatedDriverInfo := setExternalURL(prov, driverInfo)

	assert.Equal(t, "XXX", updatedDriverInfo["external_http_url"])
}

func TestSetExternalURLIPv4(t *testing.T) {
	host := makeHost()
	host.Spec.BMC.Address = "redfish-virtualmedia://1.1.1.1:1111"

	ironic := testserver.NewIronic(t).
		Node(nodes.Node{
			Name: host.Namespace + nameSeparator + host.Name,
			UUID: host.Status.Provisioning.ID,
		}).NodeUpdate(nodes.Node{
		UUID: host.Status.Provisioning.ID,
	})

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)

	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	prov.config.externalURL = "XXX"

	driverInfo := make(map[string]any, 0)
	updatedDriverInfo := setExternalURL(prov, driverInfo)

	assert.Nil(t, updatedDriverInfo["external_http_url"])
}

func TestSetExternalURLRemoving(t *testing.T) {
	host := makeHost()
	host.Spec.BMC.Address = "redfish-virtualmedia://1.1.1.1:1111"

	ironic := testserver.NewIronic(t).
		Node(nodes.Node{
			Name: host.Namespace + nameSeparator + host.Name,
			UUID: host.Status.Provisioning.ID,
		}).NodeUpdate(nodes.Node{
		UUID: host.Status.Provisioning.ID,
	})

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)

	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	driverInfo := make(map[string]any)
	driverInfo["external_http_url"] = "non-empty"
	updatedDriverInfo := setExternalURL(prov, driverInfo)

	assert.Nil(t, updatedDriverInfo["external_http_url"])
}

func TestRegisterDisablePowerOff(t *testing.T) {
	// Create a host with disable power off enabled
	host := makeHost()
	host.Spec.DisablePowerOff = true

	// Set up ironic server to return the node
	ironic := testserver.NewIronic(t).
		Node(nodes.Node{
			UUID: host.Status.Provisioning.ID,
		}).NodeUpdate(nodes.Node{
		UUID: host.Status.Provisioning.ID,
	})
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	prov.availableFeatures.MaxVersion = 95

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{DisablePowerOff: true}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Empty(t, result.ErrorMessage)
}

func TestRegisterDisablePowerOffNotAvail(t *testing.T) {
	// Create a host with disable power off enabled
	host := makeHost()

	// Set up ironic server to return the node
	ironic := testserver.NewIronic(t).
		Node(nodes.Node{
			UUID: host.Status.Provisioning.ID,
		}).NodeUpdate(nodes.Node{
		UUID: host.Status.Provisioning.ID,
	})
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	prov.availableFeatures.MaxVersion = 89

	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{DisablePowerOff: true}, false, false)
	if err != nil {
		t.Fatalf("error from Register: %s", err)
	}
	assert.Equal(t, "current ironic version does not support DisablePowerOff, refusing to manage node", result.ErrorMessage)
}

func TestRegisterDeprovisioningNeedsPreprovisioningImage(t *testing.T) {
	// Test that when deprovisioning with cleaning enabled and no
	// PreprovisioningImage available, ErrNeedsPreprovisioningImage is returned
	host := makeHost()
	host.Status.Provisioning.ID = "uuid"

	ironic := testserver.NewIronic(t).
		WithDrivers().
		Node(nodes.Node{
			Name:           host.Namespace + nameSeparator + host.Name,
			UUID:           host.Status.Provisioning.ID,
			ProvisionState: string(nodes.Manageable),
		}).NodeUpdate(nodes.Node{
		UUID: host.Status.Provisioning.ID,
	})
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}
	// Enable preprov image builder
	prov.config.havePreprovImgBuilder = true

	// Test StateDeprovisioning with cleaning enabled (not disabled) and no PreprovisioningImage
	_, _, err = prov.Register(t.Context(), provisioner.ManagementAccessData{
		State:                 metal3api.StateDeprovisioning,
		AutomatedCleaningMode: metal3api.CleaningModeMetadata, // Cleaning enabled
		// No PreprovisioningImage provided
	}, false, false)

	require.Error(t, err)
	assert.ErrorIs(t, err, provisioner.ErrNeedsPreprovisioningImage)
}

func TestRegisterDeprovisioningCleaningDisabledNoPreprovisioningImage(t *testing.T) {
	// Test that when deprovisioning with cleaning disabled,
	// no PreprovisioningImage is required
	host := makeHost()
	host.Status.Provisioning.ID = "uuid"

	ironic := testserver.NewIronic(t).
		WithDrivers().
		Node(nodes.Node{
			Name:           host.Namespace + nameSeparator + host.Name,
			UUID:           host.Status.Provisioning.ID,
			ProvisionState: string(nodes.Manageable),
		}).NodeUpdate(nodes.Node{
		UUID: host.Status.Provisioning.ID,
	})
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nil, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}
	// Enable preprov image builder
	prov.config.havePreprovImgBuilder = true

	// Test StateDeprovisioning with cleaning disabled - should NOT require PreprovisioningImage
	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		State:                 metal3api.StateDeprovisioning,
		AutomatedCleaningMode: metal3api.CleaningModeDisabled, // Cleaning disabled
		// No PreprovisioningImage provided
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
}

// TestRegisterExistingNodeWithHardwareData ensures ports are created from HardwareData
// when re-registering a host that already exists in Ironic.
func TestRegisterExistingNodeWithHardwareData(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
	host.Status.Provisioning.ID = "node-uuid"

	existingNode := nodes.Node{
		Name:           host.Namespace + nameSeparator + host.Name,
		UUID:           "node-uuid",
		ProvisionState: string(nodes.Enroll),
	}

	// Create HardwareData with NIC information
	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{
					{
						MAC: "aa:bb:cc:dd:ee:ff",
						PXE: true,
					},
					{
						MAC: "11:22:33:44:55:66",
						PXE: false,
					},
					{
						MAC: "77:88:99:aa:bb:cc",
						PXE: false,
					},
				},
			},
		},
	}

	// Track created ports
	createdPorts := []ports.Port{}

	ironic := testserver.NewIronic(t).Node(existingNode).NodeUpdate(nodes.Node{
		UUID: "node-uuid",
	})

	// Set up handler to capture port creation
	ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
	ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: hardwareData,
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "node-uuid", provID)

	// Verify that all three ports were created
	assert.Len(t, createdPorts, 3, "Expected 3 ports to be created from HardwareData")

	// Verify port details
	portMACs := make(map[string]bool)
	for _, port := range createdPorts {
		portMACs[port.Address] = port.PXEEnabled
		assert.Equal(t, "node-uuid", port.NodeUUID, "Port should be associated with the correct node")
	}

	// Check that all expected MACs were created with correct PXE settings
	assert.True(t, portMACs["aa:bb:cc:dd:ee:ff"], "Boot MAC should have PXE enabled")
	assert.False(t, portMACs["11:22:33:44:55:66"], "Second NIC should have PXE disabled")
	assert.False(t, portMACs["77:88:99:aa:bb:cc"], "Third NIC should have PXE disabled")
}

// TestRegisterExistingNodeWithoutHardwareData ensures registration works normally
// when HardwareData is not provided (backward compatibility).
func TestRegisterExistingNodeWithoutHardwareData(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = ""
	host.Status.Provisioning.ID = "node-uuid"

	existingNode := nodes.Node{
		Name:           host.Namespace + nameSeparator + host.Name,
		UUID:           "node-uuid",
		ProvisionState: string(nodes.Enroll),
	}

	ironic := testserver.NewIronic(t).Node(existingNode).NodeUpdate(nodes.Node{
		UUID: "node-uuid",
	})

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: nil, // No HardwareData provided
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "node-uuid", provID)
	assert.NotContains(t, ironic.Requests, "/v1/ports")
}

// TestRegisterExistingNodeWithEmptyHardwareData ensures registration works when
// HardwareData exists but has no NIC information.
func TestRegisterExistingNodeWithEmptyHardwareData(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = ""
	host.Status.Provisioning.ID = "node-uuid"

	existingNode := nodes.Node{
		Name:           host.Namespace + nameSeparator + host.Name,
		UUID:           "node-uuid",
		ProvisionState: string(nodes.Enroll),
	}

	// Create HardwareData with no NICs
	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{},
			},
		},
	}

	ironic := testserver.NewIronic(t).Node(existingNode).NodeUpdate(nodes.Node{
		UUID: "node-uuid",
	})

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: hardwareData,
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "node-uuid", provID)
	assert.NotContains(t, ironic.Requests, "/v1/ports")
}

// TestRegisterExistingNodeWrongStateForPortCreate ensures ports are not created
// in transient states.
func TestRegisterExistingNodeWrongStateForPortCreate(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
	host.Status.Provisioning.ID = "node-uuid"

	existingNode := nodes.Node{
		Name:           host.Namespace + nameSeparator + host.Name,
		UUID:           "node-uuid",
		ProvisionState: string(nodes.Inspecting),
	}

	// Create HardwareData with NIC information
	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{
					{
						MAC: "aa:bb:cc:dd:ee:ff",
						PXE: true,
					},
					{
						MAC: "11:22:33:44:55:66",
						PXE: false,
					},
					{
						MAC: "77:88:99:aa:bb:cc",
						PXE: false,
					},
				},
			},
		},
	}

	ironic := testserver.NewIronic(t).Node(existingNode).NodeUpdate(nodes.Node{
		UUID: "node-uuid",
	})

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: hardwareData,
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "node-uuid", provID)
	assert.NotContains(t, ironic.Requests, "/v1/ports")
}

// setupPortHandler is a helper function that creates a port handler for test servers.
// It captures port creation in the provided createdPorts slice.
func setupPortHandler(createdPorts *[]ports.Port) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			// Return empty list of ports for GET requests
			response := map[string][]ports.Port{
				"ports": {},
			}
			responseData, _ := json.Marshal(response)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write(responseData)
			return
		}

		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		var port ports.Port
		if err := json.Unmarshal(body, &port); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		port.UUID = "port-uuid-" + port.Address
		*createdPorts = append(*createdPorts, port)

		response, _ := json.Marshal(port)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write(response)
	}
}

func setupNodeHandlerForRegister(provisionState string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}

		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		var node nodes.Node
		if err := json.Unmarshal(body, &node); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}

		node.UUID = "new-node-uuid"
		node.ProvisionState = provisionState

		response, _ := json.Marshal(node)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		w.Write(response)
	}
}

// TestRegisterNewNodeWithHardwareData tests the scenario where the Ironic DB is dropped
// (node not found) and re-enrollment happens via the ironicNode == nil path.
// This ensures ports are recreated from HardwareData even when the node doesn't exist.
func TestRegisterNewNodeWithHardwareData(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
	// Clear Provisioning.ID - simulating a host that was inspected but node was lost
	host.Status.Provisioning.ID = ""

	// Create HardwareData with NIC information from previous inspection
	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{
					{
						MAC: "aa:bb:cc:dd:ee:ff",
						PXE: true,
					},
					{
						MAC: "11:22:33:44:55:66",
						PXE: false,
					},
					{
						MAC: "77:88:99:aa:bb:cc",
						PXE: false,
					},
				},
			},
		},
	}

	// Track created ports
	createdPorts := []ports.Port{}

	ironic := testserver.NewIronic(t)

	// Return 404 for node lookups (simulating DB drop)
	ironic.AddDefaultResponse("/v1/nodes/myns"+nameSeparator+"myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/myhost", "GET", http.StatusNotFound, "")
	// Return OK for PATCH on the new node
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid", "PATCH", http.StatusOK,
		`{"uuid": "new-node-uuid", "provision_state": "enroll"}`)
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid/states/provision", "PUT", http.StatusAccepted, "{}")

	// Set up handler for node creation (POST)
	ironic.Handler("/v1/nodes", setupNodeHandlerForRegister(string(nodes.Enroll)))

	// Set up handler to capture port creation
	ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
	ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: hardwareData,
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "new-node-uuid", provID)

	// Verify that all three ports were created:
	// - Boot MAC is created during enrollNode
	// - Other two MACs are created by createPortsForNode
	assert.Len(t, createdPorts, 3, "Expected 3 ports to be created: 1 boot MAC + 2 from HardwareData")

	// Verify port details
	portMACs := make(map[string]bool)
	for _, port := range createdPorts {
		portMACs[port.Address] = port.PXEEnabled
		assert.Equal(t, "new-node-uuid", port.NodeUUID, "Port should be associated with the new node")
	}

	// Check that all expected MACs were created with correct PXE settings
	assert.True(t, portMACs["aa:bb:cc:dd:ee:ff"], "Boot MAC should have PXE enabled")
	assert.False(t, portMACs["11:22:33:44:55:66"], "Second NIC should have PXE disabled")
	assert.False(t, portMACs["77:88:99:aa:bb:cc"], "Third NIC should have PXE disabled")
}

// TestRegisterNewNodeWithoutBootMACButWithHardwareData tests re-enrollment when:
// - Ironic DB is dropped (node not found)
// - No boot MAC is configured
// - But HardwareData is present with inspection data
// This ensures all ports from HardwareData are created during enrollment.
func TestRegisterNewNodeWithoutBootMACButWithHardwareData(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = ""    // No boot MAC configured
	host.Status.Provisioning.ID = "" // Clear Provisioning.ID - simulating DB drop

	// Create HardwareData with NIC information from previous inspection
	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{
					{
						MAC: "11:22:33:44:55:66",
						PXE: true,
					},
					{
						MAC: "77:88:99:aa:bb:cc",
						PXE: false,
					},
				},
			},
		},
	}

	// Track created ports
	createdPorts := []ports.Port{}

	ironic := testserver.NewIronic(t)

	// Return 404 for node lookups (simulating DB drop)
	ironic.AddDefaultResponse("/v1/nodes/myns"+nameSeparator+"myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/myhost", "GET", http.StatusNotFound, "")
	// Return OK for PATCH on the new node and PUT on its state
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid", "PATCH", http.StatusOK,
		`{"uuid": "new-node-uuid", "provision_state": "enroll"}`)
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid/states/provision", "PUT", http.StatusAccepted, "{}")

	// Set up handler for node creation (POST)
	ironic.Handler("/v1/nodes", setupNodeHandlerForRegister(string(nodes.Enroll)))

	// Set up handler to capture port creation
	ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
	ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: hardwareData,
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "new-node-uuid", provID)

	// Verify that both ports were created from HardwareData
	// Since no boot MAC is configured, enrollNode doesn't create any ports
	// All ports come from createPortsForNode
	assert.Len(t, createdPorts, 2, "Expected 2 ports to be created from HardwareData")

	// Verify port details
	portMACs := make(map[string]bool)
	for _, port := range createdPorts {
		portMACs[port.Address] = port.PXEEnabled
		assert.Equal(t, "new-node-uuid", port.NodeUUID, "Port should be associated with the new node")
	}

	// Check that all expected MACs were created with correct PXE settings
	assert.True(t, portMACs["11:22:33:44:55:66"], "First NIC should have PXE enabled")
	assert.False(t, portMACs["77:88:99:aa:bb:cc"], "Second NIC should have PXE disabled")
}

// TestRegisterNewNodeWithLLDPData tests that ports created from HardwareData
// with LLDP information get local_link_connection set from the LLDP data.
func TestRegisterNewNodeWithLLDPData(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
	host.Status.Provisioning.ID = ""

	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{
					{
						MAC:  "aa:bb:cc:dd:ee:ff",
						PXE:  true,
						Name: "eth0",
						LLDP: &metal3api.LLDP{
							SwitchID:         "00:11:22:33:44:55",
							PortID:           "Eth1/1",
							SwitchSystemName: "switch-01",
						},
					},
					{
						MAC:  "11:22:33:44:55:66",
						PXE:  false,
						Name: "eth1",
						LLDP: &metal3api.LLDP{
							SwitchID: "00:11:22:33:44:55",
							PortID:   "Eth1/2",
						},
					},
					{
						MAC:  "77:88:99:aa:bb:cc",
						PXE:  false,
						Name: "eth2",
					},
				},
			},
		},
	}

	createdPorts := []ports.Port{}

	ironic := testserver.NewIronic(t)

	ironic.AddDefaultResponse("/v1/nodes/myns"+nameSeparator+"myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid", "PATCH", http.StatusOK,
		`{"uuid": "new-node-uuid", "provision_state": "enroll"}`)
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid/states/provision", "PUT", http.StatusAccepted, "{}")

	ironic.Handler("/v1/nodes", setupNodeHandlerForRegister(string(nodes.Enroll)))
	ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
	ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}
	prov.config.enableNetworking = true

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: hardwareData,
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "new-node-uuid", provID)
	assert.Len(t, createdPorts, 3, "Expected 3 ports")

	portsByMAC := make(map[string]ports.Port)
	for _, port := range createdPorts {
		portsByMAC[port.Address] = port
	}

	// eth0 has full LLDP — should have local_link_connection
	eth0 := portsByMAC["aa:bb:cc:dd:ee:ff"]
	assert.Equal(t, "00:11:22:33:44:55", eth0.LocalLinkConnection["switch_id"])
	assert.Equal(t, "Eth1/1", eth0.LocalLinkConnection["port_id"])
	assert.Equal(t, "switch-01", eth0.LocalLinkConnection["switch_info"])

	// eth1 has partial LLDP — should have switch_id and port_id
	eth1 := portsByMAC["11:22:33:44:55:66"]
	assert.Equal(t, "00:11:22:33:44:55", eth1.LocalLinkConnection["switch_id"])
	assert.Equal(t, "Eth1/2", eth1.LocalLinkConnection["port_id"])
	assert.Nil(t, eth1.LocalLinkConnection["switch_info"])

	// eth2 has no LLDP — should have no local_link_connection
	eth2 := portsByMAC["77:88:99:aa:bb:cc"]
	assert.Empty(t, eth2.LocalLinkConnection)
}

// TestRegisterNewNodeWithLLDPAndManualOverride tests that manual LocalLinkConnection
// from NetworkInterface.SwitchPort takes precedence over LLDP data.
func TestRegisterNewNodeWithLLDPAndManualOverride(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
	host.Status.Provisioning.ID = ""

	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{
					{
						MAC:  "aa:bb:cc:dd:ee:ff",
						PXE:  true,
						Name: "eth0",
						LLDP: &metal3api.LLDP{
							SwitchID:         "lldp-switch-id",
							PortID:           "lldp-port-id",
							SwitchSystemName: "lldp-switch-name",
						},
					},
				},
			},
		},
	}

	createdPorts := []ports.Port{}

	ironic := testserver.NewIronic(t)

	ironic.AddDefaultResponse("/v1/nodes/myns"+nameSeparator+"myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid", "PATCH", http.StatusOK,
		`{"uuid": "new-node-uuid", "provision_state": "enroll"}`)
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid/states/provision", "PUT", http.StatusAccepted, "{}")

	ironic.Handler("/v1/nodes", setupNodeHandlerForRegister(string(nodes.Enroll)))
	ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
	ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)

	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	if err != nil {
		t.Fatalf("could not create provisioner: %s", err)
	}

	prov.config.enableNetworking = true

	// Pass manual LLC override via ManagementAccessData.PortConfigs
	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: hardwareData,
		PortConfigs: map[string]*provisioner.PortConfig{
			"aa:bb:cc:dd:ee:ff": {
				SwitchPortIdentifier: &metal3api.SwitchPortIdentifier{
					SwitchID:         "manual-switch-id",
					PortID:           "manual-port-id",
					SwitchSystemName: "manual-switch-name",
				},
			},
		},
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "new-node-uuid", provID)
	assert.Len(t, createdPorts, 1)

	// Manual override should take precedence over LLDP
	port := createdPorts[0]
	assert.Equal(t, "manual-switch-id", port.LocalLinkConnection["switch_id"])
	assert.Equal(t, "manual-port-id", port.LocalLinkConnection["port_id"])
	assert.Equal(t, "manual-switch-name", port.LocalLinkConnection["switch_info"])
}

func TestRegisterNewNodeWithPortConfig(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
	host.Status.Provisioning.ID = ""

	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{{MAC: "aa:bb:cc:dd:ee:ff", PXE: true, Name: "eth0"}},
			},
		},
	}
	createdPorts := []ports.Port{}

	ironic := testserver.NewIronic(t)
	ironic.AddDefaultResponse("/v1/nodes/myns"+nameSeparator+"myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/myhost", "GET", http.StatusNotFound, "")
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid", "PATCH", http.StatusOK,
		`{"uuid": "new-node-uuid", "provision_state": "enroll"}`)
	ironic.AddDefaultResponse("/v1/nodes/new-node-uuid/states/provision", "PUT", http.StatusAccepted, "{}")
	ironic.Handler("/v1/nodes", setupNodeHandlerForRegister(string(nodes.Enroll)))
	ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
	ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	require.NoError(t, err)
	prov.config.enableNetworking = true

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		HardwareData: hardwareData,
		PortConfigs: map[string]*provisioner.PortConfig{
			"aa:bb:cc:dd:ee:ff": {
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:         metal3api.SwitchportModeTrunk,
					NativeVLAN:   1,
					AllowedVLANs: []int{10, 20},
				},
				SwitchPortIdentifier: &metal3api.SwitchPortIdentifier{
					SwitchID: "recovered-switch",
					PortID:   "Ethernet1/1",
				},
			},
		},
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "new-node-uuid", provID)
	require.Len(t, createdPorts, 1)

	switchPort, ok := createdPorts[0].Extra["switchport"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "trunk", switchPort["mode"])
	assert.InDelta(t, 1, switchPort["native_vlan"], 0)
	assert.Equal(t, []interface{}{float64(10), float64(20)}, switchPort["allowed_vlans"])
	assert.Equal(t, "recovered-switch", createdPorts[0].LocalLinkConnection["switch_id"])
	assert.Equal(t, "Ethernet1/1", createdPorts[0].LocalLinkConnection["port_id"])
}

func TestRegisterNodeWithEmptyPortConfig(t *testing.T) {
	tests := []struct {
		name              string
		previousID        string
		existingNode      bool
		state             metal3api.ProvisioningState
		emptyConfigs      bool
		expectSwitchport  bool
		disableNetworking bool
	}{
		{
			name:             "initial registration applies supplied config",
			state:            metal3api.StateRegistering,
			expectSwitchport: true,
		},
		{
			name:             "initial registration retry applies supplied config",
			previousID:       "new-node-uuid",
			existingNode:     true,
			state:            metal3api.StateRegistering,
			expectSwitchport: true,
		},
		{
			name:         "provisioned host creates ports without switchport config",
			previousID:   "old-node-uuid",
			state:        metal3api.StateProvisioned,
			emptyConfigs: true,
		},
		{
			name:              "networking disabled ignores supplied switchport config",
			previousID:        "old-node-uuid",
			state:             metal3api.StateProvisioned,
			disableNetworking: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := makeHost()
			host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
			host.Status.Provisioning.ID = tt.previousID
			createdPorts := []ports.Port{}
			ironic := testserver.NewIronic(t)
			if tt.existingNode {
				node := nodes.Node{
					Name:           host.Namespace + nameSeparator + host.Name,
					UUID:           "new-node-uuid",
					ProvisionState: string(nodes.Enroll),
				}
				ironic.Node(node).NodeUpdate(node)
			} else {
				if tt.previousID != "" {
					ironic.NoNode(tt.previousID)
				}
				ironic.NoNode(host.Namespace + nameSeparator + host.Name).NoNode(host.Name)
				ironic.Handler("/v1/nodes", setupNodeHandlerForRegister(string(nodes.Enroll)))
				ironic.AddDefaultResponse("/v1/nodes/new-node-uuid", "PATCH", http.StatusOK,
					`{"uuid": "new-node-uuid", "provision_state": "enroll"}`)
			}
			ironic.AddDefaultResponse("/v1/nodes/new-node-uuid/states/provision", "PUT", http.StatusAccepted, "{}")
			ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
			ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)
			ironic.Start()
			defer ironic.Stop()

			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher,
				ironic.Endpoint(), clients.AuthConfig{Type: clients.NoAuth})
			require.NoError(t, err)
			prov.config.enableNetworking = !tt.disableNetworking
			portConfigs := make(map[string]*provisioner.PortConfig)
			if !tt.emptyConfigs {
				portConfigs["aa:bb:cc:dd:ee:ff"] = &provisioner.PortConfig{
					SwitchPortConfig: metal3api.SwitchPortConfig{
						Mode:       metal3api.SwitchportModeAccess,
						NativeVLAN: 200,
					},
				}
			}
			result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
				State:       tt.state,
				PortConfigs: portConfigs,
			}, false, false)

			require.NoError(t, err)
			assert.Empty(t, result.ErrorMessage)
			assert.Equal(t, "new-node-uuid", provID)
			require.Len(t, createdPorts, 1)
			if tt.expectSwitchport {
				switchport, ok := createdPorts[0].Extra["switchport"].(map[string]interface{})
				require.True(t, ok)
				assert.InDelta(t, 200, switchport["native_vlan"], 0)
			} else {
				assert.NotContains(t, createdPorts[0].Extra, "switchport")
			}
		})
	}
}

func TestRegisterExistingReplacementNodeWithPortConfig(t *testing.T) {
	host := makeHost()
	host.Spec.BootMACAddress = "aa:bb:cc:dd:ee:ff"
	// The controller has not persisted the replacement node ID because the
	// previous registration attempt was interrupted before it completed.
	host.Status.Provisioning.ID = "old-node-uuid"

	hardwareData := &metal3api.HardwareData{
		Spec: metal3api.HardwareDataSpec{
			HardwareDetails: &metal3api.HardwareDetails{
				NIC: []metal3api.NIC{{MAC: "aa:bb:cc:dd:ee:ff", PXE: true, Name: "eth0"}},
			},
		},
	}
	createdPorts := []ports.Port{}

	// Simulate the node having been created on the first attempt, but not its
	// ports. The retry finds it by name while the BMH still stores the old ID.
	existingNode := nodes.Node{
		Name:           host.Namespace + nameSeparator + host.Name,
		UUID:           "replacement-node-uuid",
		ProvisionState: string(nodes.Enroll),
	}
	ironic := testserver.NewIronic(t)
	ironic.AddDefaultResponse("/v1/nodes/old-node-uuid", "GET", http.StatusNotFound, "")
	ironic.Node(existingNode).NodeUpdate(existingNode)
	ironic.AddDefaultResponse("/v1/nodes/replacement-node-uuid/states/provision", "PUT", http.StatusAccepted, "{}")
	ironic.Handler("/v1/ports", setupPortHandler(&createdPorts))
	ironic.AddDefaultResponse("/v1/ports/detail", "GET", http.StatusOK, `{"ports": []}`)
	ironic.Start()
	defer ironic.Stop()

	auth := clients.AuthConfig{Type: clients.NoAuth}
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
	require.NoError(t, err)
	prov.config.enableNetworking = true

	result, provID, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
		State:        metal3api.StateRegistering,
		HardwareData: hardwareData,
		PortConfigs: map[string]*provisioner.PortConfig{
			"aa:bb:cc:dd:ee:ff": {
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:         metal3api.SwitchportModeTrunk,
					NativeVLAN:   1,
					AllowedVLANs: []int{10, 20},
				},
				SwitchPortIdentifier: &metal3api.SwitchPortIdentifier{
					SwitchID: "recovered-switch",
					PortID:   "Ethernet1/1",
				},
			},
		},
	}, false, false)

	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	assert.Equal(t, "replacement-node-uuid", provID)
	require.Len(t, createdPorts, 1)

	switchPort, ok := createdPorts[0].Extra["switchport"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "trunk", switchPort["mode"])
	assert.InDelta(t, 1, switchPort["native_vlan"], 0)
	assert.Equal(t, []interface{}{float64(10), float64(20)}, switchPort["allowed_vlans"])
	assert.Equal(t, "recovered-switch", createdPorts[0].LocalLinkConnection["switch_id"])
	assert.Equal(t, "Ethernet1/1", createdPorts[0].LocalLinkConnection["port_id"])
}

func TestUpdateNodePort(t *testing.T) {
	mtu := 9000

	tests := []struct {
		name         string
		existingPort ports.Port
		portConfig   *provisioner.PortConfig
		nic          *metal3api.NIC
		expectOps    int
		expectError  bool
	}{
		{
			name: "add switchport config to port with none",
			existingPort: ports.Port{
				UUID:    "port-1",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra:   map[string]interface{}{},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeAccess,
					NativeVLAN: 100,
				},
			},
			expectOps: 1,
		},
		{
			name: "replace switchport config on port with existing",
			existingPort: ports.Port{
				UUID:    "port-2",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra: map[string]interface{}{
					"switchport": map[string]interface{}{
						"mode":        "access",
						"native_vlan": float64(200),
					},
				},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeAccess,
					NativeVLAN: 100,
				},
			},
			expectOps: 1,
		},
		{
			name: "no update when config unchanged",
			existingPort: ports.Port{
				UUID:    "port-3",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra: map[string]interface{}{
					"switchport": map[string]interface{}{
						"mode":        "access",
						"native_vlan": float64(100),
					},
				},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeAccess,
					NativeVLAN: 100,
				},
			},
			expectOps: 0,
		},
		{
			name: "remove switchport config when portConfig is nil",
			existingPort: ports.Port{
				UUID:    "port-4",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra: map[string]interface{}{
					"switchport": map[string]interface{}{
						"mode":        "access",
						"native_vlan": float64(100),
					},
				},
			},
			portConfig: nil,
			expectOps:  1,
		},
		{
			name: "no update when nil config and no existing switchport",
			existingPort: ports.Port{
				UUID:    "port-5",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra:   map[string]interface{}{},
			},
			portConfig: nil,
			expectOps:  0,
		},
		{
			name: "add LLC from SwitchPortIdentifier",
			existingPort: ports.Port{
				UUID:    "port-6",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra:   map[string]interface{}{},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeAccess,
					NativeVLAN: 100,
				},
				SwitchPortIdentifier: &metal3api.SwitchPortIdentifier{
					SwitchID: "00:11:22:33:44:55",
					PortID:   "Eth1/1",
				},
			},
			expectOps: 2,
		},
		{
			name: "switchport with MTU",
			existingPort: ports.Port{
				UUID:    "port-7",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra:   map[string]interface{}{},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeTrunk,
					NativeVLAN: 1,
					MTU:        &mtu,
				},
			},
			expectOps: 1,
		},
		{
			name: "LLDP fallback sets LLC when no manual SwitchPortIdentifier",
			existingPort: ports.Port{
				UUID:    "port-8",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra:   map[string]interface{}{},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeAccess,
					NativeVLAN: 100,
				},
			},
			nic: &metal3api.NIC{
				MAC: "aa:bb:cc:dd:ee:ff",
				LLDP: &metal3api.LLDP{
					SwitchID: "00:11:22:33:44:55",
					PortID:   "Eth1/1",
				},
			},
			expectOps: 2,
		},
		{
			name: "LLDP fallback replaces stale manual LLC",
			existingPort: ports.Port{
				UUID:    "port-9",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra:   map[string]interface{}{},
				LocalLinkConnection: map[string]interface{}{
					"switch_id": "old:ma:nu:al:id:00",
					"port_id":   "OldPort1",
				},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeAccess,
					NativeVLAN: 100,
				},
			},
			nic: &metal3api.NIC{
				MAC: "aa:bb:cc:dd:ee:ff",
				LLDP: &metal3api.LLDP{
					SwitchID: "00:11:22:33:44:55",
					PortID:   "Eth1/1",
				},
			},
			expectOps: 2,
		},
		{
			name: "no LLC update when NIC has no LLDP data",
			existingPort: ports.Port{
				UUID:    "port-10",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra:   map[string]interface{}{},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeAccess,
					NativeVLAN: 100,
				},
			},
			nic: &metal3api.NIC{
				MAC: "aa:bb:cc:dd:ee:ff",
			},
			expectOps: 1,
		},
		{
			name: "no LLC update when LLDP matches existing",
			existingPort: ports.Port{
				UUID:    "port-11",
				Address: "aa:bb:cc:dd:ee:ff",
				Extra: map[string]interface{}{
					"switchport": map[string]interface{}{
						"mode":        "access",
						"native_vlan": float64(100),
					},
				},
				LocalLinkConnection: map[string]interface{}{
					"switch_id": "00:11:22:33:44:55",
					"port_id":   "Eth1/1",
				},
			},
			portConfig: &provisioner.PortConfig{
				SwitchPortConfig: metal3api.SwitchPortConfig{
					Mode:       metal3api.SwitchportModeAccess,
					NativeVLAN: 100,
				},
			},
			nic: &metal3api.NIC{
				MAC: "aa:bb:cc:dd:ee:ff",
				LLDP: &metal3api.LLDP{
					SwitchID: "00:11:22:33:44:55",
					PortID:   "Eth1/1",
				},
			},
			expectOps: 0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var patchCount int
			var patchBody []byte

			ironic := testserver.NewIronic(t)
			ironic.AddDefaultResponse("/v1/ports/"+tt.existingPort.UUID, "PATCH", http.StatusOK, func() string {
				data, _ := json.Marshal(tt.existingPort)
				return string(data)
			}())
			ironic.Start()
			defer ironic.Stop()

			// Intercept PATCH to count operations
			if tt.expectOps > 0 {
				ironic.Handler("/v1/ports/"+tt.existingPort.UUID, func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPatch {
						patchCount++
						patchBody, _ = io.ReadAll(r.Body)
						data, _ := json.Marshal(tt.existingPort)
						w.Header().Set("Content-Type", "application/json")
						w.WriteHeader(http.StatusOK)
						w.Write(data)
						return
					}
					http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
				})
			}

			host := makeHost()
			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			require.NoError(t, err)

			err = prov.updateNodePort(t.Context(), tt.existingPort, tt.portConfig, tt.nic)

			if tt.expectError {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)

			if tt.expectOps == 0 {
				assert.Equal(t, 0, patchCount, "expected no PATCH call")
			} else {
				assert.Equal(t, 1, patchCount, "expected exactly one PATCH call")
				assert.NotEmpty(t, patchBody, "PATCH body should not be empty")

				var ops []map[string]interface{}
				require.NoError(t, json.Unmarshal(patchBody, &ops))
				assert.Len(t, ops, tt.expectOps, "unexpected number of update operations")
			}
		})
	}
}

func TestRegisterExternallyProvisionedPort(t *testing.T) {
	const mac = "aa:bb:cc:dd:ee:ff"
	const replaceVLAN = `[{"op":"replace","path":"/extra/switchport","value":{"mode":"access","native_vlan":200}}]`
	const removePortConfig = `[{"op":"remove","path":"/extra/switchport","value":null}]`
	desired := map[string]*provisioner.PortConfig{
		mac: {SwitchPortConfig: metal3api.SwitchPortConfig{Mode: metal3api.SwitchportModeAccess, NativeVLAN: 200}},
	}
	for _, tc := range []struct {
		name      string
		state     metal3api.ProvisioningState
		configs   map[string]*provisioner.PortConfig
		bootMAC   string
		wantPatch string
	}{
		{"change VLAN", metal3api.StateExternallyProvisioned, desired, mac, replaceVLAN},
		{"remove managed config", metal3api.StateExternallyProvisioned, map[string]*provisioner.PortConfig{mac: nil}, mac, removePortConfig},
		{"remove without hardware details or boot MAC", metal3api.StateExternallyProvisioned, map[string]*provisioner.PortConfig{mac: nil}, "", removePortConfig},
		{"empty snapshot", metal3api.StateExternallyProvisioned, map[string]*provisioner.PortConfig{}, mac, ""},
		{"leave unmanaged port alone", metal3api.StateExternallyProvisioned, nil, mac, ""},
		{"defer changes on a provisioned host", metal3api.StateProvisioned, desired, mac, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			host := makeHost()
			host.Spec.BootMACAddress = tc.bootMAC
			host.Spec.ExternallyProvisioned = tc.state == metal3api.StateExternallyProvisioned
			host.Status.Provisioning.ID = "node-uuid"
			node := nodes.Node{
				Name:           host.Namespace + nameSeparator + host.Name,
				UUID:           host.Status.Provisioning.ID,
				ProvisionState: string(nodes.Active),
			}
			port := ports.Port{
				NodeUUID: node.UUID,
				UUID:     "port-uuid",
				Address:  mac,
				Extra:    map[string]any{"switchport": map[string]any{"mode": "access", "native_vlan": 100}},
			}
			unmanaged := port
			unmanaged.UUID = "unmanaged-uuid"
			unmanaged.Address = "aa:bb:cc:dd:ee:01"
			list, err := json.Marshal(map[string][]ports.Port{"ports": {port, unmanaged}})
			require.NoError(t, err)
			ironic := testserver.NewIronic(t).Node(node).NodeUpdate(node)
			ironic.AddDefaultResponse("/v1/ports/detail", http.MethodGet, http.StatusOK, string(list))
			ironic.AddDefaultResponse("/v1/ports", http.MethodGet, http.StatusOK, string(list))
			ironic.AddDefaultResponse("/v1/ports/"+port.UUID, http.MethodPatch, http.StatusOK, "{}")
			ironic.AddDefaultResponse("/v1/ports/"+unmanaged.UUID, http.MethodPatch, http.StatusOK, "{}")
			ironic.Start()
			defer ironic.Stop()

			auth := clients.AuthConfig{Type: clients.NoAuth}
			prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), auth)
			require.NoError(t, err)
			prov.config.enableNetworking = true
			result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{
				State:       tc.state,
				PortConfigs: tc.configs,
			}, false, false)
			require.NoError(t, err)
			require.Empty(t, result.ErrorMessage)
			require.Contains(t, ironic.Requests, "/v1/ports")
			assert.NotContains(t, ironic.Requests, "/v1/ports/"+unmanaged.UUID)
			body, patched := ironic.GetLastRequestFor("/v1/ports/"+port.UUID, http.MethodPatch)
			require.Equal(t, tc.wantPatch != "", patched)
			if patched {
				assert.JSONEq(t, tc.wantPatch, body)
			}
		})
	}
}

func registerExternallyProvisionedNode(t *testing.T, state metal3api.ProvisioningState, maintenance bool, nodePorts []ports.Port, configs map[string]*provisioner.PortConfig) (*testserver.IronicMock, provisioner.Result, error) {
	t.Helper()
	host := makeHost()
	host.Spec.BootMACAddress = nodePorts[0].Address
	host.Spec.ExternallyProvisioned = true
	host.Status.Provisioning.ID = "node-uuid"
	node := nodes.Node{
		Name:           host.Namespace + nameSeparator + host.Name,
		UUID:           "node-uuid",
		ProvisionState: string(nodes.Active),
		Maintenance:    maintenance,
	}
	body, err := json.Marshal(map[string][]ports.Port{"ports": nodePorts})
	require.NoError(t, err)
	ironic := testserver.NewIronic(t).Node(node).NodeUpdate(node)
	ironic.AddDefaultResponse("/v1/ports/detail", http.MethodGet, http.StatusOK, string(body))
	ironic.AddDefaultResponse("/v1/ports", http.MethodGet, http.StatusOK, string(body))
	for _, port := range nodePorts {
		ironic.AddDefaultResponse("/v1/ports/"+port.UUID, http.MethodPatch, http.StatusOK, "{}")
	}
	ironic.Start()
	t.Cleanup(ironic.Stop)
	prov, err := newProvisionerWithSettings(host, bmc.Credentials{}, nullEventPublisher, ironic.Endpoint(), clients.AuthConfig{Type: clients.NoAuth})
	require.NoError(t, err)
	prov.config.enableNetworking = true
	result, _, err := prov.Register(t.Context(), provisioner.ManagementAccessData{State: state, PortConfigs: configs}, false, false)
	return ironic, result, err
}

func TestRegisterActiveNodeLocalLinkConnection(t *testing.T) {
	const mac = "aa:bb:cc:dd:ee:ff"
	configs := map[string]*provisioner.PortConfig{mac: {
		SwitchPortConfig:     metal3api.SwitchPortConfig{Mode: metal3api.SwitchportModeAccess, NativeVLAN: 200},
		SwitchPortIdentifier: &metal3api.SwitchPortIdentifier{SwitchID: "aa:bb:cc:dd:ee:99", PortID: "Eth1/1"},
	}}
	for _, tc := range []struct {
		name        string
		existing    map[string]any
		maintenance bool
		wantError   string
	}{
		{name: "missing connection data", wantError: "has no local_link_connection"},
		{name: "different connection data", existing: map[string]any{"switch_id": "aa:bb:cc:dd:ee:01", "port_id": "Eth1/2"}, wantError: "does not match"},
		{name: "missing connection data in maintenance mode", maintenance: true},
		{name: "matching connection data", existing: map[string]any{"switch_id": "aa:bb:cc:dd:ee:99", "port_id": "Eth1/1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			port := ports.Port{NodeUUID: "node-uuid", UUID: "port-uuid", Address: mac, LocalLinkConnection: tc.existing}
			ironic, result, err := registerExternallyProvisionedNode(t, metal3api.StateExternallyProvisioned, tc.maintenance, []ports.Port{port}, configs)
			require.NoError(t, err)
			body, patched := ironic.GetLastRequestFor("/v1/ports/port-uuid", http.MethodPatch)
			if tc.wantError != "" {
				assert.Contains(t, result.ErrorMessage, tc.wantError)
				assert.Contains(t, result.ErrorMessage, "maintenance mode")
				assert.Contains(t, result.ErrorMessage, port.UUID)
				assert.Contains(t, result.ErrorMessage, mac)
				assert.Zero(t, result.RequeueAfter)
				assert.False(t, patched)
				return
			}
			assert.Empty(t, result.ErrorMessage)
			require.True(t, patched)
			if tc.maintenance {
				assert.Contains(t, body, "local_link_connection")
			} else {
				assert.NotContains(t, body, "local_link_connection")
			}
		})
	}
}

func TestRegisterRegisteringKeepsUnlistedPorts(t *testing.T) {
	const mac = "aa:bb:cc:dd:ee:ff"
	port := ports.Port{NodeUUID: "node-uuid", UUID: "port-uuid", Address: mac}
	other := ports.Port{
		NodeUUID: "node-uuid",
		UUID:     "other-uuid",
		Address:  "aa:bb:cc:dd:ee:01",
		Extra:    map[string]any{"switchport": map[string]any{"mode": "access", "native_vlan": 100}},
	}
	configs := map[string]*provisioner.PortConfig{mac: {
		SwitchPortConfig: metal3api.SwitchPortConfig{Mode: metal3api.SwitchportModeAccess, NativeVLAN: 200},
	}}
	ironic, result, err := registerExternallyProvisionedNode(t, metal3api.StateRegistering, false, []ports.Port{port, other}, configs)
	require.NoError(t, err)
	assert.Empty(t, result.ErrorMessage)
	_, patched := ironic.GetLastRequestFor("/v1/ports/port-uuid", http.MethodPatch)
	assert.True(t, patched)
	_, patched = ironic.GetLastRequestFor("/v1/ports/other-uuid", http.MethodPatch)
	assert.False(t, patched)
}

func TestRegisterPreflightsAllActivePorts(t *testing.T) {
	const first = "aa:bb:cc:dd:ee:01"
	const second = "aa:bb:cc:dd:ee:02"
	configs := map[string]*provisioner.PortConfig{
		first: {SwitchPortConfig: metal3api.SwitchPortConfig{Mode: metal3api.SwitchportModeAccess, NativeVLAN: 200}},
		second: {
			SwitchPortConfig:     metal3api.SwitchPortConfig{Mode: metal3api.SwitchportModeAccess, NativeVLAN: 300},
			SwitchPortIdentifier: &metal3api.SwitchPortIdentifier{SwitchID: "aa:bb:cc:dd:ee:99", PortID: "Eth1/2"},
		},
	}
	nodePorts := []ports.Port{
		{NodeUUID: "node-uuid", UUID: "first-uuid", Address: first},
		{NodeUUID: "node-uuid", UUID: "second-uuid", Address: second},
	}
	ironic, result, err := registerExternallyProvisionedNode(t, metal3api.StateExternallyProvisioned, false, nodePorts, configs)
	require.NoError(t, err)
	require.Contains(t, result.ErrorMessage, "second-uuid")
	for _, port := range nodePorts {
		_, patched := ironic.GetLastRequestFor("/v1/ports/"+port.UUID, http.MethodPatch)
		assert.False(t, patched)
	}
}
