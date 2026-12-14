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
	"testing"

	metal3api "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/stretchr/testify/assert"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestHostActivityChanged(t *testing.T) {
	host := func(state metal3api.ProvisioningState, status metal3api.OperationalStatus) *metal3api.BareMetalHost {
		bmh := &metal3api.BareMetalHost{}
		bmh.Status.Provisioning.State = state
		bmh.Status.OperationalStatus = status
		return bmh
	}
	servicing := host(metal3api.StateProvisioned, metal3api.OperationalStatusServicing)
	serviced := host(metal3api.StateProvisioned, metal3api.OperationalStatusOK)
	preparing := host(metal3api.StatePreparing, metal3api.OperationalStatusOK)
	available := host(metal3api.StateAvailable, metal3api.OperationalStatusOK)

	assert.True(t, hostActivityChanged(event.UpdateEvent{ObjectOld: servicing, ObjectNew: serviced}), "servicing finished")
	assert.True(t, hostActivityChanged(event.UpdateEvent{ObjectOld: preparing, ObjectNew: available}), "cleaning finished")
	assert.False(t, hostActivityChanged(event.UpdateEvent{ObjectOld: available, ObjectNew: available.DeepCopy()}))
	assert.False(t, hostActivityChanged(event.UpdateEvent{
		ObjectOld: &metal3api.HostFirmwareSettings{}, ObjectNew: &metal3api.HostFirmwareSettings{},
	}), "not a host")
}
