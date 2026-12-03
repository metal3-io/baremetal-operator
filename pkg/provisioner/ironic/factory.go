package ironic

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/baremetal/v1/drivers"
	"github.com/gophercloud/gophercloud/v2/pagination"
	"github.com/metal3-io/baremetal-operator/pkg/features"
	. "github.com/metal3-io/baremetal-operator/pkg/logging"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner"
	"github.com/metal3-io/baremetal-operator/pkg/provisioner/ironic/clients"
	"github.com/metal3-io/baremetal-operator/pkg/secretutils"
	ironicv1alpha1 "github.com/metal3-io/ironic-standalone-operator/api/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var ironicProvisionerCacheDefaultTTL = 5 * time.Second

type ironicProvisionerCache struct {
	lock              sync.Mutex
	expiresAt         time.Time
	clientIronic      *gophercloud.ServiceClient
	availableFeatures clients.AvailableFeatures
}

type ironicProvisionerFactory struct {
	log    logr.Logger
	config ironicConfig

	// Keep pointers to ironic client configured with the global
	// auth settings to reuse the connection between reconcilers.
	clientIronic *gophercloud.ServiceClient

	// Kubernetes client for reading Ironic CR
	k8sClient client.Client
	apiReader client.Reader

	// Ironic CR configuration
	ironicName      string
	ironicNamespace string

	// Information to cache between reconciliations
	cache    *ironicProvisionerCache
	cacheTTL time.Duration

	// HTTP client timeout for all requests to Ironic
	clientTimeout time.Duration
}

func NewProvisionerFactory(logger logr.Logger, havePreprovImgBuilder bool) (provisioner.Factory, error) {
	factory := ironicProvisionerFactory{
		log:   logger.WithName("ironic"),
		cache: new(ironicProvisionerCache),
	}

	err := factory.init(havePreprovImgBuilder)
	return factory, err
}

func NewProvisionerFactoryWithClient(logger logr.Logger, havePreprovImgBuilder bool, k8sClient client.Client, apiReader client.Reader, ironicName, ironicNamespace string) (provisioner.Factory, error) {
	factory := ironicProvisionerFactory{
		log:             logger.WithName("ironic"),
		cache:           new(ironicProvisionerCache),
		k8sClient:       k8sClient,
		apiReader:       apiReader,
		ironicName:      ironicName,
		ironicNamespace: ironicNamespace,
	}

	err := factory.init(havePreprovImgBuilder)
	return factory, err
}

