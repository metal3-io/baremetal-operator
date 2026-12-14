# Baremetal Operator end to end tests

The work here is heavily inspired by the Cluster API e2e framework.

The idea is to have fairly flexible framework that allows running tests in
different contexts. For CI we mainly rely on libvirt, but the tests are meant to
be reusable so that they can run also on real hardware. This is accomplished by
tuning the tests based on a configuration file and flags. Examples can be seen
in `config`.

In the CI system we use a script ([ci-e2e.sh](../../hack/ci-e2e.sh)) to make
some preparations before running the test suite. The script creates VMs to
represent BareMetalHosts, and configures either VBMC or sushy-tools to be used
as BMC. Ironic runs in the "host network" of the kind cluster in the test. The
kind cluster is then configured to expose the relevant ports on the actual host
so that they can be reached from the BareMetalHost VMs.
With `BMC_PROTOCOL=fixture` the script skips the VMs, BMC emulators and Ironic,
and runs the suite against the fixture provisioner (`config/fixture.yaml`).

However, before running the script ensure the environment is setup correctly:

```bash
make verify-e2e-prerequisites
```

This check uses a script that currently runs only on Ubuntu. If any required
components are missing, run the same script to install them:

```bash
# After running the script, you may need to log out/in (or start a new shell)
# before docker works without sudo.
./hack/e2e/ensure_e2e_prerequisites.sh
```

Please note that the script installs Go in `/usr/local/go`. If you want to invoke
the e2e Makefile target directly with `make test-e2e`, you may need to adjust your
`PATH` accordingly.

Currently there are two sets of tests, which cannot be ran together in the same
cluster. One is the "optional" set, currently consists of only the
upgrade tests (`upgrade_*_test.go`), and the "required" set, which are the ones
required to run in every BMO PR. Every spec is labeled (via Ginkgo's
`Label(...)`) with its tier (`required` or `optional`), plus additional area
labels (e.g. `provision`, `inspection`, `firmware`).

