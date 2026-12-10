/*
Copyright 2017 The Kubernetes Authors.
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

package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gophercloud/gophercloud"
	"github.com/gophercloud/gophercloud/openstack"

	"github.com/kubernetes-incubator/external-dns/pkg/tlsutils"
	log "github.com/sirupsen/logrus"
)

// copies environment variables to new names without overwriting existing values
func remapEnv(mapping map[string]string) {
	for k, v := range mapping {
		currentVal := os.Getenv(k)
		newVal := os.Getenv(v)
		if currentVal == "" && newVal != "" {
			os.Setenv(k, newVal)
		}
	}
}

// normalizeIdentityEndpoint appends a trailing slash and a default identity
// API version (v2.0) if the endpoint does not name one.
func normalizeIdentityEndpoint(endpoint string) string {
	if !strings.HasSuffix(endpoint, "/") {
		endpoint += "/"
	}
	if !strings.HasSuffix(endpoint, "/v2.0/") && !strings.HasSuffix(endpoint, "/v3/") {
		endpoint += "v2.0/"
	}
	return endpoint
}

// secretValue returns the string value of key in data ("" if absent).
func secretValue(data map[string][]byte, key string) string {
	return string(data[key])
}

// getAuthSettings returns OpenStack Keystone authentication settings by obtaining
// values from standard environment variables.
// also fixes incompatibilities between gophercloud implementation and *-stackrc files that can be downloaded
// from OpenStack dashboard in latest versions
func getAuthSettings() (gophercloud.AuthOptions, error) {
	remapEnv(map[string]string{
		"OS_TENANT_NAME": "OS_PROJECT_NAME",
		"OS_TENANT_ID":   "OS_PROJECT_ID",
		"OS_DOMAIN_NAME": "OS_USER_DOMAIN_NAME",
		"OS_DOMAIN_ID":   "OS_USER_DOMAIN_ID",
	})

	opts, err := openstack.AuthOptionsFromEnv()
	if err != nil {
		return gophercloud.AuthOptions{}, fmt.Errorf("failed to get auth options from env: %w", err)
	}
	opts.AllowReauth = true
	opts.IdentityEndpoint = normalizeIdentityEndpoint(opts.IdentityEndpoint)
	return opts, nil
}

// authOptionsFromSecretData returns OpenStack Keystone authentication settings
// from the data of a Kubernetes Secret. The expected keys are the same as the
// OS_* environment variables documented in the README, including the
// OS_TENANT_*/OS_DOMAIN_* openrc-style aliases.
func authOptionsFromSecretData(data map[string][]byte) (gophercloud.AuthOptions, string, error) {
	authURL := secretValue(data, "OS_AUTH_URL")
	if authURL == "" {
		return gophercloud.AuthOptions{}, "", errors.New(`designate: credentials secret is missing required key "OS_AUTH_URL"`)
	}

	// openrc-style aliases, mirroring remapEnv() for the environment-based path.
	tenantID := secretValue(data, "OS_PROJECT_ID")
	if tenantID == "" {
		tenantID = secretValue(data, "OS_TENANT_ID")
	}
	tenantName := secretValue(data, "OS_PROJECT_NAME")
	if tenantName == "" {
		tenantName = secretValue(data, "OS_TENANT_NAME")
	}
	userDomainName := secretValue(data, "OS_USER_DOMAIN_NAME")
	if userDomainName == "" {
		userDomainName = secretValue(data, "OS_DOMAIN_NAME")
	}
	userDomainID := secretValue(data, "OS_USER_DOMAIN_ID")
	if userDomainID == "" {
		userDomainID = secretValue(data, "OS_DOMAIN_ID")
	}

	username := secretValue(data, "OS_USERNAME")
	password := secretValue(data, "OS_PASSWORD")
	applicationCredentialID := secretValue(data, "OS_APPLICATION_CREDENTIAL_ID")
	applicationCredentialName := secretValue(data, "OS_APPLICATION_CREDENTIAL_NAME")
	applicationCredentialSecret := secretValue(data, "OS_APPLICATION_CREDENTIAL_SECRET")

	if username == "" && password == "" && applicationCredentialID == "" && applicationCredentialName == "" {
		return gophercloud.AuthOptions{}, "", errors.New(`designate: credentials secret must contain either "OS_USERNAME" and "OS_PASSWORD" or an application credential ("OS_APPLICATION_CREDENTIAL_ID" or "OS_APPLICATION_CREDENTIAL_NAME") together with "OS_APPLICATION_CREDENTIAL_SECRET"`)
	}
	if username != "" && password == "" {
		return gophercloud.AuthOptions{}, "", errors.New(`designate: credentials secret contains "OS_USERNAME" but is missing "OS_PASSWORD"`)
	}
	if password != "" && username == "" {
		return gophercloud.AuthOptions{}, "", errors.New(`designate: credentials secret contains "OS_PASSWORD" but is missing "OS_USERNAME"`)
	}
	if (applicationCredentialID != "" || applicationCredentialName != "") && applicationCredentialSecret == "" {
		return gophercloud.AuthOptions{}, "", errors.New(`designate: credentials secret references an application credential but is missing "OS_APPLICATION_CREDENTIAL_SECRET"`)
	}
	if tenantID == "" && tenantName == "" {
		return gophercloud.AuthOptions{}, "", errors.New(`designate: credentials secret is missing "OS_PROJECT_ID" or "OS_PROJECT_NAME"`)
	}

	opts := gophercloud.AuthOptions{
		IdentityEndpoint:            normalizeIdentityEndpoint(authURL),
		Username:                    username,
		Password:                    password,
		DomainID:                    userDomainID,
		DomainName:                  userDomainName,
		TenantID:                    tenantID,
		TenantName:                  tenantName,
		ApplicationCredentialID:     applicationCredentialID,
		ApplicationCredentialName:   applicationCredentialName,
		ApplicationCredentialSecret: applicationCredentialSecret,
		AllowReauth:                 true,
	}
	return opts, secretValue(data, "OS_REGION_NAME"), nil
}

