package main

import (
	"strings"
	"testing"
)

// TestInvalidCredentialsSecret covers the pre-authentication validation of
// the per-Issuer credentials secret: misconfigured secrets must produce
// explicit, actionable errors instead of cryptic Keystone failures.
func TestInvalidCredentialsSecret(t *testing.T) {
	cases := []struct {
		name       string
		stringData map[string]string
		wantErr    string
	}{
		{
			name:       "missing auth url",
			stringData: map[string]string{"OS_USERNAME": "u", "OS_PASSWORD": "p", "OS_PROJECT_ID": "p1"},
			wantErr:    `missing required key "OS_AUTH_URL"`,
		},
		{
			name:       "username without password",
			stringData: map[string]string{"OS_AUTH_URL": "http://k/v3/", "OS_USERNAME": "u", "OS_PROJECT_ID": "p1"},
			wantErr:    `missing "OS_PASSWORD"`,
		},
		{
			name:       "password without username",
			stringData: map[string]string{"OS_AUTH_URL": "http://k/v3/", "OS_PASSWORD": "p", "OS_PROJECT_ID": "p1"},
			wantErr:    `missing "OS_USERNAME"`,
		},
		{
			name:       "application credential without secret",
			stringData: map[string]string{"OS_AUTH_URL": "http://k/v3/", "OS_APPLICATION_CREDENTIAL_ID": "ac", "OS_PROJECT_ID": "p1"},
			wantErr:    `missing "OS_APPLICATION_CREDENTIAL_SECRET"`,
		},
		{
			name:       "no identity at all",
			stringData: map[string]string{"OS_AUTH_URL": "http://k/v3/", "OS_PROJECT_ID": "p1"},
			wantErr:    `must contain either "OS_USERNAME" and "OS_PASSWORD"`,
		},
		{
			name:       "missing project",
			stringData: map[string]string{"OS_AUTH_URL": "http://k/v3/", "OS_USERNAME": "u", "OS_PASSWORD": "p"},
			wantErr:    `missing "OS_PROJECT_ID" or "OS_PROJECT_NAME"`,
		},
		{
			name: "application credential by id",
			stringData: map[string]string{
				"OS_AUTH_URL":                      "http://k/v3/",
				"OS_PROJECT_ID":                    "p1",
				"OS_APPLICATION_CREDENTIAL_ID":     "ac",
				"OS_APPLICATION_CREDENTIAL_SECRET": "ac-secret",
			},
			wantErr: "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := make(map[string][]byte)
			for k, v := range tc.stringData {
				data[k] = []byte(v)
			}
			_, _, err := authOptionsFromSecretData(data)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("expected valid credentials, got: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}