func (f *ironicProvisionerFactory) init(havePreprovImgBuilder bool) error {
	var err error

	if cacheTTLString := os.Getenv("IRONIC_CLIENT_CACHE_TTL"); cacheTTLString != "" {
		f.cacheTTL, err = time.ParseDuration(cacheTTLString)
		if err != nil {
			return fmt.Errorf("invalid IRONIC_CLIENT_CACHE_TTL %q: %w", cacheTTLString, err)
		}
		if f.cacheTTL < 0 {
			return fmt.Errorf("invalid IRONIC_CLIENT_CACHE_TTL %q: must be >= 0", cacheTTLString)
		}
	} else {
		f.cacheTTL = ironicProvisionerCacheDefaultTTL
	}

	if timeoutString := os.Getenv("IRONIC_CLIENT_TIMEOUT"); timeoutString != "" {
		f.clientTimeout, err = time.ParseDuration(timeoutString)
		if err != nil {
			return fmt.Errorf("invalid IRONIC_CLIENT_TIMEOUT %q: %w", timeoutString, err)
		}
		if f.clientTimeout <= 0 {
			return fmt.Errorf("invalid IRONIC_CLIENT_TIMEOUT %q: must be > 0", timeoutString)
		}
	}

	f.config, err = loadConfigFromEnv(havePreprovImgBuilder)
	if err != nil {
		return err
	}

	if f.ironicName != "" && f.ironicNamespace != "" {
		f.log.Info("will use Ironic resource configuration",
			"ironicName", f.ironicName,
			"ironicNamespace", f.ironicNamespace,
			"deployKernelURL", f.config.deployKernelURL,
			"deployRamdiskURL", f.config.deployRamdiskURL,
			"deployISOURL", f.config.deployISOURL,
			"liveISOForcePersistentBootDevice", f.config.liveISOForcePersistentBootDevice,
		)
		// NOTE(dtantsur): the Ironic object will be loaded from the client cache on each reconciliation, so exiting here.
		return nil
	}

	f.log.V(1).Info("will use environment variables configuration")
	// For environment variable mode, validate configuration early and create a static client
	ironicAuth, err := clients.LoadAuth()
	if err != nil {
		return err
	}

	ironicEndpoint, err := loadEndpointsFromEnv()
	if err != nil {
		return err
	}

	tlsConf := loadTLSConfigFromEnv()

	f.log.Info("ironic settings from environment variables",
		"endpoint", ironicEndpoint,
		"ironicAuthType", ironicAuth.Type,
		"deployKernelURL", f.config.deployKernelURL,
		"deployRamdiskURL", f.config.deployRamdiskURL,
		"deployISOURL", f.config.deployISOURL,
		"liveISOForcePersistentBootDevice", f.config.liveISOForcePersistentBootDevice,
		"directDeployForcePersistentBootDevice", f.config.directDeployForcePersistentBootDevice,
		"CACertFile", tlsConf.TrustedCAFile,
		"ClientCertFile", tlsConf.ClientCertificateFile,
		"ClientPrivKeyFile", tlsConf.ClientPrivateKeyFile,
		"TLSInsecure", tlsConf.InsecureSkipVerify,
		"SkipClientSANVerify", tlsConf.SkipClientSANVerify,
	)

	f.clientIronic, err = clients.IronicClient(ironicEndpoint, ironicAuth, tlsConf, f.clientTimeout)
	if err != nil {
		return err
	}

	return nil
}

func (f ironicProvisionerFactory) refreshCache(ctx context.Context, createClient func() (*gophercloud.ServiceClient, error)) (*gophercloud.ServiceClient, clients.AvailableFeatures, error) {
	enableCache := f.cacheTTL > 0
	if enableCache {
		f.cache.lock.Lock()
		defer f.cache.lock.Unlock()

		isExpired := time.Now().After(f.cache.expiresAt)
		if f.cache.clientIronic != nil && f.cache.availableFeatures.MaxVersion != 0 && !isExpired {
			return f.cache.clientIronic, f.cache.availableFeatures, nil // cache is up-to-date
		}

		f.log.V(VerbosityLevelDebug).Info("client cache expired, refreshing", "TTL", f.cacheTTL, "HasGlobalClient", f.ironicName == "")
	} else {
		f.log.V(VerbosityLevelDebug).Info("creating and verifying a client (cache disabled)", "HasGlobalClient", f.ironicName == "")
	}

	newClient, err := createClient()
	if err != nil {
		return nil, clients.AvailableFeatures{}, err
	}

	// NOTE(dtantsur): verify the connection by checking the available feature and
	// the list of enabled drivers (which is indicative of the conductor health).
	// We do it without lifting the lock since the goal here is to reduce the load on Ironic.
	// If the lock is lifted, all concurrent reconcilers will do the same requests.

	availableFeatures, err := f.initAvailableFeature(ctx, newClient)
	if err != nil {
		return nil, clients.AvailableFeatures{}, err
	}

	availableFeatures.InspectInterfaces, err = f.checkIronicConductor(ctx, newClient)
	if err != nil {
		return nil, clients.AvailableFeatures{}, err
	}

	if enableCache {
		// NOTE(dtantsur): the cache is only updated on success. If validation
		// fails, the cache stays expired until the next try.
		f.cache.clientIronic = newClient
		f.cache.availableFeatures = availableFeatures
		f.cache.expiresAt = time.Now().Add(f.cacheTTL)
	}

	return newClient, availableFeatures, nil
}

