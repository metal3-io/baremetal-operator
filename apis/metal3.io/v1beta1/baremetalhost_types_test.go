package v1beta1

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
)

func TestHostNeedsProvisioning(t *testing.T) {
	testCases := []struct {
		Scenario string
		Host     BareMetalHost
		Expected bool
	}{

		{
			Scenario: "without image",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					PowerState: PowerStateOn,
				},
			},
			Expected: false,
		},

		{
			Scenario: "without image url",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image:      &Image{},
					PowerState: PowerStateOn,
				},
			},
			Expected: false,
		},

		{
			Scenario: "with image url, online",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						URL: "not-empty",
					},
					PowerState: PowerStateOn,
				},
			},
			Expected: true,
		},

		{
			Scenario: "with image url, offline",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						URL: "not-empty",
					},
					PowerState: PowerStateOff,
				},
			},
			Expected: false,
		},

		{
			Scenario: "already provisioned",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						URL: "not-empty",
					},
					PowerState: PowerStateOn,
				},
				Status: BareMetalHostStatus{
					Provisioning: ProvisionStatus{
						Image: Image{
							URL: "also-not-empty",
						},
					},
				},
			},
			Expected: false,
		},

		{
			Scenario: "externally provisioned",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					ExternallyProvisioned: true,
					Image: &Image{
						URL: "not-empty",
					},
					PowerState: PowerStateOn,
				},
				Status: BareMetalHostStatus{
					Provisioning: ProvisionStatus{
						Image: Image{
							URL: "also-not-empty",
						},
					},
				},
			},
			Expected: false,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			actual := tc.Host.NeedsProvisioning()
			if tc.Expected && !actual {
				t.Error("expected to need provisioning")
			}
			if !tc.Expected && actual {
				t.Error("did not expect to need provisioning")
			}
		})
	}
}

func TestCredentialStatusMatch(t *testing.T) {
	for _, tc := range []struct {
		Scenario   string
		CredStat   CredentialsStatus
		SecretName string
		Secret     corev1.Secret
		Expected   bool
	}{
		{
			Scenario: "not set",
			Secret:   corev1.Secret{},
			Expected: false,
		},

		{
			Scenario: "new name",
			CredStat: CredentialsStatus{
				Ref: &corev1.SecretReference{
					Name:      "old name",
					Namespace: "namespace",
				},
				Version: "1",
			},
			Secret: corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name: "new name",
				},
			},
			Expected: false,
		},

		{
			Scenario: "match",
			CredStat: CredentialsStatus{
				Ref: &corev1.SecretReference{
					Name:      "match",
					Namespace: "namespace",
				},
				Version: "1",
			},
			Secret: corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "match",
					Namespace:       "namespace",
					ResourceVersion: "1",
				},
			},
			Expected: true,
		},

		{
			Scenario: "wrong namespace",
			CredStat: CredentialsStatus{
				Ref: &corev1.SecretReference{
					Name:      "match",
					Namespace: "namespace",
				},
				Version: "1",
			},
			Secret: corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "match",
					Namespace:       "namespace2",
					ResourceVersion: "1",
				},
			},
			Expected: false,
		},

		{
			Scenario: "new version",
			CredStat: CredentialsStatus{
				Ref: &corev1.SecretReference{
					Name:      "new version",
					Namespace: "namespace",
				},
				Version: "1",
			},
			Secret: corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:            "new version",
					ResourceVersion: "2",
				},
			},
			Expected: false,
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			actual := tc.CredStat.Match(tc.Secret)
			if actual != tc.Expected {
				t.Errorf("expected %v but got %v", tc.Expected, actual)
			}
		})
	}
}

