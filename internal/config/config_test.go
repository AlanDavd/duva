package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestEnvironments(t *testing.T) {
	p := filepath.Join(t.TempDir(), "duva.yaml")
	os.WriteFile(p, []byte(`
http:
  base_url: http://localhost
  headers: {X-Client: duva, X-Tenant: dev}
defaults: {retries: 1}
environments:
  staging:
    http:
      base_url: https://staging
      headers: {X-Tenant: staging}
  prod:
    http: {base_url: "${DUVA_TEST_PROD_URL}"}
    auth:
      oauth2: {token_url: x, client_id: y, client_secret: "${DUVA_TEST_SECRET}"}
`), 0o644)

	// Unset vars in environments that aren't chosen don't matter.
	c, err := Load(p, "")
	if err != nil || c.HTTP.BaseURL != "http://localhost" || c.Auth.OAuth2 != nil {
		t.Fatalf("no env: %+v %v", c, err)
	}
	c, err = Load(p, "staging")
	if err != nil {
		t.Fatal(err)
	}
	h := c.HTTP.Headers
	if c.HTTP.BaseURL != "https://staging" || h["X-Client"] != "duva" || h["X-Tenant"] != "staging" || c.Defaults.Retries != 1 {
		t.Errorf("staging: %+v", c)
	}
	if _, err := Load(p, "prod"); err == nil || !strings.Contains(err.Error(), "DUVA_TEST_PROD_URL") {
		t.Errorf("prod without vars: %v", err)
	}
	t.Setenv("DUVA_TEST_PROD_URL", "https://prod")
	t.Setenv("DUVA_TEST_SECRET", "s3cr3t-value")
	c, err = Load(p, "prod")
	if err != nil || c.Auth.OAuth2.ClientSecret != "s3cr3t-value" || !reflect.DeepEqual(c.Secrets, []string{"s3cr3t-value"}) {
		t.Errorf("prod: %+v %v", c, err)
	}
	if _, err := Load(p, "qa"); err == nil || !strings.Contains(err.Error(), "staging") {
		t.Errorf("unknown env: %v", err)
	}
}