func (f ironicProvisionerFactory) initAvailableFeature(ctx context.Context, client *gophercloud.ServiceClient) (clients.AvailableFeatures, error) {
	availableFeatures, err := clients.GetAvailableFeatures(ctx, client)
	if err != nil {
		f.log.Info("error caught while checking endpoint, will retry", "endpoint", client.Endpoint, "error", err)
		return clients.AvailableFeatures{}, fmt.Errorf("%w: cannot reach ironic endpoint", provisioner.ErrNotReady)
	}

	client.Microversion = availableFeatures.ChooseMicroversion()
	availableFeatures.Log(f.log.V(1))

	return availableFeatures, nil
}

// checkIronicConductor checks that Ironic has drivers loaded and returns the
// enabled inspect interfaces of each driver. A driver without any enabled
// inspect interface still counts as loaded; its hosts keep the default
// inspect interface.
func (f ironicProvisionerFactory) checkIronicConductor(ctx context.Context, client *gophercloud.ServiceClient) (map[string][]string, error) {
	pager := drivers.ListDrivers(client, drivers.ListDriversOpts{
		Detail: true,
	})
	if pager.Err != nil {
		return nil, pager.Err
	}

	driverCount := 0
	inspectInterfaces := make(map[string][]string)
	err := pager.EachPage(ctx, func(_ context.Context, page pagination.Page) (bool, error) {
		actual, driverErr := drivers.ExtractDrivers(page)
		if driverErr != nil {
			return false, driverErr
		}
		driverCount += len(actual)
		for _, driver := range actual {
			inspectInterfaces[driver.Name] = driver.EnabledInspectInterfaces
		}
		return true, nil
	})
	if err != nil {
		f.log.Error(err, "Unexpected error from the drivers API, still initializing?")
		return nil, fmt.Errorf("%w: unexpected error from the drivers API", provisioner.ErrNotReady)
	}

	if driverCount == 0 {
		return nil, fmt.Errorf("%w: no drivers loaded in ironic", provisioner.ErrNotReady)
	}

	return inspectInterfaces, nil
}

func (f ironicProvisionerFactory) ironicProvisioner(ctx context.Context, hostData provisioner.HostData, publisher provisioner.EventPublisher) (*ironicProvisioner, error) {
	provisionerLogger := f.log.WithValues("host", ironicNodeName(hostData.ObjectMeta))

	var createClient func() (*gophercloud.ServiceClient, error)

	// Check if we should use Ironic CR configuration (fetch fresh config on each provisioner creation)
	if f.ironicName != "" && f.ironicNamespace != "" && f.k8sClient != nil {
		createClient = func() (*gophercloud.ServiceClient, error) {
			ironicEndpoint, ironicAuth, tlsConf, err := f.loadConfigFromIronicCR(ctx)
			// NOTE(dtantsur): the file may be created even if an error is returned, so plan deletion before checking err.
			if tlsConf.TrustedCAFileIsTemporary {
				defer func() {
					if rmErr := os.Remove(tlsConf.TrustedCAFile); rmErr != nil && !os.IsNotExist(rmErr) {
						provisionerLogger.Error(rmErr, "failed to remove temporary CA file", "file", tlsConf.TrustedCAFile)
					}
				}()
			}
			if err != nil {
				return nil, fmt.Errorf("failed to load configuration from Ironic resource %s/%s: %w", f.ironicNamespace, f.ironicName, err)
			}

			provisionerLogger.V(1).Info("ironic settings from Ironic resource",
				"ironicName", f.ironicName,
				"ironicNamespace", f.ironicNamespace,
				"endpoint", ironicEndpoint,
				"CACertFile", tlsConf.TrustedCAFile,
			)

			ironicClient, err := clients.IronicClient(ironicEndpoint, ironicAuth, tlsConf, f.clientTimeout)
			if err != nil {
				return nil, fmt.Errorf("failed to create a client from Ironic resource %s/%s: %w", f.ironicNamespace, f.ironicName, err)
			}
			return ironicClient, nil
		}
	} else {
		// Use the pre-configured client from environment variables
		createClient = func() (*gophercloud.ServiceClient, error) {
			// NOTE(dtantsur): refreshCache mutates the client by setting Microversion.
			// Make a shallow copy of the global client object to avoid data races.
			clientCopy := *f.clientIronic
			return &clientCopy, nil
		}
	}

	clientIronic, availableFeatures, err := f.refreshCache(ctx, createClient)
	if err != nil {
		return nil, err
	}

	p := &ironicProvisioner{
		config:                  f.config,
		objectMeta:              hostData.ObjectMeta,
		nodeID:                  hostData.ProvisionerID,
		bmcCreds:                hostData.BMCCredentials,
		bmcAddress:              hostData.BMCAddress,
		disableCertVerification: hostData.DisableCertificateVerification,
		bootMACAddress:          hostData.BootMACAddress,
		client:                  clientIronic,
		log:                     provisionerLogger,
		debugLog:                provisionerLogger.V(1),
		publisher:               publisher,
		availableFeatures:       availableFeatures,
	}

	return p, nil
}

