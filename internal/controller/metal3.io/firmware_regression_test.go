package controllers

import (
	"context"
	"testing"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner"
	"github.com/stretchr/testify/require"
)

type firmwareNode struct {
	*mockProvisioner
	state    string
	inFlight []metal3api.FirmwareUpdate
	flashed  map[string]string
}

func newFirmwareNode(state string) *firmwareNode {
	return &firmwareNode{mockProvisioner: newMockProvisioner(), state: state, flashed: map[string]string{}}
}

func (n *firmwareNode) Prepare(_ context.Context, data provisioner.PrepareData, unprepared, _ bool) (provisioner.Result, bool, error) {
	if n.state == "clean wait" {
		return provisioner.Result{Dirty: true}, false, nil
	}
	if unprepared && len(data.TargetFirmwareComponents) > 0 {
		n.state, n.inFlight = "clean wait", data.TargetFirmwareComponents
		return provisioner.Result{Dirty: true}, true, nil
	}
	return provisioner.Result{}, unprepared, nil
}

func (n *firmwareNode) Service(_ context.Context, data provisioner.ServicingData, unprepared, restart bool) (provisioner.Result, bool, error) {
	switch n.state {
	case "service wait":
		if !data.HasFirmwareSpec {
			n.state, n.inFlight = "active", nil
			return provisioner.Result{Dirty: true}, true, nil
		}
		return provisioner.Result{Dirty: true}, false, nil
	case "service failed":
		if !restart {
			return provisioner.Result{ErrorMessage: "servicing failed"}, false, nil
		}
		unprepared = true
	}
	if unprepared && len(data.TargetFirmwareComponents) > 0 {
		n.state, n.inFlight = "service wait", data.TargetFirmwareComponents
		return provisioner.Result{Dirty: true}, true, nil
	}
	n.state = "active"
	return provisioner.Result{}, unprepared, nil
}

func (n *firmwareNode) finish(state string, components ...string) {
	for _, update := range n.inFlight {
		for _, component := range components {
			if update.Component == component {
				n.flashed[component] = update.URL
			}
		}
	}
	n.state, n.inFlight = state, nil
}

type firmwareCase struct {
	t    *testing.T
	r    *BareMetalHostReconciler
	info *reconcileInfo
	host *metal3api.BareMetalHost
	node *firmwareNode
}

func newFirmwareCase(t *testing.T, state metal3api.ProvisioningState, nodeState string, spec, applied []metal3api.FirmwareUpdate) *firmwareCase {
	t.Helper()
	host := newDefaultNamedHost(t, "host-0")
	host.Status.Provisioning.State = state
	host.Status.OperationalStatus = metal3api.OperationalStatusOK
	hfc := newHostFirmwareComponents(host)
	hfc.Spec.Updates, hfc.Status.Updates = spec, applied
	c := &firmwareCase{t: t, r: newTestReconciler(t, host, hfc), host: host, node: newFirmwareNode(nodeState)}
	for _, u := range applied {
		c.node.flashed[u.Component] = u.URL
	}
	c.info = makeReconcileInfo(host)
	c.info.request = newRequest(host)
	c.syncComponents()
	return c
}

func (c *firmwareCase) syncComponents() {
	c.t.Helper()
	r := &HostFirmwareComponentsReconciler{Client: c.r.Client, Log: c.r.Log, ProvisionerFactory: c.r.ProvisionerFactory}
	_, err := r.Reconcile(c.t.Context(), c.info.request)
	require.NoError(c.t, err)
}

func (c *firmwareCase) get() *metal3api.HostFirmwareComponents {
	c.t.Helper()
	hfc := &metal3api.HostFirmwareComponents{}
	require.NoError(c.t, c.r.Get(c.t.Context(), c.info.request.NamespacedName, hfc))
	return hfc
}

func (c *firmwareCase) setSpec(updates []metal3api.FirmwareUpdate) {
	c.t.Helper()
	hfc := c.get()
	hfc.Spec.Updates = updates
	hfc.Generation++
	require.NoError(c.t, c.r.Update(c.t.Context(), hfc))
	c.syncComponents()
}

func (c *firmwareCase) service() {
	c.t.Helper()
	hup := newHostUpdatePolicy(c.host, metal3api.HostUpdatePolicyOnReboot)
	c.r.doServiceIfNeeded(c.t.Context(), c.node, c.info, hup, []metal3api.UpdatePolicy{metal3api.HostUpdatePolicyOnReboot})
	c.syncComponents()
}

func (c *firmwareCase) prepare() {
	c.t.Helper()
	c.r.actionPreparing(c.t.Context(), c.node, c.info)
	c.syncComponents()
}

func updates(pairs ...string) []metal3api.FirmwareUpdate {
	var list []metal3api.FirmwareUpdate
	for i := 0; i < len(pairs); i += 2 {
		list = append(list, metal3api.FirmwareUpdate{Component: pairs[i], URL: "https://example.com/" + pairs[i+1]})
	}
	return list
}

const v1, v2 = "https://example.com/v1", "https://example.com/v2"