func TestGetImageChecksum(t *testing.T) {
	for _, tc := range []struct {
		Scenario     string
		Host         BareMetalHost
		Expected     bool
		ExpectedType string
	}{
		{
			Scenario: "md5 checksum type is not supported",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						Checksum:     "md5hash",
						ChecksumType: "md5",
					},
				},
			},
			Expected: false,
		},
		{
			Scenario: "checksum value specified and type not specified, default to auto type",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						Checksum: "md5hash",
					},
				},
			},
			Expected:     true,
			ExpectedType: "",
		},
		{
			Scenario: "checksum value specified, auto type",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						Checksum:     "md5hash",
						ChecksumType: AutoChecksum,
					},
				},
			},
			Expected:     true,
			ExpectedType: "",
		},
		{
			Scenario: "sha256 checksum value and type specified",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						Checksum:     "sha256hash",
						ChecksumType: SHA256,
					},
				},
			},
			Expected:     true,
			ExpectedType: "sha256",
		},
		{
			Scenario: "sha512 checksum value and type specified",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						Checksum:     "sha512hash",
						ChecksumType: SHA512,
					},
				},
			},
			Expected:     true,
			ExpectedType: "sha512",
		},
		{
			Scenario: "checksum value not specified",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						ChecksumType: SHA512,
					},
				},
			},
			Expected: false,
		},
		{
			Scenario: "neither checksum value nor hash specified",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						URL: "someurl",
					},
				},
			},
			Expected: false,
		},
		{
			Scenario: "wrong checksum hash specified",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						Checksum:     "somehash",
						ChecksumType: "boondoggle",
					},
				},
			},
			Expected: false,
		},
		{
			Scenario: "no image",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{},
			},
			Expected: false,
		},
		{
			Scenario: "OCI image without checksum",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						URL: "oci://example.com/image:latest",
					},
				},
			},
			Expected:     true,
			ExpectedType: "",
		},
		{
			Scenario: "OCI image with checksum",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						URL:      "oci://example.com/image:latest",
						Checksum: "sha256hash",
					},
				},
			},
			Expected:     false,
			ExpectedType: "",
		},
		{
			Scenario: "OCI image with live-iso format and checksum",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						URL:      "oci://example.com/image:latest",
						Checksum: "sha256hash",
						Format:   ptr.To("live-iso"),
					},
				},
			},
			Expected:     false,
			ExpectedType: "",
		},
		{
			Scenario: "live-iso without checksum",
			Host: BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					Image: &Image{
						URL:    "http://example.com/image.iso",
						Format: ptr.To("live-iso"),
					},
				},
			},
			Expected:     true,
			ExpectedType: "",
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			_, checksumType, actual := tc.Host.Spec.Image.GetChecksum()
			assert.Equal(t, tc.Expected, actual == nil)
			if tc.Expected {
				assert.Equal(t, tc.ExpectedType, checksumType)
			}
		})
	}
}

func TestBootMode(t *testing.T) {
	for _, tc := range []struct {
		Scenario  string
		HostValue BootMode
		Expected  BootMode
	}{
		{
			Scenario:  "default",
			HostValue: "",
			Expected:  UEFI,
		},
		{
			Scenario:  "UEFI",
			HostValue: UEFI,
			Expected:  UEFI,
		},
		{
			Scenario:  "legacy",
			HostValue: Legacy,
			Expected:  Legacy,
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := &BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "myhost",
					Namespace: "myns",
				},
				Spec: BareMetalHostSpec{
					BootMode: tc.HostValue,
				},
			}
			actual := host.BootMode()
			assert.Equal(t, tc.Expected, actual)
		})
	}
}

func TestSetOperationalStatus(t *testing.T) {
	for _, tc := range []struct {
		Scenario  string
		Host      BareMetalHost
		StatusArg OperationalStatus
		Expected  bool
	}{
		{
			Scenario: "Host is partially configured and operationalStatus is ok",
			Host: BareMetalHost{
				Status: BareMetalHostStatus{
					OperationalStatus: "OK",
				},
			},
			StatusArg: "discovered",
			Expected:  true,
		},
		{
			Scenario: "Host is detached and operationalStatus is also detached",
			Host: BareMetalHost{
				Status: BareMetalHostStatus{
					OperationalStatus: "detached",
				},
			},
			StatusArg: "detached",
			Expected:  false,
		},
		{
			Scenario: "Host has an error and operationalStatus also has an error",
			Host: BareMetalHost{
				Status: BareMetalHostStatus{
					OperationalStatus: "error",
				},
			},
			StatusArg: "error",
			Expected:  false,
		},
		{
			Scenario: "Host is delayed and operationalStatus is not defined",
			Host: BareMetalHost{
				Status: BareMetalHostStatus{},
			},
			StatusArg: "delayed",
			Expected:  true,
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			actual := tc.Host.SetOperationalStatus(tc.StatusArg)
			if tc.Expected && !actual {
				t.Error("Expected a change in operational status")
			}
			if !tc.Expected && actual {
				t.Error("Did not expect a change in operational status")
			}
		})
	}
}

