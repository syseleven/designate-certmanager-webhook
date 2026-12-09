package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"

	whapi "github.com/cert-manager/cert-manager/pkg/acme/webhook/apis/acme/v1alpha1"
	acmeutil "github.com/cert-manager/cert-manager/pkg/issuer/acme/dns/util"
	logf "github.com/cert-manager/cert-manager/pkg/logs"
	acmetest "github.com/cert-manager/cert-manager/test/acme"

	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestRunsSuite runs the cert-manager ACME webhook conformance suite against
// a real OpenStack Designate zone, using the webhook's ambient credentials
// (the platform's cloud-credentials secret). It models the platform
// ClusterIssuer flow, where cert-manager sets AllowAmbientCredentials=true.
//
// Note: this suite previously ran with
// AllowAmbientCredentials=false and an empty config. That combination (a
// namespaced Issuer solved with the platform's credentials) is a security
// issue and is now refused by design.
func TestRunsSuite(t *testing.T) {
	logf.InitLogs()
	defer logf.FlushLogs()
	ctrl.SetLogger(logf.Log)

	zone := os.Getenv("TEST_ZONE_NAME")
	if zone == "" {
		t.Fatalf("TEST_ZONE_NAME is not set")
	}

	solver := &designateDNSProviderSolver{}
	fixture := acmetest.NewFixture(solver,
		acmetest.SetResolvedZone(zone),
		acmetest.SetDNSName("*."+zone),
		acmetest.SetAllowAmbientCredentials(true),
		// The fixture passes the config through json.Marshal, so a Go
		// string would arrive double-encoded (a JSON string, not an
		// object). An empty map marshals to the empty JSON object that
		// an issuer without any config sends.
		acmetest.SetConfig(map[string]interface{}{}),
	)

	fixture.RunBasic(t)
	fixture.RunExtended(t)
}

