package client

import (
	"crypto/x509"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serverCAPEM(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

func TestNewCATrustTransportTrustsGivenCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	tr, err := NewCATrustTransport(serverCAPEM(t, srv))
	if err != nil {
		t.Fatalf("NewCATrustTransport: %v", err)
	}
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err != nil {
		t.Fatalf("request to server signed by the given CA failed: %v", err)
	}
	_ = resp.Body.Close()
}

// Controllers such as NetFoundry hosted ones serve a publicly trusted
// certificate while the EST CA only covers the private PKI, so the transport
// must trust the system roots in addition to the given CA.
func TestNewCATrustTransportKeepsSystemRoots(t *testing.T) {
	system, err := x509.SystemCertPool()
	if err != nil || system == nil {
		t.Skipf("system cert pool unavailable: %v", err)
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	caPEM := serverCAPEM(t, srv)

	tr, err := NewCATrustTransport(caPEM)
	if err != nil {
		t.Fatalf("NewCATrustTransport: %v", err)
	}

	want := system.Clone()
	if !want.AppendCertsFromPEM([]byte(caPEM)) {
		t.Fatal("cannot append test CA")
	}
	if !tr.TLSClientConfig.RootCAs.Equal(want) {
		t.Errorf("RootCAs is not the system roots plus the given CA")
	}

	onlyGiven := x509.NewCertPool()
	onlyGiven.AppendCertsFromPEM([]byte(caPEM))
	if tr.TLSClientConfig.RootCAs.Equal(onlyGiven) {
		t.Errorf("RootCAs contains only the given CA, system roots are missing")
	}
}

func TestNewCATrustTransportRejectsInvalidPEM(t *testing.T) {
	if _, err := NewCATrustTransport("not a certificate"); err == nil {
		t.Error("expected an error for invalid PEM")
	}
}
