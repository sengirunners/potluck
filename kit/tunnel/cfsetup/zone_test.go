package cfsetup

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoginZone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cert.pem")
	cert := pem.EncodeToMemory(&pem.Block{Type: "ARGO TUNNEL TOKEN", Bytes: []byte(`{"zoneID":"zone-id","apiToken":"test-token"}`)})
	if err := os.WriteFile(path, cert, 0600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/zones/zone-id" || r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("incorrect zone lookup request")
			w.WriteHeader(400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"success":true,"result":{"id":"zone-id","name":"example.com"}}`))
	}))
	defer srv.Close()
	if zone, err := loginZone(context.Background(), path, srv.URL, srv.Client()); err != nil || zone != "example.com" {
		t.Fatalf("zone %q: %v", zone, err)
	}
	if err := os.WriteFile(path, []byte("not a certificate with test-token"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loginZone(context.Background(), path, srv.URL, srv.Client()); err == nil || strings.Contains(err.Error(), "test-token") {
		t.Fatalf("invalid certificate: %v", err)
	}
}
