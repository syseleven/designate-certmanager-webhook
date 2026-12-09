package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack/dns/v2/recordsets"
	"github.com/gophercloud/gophercloud/openstack/dns/v2/zones"

	log "github.com/sirupsen/logrus"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/cert-manager/cert-manager/pkg/acme/webhook/apis/acme/v1alpha1"
	"github.com/cert-manager/cert-manager/pkg/acme/webhook/cmd"
)

const GroupName = "acme.syseleven.de"

// tenantCredentialsEnvVar enables the per-Issuer credential path
// (config.credentialsSecret) when set to "true". It is set by the Helm chart
// from the tenantCredentials.enabled value.
const tenantCredentialsEnvVar = "DESIGNATE_TENANT_CREDENTIALS"

// clientCacheSize bounds the number of cached Designate clients.
const clientCacheSize = 512

// secretLookupTimeout bounds how long reading a credentials Secret may take.
const secretLookupTimeout = 10 * time.Second

func main() {
	cmd.RunWebhookServer(GroupName,
		&designateDNSProviderSolver{},
	)
}

// solverConfig is the JSON "config" block of the webhook provider as
// configured on a cert-manager Issuer or ClusterIssuer:
//
//	solvers:
//	- dns01:
//	    webhook:
//	      groupName: acme.syseleven.de
//	      solverName: designatedns
//	      config:
//	        credentialsSecret: my-designate-credentials
//
// credentialsSecret names a Secret in the namespace of the Issuer holding the
// OpenStack credentials (same keys as the documented cloud-credentials
// secret). If unset, the challenge is solved with the webhook's ambient
// credentials - which cert-manager only permits for ClusterIssuers.
type solverConfig struct {
	CredentialsSecret string `json:"credentialsSecret,omitempty"`
}

