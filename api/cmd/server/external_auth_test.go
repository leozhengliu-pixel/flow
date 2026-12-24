package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"flow/api/internal/config"

	"github.com/go-jose/go-jose/v4"

	"flow/api/internal/store"
)

func TestAuthProvidersAndEmailGate(t *testing.T) {
	repository, err := store.OpenSQLiteTestFixture(filepath.Join(t.TempDir(), "flow.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer repository.Close()
	server := &server{store: repository, uploadPath: t.TempDir(), externalAuth: &externalAuth{config: config.AuthConfig{EmailEnabled: false, SAML: config.SAMLProvider{Enabled: true, DisplayName: "Company SSO"}}, providers: map[string]*oidcClient{"oidc": {name: "Enterprise OIDC"}}, saml: nil}}
	handler := newHandler(server)
	request := httptest.NewRequest(http.MethodGet, "/api/auth/providers", nil)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("providers status=%d body=%s", response.Code, response.Body.String())
	}
	var result struct {
		Email     bool                        `json:"email"`
		Providers []struct{ ID, Name string } `json:"providers"`
	}
	if json.Unmarshal(response.Body.Bytes(), &result) != nil || result.Email || len(result.Providers) != 1 || result.Providers[0].ID != "oidc" {
		t.Fatalf("providers response=%#v", result)
	}
	request = httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusNotFound {
		t.Fatalf("disabled email login status=%d", response.Code)
	}
}

func TestAllowedExternalEmail(t *testing.T) {
	if !allowedExternalEmail("User@Example.com", []string{"example.com"}) || allowedExternalEmail("user@other.com", []string{"example.com"}) {
		t.Fatal("external email domain restriction failed")
	}
}

func TestExternalOIDCRoleMapping(t *testing.T) {
	provider := config.OIDCProvider{RoleClaim: "groups", RoleMapping: map[string]string{"staff": "admin"}, DefaultRole: "member"}
	if got := externalOIDCRole(provider, map[string]any{"groups": []any{"staff"}}); got != "admin" {
		t.Fatalf("mapped OIDC role = %q", got)
	}
	if got := externalOIDCRole(provider, map[string]any{}); got != "member" {
		t.Fatalf("default OIDC role = %q", got)
	}
	if got := externalOIDCRole(provider, map[string]any{"groups": []any{"unknown"}}); got != "member" {
		t.Fatalf("unmapped OIDC role should use default, got %q", got)
	}
}

func TestOIDCRejectsOversizedRSAJWK(t *testing.T) {
	modulus := new(big.Int).Lsh(big.NewInt(1), 4096)
	keyJSON := []byte(`{"kty":"RSA","n":"` + base64.RawURLEncoding.EncodeToString(modulus.Bytes()) + `","e":"AQAB"}`)
	var key jose.JSONWebKey
	if err := json.Unmarshal(keyJSON, &key); err == nil || !strings.Contains(err.Error(), "modulus too large") {
		t.Fatalf("oversized RSA JWK error = %v", err)
	}
}

func TestConfigureSAMLFromMetadata(t *testing.T) {
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	certificateRaw, err := x509.CreateCertificate(rand.Reader, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Flow SAML test"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}, &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Flow SAML test"}, NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature}, &privateKey.PublicKey, privateKey)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)})
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certificateRaw})
	metadata := `<?xml version="1.0"?><EntityDescriptor xmlns="urn:oasis:names:tc:SAML:2.0:metadata" entityID="https://idp.example"><IDPSSODescriptor protocolSupportEnumeration="urn:oasis:names:tc:SAML:2.0:protocol"><KeyDescriptor use="signing"><KeyInfo xmlns="http://www.w3.org/2000/09/xmldsig#"><X509Data><X509Certificate>` + base64.StdEncoding.EncodeToString(certificateRaw) + `</X509Certificate></X509Data></KeyInfo></KeyDescriptor><SingleSignOnService Binding="urn:oasis:names:tc:SAML:2.0:bindings:HTTP-Redirect" Location="https://idp.example/sso"/></IDPSSODescriptor></EntityDescriptor>`
	middleware, err := configureSAML(t.Context(), config.SAMLProvider{Enabled: true, MetadataXML: metadata, EntityID: "https://flow.example", ACSURL: "https://flow.example/api/auth/saml/acs", SPPrivateKey: string(keyPEM), SPCertificate: string(certPEM)}, "https://flow.example")
	if err != nil {
		t.Fatal(err)
	}
	if middleware.ServiceProvider.AcsURL.Path != "/api/auth/saml/acs" || middleware.ServiceProvider.MetadataURL.Path != "/api/auth/saml/metadata" {
		t.Fatalf("SAML endpoints: ACS=%s metadata=%s", middleware.ServiceProvider.AcsURL.Path, middleware.ServiceProvider.MetadataURL.Path)
	}
}

func TestExternalAuthBusy(t *testing.T) {
	for _, tc := range []struct{ accept, language, want string }{
		{"text/html", "en", "Sign-in is busy. Please try again shortly."},
		{"text/html,application/json", "zh-CN", "登录服务繁忙，请稍后重试。"},
		{"application/json", "en", ""},
	} {
		r := httptest.NewRequest(http.MethodGet, "/callback", nil)
		r.Header.Set("Accept", tc.accept)
		r.Header.Set("Accept-Language", tc.language)
		w := httptest.NewRecorder()
		if !writeExternalAuthBusy(w, r, "https://app.example", store.ErrDatabaseWriteBusy) {
			t.Fatal("busy error not handled")
		}
		if tc.want == "" {
			if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || w.Header().Get("Location") != "" {
				t.Fatalf("API response %d", w.Code)
			}
			continue
		}
		loc, err := w.Result().Location()
		if w.Code != http.StatusFound || err != nil || loc.Host != "app.example" || loc.Path != "/auth/error" || loc.Query().Get("error") != tc.want {
			t.Fatalf("browser response %d %v %v", w.Code, loc, err)
		}
	}
}