// NewProvisioner returns a new Ironic Provisioner using the global
// configuration for finding the Ironic services.
// Returns provisioner.ErrNotReady if Ironic is not available yet.
func (f ironicProvisionerFactory) NewProvisioner(ctx context.Context, hostData provisioner.HostData, publisher provisioner.EventPublisher) (provisioner.Provisioner, error) {
	return f.ironicProvisioner(ctx, hostData, publisher)
}

func loadConfigFromEnv(havePreprovImgBuilder bool) (ironicConfig, error) {
	c := ironicConfig{
		havePreprovImgBuilder: havePreprovImgBuilder,
	}

	c.deployKernelURL = os.Getenv("DEPLOY_KERNEL_URL")
	c.deployRamdiskURL = os.Getenv("DEPLOY_RAMDISK_URL")
	c.deployISOURL = os.Getenv("DEPLOY_ISO_URL")
	if !havePreprovImgBuilder {
		// NOTE(dtantsur): with a PreprovisioningImage controller, it makes sense to set only the kernel.
		// Without it, either both or neither must be set.
		if (c.deployKernelURL == "" && c.deployRamdiskURL != "") ||
			(c.deployKernelURL != "" && c.deployRamdiskURL == "") {
			return c, errors.New("DEPLOY_KERNEL_URL and DEPLOY_RAMDISK_URL can only be set together")
		}
	}
	if c.deployKernelURL == "" && c.deployRamdiskURL != "" {
		return c, errors.New("DEPLOY_RAMDISK_URL requires DEPLOY_KERNEL_URL to be set also")
	}

	c.maxBusyHosts = 20
	if maxHostsStr := os.Getenv("PROVISIONING_LIMIT"); maxHostsStr != "" {
		value, err := strconv.Atoi(maxHostsStr)
		if err != nil {
			return c, fmt.Errorf("invalid value set for variable PROVISIONING_LIMIT=%s", maxHostsStr)
		}
		c.maxBusyHosts = value
	}

	if liveISOForcePersistentBootDevice := os.Getenv("LIVE_ISO_FORCE_PERSISTENT_BOOT_DEVICE"); liveISOForcePersistentBootDevice != "" {
		if liveISOForcePersistentBootDevice != "Default" && liveISOForcePersistentBootDevice != "Always" && liveISOForcePersistentBootDevice != "Never" {
			return c, errors.New("invalid value for variable LIVE_ISO_FORCE_PERSISTENT_BOOT_DEVICE, must be one of Default, Always or Never")
		}
		c.liveISOForcePersistentBootDevice = liveISOForcePersistentBootDevice
	}
	if directDeployForcePersistentBootDevice := os.Getenv("DIRECT_DEPLOY_FORCE_PERSISTENT_BOOT_DEVICE"); directDeployForcePersistentBootDevice != "" {
		if directDeployForcePersistentBootDevice != "Default" && directDeployForcePersistentBootDevice != "Always" && directDeployForcePersistentBootDevice != "Never" {
			return c, errors.New("invalid value for variable DIRECT_DEPLOY_FORCE_PERSISTENT_BOOT_DEVICE, must be one of Default, Always or Never")
		}
		c.directDeployForcePersistentBootDevice = directDeployForcePersistentBootDevice
	}

	c.externalURL = os.Getenv("IRONIC_EXTERNAL_URL_V6")

	// Let's see if externalURL looks like a URL
	if c.externalURL != "" {
		_, externalURLParseErr := url.Parse(c.externalURL)

		if externalURLParseErr != nil {
			return c, externalURLParseErr
		}
	}

	c.provNetDisabled = strings.ToLower(os.Getenv("PROVISIONING_NETWORK_DISABLED")) == "true"

	// Enable management of switch ports when the feature gate is enabled.
	c.enableNetworking = features.CurrentFeatureGate.Enabled(features.FeatureIronicNetworking)

	// Ironic currently only supports a single interface for standalone switch
	// port configurations, but we have this variable so that we can override
	// this to "noop" for the purpose of running e2e tests since we don't (yet)
	// have a virtual switch available in the test environment.  If, by the time
	// we implement a virtual switch in the test environment, we still don't
	// have other driver interfaces available in Ironic we can remove this
	// variable.
	c.networkInterface = os.Getenv("IRONIC_NETWORK_INTERFACE")
	if c.networkInterface == "" && c.enableNetworking {
		c.networkInterface = "ironic-networking"
	}

	return c, nil
}