// TestTenantCredentialsSuite runs the per-Issuer credentials path (config.
// credentialsSecret) against a real OpenStack Designate zone owned by a
// tenant's own OpenStack credential. It models the namespaced Issuer flow,
// where cert-manager sets AllowAmbientCredentials=false.
//
// The test is skipped unless the following environment variables are set:
//
//	TEST_TENANT_ZONE_NAME                the tenant's Designate zone
//	TEST_TENANT_OS_AUTH_URL              Keystone URL
//	TEST_TENANT_OS_PROJECT_ID or TEST_TENANT_OS_PROJECT_NAME
//	TEST_TENANT_OS_USERNAME and TEST_TENANT_OS_PASSWORD
//	or TEST_TENANT_OS_APPLICATION_CREDENTIAL_ID and TEST_TENANT_OS_APPLICATION_CREDENTIAL_SECRET
//
// Optional: TEST_TENANT_OS_DOMAIN_NAME (default "Default"),
// TEST_TENANT_OS_REGION_NAME, TEST_TENANT_OS_CA_CERT.
func TestTenantCredentialsSuite(t *testing.T) {
	zone := os.Getenv("TEST_TENANT_ZONE_NAME")
	authURL := os.Getenv("TEST_TENANT_OS_AUTH_URL")
	if zone == "" || authURL == "" {
		t.Skip("TEST_TENANT_ZONE_NAME / TEST_TENANT_OS_AUTH_URL are not set; skipping tenant credentials integration test")
	}

	logf.InitLogs()
	defer logf.FlushLogs()
	ctrl.SetLogger(logf.Log)

	secretData := map[string]string{
		"OS_AUTH_URL": authURL,
	}
	if v := os.Getenv("TEST_TENANT_OS_DOMAIN_NAME"); v != "" {
		secretData["OS_DOMAIN_NAME"] = v
	} else {
		secretData["OS_DOMAIN_NAME"] = "Default"
	}
	if v := os.Getenv("TEST_TENANT_OS_REGION_NAME"); v != "" {
		secretData["OS_REGION_NAME"] = v
	}
	if v := os.Getenv("TEST_TENANT_OS_PROJECT_ID"); v != "" {
		secretData["OS_PROJECT_ID"] = v
	} else if v := os.Getenv("TEST_TENANT_OS_PROJECT_NAME"); v != "" {
		secretData["OS_PROJECT_NAME"] = v
	} else {
		t.Skip("neither TEST_TENANT_OS_PROJECT_ID nor TEST_TENANT_OS_PROJECT_NAME is set; skipping tenant credentials integration test")
	}
	if id := os.Getenv("TEST_TENANT_OS_APPLICATION_CREDENTIAL_ID"); id != "" {
		secret := os.Getenv("TEST_TENANT_OS_APPLICATION_CREDENTIAL_SECRET")
		if secret == "" {
			t.Skip("TEST_TENANT_OS_APPLICATION_CREDENTIAL_SECRET is not set; skipping tenant credentials integration test")
		}
		secretData["OS_APPLICATION_CREDENTIAL_ID"] = id
		secretData["OS_APPLICATION_CREDENTIAL_SECRET"] = secret
	} else {
		username := os.Getenv("TEST_TENANT_OS_USERNAME")
		password := os.Getenv("TEST_TENANT_OS_PASSWORD")
		if username == "" || password == "" {
			t.Skip("TEST_TENANT_OS_USERNAME / TEST_TENANT_OS_PASSWORD are not set; skipping tenant credentials integration test")
		}
		secretData["OS_USERNAME"] = username
		secretData["OS_PASSWORD"] = password
	}
	if v := os.Getenv("TEST_TENANT_OS_CA_CERT"); v != "" {
		secretData["OS_CA_CERT"] = v
	}

	const (
		namespace  = "tenant-credentials-test"
		secretName = "test-tenant-credentials"
	)

	// A bare kube-apiserver (envtest) provides the API for the test namespace
	// and the credentials secret. It is skipped when the envtest binaries
	// (etcd, kube-apiserver) are not available.
	env := &envtest.Environment{AttachControlPlaneOutput: false}
	if _, err := env.Start(); err != nil {
		t.Skipf("skipping tenant credentials integration test (envtest not available): %v", err)
	}
	defer func() {
		if err := env.Stop(); err != nil {
			t.Errorf("failed to shut down control plane: %v", err)
		}
	}()

	env.Config.UserAgent = rest.DefaultKubernetesUserAgent()

	clientset, err := kubernetes.NewForConfig(env.Config)
	if err != nil {
		t.Fatalf("failed to create kubernetes client: %v", err)
	}
	ctx := t.Context()

	if _, err := clientset.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: namespace},
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create test namespace: %v", err)
	}
	if _, err := clientset.CoreV1().Secrets(namespace).Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: secretName},
		StringData: secretData,
	}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("failed to create credentials secret: %v", err)
	}

	solver := &designateDNSProviderSolver{}
	stopCh := make(chan struct{})
	defer close(stopCh)
	if err := solver.Initialize(env.Config, stopCh); err != nil {
		t.Fatalf("failed to initialize solver: %v", err)
	}

	ch := &whapi.ChallengeRequest{
		UID:                     "tenant-credentials-test",
		Type:                    "dns-01",
		DNSName:                 "*" + zone,
		Key:                     "123d==",
		ResolvedZone:            zone,
		ResolvedFQDN:            fmt.Sprintf("_acme-challenge.%s", zone),
		ResourceNamespace:       namespace,
		AllowAmbientCredentials: false,
		Config:                  testConfig(t, map[string]interface{}{"credentialsSecret": secretName}),
	}

	if err := solver.Present(ch); err != nil {
		t.Fatalf("Present failed: %v", err)
	}
	defer func() {
		if err := solver.CleanUp(ch); err != nil {
			t.Errorf("CleanUp failed: %v", err)
		}
	}()

	dnsServer := "8.8.8.8:53"
	if err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		return acmeutil.PreCheckDNS(ctx, ch.ResolvedFQDN, ch.Key, []string{dnsServer}, true)
	}); err != nil {
		t.Fatalf("error waiting for DNS record propagation: %v", err)
	}

	if err := solver.CleanUp(ch); err != nil {
		t.Fatalf("CleanUp failed: %v", err)
	}
	if err := wait.PollUntilContextTimeout(ctx, 3*time.Second, 2*time.Minute, true, func(ctx context.Context) (bool, error) {
		msg, err := acmeutil.DNSQuery(ctx, ch.ResolvedFQDN, dns.TypeTXT, []string{dnsServer}, true)
		if err != nil {
			return false, err
		}
		return msg.Rcode == dns.RcodeNameError, nil
	}); err != nil {
		t.Fatalf("error waiting for record deletion: %v", err)
	}
}

