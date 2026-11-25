# API and Resource Definitions

## BareMetalHost

**Metal³** introduces the concept of **BareMetalHost** resource, which
defines a physical host and its properties. See [BareMetalHost
CR](https://doc.crds.dev/github.com/metal3-io/baremetal-operator/metal3.io/BareMetalHost/v1alpha1)
or check the source code at `apis/metal3.io/v1alpha1/baremetalhost_types.go`
for a detailed API description. See the [user
guide](https://book.metal3.io/bmo/introduction) for information on how to
manage hosts.

## Triggering Provisioning

Several conditions must be met in order to initiate provisioning.

1. Either `spec.image.url` contains a URL for a valid image file that
   is visible from within the cluster and from the host receiving the
   image, or `spec.customDeploy` is set.
1. The host must have `online` set to `true` so that the operator will
   keep the host powered on.
1. The host must have all of the BMC details.

To initiate deprovisioning, clear the image URL and `customDeploy`
from the host spec.

## Operation Progress

While the provisioner runs a deploy, clean or service operation, the host
status reports its progress in `status.provisioning`:

- `currentActivity` is the step that is currently running, in
   `<interface>.<step>` form. It is omitted when no step is running.
- `steps` lists the ordered steps of the current operation. Each step has
   a `name`, an optional human-readable `description`, and a `state`:
   `unknown`, `not-started`, `in-progress` or `completed`.
   `unknown` means the step's state cannot be determined.

Step states are best-effort snapshots: BMO polls Ironic periodically and
derives states from its step list and index. Ironic can change the list during
deployment, so states may be temporarily inaccurate or intermediate changes
may be missed. If an operation fails before a later poll corrects an
inaccurate completed state, that state may remain recorded.

If the operation fails, or the host records another error while it is
running, previously observed completed steps remain completed; other step
states become `unknown` because their progress can no longer be confirmed
(Ironic does not identify the failed step reliably). The current activity is
cleared and the error is reported in `status.errorMessage`. When the next
operation starts, BMO clears `status.provisioning.currentActivity`; it clears
the previous `status.errorMessage` when that operation returns a non-error
result. A successful operation also clears both fields. Run
`kubectl get bmh -o wide` to see the current activity of each host.

```yaml
status:
  provisioning:
    state: provisioning
    currentActivity: deploy.write_image
    steps:
    - name: deploy.deploy
      state: completed
      description: Initiating deployment
    - name: deploy.write_image
      state: in-progress
      description: Writing image to disk
    - name: deploy.boot_instance
      state: not-started
      description: Booting instance
```

## Unmanaged Hosts

Hosts created without BMC details will be left in the `unmanaged`
state until the details are provided. Unmanaged hosts cannot be
provisioned and their power state is undefined.

## Pausing reconciliation

It is possible to pause the reconciliation of a BareMetalHost object by adding
an annotation `baremetalhost.metal3.io/paused`. **Metal³**  provider sets the
value of this annotation as `metal3.io/capm3` when the cluster to which the
**BareMetalHost** belongs, is paused and removes it when the cluster is
not paused. If you want to pause the reconciliation of **BareMetalHost** you can
put any value on this annotation **other than `metal3.io/capm3`**. Please make
sure that you remove the annotation  **only if the value of the annotation is
not `metal3.io/capm3`, but another value that you have provided**. Removing the
annotation will enable the reconciliation again.

## HostFirmwareSettings

A **HostFirmwareSettings** resource is used to manage BIOS settings for a host,
there is a one-to-one mapping with **BareMetalHosts**.  The resource is
created during host registration.  BIOS values are filled in later when
they are read from Ironic.  These settings are the complete actual BIOS
configuration names returned from the BMC, typically 100-200 settings per
host, as compared to the three vendor-independent fields stored in the
**BareMetalHosts** `firmware` field.

See [HostFirmwareSettings
CR](https://doc.crds.dev/github.com/metal3-io/baremetal-operator/metal3.io/HostFirmwareSettings/v1alpha1)
or check the source code at `apis/metal3.io/v1alpha1/hostfirmwaresettings_types.go`
for a detailed API description. See the [firmware settings
guide](https://book.metal3.io/bmo/firmware_settings) for information on how to
change firmware settings.

## FirmwareSchema

A **FirmwareSchema** resource contains the limits each setting, specific to
each host.  This data comes directly from the BMC via Ironic. It can be used
to prevent misconfiguration of the **HostFirmwareSettings** *spec* field so
that invalid values are not sent to the host. The **FirmwareSchema** has a
unique identifier derived from its settings and limits. Multiple hosts may therefore
have the same **FirmwareSchema** identifier so its likely that more than one
**HostFirmwareSettings** reference the same **FirmwareSchema** when
hardware of the same vendor and model are used.

See [FirmwareSchema
CR](https://doc.crds.dev/github.com/metal3-io/baremetal-operator/metal3.io/FirmwareSchema/v1alpha1)
or check the source code at `apis/metal3.io/v1alpha1/firmwareschema_types.go`
for a detailed API description.

## HardwareData

A **HardwareData** resource contains hardware specifications data of a
specific host and it is tightly coupled to its owner resource
BareMetalHost. The data in the HardwareData comes from Ironic after a
successful inspection phase. The operator creates HardwareData when
inspection completes, before the host moves from inspecting to
preparing. HardwareData gets deleted automatically by the operator
whenever its BareMetalHost is deleted. Deprovisioning of the
BareMetalHost should not trigger the deletion of HardwareData, but a
later re-inspection can recreate it (with the same name and namespace)
with the latest inspection data retrieved from Ironic. HardwareData holds
the same name and namespace as its corresponding BareMetalHost resource.
Currently, HardwareData doesn't have *Status* subresource but only the
*Spec*.

See [HardwareData
CR](https://doc.crds.dev/github.com/metal3-io/baremetal-operator/metal3.io/HardwareData/v1alpha1)
or check the source code at `apis/metal3.io/v1alpha1/hardwaredata_types.go`
for a detailed API description.

## PreprovisioningImage

A **PreprovisioningImage** resource is automatically created by
baremetal-operator for each BareMetalHost to ensure creation of a
*preprovisioning image* for it. In this context, a preprovisioning image
is an ISO or initramfs file that contains the [Ironic
agent](https://docs.openstack.org/ironic-python-agent/). The relevant
parts of BareMetalHost are copied to the PreprovisioningImage *Spec*,
the resulting image is expected to appear in the *Status*.

The baremetal-operator project contains a simple controller for
PreprovisioningImages that uses images provided in the environment
variables `DEPLOY_ISO_URL` and `DEPLOY_RAMDISK_URL`. More sophisticated
controllers may be written downstream (for example, the OpenShift
[image-customization-controller](https://github.com/openshift/image-customization-controller)).

See [PreprovisioningImage
CR](https://doc.crds.dev/github.com/metal3-io/baremetal-operator/metal3.io/PreprovisioningImage/v1alpha1)
or check the source code at `apis/metal3.io/v1alpha1/preprovisioningimage_types.go`
for a detailed API description.

## BareMetalSwitch

A **BareMetalSwitch** resource represents a Top-of-Rack network switch
that can be accessed to manage the switch ports connecting BareMetalHosts to
the network. When the BareMetalSwitch controller is enabled, the operator
watches BareMetalSwitch resources and generates an INI-format configuration file
that is written to a Kubernetes secret. This secret is expected to be mounted
into the Ironic networking service, which in turn reads it to know how
to connect to each switch and configure port VLANs during bare metal
provisioning. Each BareMetalSwitch references a credentials secret containing
the authentication details needed to access the switch. If a switch's
credential secret is missing or misconfigured, the controller skips that switch
and continues generating config for the remaining healthy switches.

See [BareMetalSwitch
CR](https://doc.crds.dev/github.com/metal3-io/baremetal-operator/metal3.io/BareMetalSwitch/v1alpha1)
or check the source code at `apis/metal3.io/v1alpha1/baremetalswitch_types.go`
for a detailed API description.

The BareMetalSwitch controller is enabled when the `IronicNetworking`
feature gate is enabled. Creating a BareMetalSwitch requires this gate. See
[Configuration](configuration.md).

## HostFirmwareComponents

A **HostFirmwareComponents** resource tracks BIOS and BMC firmware
versions for a host, with a one-to-one mapping to **BareMetalHost**.
The operator creates it during registration when the provisioner
reports firmware components. Desired updates are listed in `spec.updates`
as component name and image URL pairs. Those updates are applied in
`preparing`, or on a provisioned host during servicing when a matching
**HostUpdatePolicy** allows it.

See [HostFirmwareComponents
CR](../apis/metal3.io/v1alpha1/hostfirmwarecomponents_types.go)
for a detailed API description. See the [firmware updates
guide](https://book.metal3.io/bmo/firmware_updates) for how to
apply firmware updates.

## HostUpdatePolicy

A **HostUpdatePolicy** resource opts a host into live firmware changes
while it is provisioned. The name must match the BareMetalHost.
`spec.firmwareSettings` and `spec.firmwareUpdates` can each be set to:

- `onPreparing` (default): apply changes in `preparing` only.
- `onReboot`: apply changes on the next reboot of a provisioned host.
- `onRequest`: apply changes to a provisioned host only when requested
  with the `service.metal3.io` annotation, without rebooting it first.

Applying changes on a provisioned host sets `operationalStatus` to
`servicing`. A reboot only applies `onReboot` changes, and the
annotation only applies `onRequest` changes.

To request servicing, add the `service.metal3.io` annotation to a
provisioned host. The host does not need to be powered on, and its power
state follows `spec.online` again once servicing has finished. The
operator removes the annotation once servicing has finished, or right
away if there is nothing to apply. Do not remove it while servicing is
in progress. If no field is set to `onRequest`, the operator removes the
annotation and publishes a `ServiceAnnotationIgnored` event. The
servicing steps themselves may still reboot the host when the change
requires it. Do not add the annotation while servicing triggered by a
reboot is in progress, or reboot the host while servicing requested
with the annotation is in progress.
This annotation is a temporary solution and may be deprecated once a
dedicated API for host operations is available.

See [HostUpdatePolicy
CR](../apis/metal3.io/v1alpha1/hostupdatepolicy_types.go)
for a detailed API description. See the [live updates
guide](https://book.metal3.io/bmo/live_updates_servicing).

## BMCEventSubscription

A **BMCEventSubscription** resource registers a webhook destination
on a host BMC so that hardware events can be forwarded. It references
a BareMetalHost by name and an optional secret of HTTP headers to send
with each notification.

See [BMCEventSubscription
CR](../apis/metal3.io/v1alpha1/bmceventsubscription_types.go)
for a detailed API description.

## DataImage

A **DataImage** resource attaches a virtual-media image (for example an
ISO) to a BareMetalHost. The name must match the BareMetalHost. The
controller attaches `spec.url` via the BMC and reports the currently
attached image in status.

See [DataImage
CR](../apis/metal3.io/v1alpha1/dataimage_types.go)
for a detailed API description.

## HostClaim

> **⚠️ Under development.** This API is not ready for use. The
> controller is not functional yet; the CRD exists for early review
> only.

A **HostClaim** selects and binds a BareMetalHost, then copies
provisioning fields (image, user/network/meta data, custom deploy,
power) onto that host. It is an alternative to writing those fields
directly on the BareMetalHost, typically used when a consumer such as
Cluster API claims hardware. The HostClaim controller is disabled by
default and is enabled with the `-hostclaims` flag.

See [HostClaim
CR](../apis/metal3.io/v1alpha1/hostclaim_types.go)
for a detailed API description.

## HostDeployPolicy

> **⚠️ Under development.** This API is not ready for use. It is part
> of the HostClaim work; the controller is not functional yet.

A **HostDeployPolicy** restricts which namespaces may bind
BareMetalHosts in the policy's namespace via HostClaim
(`spec.hostClaimNamespaces`).

See [HostDeployPolicy
CR](../apis/metal3.io/v1alpha1/hostdeploypolicy_types.go)
for a detailed API description.

## HostNetworkAttachment

A **HostNetworkAttachment** describes switchport configuration (access,
trunk, or hybrid VLAN mode) that a BareMetalHost can reference from
`spec.networkInterfaces`. The BareMetalSwitch controller uses this
together with BareMetalSwitch resources to generate Ironic networking
configuration.
Creating a HostNetworkAttachment requires the `IronicNetworking` feature gate.

See [HostNetworkAttachment
CR](https://doc.crds.dev/github.com/metal3-io/baremetal-operator/metal3.io/HostNetworkAttachment/v1alpha1)
or check the source code at `apis/metal3.io/v1alpha1/hostnetworkattachment_types.go`
for a detailed API description.