func loadEndpointsFromEnv() (ironicEndpoint string, err error) {
	ironicEndpoint = os.Getenv("IRONIC_ENDPOINT")
	if ironicEndpoint == "" {
		err = errors.New("no IRONIC_ENDPOINT variable set")
	}
	return
}

func loadTLSConfigFromEnv() clients.TLSConfig {
	ironicCACertFile := os.Getenv("IRONIC_CACERT_FILE")
	if ironicCACertFile == "" {
		ironicCACertFile = "/opt/metal3/certs/ca/tls.crt"
	}
	ironicClientCertFile := os.Getenv("IRONIC_CLIENT_CERT_FILE")
	if ironicClientCertFile == "" {
		ironicClientCertFile = "/opt/metal3/certs/client/tls.crt"
	}
	ironicClientPrivKeyFile := os.Getenv("IRONIC_CLIENT_PRIVATE_KEY_FILE")
	if ironicClientPrivKeyFile == "" {
		ironicClientPrivKeyFile = "/opt/metal3/certs/client/tls.key"
	}
	insecure := false
	ironicInsecureStr := os.Getenv("IRONIC_INSECURE")
	if strings.EqualFold(ironicInsecureStr, "true") {
		insecure = true
	}
	skipClientSANVerify := false
	ironicSkipClientSANVerifyStr := os.Getenv("IRONIC_SKIP_CLIENT_SAN_VERIFY")
	if strings.EqualFold(ironicSkipClientSANVerifyStr, "true") {
		skipClientSANVerify = true
	}
	return clients.TLSConfig{
		TrustedCAFile:         ironicCACertFile,
		ClientCertificateFile: ironicClientCertFile,
		ClientPrivateKeyFile:  ironicClientPrivKeyFile,
		InsecureSkipVerify:    insecure,
		SkipClientSANVerify:   skipClientSANVerify,
	}
}

func ironicUnreadyReason(ironic *ironicv1alpha1.Ironic) string {
	cond := meta.FindStatusCondition(ironic.Status.Conditions, string(ironicv1alpha1.IronicStatusReady))
	if cond == nil || cond.ObservedGeneration != ironic.Generation {
		return "reconciliation hasn't started yet"
	}
	if cond.Status != metav1.ConditionTrue {
		return cond.Message
	}
	return ""
}