func TestHasBMCDetails(t *testing.T) {
	for _, tc := range []struct {
		Scenario string
		Host     BareMetalHost
		Expected bool
	}{
		{
			Scenario: "Only host bmc address is set",
			Host: BareMetalHost{
				Spec: BareMetalHostSpec{
					BMC: BMCDetails{
						Address: "http://127.0.0.1/",
					},
				},
			},
			Expected: true,
		},
		{
			Scenario: "Only host credentialsName is set",
			Host: BareMetalHost{
				Spec: BareMetalHostSpec{
					BMC: BMCDetails{
						CredentialsName: "test",
					},
				},
			},
			Expected: true,
		},
		{
			Scenario: "Neither host credentialsName nor address is set",
			Host: BareMetalHost{
				Spec: BareMetalHostSpec{
					BMC: BMCDetails{},
				},
			},
			Expected: false,
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			actual := tc.Host.HasBMCDetails()
			if tc.Expected && !actual {
				t.Error("Expected BMC details exist")
			}
			if !tc.Expected && actual {
				t.Error("Did not expect that BMC details exist")
			}
		})
	}
}

func TestInspectionDisabled(t *testing.T) {
	for _, tc := range []struct {
		Scenario       string
		InspectionMode InspectionMode
		Annotations    map[string]string
		Expected       bool
	}{
		{
			Scenario: "default",
		},
		{
			// The annotation is not honoured in v1beta1: the webhook rejects
			// this value and the conversion turns it into the field.
			Scenario: "annotation is ignored",
			Annotations: map[string]string{
				InspectAnnotationPrefix: "disabled",
			},
		},
		{
			Scenario: "empty annotation value",
			Annotations: map[string]string{
				InspectAnnotationPrefix: "",
			},
		},
		{
			Scenario:       "InspectionMode",
			InspectionMode: InspectionModeDisabled,
			Expected:       true,
		},
		{
			Scenario: "both",
			Annotations: map[string]string{
				InspectAnnotationPrefix: "disabled",
			},
			InspectionMode: InspectionModeDisabled,
			Expected:       true,
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := BareMetalHost{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: tc.Annotations,
				},
				Spec: BareMetalHostSpec{
					InspectionMode: tc.InspectionMode,
				},
			}
			actual := host.InspectionDisabled()
			assert.Equal(t, tc.Expected, actual)
		})
	}
}

func TestIsOCI(t *testing.T) {
	for _, tc := range []struct {
		Scenario string
		Image    *Image
		Expected bool
	}{
		{
			Scenario: "nil image",
			Image:    nil,
			Expected: false,
		},
		{
			Scenario: "OCI image",
			Image: &Image{
				URL: "oci://example.com/image:latest",
			},
			Expected: true,
		},
		{
			Scenario: "OCI image with checksum",
			Image: &Image{
				URL:      "oci://registry.io/namespace/image:tag",
				Checksum: "sha256:abc123",
			},
			Expected: true,
		},
		{
			Scenario: "HTTP image",
			Image: &Image{
				URL: "http://example.com/image.qcow2",
			},
			Expected: false,
		},
		{
			Scenario: "HTTPS image",
			Image: &Image{
				URL: "https://example.com/image.qcow2",
			},
			Expected: false,
		},
		{
			Scenario: "empty URL",
			Image: &Image{
				URL: "",
			},
			Expected: false,
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			actual := tc.Image.IsOCI()
			assert.Equal(t, tc.Expected, actual)
		})
	}
}

func TestIsLiveISO(t *testing.T) {
	for _, tc := range []struct {
		Scenario string
		Image    *Image
		Expected bool
	}{
		{
			Scenario: "nil image",
			Image:    nil,
			Expected: false,
		},
		{
			Scenario: "live-iso format",
			Image: &Image{
				URL:    "http://example.com/image.iso",
				Format: ptr.To("live-iso"),
			},
			Expected: true,
		},
		{
			Scenario: "raw format",
			Image: &Image{
				URL:    "http://example.com/image.qcow2",
				Format: ptr.To("raw"),
			},
			Expected: false,
		},
		{
			Scenario: "no format specified",
			Image: &Image{
				URL: "http://example.com/image.qcow2",
			},
			Expected: false,
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			actual := tc.Image.IsLiveISO()
			assert.Equal(t, tc.Expected, actual)
		})
	}
}