// fakeOpenStack emulates just enough of Keystone (v3 auth) and Designate (v2)
// to exercise the solver without a real OpenStack cloud. The same fake serves
// both roles: the keystone part issues tokens and advertises the designate
// part in the service catalog.
type fakeOpenStack struct {
	keystoneURL  string
	designateURL string

	mu           sync.Mutex
	tokenCounter int
	authReqs     []map[string]interface{}
	createdRS    []map[string]interface{}
	deletedIDs   []string
	recordsets   map[string]map[string]interface{}
}

func newFakeOpenStack(t *testing.T) *fakeOpenStack {
	t.Helper()

	f := &fakeOpenStack{
		recordsets: make(map[string]map[string]interface{}),
	}

	keystone := httptest.NewServer(http.HandlerFunc(f.keystoneHandler))
	t.Cleanup(keystone.Close)
	f.keystoneURL = keystone.URL + "/v3/"

	designate := httptest.NewServer(http.HandlerFunc(f.designateHandler))
	t.Cleanup(designate.Close)
	f.designateURL = designate.URL + "/"

	return f
}

func (f *fakeOpenStack) keystoneHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/v3/auth/tokens" {
		http.NotFound(w, r)
		return
	}

	var body map[string]interface{}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}

	req := map[string]interface{}{}
	if auth, ok := body["auth"].(map[string]interface{}); ok {
		if identity, ok := auth["identity"].(map[string]interface{}); ok {
			if pw, ok := identity["password"].(map[string]interface{}); ok {
				req["auth"] = "password"
				if user, ok := pw["user"].(map[string]interface{}); ok {
					req["username"] = user["name"]
					req["password"] = user["password"]
					if d, ok := user["domain"].(map[string]interface{}); ok {
						req["domain"] = d["name"]
					}
				}
			}
			if ac, ok := identity["application_credential"].(map[string]interface{}); ok {
				req["auth"] = "application_credential"
				req["application_credential_id"] = ac["id"]
				req["application_credential_name"] = ac["name"]
				req["application_credential_secret"] = ac["secret"]
			}
		}
		if scope, ok := auth["scope"].(map[string]interface{}); ok {
			if project, ok := scope["project"].(map[string]interface{}); ok {
				req["project_id"] = project["id"]
				req["project_name"] = project["name"]
			}
		}
	}

	f.mu.Lock()
	f.tokenCounter++
	token := fmt.Sprintf("fake-token-%d", f.tokenCounter)
	f.authReqs = append(f.authReqs, req)
	f.mu.Unlock()

	w.Header().Set("X-Subject-Token", token)
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"token": map[string]interface{}{
			"methods":    []string{"password"},
			"expires_at": "2030-01-01T00:00:00+00:00",
			"catalog": []map[string]interface{}{
				{
					"type": "dns",
					"name": "designate",
					"endpoints": []map[string]interface{}{
						{
							"id":        "ep-dns-public",
							"interface": "public",
							"region":    "RegionOne",
							"url":       f.designateURL,
						},
					},
				},
			},
		},
	})
}

func (f *fakeOpenStack) designateHandler(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v2/zones":
		w.Header().Set("Content-Type", "application/json")
		zoneName := r.URL.Query().Get("name")
		if zoneName == "" {
			zoneName = "example.com."
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"zones": []map[string]interface{}{
				{
					"id":     "zone-1",
					"name":   zoneName,
					"email":  "admin@example.com",
					"status": "active",
					"ttl":    3600,
				},
			},
		})

	case r.Method == http.MethodPost && r.URL.Path == "/v2/zones/zone-1/recordsets":
		var created map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		created["id"] = fmt.Sprintf("rs-%d", len(f.createdRS)+1)
		created["zone_id"] = "zone-1"

		f.mu.Lock()
		f.createdRS = append(f.createdRS, created)
		f.recordsets[created["id"].(string)] = created
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"recordset": created})

	case r.Method == http.MethodGet && r.URL.Path == "/v2/zones/zone-1/recordsets":
		name := r.URL.Query().Get("name")
		data := r.URL.Query().Get("data")

		f.mu.Lock()
		var matching []map[string]interface{}
		for _, rs := range f.recordsets {
			if rs["name"] != name {
				continue
			}
			if data != "" {
				records, _ := rs["records"].([]interface{})
				contains := false
				for _, rec := range records {
					if rec == data {
						contains = true
						break
					}
				}
				if !contains {
					continue
				}
			}
			matching = append(matching, rs)
		}
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"recordsets": matching})

	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v2/zones/zone-1/recordsets/"):
		id := strings.TrimPrefix(r.URL.Path, "/v2/zones/zone-1/recordsets/")
		f.mu.Lock()
		delete(f.recordsets, id)
		f.deletedIDs = append(f.deletedIDs, id)
		f.mu.Unlock()
		w.WriteHeader(http.StatusAccepted)

	default:
		http.NotFound(w, r)
	}
}