func (f *ironicProvisionerFactory) loadConfigFromIronicCR(ctx context.Context) (endpoint string, auth clients.AuthConfig, tlsConfig clients.TLSConfig, err error) {
	sm := secretutils.NewSecretManager(f.log, f.k8sClient, f.apiReader)

	// Get the Ironic CR
	ironicCR := &ironicv1alpha1.Ironic{}
	key := types.NamespacedName{
		Name:      f.ironicName,
		Namespace: f.ironicNamespace,
	}

	err = f.k8sClient.Get(ctx, key, ironicCR)
	if err != nil {
		return "", clients.AuthConfig{}, clients.TLSConfig{}, fmt.Errorf("failed to get Ironic resource %s/%s: %w", f.ironicNamespace, f.ironicName, err)
	}

	// Check if the Ironic CR is ready
	if unreadyReason := ironicUnreadyReason(ironicCR); unreadyReason != "" {
		return "", clients.AuthConfig{}, clients.TLSConfig{}, fmt.Errorf("ironic resource %s/%s is not ready: %s", f.ironicNamespace, f.ironicName, unreadyReason)
	}

	endpoint = fmt.Sprintf("http://%s.%s.svc", f.ironicName, f.ironicNamespace)

	// Handle authentication
	auth, err = f.loadAuthConfigFromIronicCR(ctx, &sm, ironicCR)
	if err != nil {
		return "", clients.AuthConfig{}, clients.TLSConfig{}, err
	}

	// Handle TLS.
	// Do it last because it may create a temporary file that will need to be cleaned up
	// by the caller even in case of an error.
	if ironicCR.Spec.TLS.CertificateName != "" {
		endpoint = fmt.Sprintf("https://%s.%s.svc", f.ironicName, f.ironicNamespace)
		tlsConfig, err = f.loadTLSConfigFromIronicCR(ctx, &sm, ironicCR)
		if err != nil {
			return "", clients.AuthConfig{}, clients.TLSConfig{}, err
		}
	}

	return endpoint, auth, tlsConfig, nil
}

func (f *ironicProvisionerFactory) loadAuthConfigFromIronicCR(ctx context.Context, sm *secretutils.SecretManager, ironicCR *ironicv1alpha1.Ironic) (clients.AuthConfig, error) {
	key := types.NamespacedName{
		Name:      ironicCR.Spec.APICredentialsName,
		Namespace: ironicCR.Namespace,
	}

	secret, err := sm.ObtainSecret(ctx, key)
	if err != nil {
		return clients.AuthConfig{}, fmt.Errorf("failed to get auth secret %s/%s: %w", key.Namespace, key.Name, err)
	}

	username, usernameExists := secret.Data["username"]
	password, passwordExists := secret.Data["password"]

	if !usernameExists || !passwordExists {
		return clients.AuthConfig{}, fmt.Errorf("auth secret %s/%s must contain 'username' and 'password' keys", key.Namespace, key.Name)
	}

	return clients.AuthConfig{
		Type:     clients.HTTPBasicAuth,
		Username: string(username),
		Password: string(password),
	}, nil
}

func (f *ironicProvisionerFactory) loadTLSConfigFromIronicCR(ctx context.Context, sm *secretutils.SecretManager, ironicCR *ironicv1alpha1.Ironic) (clients.TLSConfig, error) {
	// Allow client TLS configuration from the environment
	tlsConfig := loadTLSConfigFromEnv()

	key := types.NamespacedName{
		Name:      ironicCR.Spec.TLS.CertificateName,
		Namespace: ironicCR.Namespace,
	}

	secret, err := sm.ObtainSecret(ctx, key)
	if err != nil {
		return clients.TLSConfig{}, fmt.Errorf("failed to get TLS secret %s/%s: %w", ironicCR.Namespace, ironicCR.Spec.TLS.CertificateName, err)
	}

	caCert := secret.Data["tls.crt"]
	if caCert != nil {
		caFile, err := writeTempFile("ironic-ca-", caCert)
		if err != nil {
			return clients.TLSConfig{}, fmt.Errorf("failed to write CA certificate: %w", err)
		}
		tlsConfig.TrustedCAFile = caFile
		tlsConfig.TrustedCAFileIsTemporary = true
	}

	return tlsConfig, nil
}

func writeTempFile(prefix string, data []byte) (string, error) {
	tmpFile, err := os.CreateTemp("", prefix)
	if err != nil {
		return "", err
	}
	defer tmpFile.Close()

	name := tmpFile.Name()
	_, err = tmpFile.Write(data)
	if err != nil {
		if rmErr := os.Remove(name); rmErr != nil && !os.IsNotExist(rmErr) { //nolint:gosec // name is from os.CreateTemp, not user input
			rmErr = fmt.Errorf("failed to delete temporary file during clean-up: %w", rmErr)
			return "", errors.Join(err, rmErr)
		}
		return "", err
	}

	return name, nil
}
