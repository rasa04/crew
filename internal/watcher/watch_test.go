package watcher

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/rasa04/crew/internal/loop"
)

// Only a host that cannot be dialed is offline; one that answers wrongly is an error to report.
func TestFetchOfflineOnlyWhenTheDialFails(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	addr := l.Addr().String()
	l.Close()
	req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/x", nil)
	if _, err := fetch(req, &struct{}{}, nil); err == nil || !loop.OfflineRe.MatchString(err.Error()) {
		t.Fatalf("a refused dial: %v", err)
	}
	srv := httptest.NewTLSServer(http.NotFoundHandler()) // a certificate this client does not trust
	defer srv.Close()
	req, _ = http.NewRequest(http.MethodGet, srv.URL, nil)
	if _, err := fetch(req, &struct{}{}, nil); err == nil || loop.OfflineRe.MatchString(err.Error()) {
		t.Fatalf("a TLS failure taken for no connection: %v", err)
	}
}