Which tier(s) run is controlled entirely by the `GINKGO_LABEL_FILTER` env var,
a single [Ginkgo label-filter expression](https://onsi.github.io/ginkgo/#spec-labels)
applied consistently whether you invoke `make test-e2e` directly or through
`hack/ci-e2e.sh`. `hack/ci-e2e.sh` defaults `GINKGO_LABEL_FILTER` to
`required` (the mandatory tier); `make test-e2e` on its own (e.g. for
the fixture provider) defaults it to an empty filter, running the whole
suite.

E.g. Here is how to run the E2E required tests:

```bash
./hack/ci-e2e.sh
```

And here is how to run the E2E optional tests:

```bash
export GINKGO_LABEL_FILTER="optional"
./hack/ci-e2e.sh
```

`GINKGO_FOCUS` and `GINKGO_SKIP` are still available, but only intended for
ad-hoc developer runs, not for tier selection. They are regex-based (as opposed
to the label-based `GINKGO_LABEL_FILTER`) and match against the spec text (case
sensitive). `GINKGO_FOCUS` can be set manually to run specific tests. The
options for these can be found as the first string value (formatting included)
of the line with `Describe` or `It`. These can also be combined with other
proceeding sections to match to even more specific test sections. The value
`GINKGO_FOCUS` uses is a regexp that should match the description of the spec
but not match the regexp specified in `GINKGO_SKIP`.

Example:

```go
var _ = Describe("basic", ...
  It("should control power cycle of BMH though annotations", ...
...
  )
)
```

Could be used with:

```bash
export GINKGO_FOCUS="basic should control power"
```

A special tag `ironic` can be used to run all tests that exercise the Ironic
provisioner (as opposed to only BMO itself).

Additionally, if you wish to run multiple different tests, just maually
add another `--focus=` with string to the root Makefile's `test-e2e`
target.

Skipping tests works otherwise similiarly to adding focus, but in the Makefile
`GINKGO_SKIP` is split separated by space. Thus, you can either use
test-specific words with it or you can add another `--skip=` with a longer
string to the `test-e2e` target.

`BMC_PROTOCOL` can also be set manually. By default the [ci-e2e.sh](../../hack/ci-e2e.sh)
script runs it as `redfish`, but it can also be set to `redfish-virtualmedia`,
`redfish`, or `ipmi`. Ipmi uses `vbmc` as the BMO e2e emulator, whereas the
others use `sushy-tools`.

After the tests are run, please ensure proper cleanup before running them again.
The due process for ensuring all is clean for the next run is (in the
root directory):

```bash
make clean-e2e
```

If you want to keep the image directory, run the following command instead:

```bash
make KEEP_E2E_IMAGES=true clean-e2e
```

In addition, make sure related docker containers are removed as well.

It is also possible to run the tests with the fixture provider instead of
Ironic. Without any changes, the whole suite (including optional tests) will be
run. Please note, however, that it is quite questionable to call this
configuration "end to end".

Fixture provider is configured to be the default one. This is how to run the e2e
test suite with it:

```bash
make test-e2e
```

If you want to run tests using IPv6 only networking, set `USE_IPV6=true`. IPv6
testing is not supported with fixture tests. IrSO version 0.10 is minimum
requirement for the tests. At the time of writing, this also requires using IPA
image which is built with `DIB_SIMPLE_INIT_NO_DHCP_FALLBACK=1`. This is not the
case with the upstream IPA image.

IPv6 only tests also disables checking provisioned images over SSH, because
assigning static IPv6 addresses with dnsmasq is not as straightforward as
assigning IPv4 addresses.

_Please note_ that the configuration files with IP addresses are created only
the first time when the tests are run. If you want to change the IP version you
need to remove the configuration files. This is automatically done by e2e
cleanup:

```bash
make clean-e2e
```

## BMCs config

In case you want to run the tests with your own hardware, the information
regarding BMCs should be stored in a yaml file, whose path is exported to
`E2E_BMCS_CONF_FILE` variable (please take a look at
[bmcs-redfish-virtualmedia.yaml](config/bmcs-redfish-virtualmedia.yaml.tmpl)
to understand the file structure).

## TLS-hardened IPA (Ironic Python Agent) downloads

The image server used in CI (managed by `vbmctl`, see
[test/vbmctl](../vbmctl)) caches the Ironic Python Agent (IPA) kernel/ramdisk
tarball, the cirros disk image and the SystemRescue ISO. By default, Ironic's
`ramdisk-downloader` init container fetches the IPA tarball from this server.

`ci-e2e.sh` generates a self-signed TLS certificate for the image server using
`openssl` and configures Ironic to download the IPA tarball over HTTPS,
validating the image server's certificate via `spec.tls.trustedCA`
(`data/ironic-standalone-operator/components/trusted-ca`). `vbmctl` has no
built-in TLS support; instead, the certificate/key and a static nginx
configuration file adding an HTTPS server block
(`config/nginx-tls.conf`) are mounted into the image server container using
the generic `extraMounts`/`extraPorts` fields of its `imageServer` config
(see `config/vbmctl.yaml.tmpl` and [test/vbmctl](../vbmctl)).
The `ramdisk-downloader` init container itself is replaced via
`spec.overrides.initContainers` (an experimental ironic-standalone-operator
feature, enabled via `FEATURE_GATES=Overrides=true`) so that `CURL_CA_BUNDLE`
can be set, since ironic-standalone-operator does not otherwise pass this
through.

The disk image (`IMAGE_URL`) and the live-ISO (`ISO_IMAGE_URL`) are served
from the same image server over HTTPS as well, so that the whole provisioning
flow is exercised with TLS. Ironic is also configured to pass `ipa-insecure=0`
to IPA through `spec.deployRamdisk.extraKernelParams`, which makes IPA verify
the certificates of the servers it talks to and download from. The CA
certificate is injected into the ramdisk by ironic-image (from
`spec.tls.trustedCA`).

> **Note:** ironic-image always adds its own `ipa-insecure=<value>` (default
> `1`) to the kernel parameters _before_ the ones from `extraKernelParams`, so
> the parameter appears twice on the kernel command line. IPA reads the
> command line into a dictionary, so the last occurrence is the effective one.
> `ipa-insecure=0` must therefore stay at the end of `extraKernelParams`.
> `VerifyIronicManagedBoot` checks the effective value from `/proc/cmdline`
> in the e2e tests.

## Tests

Here is a list of the currently implemented tests. As mentioned above, we divide
them into two sets, one required and one optional. The required tests must pass
on every PR before merging. Optional tests may be triggered for extra
verification but are not expected to run on all PRs. All tests are checked with
both redfish and ipmi protocols in CI.

**Required tests:**

- Inspection: Check that a BareMetalHost is registered and inspected when
  created, and that it becomes available after the inspection.
- External inspection: Check that a BareMetalHost, with inspection disabled and
  hardware details added through an annotation, skips inspection, accepts the
  hardware details from the annotation and becomes available.
- Re-inspection: Check that an available BareMetalHost is re-inspected when the
  inspect annotation is added and that this updates the hardware details.
- Provisioning: Check that an available BareMetalHost can be provisioned, that
  it can be detatched, deleted and re-created, with the status annotation,
  without affecting the host. Finally checks that the BareMetalHost can be
  deprovisioned and becomes available again.
- Live-ISO: Check that an available BareMetalHost can be provisioned with a
  live-ISO image.
- Automated cleaning: Check that when automated cleaning is enabled the disks are
  cleaned after deprovision.
- Networking: Check that switch port configurations specified via NetworkInterfaces
  and HostNetworkAttachments are correctly resolved, validated, and applied to
  Ironic ports during registration.

**Optional tests:**

- Bare Metal Operator upgrade: Check that an older version of the Bare Metal
  Operator works by creating a BareMetalHost with external inspection. Then
  upgrade the Bare Metal Operator and check the BareMetalHost can be
  provisioned with the upgraded version.