func TestNewEventRelated(t *testing.T) {
	testCases := []struct {
		Scenario string
		Consumer *ConsumerReference
		Expected *corev1.ObjectReference
	}{
		{
			Scenario: "no consumer",
			Consumer: nil,
			Expected: nil,
		},
		{
			Scenario: "consumer with group",
			Consumer: &ConsumerReference{Name: "claim", Namespace: "ns", APIGroup: "metal3.io", Kind: "HostClaim"},
			Expected: &corev1.ObjectReference{Kind: "HostClaim", Namespace: "ns", Name: "claim", APIVersion: "metal3.io/"},
		},
		{
			Scenario: "consumer without group",
			Consumer: &ConsumerReference{Name: "claim", Namespace: "ns", Kind: "HostClaim"},
			Expected: &corev1.ObjectReference{Kind: "HostClaim", Namespace: "ns", Name: "claim"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.Scenario, func(t *testing.T) {
			host := BareMetalHost{Spec: BareMetalHostSpec{ConsumerRef: tc.Consumer}}
			assert.Equal(t, tc.Expected, host.NewEvent("reason", "message").Related)
		})
	}
}

// marshalToMap serializes obj to JSON and decodes it into a generic map, so
// that a test can check which keys the API server receives.
func marshalToMap(t *testing.T, obj any) map[string]any {
	t.Helper()
	data, err := json.Marshal(obj)
	require.NoError(t, err)
	result := map[string]any{}
	require.NoError(t, json.Unmarshal(data, &result))
	return result
}

func TestPowerStateJSONSerialization(t *testing.T) {
	for _, tc := range []struct {
		Scenario   string
		PowerState PowerState
		ExpectKey  bool
	}{
		{
			Scenario:   "unset is omitted",
			PowerState: "",
			ExpectKey:  false,
		},
		{
			Scenario:   "poweredOff is kept",
			PowerState: PowerStateOff,
			ExpectKey:  true,
		},
		{
			Scenario:   "poweredOn is kept",
			PowerState: PowerStateOn,
			ExpectKey:  true,
		},
	} {
		t.Run(tc.Scenario, func(t *testing.T) {
			spec := marshalToMap(t, BareMetalHostSpec{PowerState: tc.PowerState})

			value, found := spec["powerState"]
			require.Equal(t, tc.ExpectKey, found)
			if tc.ExpectKey {
				assert.Equal(t, string(tc.PowerState), value)
			}

			// The round trip must give back the same value.
			data, err := json.Marshal(BareMetalHostSpec{PowerState: tc.PowerState})
			require.NoError(t, err)
			var decoded BareMetalHostSpec
			require.NoError(t, json.Unmarshal(data, &decoded))
			assert.Equal(t, tc.PowerState, decoded.PowerState)
		})
	}
}

func TestProvisioningStatusJSONSerialization(t *testing.T) {
	t.Run("zero image is omitted when other provisioning fields are set", func(t *testing.T) {
		status := marshalToMap(t, BareMetalHostStatus{
			Provisioning: ProvisionStatus{
				State: StateProvisioning,
				ID:    "node-uuid",
			},
		})

		provisioning, ok := status["provisioning"].(map[string]any)
		require.True(t, ok, "provisioning must be present")
		assert.Equal(t, string(StateProvisioning), provisioning["state"])
		assert.Equal(t, "node-uuid", provisioning["id"])
		assert.NotContains(t, provisioning, "image")
	})

	t.Run("non-zero image is kept", func(t *testing.T) {
		status := marshalToMap(t, BareMetalHostStatus{
			Provisioning: ProvisionStatus{
				State: StateProvisioned,
				Image: Image{URL: "http://example.test/image.qcow2"},
			},
		})

		provisioning, ok := status["provisioning"].(map[string]any)
		require.True(t, ok, "provisioning must be present")
		image, ok := provisioning["image"].(map[string]any)
		require.True(t, ok, "image must be present")
		assert.Equal(t, "http://example.test/image.qcow2", image["url"])
	})

	t.Run("zero provisioning is omitted", func(t *testing.T) {
		status := marshalToMap(t, BareMetalHostStatus{})
		assert.NotContains(t, status, "provisioning")
	})
}

func TestBMCDetailsJSONSerialization(t *testing.T) {
	t.Run("zero bmc is omitted", func(t *testing.T) {
		spec := marshalToMap(t, BareMetalHostSpec{})
		assert.NotContains(t, spec, "bmc")
	})

	t.Run("non-zero bmc is kept", func(t *testing.T) {
		spec := marshalToMap(t, BareMetalHostSpec{
			BMC: BMCDetails{
				Address:         "redfish://192.0.2.1/redfish/v1/Systems/1",
				CredentialsName: "bmc-secret",
			},
		})

		bmcDetails, ok := spec["bmc"].(map[string]any)
		require.True(t, ok, "bmc must be present")
		assert.Equal(t, "redfish://192.0.2.1/redfish/v1/Systems/1", bmcDetails["address"])
		assert.Equal(t, "bmc-secret", bmcDetails["credentialsName"])
	})

	t.Run("bmc with only disableCertificateVerification is kept", func(t *testing.T) {
		spec := marshalToMap(t, BareMetalHostSpec{
			BMC: BMCDetails{DisableCertificateVerification: true},
		})
		assert.Contains(t, spec, "bmc")
	})
}