// parseSolverConfig decodes ch.Config. Unknown fields are rejected so that
// typos fail fast instead of silently falling back to the ambient path.
func parseSolverConfig(cfg *apiextensionsv1.JSON) (*solverConfig, error) {
	out := &solverConfig{}
	if cfg == nil || len(cfg.Raw) == 0 {
		return out, nil
	}
	dec := json.NewDecoder(bytes.NewReader(cfg.Raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return nil, fmt.Errorf("designate: invalid solver config: %w", err)
	}
	return out, nil
}

// envBool parses a boolean environment variable; any value other than
// "true" (case-insensitive) or "1" yields false.
func envBool(name string) bool {
	v := os.Getenv(name)
	if v == "true" || v == "1" || v == "TRUE" || v == "True" {
		return true
	}
	return false
}

type designateDNSProviderSolver struct {
	// ambientClient is a Designate client using the credentials from the
	// webhook pod's environment (the platform's cloud-credentials secret).
	// It may only be used for challenges where cert-manager sets
	// AllowAmbientCredentials (ClusterIssuers by default).
	ambientClient *gophercloud.ServiceClient

	// kubeClient reads per-Issuer credentials Secrets.
	kubeClient kubernetes.Interface

	// tenantCredentialsEnabled gates the config.credentialsSecret path.
	tenantCredentialsEnabled bool

	// clients caches Designate clients keyed by credential identity.
	clients *designateClientCache
}

func (c *designateDNSProviderSolver) Name() string {
	return "designatedns"
}

// clientForChallenge selects the Designate client for a challenge request.
//
// Security model: the ambient platform credentials must never be
// used for challenges that cert-manager marks as not allowed to use ambient
// credentials (namespaced Issuers by default). Such challenges must either
// reference their own credentials via config.credentialsSecret (a Secret in
// the Issuer's namespace, resolved from ch.ResourceNamespace), or are
// refused.
func (c *designateDNSProviderSolver) clientForChallenge(ctx context.Context, ch *v1alpha1.ChallengeRequest) (*gophercloud.ServiceClient, error) {
	cfg, err := parseSolverConfig(ch.Config)
	if err != nil {
		return nil, err
	}

	if cfg.CredentialsSecret != "" {
		if !c.tenantCredentialsEnabled {
			return nil, errors.New("designate: per-Issuer credentials (config.credentialsSecret) are disabled in this webhook deployment (helm value tenantCredentials.enabled=false); use a ClusterIssuer that may use the platform's credentials instead")
		}
		if ch.ResourceNamespace == "" {
			return nil, errors.New("designate: challenge request does not carry the issuer namespace, cannot resolve config.credentialsSecret")
		}
		log.Debugf("challenge %s: using per-Issuer credentials from secret %s/%s", ch.UID, ch.ResourceNamespace, cfg.CredentialsSecret)

		ctx, cancel := context.WithTimeout(ctx, secretLookupTimeout)
		defer cancel()
		secret, err := c.kubeClient.CoreV1().Secrets(ch.ResourceNamespace).Get(ctx, cfg.CredentialsSecret, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("designate: failed to read credentials secret %s/%s: %w", ch.ResourceNamespace, cfg.CredentialsSecret, err)
		}

		return c.clientFromSecretData(ch.ResourceNamespace, cfg.CredentialsSecret, secret.Data)
	}

	if !ch.AllowAmbientCredentials {
		return nil, errors.New("designate: ambient credentials are not allowed for this issuer; namespaced issuers must reference their own OpenStack credentials via config.credentialsSecret (see the webhook README)")
	}
	if c.ambientClient == nil {
		return nil, errors.New("designate: ambient Designate client is not available; no OS_* credentials are configured on the webhook pod")
	}
	return c.ambientClient, nil
}

// clientFromSecretData returns a Designate client for the given credential
// data, using the cache keyed by credential identity so that repeated
// challenges do not re-authenticate against Keystone every time.
func (c *designateDNSProviderSolver) clientFromSecretData(namespace, secretName string, data map[string][]byte) (*gophercloud.ServiceClient, error) {
	opts, region, err := authOptionsFromSecretData(data)
	if err != nil {
		return nil, fmt.Errorf("designate: credentials secret %s/%s is invalid: %w", namespace, secretName, err)
	}

	key := clientIdentityKey(opts, region, secretValue(data, "OS_CA_CERT"), tlsSkipVerifySet(data))
	if cl, ok := c.clients.get(key); ok {
		return cl, nil
	}

	tlsConfig, err := tlsConfigFromSecretData(data)
	if err != nil {
		return nil, fmt.Errorf("designate: credentials secret %s/%s has invalid TLS settings: %w", namespace, secretName, err)
	}

	cl, err := newDesignateServiceClient(opts, region, tlsConfig)
	if err != nil {
		return nil, fmt.Errorf("designate: failed to create Designate client from credentials secret %s/%s: %w", namespace, secretName, err)
	}

	c.clients.put(key, cl)
	return cl, nil
}

// clientIdentityKey derives a stable cache key from the identity-relevant
// parts of the credential. Secret values (passwords, application credential
// secrets) are intentionally not part of the key; the client already holds
// them for re-authentication.
func clientIdentityKey(opts gophercloud.AuthOptions, region, caCert string, skipTLSVerify bool) string {
	identity := strings.Join([]string{
		opts.IdentityEndpoint,
		opts.Username,
		opts.UserID,
		opts.DomainID,
		opts.DomainName,
		opts.TenantID,
		opts.TenantName,
		opts.ApplicationCredentialID,
		opts.ApplicationCredentialName,
		region,
		caCert,
		strconv.FormatBool(skipTLSVerify),
	}, "\x00")
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

func tlsSkipVerifySet(data map[string][]byte) bool {
	switch secretValue(data, "OS_INSECURE_SKIP_TLS_VERIFY") {
	case "true", "1":
		return true
	}
	return false
}

type designateClientEntry struct {
	client   *gophercloud.ServiceClient
	lastUsed time.Time
}

// designateClientCache is a bounded LRU cache of Designate clients.
type designateClientCache struct {
	mu         sync.Mutex
	maxEntries int
	entries    map[string]*designateClientEntry
}

func newDesignateClientCache(maxEntries int) *designateClientCache {
	return &designateClientCache{
		maxEntries: maxEntries,
		entries:    make(map[string]*designateClientEntry),
	}
}

func (c *designateClientCache) get(key string) (*gophercloud.ServiceClient, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	entry.lastUsed = time.Now()
	return entry.client, true
}

func (c *designateClientCache) put(key string, client *gophercloud.ServiceClient) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if _, exists := c.entries[key]; !exists && len(c.entries) >= c.maxEntries {
		// Evict the least recently used entry.
		var oldestKey string
		var oldest time.Time
		for k, e := range c.entries {
			if oldestKey == "" || e.lastUsed.Before(oldest) {
				oldestKey = k
				oldest = e.lastUsed
			}
		}
		delete(c.entries, oldestKey)
	}
	c.entries[key] = &designateClientEntry{client: client, lastUsed: time.Now()}
}

func (c *designateDNSProviderSolver) Present(ch *v1alpha1.ChallengeRequest) error {
	log.Debugf("Present() called ch.DNSName=%s ch.ResolvedZone=%s ch.ResolvedFQDN=%s ch.Type=%s", ch.DNSName, ch.ResolvedZone, ch.ResolvedFQDN, ch.Type)

	client, err := c.clientForChallenge(context.Background(), ch)
	if err != nil {
		return err
	}

	listOpts := zones.ListOpts{
		Name: ch.ResolvedZone,
	}

	allPages, err := zones.List(client, listOpts).AllPages()
	if err != nil {
		return fmt.Errorf("failed to list zones: %w", err)
	}

	allZones, err := zones.ExtractZones(allPages)
	if err != nil {
		return fmt.Errorf("failed to extract zones: %w", err)
	}

	if len(allZones) != 1 {
		return fmt.Errorf("Present: Expected to find 1 zone %s, found %v", ch.ResolvedZone, len(allZones))
	}

	var opts recordsets.CreateOpts
	opts.Name = ch.ResolvedFQDN
	opts.Type = "TXT"
	opts.Records = []string{quoteRecord(ch.Key)}
	opts.TTL = 60

	_, err = recordsets.Create(client, allZones[0].ID, opts).Extract()
	if err != nil {
		return fmt.Errorf("failed to create record set: %w", err)
	}

	return nil
}

func (c *designateDNSProviderSolver) CleanUp(ch *v1alpha1.ChallengeRequest) error {
	log.Debugf("CleanUp called ch.ResolvedZone=%s ch.ResolvedFQDN=%s", ch.ResolvedZone, ch.ResolvedFQDN)

	client, err := c.clientForChallenge(context.Background(), ch)
	if err != nil {
		return err
	}

	listOpts := zones.ListOpts{
		Name: ch.ResolvedZone,
	}

	allPages, err := zones.List(client, listOpts).AllPages()
	if err != nil {
		return fmt.Errorf("failed to list zones: %w", err)
	}

	allZones, err := zones.ExtractZones(allPages)
	if err != nil {
		return fmt.Errorf("failed to extract zones: %w", err)
	}

	if len(allZones) != 1 {
		return fmt.Errorf("CleanUp: Expected to find 1 zone %s, found %v", ch.ResolvedZone, len(allZones))
	}

	recordListOpts := recordsets.ListOpts{
		Name: ch.ResolvedFQDN,
		Type: "TXT",
		Data: quoteRecord(ch.Key),
	}

	allRecordPages, err := recordsets.ListByZone(client, allZones[0].ID, recordListOpts).AllPages()

	if err != nil {
		return fmt.Errorf("failed to list record sets: %w", err)
	}

	allRRs, err := recordsets.ExtractRecordSets(allRecordPages)
	if err != nil {
		return fmt.Errorf("failed to extract record sets: %w", err)
	}

	if len(allRRs) == 0 {
		// cleanup may happen multiple times, at least in tests
		// => no error if RS was already deleted
		return nil
	}

	if len(allRRs) != 1 {
		return fmt.Errorf("CleanUp: Expected to find 1 recordset matching %s in zone %s, found %v", ch.ResolvedFQDN, ch.ResolvedZone, len(allRRs))
	}

	// TODO rather than deleting the whole recordset we may have to delete individual records from it, i.e. perform an update rather than a delete
	err = recordsets.Delete(client, allZones[0].ID, allRRs[0].ID).ExtractErr()
	if err != nil {
		return fmt.Errorf("failed to delete recordset: %w", err)
	}
	return nil
}

func (c *designateDNSProviderSolver) Initialize(kubeClientConfig *rest.Config, stopCh <-chan struct{}) error {
	log.Debugf("Initialize called")

	ambient, err := createDesignateServiceClient()
	if err != nil {
		return fmt.Errorf("failed to create ambient Designate client: %w", err)
	}
	c.ambientClient = ambient

	if c.kubeClient == nil {
		kubeClient, err := kubernetes.NewForConfig(kubeClientConfig)
		if err != nil {
			return fmt.Errorf("failed to create Kubernetes client: %w", err)
		}
		c.kubeClient = kubeClient
	}

	c.tenantCredentialsEnabled = envBool(tenantCredentialsEnvVar)
	if c.tenantCredentialsEnabled {
		log.Infof("Per-Issuer credentials (config.credentialsSecret) are enabled; the webhook may read credential Secrets from issuer namespaces")
	} else {
		log.Infof("Per-Issuer credentials are disabled; challenges are only solved with the platform's ambient credentials when allowed")
	}
	c.clients = newDesignateClientCache(clientCacheSize)

	return nil
}

func quoteRecord(r string) string {
	if strings.HasPrefix(r, "\"") && strings.HasSuffix(r, "\"") {
		return r
	} else {
		return strconv.Quote(r)
	}
}