// tlsConfigFromSecretData builds the TLS configuration for connections to a
// tenant's OpenStack endpoints. If the secret provides "OS_CA_CERT" (PEM),
// only that CA is trusted; otherwise the system trust store is used.
// "OS_INSECURE_SKIP_TLS_VERIFY" set to "true" disables certificate
// verification for this tenant's connections only. The platform's own
// OPENSTACK_* TLS settings never apply to tenant clients.
func tlsConfigFromSecretData(data map[string][]byte) (*tls.Config, error) {
	tlsConfig := &tls.Config{}

	if ca := secretValue(data, "OS_CA_CERT"); ca != "" {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM([]byte(ca)) {
			return nil, errors.New(`designate: credentials secret key "OS_CA_CERT" does not contain a valid PEM-encoded CA certificate`)
		}
		tlsConfig.RootCAs = pool
	}

	switch secretValue(data, "OS_INSECURE_SKIP_TLS_VERIFY") {
	case "true", "1":
		tlsConfig.InsecureSkipVerify = true
	}

	return tlsConfig, nil
}

// newDesignateServiceClient authenticates to the Keystone at
// opts.IdentityEndpoint using the provided TLS configuration and returns a
// Designate v2 service client. region may be empty.
func newDesignateServiceClient(opts gophercloud.AuthOptions, region string, tlsConfig *tls.Config) (*gophercloud.ServiceClient, error) {
	log.Infof("Using OpenStack Keystone at %s", opts.IdentityEndpoint)
	authProvider, err := openstack.NewClient(opts.IdentityEndpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to create auth provider: %w", err)
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		TLSClientConfig:       tlsConfig,
	}
	authProvider.HTTPClient.Transport = transport

	if err = openstack.Authenticate(authProvider, opts); err != nil {
		return nil, fmt.Errorf("failed to authenticate: %w", err)
	}

	eo := gophercloud.EndpointOpts{
		Region: region,
	}

	client, err := openstack.NewDNSV2(authProvider, eo)
	if err != nil {
		return nil, fmt.Errorf("failed to create DNSV2 client: %w", err)
	}
	log.Infof("Found OpenStack Designate service at %s", client.Endpoint)
	return client, nil
}

// createDesignateServiceClient authenticates using the credentials from the
// pod's environment (the platform's "cloud-credentials" secret).
func createDesignateServiceClient() (*gophercloud.ServiceClient, error) {
	opts, err := getAuthSettings()
	if err != nil {
		return nil, fmt.Errorf("failed to get auth settings: %w", err)
	}

	tlsConfig, err := tlsutils.CreateTLSConfig("OPENSTACK")
	if err != nil {
		return nil, fmt.Errorf("failed to create TLS config: %w", err)
	}

	return newDesignateServiceClient(opts, os.Getenv("OS_REGION_NAME"), tlsConfig)
}