func TestFirmwareRestoredAfterAbort(t *testing.T) {
	c := newFirmwareCase(t, metal3api.StateProvisioned, "active", updates("bmc", "v2"), updates("bmc", "v1"))
	c.service()
	c.service()
	require.Equal(t, "service wait", c.node.state)

	c.setSpec(nil)
	c.service()
	require.Equal(t, "active", c.node.state, "removing the request aborts servicing")
	require.Equal(t, v1, c.node.flashed["bmc"])

	c.setSpec(updates("bmc", "v2"))
	for range 4 {
		c.service()
		if c.node.state == "service wait" {
			c.node.finish("active", "bmc")
		}
	}
	t.Logf("node has %s, status says %v", c.node.flashed["bmc"], c.get().Status.Updates)
	require.Equal(t, v2, c.node.flashed["bmc"], "the restored update must still be applied")
	require.Equal(t, updates("bmc", "v2"), c.get().Status.Updates)
	require.Empty(t, c.get().Status.PendingUpdates)
}

func TestFirmwareRemovedDuringCleaning(t *testing.T) {
	c := newFirmwareCase(t, metal3api.StatePreparing, "manageable", updates("bmc", "v2"), updates("bmc", "v1"))
	c.prepare()
	require.Equal(t, "clean wait", c.node.state)
	c.setSpec(nil)
	c.prepare()
	c.node.finish("manageable", "bmc")
	c.prepare()
	require.Equal(t, v2, c.node.flashed["bmc"])
	require.Equal(t, updates("bmc", "v2"), c.get().Status.Updates)
	require.Empty(t, c.get().Status.PendingUpdates)

	c.setSpec(updates("bmc", "v1"))
	for range 3 {
		c.prepare()
		if c.node.state == "clean wait" {
			c.node.finish("manageable", "bmc")
		}
	}
	t.Logf("node has %s, status says %v", c.node.flashed["bmc"], c.get().Status.Updates)
	require.Equal(t, v1, c.node.flashed["bmc"], "going back to v1 must flash v1")
	require.Equal(t, updates("bmc", "v1"), c.get().Status.Updates)
	require.Empty(t, c.get().Status.PendingUpdates)
}

func TestFirmwareRollbackAfterPartialFailure(t *testing.T) {
	c := newFirmwareCase(t, metal3api.StateProvisioned, "active", updates("bmc", "v2", "bios", "v2"), updates("bmc", "v1"))
	c.service()
	c.service()
	require.Equal(t, "service wait", c.node.state)
	c.node.finish("service failed", "bmc")
	c.service()
	require.Equal(t, metal3api.ServicingError, c.host.Status.ErrorType)
	require.Equal(t, v2, c.node.flashed["bmc"])
	require.Empty(t, c.get().Status.Updates)
	require.Empty(t, c.get().Status.PendingUpdates)

	c.setSpec(updates("bmc", "v1"))
	for range 4 {
		c.service()
		if c.node.state == "service wait" {
			c.node.finish("active", "bmc")
		}
	}
	t.Logf("node has %s, status says %v", c.node.flashed["bmc"], c.get().Status.Updates)
	require.Equal(t, v1, c.node.flashed["bmc"], "going back to v1 must flash v1")
	require.Equal(t, updates("bmc", "v1"), c.get().Status.Updates)
	require.Empty(t, c.get().Status.PendingUpdates)
}

func TestFirmwareClearedThenRequestedAgain(t *testing.T) {
	c := newFirmwareCase(t, metal3api.StatePreparing, "manageable", updates("bmc", "v2"), updates("bmc", "v2"))
	c.setSpec(nil)
	c.prepare()
	require.Empty(t, c.get().Status.Updates)
	require.Empty(t, c.get().Status.PendingUpdates)
	c.node.flashed["bmc"] = v1
	c.setSpec(updates("bmc", "v2"))
	for range 3 {
		c.prepare()
		if c.node.state == "service wait" {
			c.node.finish("manageable", "bmc")
		}
	}
	t.Logf("node has %s, status says %v", c.node.flashed["bmc"], c.get().Status.Updates)
	require.Equal(t, v2, c.node.flashed["bmc"], "the update must be sent again")
	require.Equal(t, updates("bmc", "v2"), c.get().Status.Updates)
	require.Empty(t, c.get().Status.PendingUpdates)
}

func TestFirmwarePolicyChangedDuringService(t *testing.T) {
	for _, complete := range []bool{false, true} {
		name := "cancelled"
		if complete {
			name = "completed"
		}
		t.Run(name, func(t *testing.T) {
			requested := updates("bmc", "v2")
			c := newFirmwareCase(t, metal3api.StateProvisioned, "active", requested, updates("bmc", "v1"))
			c.service()
			c.service()
			require.Equal(t, "service wait", c.node.state)
			require.Equal(t, requested, c.get().Status.PendingUpdates)
			if complete {
				c.node.finish("active", "bmc")
			}
			hup := newHostUpdatePolicy(c.host, metal3api.HostUpdatePolicyOnPreparing)
			for range 2 {
				c.r.doServiceIfNeeded(t.Context(), c.node, c.info, hup, []metal3api.UpdatePolicy{metal3api.HostUpdatePolicyOnReboot})
				c.syncComponents()
			}
			require.Equal(t, "active", c.node.state)
			require.Equal(t, metal3api.OperationalStatusOK, c.host.Status.OperationalStatus)
			require.Empty(t, c.get().Status.PendingUpdates)
			c.service()
			c.service()
			got := c.get()
			if complete {
				require.Equal(t, "active", c.node.state)
				require.Equal(t, requested, got.Status.Updates)
				require.Empty(t, got.Status.PendingUpdates)
			} else {
				require.Equal(t, requested, got.Status.PendingUpdates)
				require.Equal(t, v1, c.node.flashed["bmc"])
				require.Equal(t, "service wait", c.node.state, "firmware must be retryable after policy restoration")
			}
		})
	}
}