// authRequests returns a copy of the captured auth requests.
func (f *fakeOpenStack) authRequests() []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]interface{}, len(f.authReqs))
	copy(out, f.authReqs)
	return out
}

func (f *fakeOpenStack) created() []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]map[string]interface{}, len(f.createdRS))
	copy(out, f.createdRS)
	return out
}

func (f *fakeOpenStack) deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.deletedIDs))
	copy(out, f.deletedIDs)
	return out
}

// newTestSolver builds a solver for unit tests. The ambient client is
// deliberately left nil unless the test initializes one, so any accidental
// use of the ambient path fails loudly.
func newTestSolver(tenantEnabled bool, kube kubernetes.Interface) *designateDNSProviderSolver {
	return &designateDNSProviderSolver{
		kubeClient:               kube,
		tenantCredentialsEnabled: tenantEnabled,
		clients:                  newDesignateClientCache(clientCacheSize),
	}
}

func testConfig(t *testing.T, v interface{}) *apiextensionsv1.JSON {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}
	return &apiextensionsv1.JSON{Raw: b}
}

func testChallenge(config *apiextensionsv1.JSON, namespace string, allowAmbient bool) *whapi.ChallengeRequest {
	return &whapi.ChallengeRequest{
		UID:                     "test-uid",
		Type:                    "dns-01",
		DNSName:                 "*.example.com",
		Key:                     "123d==",
		ResolvedZone:            "example.com.",
		ResolvedFQDN:            "_acme-challenge.example.com.",
		ResourceNamespace:       namespace,
		AllowAmbientCredentials: allowAmbient,
		Config:                  config,
	}
}

func credentialSecret(namespace, name string, stringData map[string]string) *corev1.Secret {
	// Build Data directly: the fake clientset does not perform the
	// StringData -> Data conversion that a real apiserver does.
	data := make(map[string][]byte, len(stringData))
	for k, v := range stringData {
		data[k] = []byte(v)
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Data:       data,
	}
}

// TestPresentRefusesAmbientCredentialsForNamespacedIssuer covers the
// vulnerable scenario: a namespaced Issuer (AllowAmbientCredentials=false)
// without its own credentials must be refused, even though the webhook pod
// holds the platform's ambient credentials.
func TestPresentRefusesAmbientCredentialsForNamespacedIssuer(t *testing.T) {
	solver := newTestSolver(true, fake.NewClientset())

	for _, cfg := range []interface{}{nil, map[string]interface{}{}} {
		var chConfig *apiextensionsv1.JSON
		if cfg != nil {
			chConfig = testConfig(t, cfg)
		}
		ch := testChallenge(chConfig, "tenant-a", false)
		err := solver.Present(ch)
		if err == nil {
			t.Fatalf("expected Present to refuse a namespaced issuer without credentials, got nil")
		}
		if !strings.Contains(err.Error(), "ambient credentials are not allowed") {
			t.Fatalf("unexpected refusal message: %v", err)
		}
	}
}

