package controllers

import (
	"testing"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/metal3-io/baremetal-operator/pkg/hardwareutils/bmc"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner/fixture"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

func TestFirmwareCancellation(t *testing.T) {
	const (
		deprovision = "deprovision during servicing"
		abort       = "abort after servicing error"
		complete    = "successful servicing"
	)
	for _, scenario := range []string{deprovision, abort, complete} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			host := newDefaultNamedHost(t, "host-0")
			host.Annotations = map[string]string{metal3api.ServiceAnnotation: ""}
			host.Spec.Online = true
			host.Spec.Image = &metal3api.Image{URL: "https://example.com/image"}
			host.Status.Provisioning.State = metal3api.StateProvisioned
			host.Status.Provisioning.Image = *host.Spec.Image
			host.Status.PoweredOn = true

			hup := newHostUpdatePolicy(host, metal3api.HostUpdatePolicyOnRequest)
			hup.Spec.FirmwareSettings = metal3api.HostUpdatePolicyOnReboot
			hfc := newHostFirmwareComponents(host)
			hfc.Spec.Updates[0].URL = "https://example.com/new.bin"
			previous := []metal3api.FirmwareUpdate{{Component: "bmc", URL: "https://example.com/old.bin"}}
			hfc.Status.Updates = previous
			requested := hfc.Spec.Updates
			fix := &fixture.Fixture{PoweredOn: true}
			r := newTestReconcilerWithFixture(t, fix, host, hup, hfc)
			tryReconcile(t, r, host, func(_ *metal3api.BareMetalHost, _ reconcile.Result) bool {
				return fix.LastServicingData != nil
			})
			require.Equal(t, requested, fix.LastServicingData.TargetFirmwareComponents)
			require.Equal(t, metal3api.OperationalStatusServicing, host.Status.OperationalStatus)

			info := makeReconcileInfo(host)
			info.request = newRequest(host)
			key := info.request.NamespacedName
			switch scenario {
			case deprovision:
				host.Spec.Image = nil
				require.NoError(t, r.Update(ctx, host))
				waitForProvisioningState(t, r, host, metal3api.StateDeprovisioning)
				waitForProvisioningState(t, r, host, metal3api.StateAvailable)
			case abort:
				require.NoError(t, r.Get(ctx, key, hfc))
				hfc.Spec.Updates = nil
				require.NoError(t, r.Update(ctx, hfc))
				host.Status.ErrorType = metal3api.ServicingError
				host.Status.OperationalStatus = metal3api.OperationalStatusError
				prov, err := fix.NewProvisioner(ctx, provisioner.BuildHostData(*host, bmc.Credentials{}), info.publishEvent)
				require.NoError(t, err)
				result := r.doServiceIfNeeded(ctx, prov, info, hup, []metal3api.UpdatePolicy{metal3api.HostUpdatePolicyOnRequest})
				require.IsType(t, actionUpdate{}, result)
				require.Empty(t, host.Status.ErrorType)
				require.NoError(t, r.Get(ctx, key, hfc))
				hfc.Spec.Updates = requested
				require.NoError(t, r.Update(ctx, hfc))
			case complete:
				waitForStatus(t, r, host, metal3api.OperationalStatusOK)
			}

			components := &HostFirmwareComponentsReconciler{Client: r.Client, Log: r.Log, ProvisionerFactory: fix}
			_, err := components.Reconcile(ctx, info.request)
			require.NoError(t, err)
			changed, stored, err := r.getHostFirmwareComponents(ctx, info)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, requested, stored.Spec.Updates)
			assert.Empty(t, stored.Status.PendingUpdates)
			if scenario == complete {
				assert.False(t, changed)
				assert.Equal(t, requested, stored.Status.Updates)
				return
			}
			assert.True(t, changed, "the interrupted update should be retried")
			if scenario == abort {
				assert.Empty(t, stored.Status.Updates)
			} else {
				assert.Equal(t, previous, stored.Status.Updates)
			}
			assert.Equal(t, requested, getUpdatesDifference(stored.Spec.Updates, stored.Status.Updates))
		})
	}
}