// TestPresentRefusesTenantCredentialsWhenDisabled verifies the kill switch:
// with tenantCredentials disabled, referencing a credentialsSecret must fail
// instead of silently falling through to another code path.
func TestPresentRefusesTenantCredentialsWhenDisabled(t *testing.T) {
	kube := fake.NewClientset(credentialSecret("tenant-a", "creds", map[string]string{
		"OS_AUTH_URL": "http://127.0.0.1/v3/",
	}))
	solver := newTestSolver(false, kube)

	ch := testChallenge(testConfig(t, map[string]interface{}{"credentialsSecret": "creds"}), "tenant-a", false)
	err := solver.Present(ch)
	if err == nil {
		t.Fatal("expected Present to fail, got nil")
	}
	if !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPresentRefusesUnknownConfigField(t *testing.T) {
	solver := newTestSolver(true, fake.NewClientset())

	ch := testChallenge(testConfig(t, map[string]interface{}{"credentialSecret": "creds"}), "tenant-a", false)
	err := solver.Present(ch)
	if err == nil {
		t.Fatal("expected Present to fail, got nil")
	}
	if !strings.Contains(err.Error(), "invalid solver config") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPresentRefusesMalformedConfigJSON(t *testing.T) {
	solver := newTestSolver(true, fake.NewClientset())

	ch := testChallenge(&apiextensionsv1.JSON{Raw: []byte(`{"credentialsSecret": `)}, "tenant-a", false)
	if err := solver.Present(ch); err == nil {
		t.Fatal("expected Present to fail, got nil")
	}
}

func TestPresentRefusesMissingCredentialsSecret(t *testing.T) {
	solver := newTestSolver(true, fake.NewClientset()) // no secret at all

	ch := testChallenge(testConfig(t, map[string]interface{}{"credentialsSecret": "creds"}), "tenant-a", false)
	err := solver.Present(ch)
	if err == nil {
		t.Fatal("expected Present to fail, got nil")
	}
	if !strings.Contains(err.Error(), "failed to read credentials secret tenant-a/creds") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestTenantPresentCleanUpWithFakeOpenStack exercises the full per-Issuer
// flow against the fake Keystone/Designate: the challenge must authenticate
// with the secret's credentials (never ambient ones) and write/clean up the
// TXT record in the zone.
func TestTenantPresentCleanUpWithFakeOpenStack(t *testing.T) {
	fs := newFakeOpenStack(t)

	kube := fake.NewClientset(credentialSecret("tenant-a", "creds", map[string]string{
		"OS_AUTH_URL":    fs.keystoneURL,
		"OS_USERNAME":    "tenant-user",
		"OS_PASSWORD":    "tenant-password",
		"OS_DOMAIN_NAME": "Default",
		"OS_PROJECT_ID":  "project-tenant",
		"OS_REGION_NAME": "RegionOne",
	}))
	solver := newTestSolver(true, kube)

	ch := testChallenge(testConfig(t, map[string]interface{}{"credentialsSecret": "creds"}), "tenant-a", false)
	if err := solver.Present(ch); err != nil {
		t.Fatalf("Present failed: %v", err)
	}

	// exactly one auth, using the secret's credentials and project scope
	auths := fs.authRequests()
	if len(auths) != 1 {
		t.Fatalf("expected 1 auth request, got %d", len(auths))
	}
	if got := auths[0]["username"]; got != "tenant-user" {
		t.Fatalf("expected auth with username tenant-user, got %v", got)
	}
	if got := auths[0]["password"]; got != "tenant-password" {
		t.Fatalf("expected auth with the secret's password, got %v", got)
	}
	if got := auths[0]["domain"]; got != "Default" {
		t.Fatalf("expected user domain Default, got %v", got)
	}
	if got := auths[0]["project_id"]; got != "project-tenant" {
		t.Fatalf("expected project scope project-tenant, got %v", got)
	}

	created := fs.created()
	if len(created) != 1 {
		t.Fatalf("expected 1 created recordset, got %d", len(created))
	}
	if got := created[0]["name"]; got != "_acme-challenge.example.com." {
		t.Fatalf("unexpected recordset name: %v", got)
	}
	if got := created[0]["type"]; got != "TXT" {
		t.Fatalf("unexpected recordset type: %v", got)
	}
	if got := created[0]["ttl"]; got != float64(60) {
		t.Fatalf("unexpected recordset ttl: %v", got)
	}
	records, _ := created[0]["records"].([]interface{})
	if len(records) != 1 || records[0] != `"123d=="` {
		t.Fatalf("unexpected records: %v", created[0]["records"])
	}

	// CleanUp reuses the cached client (no second auth) and deletes the record
	if err := solver.CleanUp(ch); err != nil {
		t.Fatalf("CleanUp failed: %v", err)
	}
	if got := len(fs.authRequests()); got != 1 {
		t.Fatalf("expected client to be cached (still 1 auth request), got %d", got)
	}
	if deleted := fs.deleted(); len(deleted) != 1 {
		t.Fatalf("expected 1 deleted recordset, got %v", deleted)
	}
}

// TestTenantSecretPinnedToResourceNamespace verifies that the credentials
// secret is only ever read from the issuer's namespace, never from anywhere
// else.
func TestTenantSecretPinnedToResourceNamespace(t *testing.T) {
	fs := newFakeOpenStack(t)
	secret := credentialSecret("other-namespace", "creds", map[string]string{
		"OS_AUTH_URL": fs.keystoneURL,
	})
	kube := fake.NewClientset(secret)
	solver := newTestSolver(true, kube)

	ch := testChallenge(testConfig(t, map[string]interface{}{"credentialsSecret": "creds"}), "tenant-a", false)
	err := solver.Present(ch)
	if err == nil {
		t.Fatal("expected Present to fail, got nil")
	}
	if !strings.Contains(err.Error(), "failed to read credentials secret tenant-a/creds") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(fs.authRequests()) != 0 {
		t.Fatalf("expected no auth attempt, got %d", len(fs.authRequests()))
	}
}

// TestAmbientAllowedUsesAmbientClient verifies the platform path (ClusterIssuer
// flow): with AllowAmbientCredentials=true and no explicit credentials, the
// ambient client built in Initialize from the pod's environment is used.
func TestAmbientAllowedUsesAmbientClient(t *testing.T) {
	fs := newFakeOpenStack(t)

	t.Setenv("OS_AUTH_URL", fs.keystoneURL)
	t.Setenv("OS_USERNAME", "platform-user")
	t.Setenv("OS_PASSWORD", "platform-password")
	t.Setenv("OS_DOMAIN_NAME", "Default")
	t.Setenv("OS_PROJECT_ID", "project-platform")
	t.Setenv("OS_REGION_NAME", "RegionOne")

	solver := &designateDNSProviderSolver{}
	stopCh := make(chan struct{})
	if err := solver.Initialize(&rest.Config{Host: "https://127.0.0.1:1"}, stopCh); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	close(stopCh)

	ch := testChallenge(nil, "cert-manager", true)
	if err := solver.Present(ch); err != nil {
		t.Fatalf("Present failed: %v", err)
	}

	auths := fs.authRequests()
	if len(auths) != 1 {
		t.Fatalf("expected 1 auth request, got %d", len(auths))
	}
	if got := auths[0]["username"]; got != "platform-user" {
		t.Fatalf("expected ambient auth with platform-user, got %v", got)
	}
}

// TestExplicitSecretWinsOverAmbient verifies that an explicit credentialsSecret
// is used even when ambient credentials would be allowed (ClusterIssuer with
// its own dedicated service account).
func TestExplicitSecretWinsOverAmbient(t *testing.T) {
	fs := newFakeOpenStack(t)

	t.Setenv("OS_AUTH_URL", fs.keystoneURL)
	t.Setenv("OS_USERNAME", "platform-user")
	t.Setenv("OS_PASSWORD", "platform-password")
	t.Setenv("OS_DOMAIN_NAME", "Default")
	t.Setenv("OS_PROJECT_ID", "project-platform")
	t.Setenv("OS_REGION_NAME", "RegionOne")
	t.Setenv(tenantCredentialsEnvVar, "true")

	kube := fake.NewClientset(credentialSecret("cert-manager", "dedicated-creds", map[string]string{
		"OS_AUTH_URL":    fs.keystoneURL,
		"OS_USERNAME":    "dedicated-user",
		"OS_PASSWORD":    "dedicated-password",
		"OS_DOMAIN_NAME": "Default",
		"OS_PROJECT_ID":  "project-dedicated",
		"OS_REGION_NAME": "RegionOne",
	}))

	solver := &designateDNSProviderSolver{
		kubeClient: kube,
	}
	stopCh := make(chan struct{})
	if err := solver.Initialize(&rest.Config{Host: "https://127.0.0.1:1"}, stopCh); err != nil {
		t.Fatalf("Initialize failed: %v", err)
	}
	close(stopCh)

	ch := testChallenge(testConfig(t, map[string]interface{}{"credentialsSecret": "dedicated-creds"}), "cert-manager", true)
	if err := solver.Present(ch); err != nil {
		t.Fatalf("Present failed: %v", err)
	}

	// Initialize authenticated with the ambient (platform) credentials;
	// Present must have used the secret's dedicated credentials.
	auths := fs.authRequests()
	if len(auths) != 2 {
		t.Fatalf("expected 2 auth requests (ambient init + tenant secret), got %d: %v", len(auths), auths)
	}
	if got := auths[len(auths)-1]["username"]; got != "dedicated-user" {
		t.Fatalf("expected the challenge to be solved with dedicated-user, got %v", got)
	}
	if got := auths[len(auths)-1]["project_id"]; got != "project-dedicated" {
		t.Fatalf("expected the challenge to be solved in project project-dedicated, got %v", got)
	}
}

// TestClientCacheKeepsSeparateClientsPerIdentity verifies that distinct
// credential identities get distinct clients (and re-authenticate), while
// repeated use of the same identity reuses the cached client.
func TestClientCacheKeepsSeparateClientsPerIdentity(t *testing.T) {
	fs := newFakeOpenStack(t)

	secretA := credentialSecret("tenant-a", "creds", map[string]string{
		"OS_AUTH_URL":    fs.keystoneURL,
		"OS_USERNAME":    "user-a",
		"OS_PASSWORD":    "pass-a",
		"OS_DOMAIN_NAME": "Default",
		"OS_PROJECT_ID":  "project-a",
		"OS_REGION_NAME": "RegionOne",
	})
	secretB := credentialSecret("tenant-b", "creds", map[string]string{
		"OS_AUTH_URL":    fs.keystoneURL,
		"OS_USERNAME":    "user-b",
		"OS_PASSWORD":    "pass-b",
		"OS_DOMAIN_NAME": "Default",
		"OS_PROJECT_ID":  "project-b",
		"OS_REGION_NAME": "RegionOne",
	})
	kube := fake.NewClientset(secretA, secretB)
	solver := newTestSolver(true, kube)

	present := func(namespace string) error {
		ch := testChallenge(testConfig(t, map[string]interface{}{"credentialsSecret": "creds"}), namespace, false)
		return solver.Present(ch)
	}

	if err := present("tenant-a"); err != nil {
		t.Fatalf("Present A failed: %v", err)
	}
	if err := present("tenant-b"); err != nil {
		t.Fatalf("Present B failed: %v", err)
	}
	if err := present("tenant-a"); err != nil {
		t.Fatalf("Present A (repeat) failed: %v", err)
	}

	auths := fs.authRequests()
	if len(auths) != 2 {
		t.Fatalf("expected 2 auth requests (one per identity), got %d", len(auths))
	}
	usernames := []string{auths[0]["username"].(string), auths[1]["username"].(string)}
	if usernames[0] != "user-a" || usernames[1] != "user-b" {
		t.Fatalf("unexpected auth order: %v", usernames)
	}
}

// TestPresentRefusesWithoutResourceNamespace guards against a challenge that
// names a credentials secret but does not carry the issuer namespace.
func TestPresentRefusesWithoutResourceNamespace(t *testing.T) {
	solver := newTestSolver(true, fake.NewClientset())

	ch := testChallenge(testConfig(t, map[string]interface{}{"credentialsSecret": "creds"}), "", false)
	err := solver.Present(ch)
	if err == nil {
		t.Fatal("expected Present to fail, got nil")
	}
	if !strings.Contains(err.Error(), "does not carry the issuer namespace") {
		t.Fatalf("unexpected error: %v", err)
	}
}

// TestClientCacheEvictsLRU checks the bounded cache evicts the least
// recently used entry once full.
func TestClientCacheEvictsLRU(t *testing.T) {
	cache := newDesignateClientCache(2)

	cache.put("a", nil)
	cache.put("b", nil)
	cache.put("c", nil) // evicts "a"

	if _, ok := cache.get("a"); ok {
		t.Fatal("expected entry a to be evicted")
	}
	if _, ok := cache.get("b"); !ok {
		t.Fatal("expected entry b to remain")
	}
	if _, ok := cache.get("c"); !ok {
		t.Fatal("expected entry c to remain")
	}
}
